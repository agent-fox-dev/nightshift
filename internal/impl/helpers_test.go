package impl_test

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/spec/afspec"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/gate/gatetest"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// registered is a workspace source holding the slugs it lists.
type registered []string

func (r registered) Get(_ context.Context, slug string) (workspace.Workspace, error) {
	if !slices.Contains(r, slug) {
		return workspace.Workspace{}, fmt.Errorf("workspace %s: %w", slug, workspace.ErrNotFound)
	}
	return workspace.Workspace{Slug: slug}, nil
}

func (r registered) List(context.Context) ([]workspace.Workspace, error) {
	out := make([]workspace.Workspace, len(r))
	for i, slug := range r {
		out[i] = workspace.Workspace{Slug: slug}
	}
	return out, nil
}

// pkg is a package of the fixtures, built through afspec: a full package
// with one task that touches greet.go, active unless sealed.
type pkg struct {
	id, name string
	// deps are the packages its tasks.json names as dependencies, in order.
	deps string
	// paths are what its task touches, in order, greet.go for none.
	paths string
	// done has every task done; claimed has its task in progress; sealed
	// seals the package with its task open.
	done, claimed, sealed bool
}

// The packages of the fixtures: the one an item implements, and the ones
// it may depend on.
var (
	greeting = pkg{id: "12", name: "greeting"}
	alpha    = pkg{id: "02", name: "alpha"}
	beta     = pkg{id: "03", name: "beta"}
	gamma    = pkg{id: "04", name: "gamma"}
)

// greetingDir is the directory of the package the fixtures' items
// implement.
const greetingDir = ".specs/12_greeting"

// needing is the package with the dependencies ids, in that order.
func (p pkg) needing(ids ...string) pkg {
	p.deps = strings.Join(ids, " ")
	return p
}

// touching is the package whose task touches paths, in that order.
func (p pkg) touching(paths ...string) pkg {
	p.paths = strings.Join(paths, " ")
	return p
}

// finished is the package with every task done.
func (p pkg) finished() pkg {
	p.done = true
	return p
}

// begun is the package with its task in progress.
func (p pkg) begun() pkg {
	p.claimed = true
	return p
}

// dir is the package's directory in a repository.
func (p pkg) dir() string { return ".specs/" + p.id + "_" + p.name }

// built holds the files of each package asked for, built once per test
// process.
var built sync.Map

// files is the files of a tree whose .specs holds the package, by
// slash-separated path.
func (p pkg) files(t testing.TB) map[string]string {
	t.Helper()
	build, _ := built.LoadOrStore(p, sync.OnceValues(p.build))
	files, err := build.(func() (map[string]string, error))()
	if err != nil {
		t.Fatalf("building the package %s: %v", p.dir(), err)
	}
	return files
}

// build saves the package through afspec and reads the tree it wrote.
func (p pkg) build() (map[string]string, error) {
	root, err := os.MkdirTemp("", "impl-package-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	dir := filepath.Join(root, filepath.FromSlash(p.dir()))
	spec := afspec.CreateSpec(p.id, p.name)
	spec.Title, spec.CreatedAt, spec.Source = "Greeting", "2026-11-28T00:00:00Z", "docs/prd/greeting.md"
	spec.PRDBody = "# Greeting\n\n## Intent\n\nGreet the person.\n\n## Goals\n\n- Say hello.\n\n## Non-goals\n\n- Say more.\n"
	rationale := "a person likes to be greeted"
	req, err := afspec.AddRequirement(*spec.Requirements, afspec.Requirement{Id: "REQ-1", Title: "Greeting", Rationale: &rationale,
		Criteria: []afspec.Criterion{afspec.EventDrivenCriterion("REQ-1.1", "a person asks", "greeter", "say hello").
			WithContract("the text hello").WithCheck(afspec.CheckKindUnit, nil, "assert greet() == 'hello'")}})
	if err != nil {
		return nil, err
	}
	req, err = afspec.AddExecutionPath(req, afspec.ExecutionPath{Id: "PATH-1", Title: "A greeting",
		Steps: []afspec.PathStep{{Actor: "person", Action: "asks"}, {Actor: "greeter", Action: "says hello"}},
		Smoke: afspec.Smoke{RealComponents: []string{"greeter"}, EndState: []string{"hello is printed"}}})
	if err != nil {
		return nil, err
	}
	touches := []string{"greet.go"}
	if p.paths != "" {
		touches = strings.Fields(p.paths)
	}
	tasks, err := afspec.AddTask(*spec.Tasks, afspec.Task{Id: 1, Title: "Greet", Criteria: []string{"REQ-1"},
		Steps: []string{"write greet"}, Touches: touches})
	if err != nil {
		return nil, err
	}
	tasks.TestCommands = afspec.TestCommands{AllTests: "go test ./...", Linter: "go vet ./..."}
	for _, id := range strings.Fields(p.deps) {
		tasks = afspec.AddDependency(tasks, afspec.Dependency{Spec: id, Reason: "builds on it"})
	}
	spec.Requirements, spec.Tasks = &req, &tasks
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := spec.Save(dir); err != nil {
		return nil, err
	}
	active, err := spec.Transition("active", dir)
	if err != nil {
		return nil, err
	}
	if p.done {
		// The task and the integration task a full package has after it.
		active.Progress = active.CompleteTaskStates([]int{1, 2})
		if err := active.SaveProgress(dir); err != nil {
			return nil, err
		}
	}
	if p.claimed {
		if active.Progress, err = active.TransitionTask(1, "in_progress"); err != nil {
			return nil, err
		}
		if err := active.SaveProgress(dir); err != nil {
			return nil, err
		}
	}
	if p.sealed {
		if _, err := active.Transition("sealed", dir); err != nil {
			return nil, err
		}
	}
	files := map[string]string{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		files[filepath.ToSlash(rel)] = string(content)
		return err
	})
	return files, err
}

// tree is the files of the packages together, as one commit holds them.
func tree(t testing.TB, pkgs ...pkg) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, p := range pkgs {
		for name, content := range p.files(t) {
			files[name] = content
		}
	}
	return files
}

// keptPlans stands in for the plan service: it holds the package kept
// for each item that has one, its directory and, where a test gave them,
// its files, and the functions registered to prepare a plan's answer.
type keptPlans struct {
	mu       sync.Mutex
	dirs     map[int64]string
	files    map[int64]map[string][]byte
	prepares map[string]func(ctx context.Context, n int64) error
	// taken is how often the plan of each item was told to take the head
	// of its restored branch.
	taken map[int64]int
}

// keep makes dir the directory of the package kept for the item n.
func (k *keptPlans) keep(n int64, dir string) { k.keepFiles(n, dir, nil) }

// keepFiles makes the package in dir with files, by their path below it,
// the one kept for the item n.
func (k *keptPlans) keepFiles(n int64, dir string, files map[string][]byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.dirs == nil {
		k.dirs, k.files = map[int64]string{}, map[int64]map[string][]byte{}
	}
	k.dirs[n], k.files[n] = dir, files
}

// TakeRestored counts the call for the item n.
func (k *keptPlans) TakeRestored(_ context.Context, n int64) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.taken == nil {
		k.taken = map[int64]int{}
	}
	k.taken[n]++
	return nil
}

// restored is how often TakeRestored was called for the item n.
func (k *keptPlans) restored(n int64) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.taken[n]
}

func (k *keptPlans) Kept(_ context.Context, n int64) (plan.Package, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	dir, ok := k.dirs[n]
	if !ok {
		return plan.Package{}, fmt.Errorf("item %d: %w", n, plan.ErrNotFound)
	}
	return plan.Package{Number: strings.SplitN(strings.TrimPrefix(dir, ".specs/"), "_", 2)[0], Dir: dir, Files: k.files[n]}, nil
}

func (k *keptPlans) RegisterPrepare(name string, fn func(ctx context.Context, n int64) error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.prepares == nil {
		k.prepares = map[string]func(ctx context.Context, n int64) error{}
	}
	k.prepares[name] = fn
}

// prepare is the function registered under name to prepare a plan's
// answer, nil for none.
func (k *keptPlans) prepare(name string) func(ctx context.Context, n int64) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.prepares[name]
}

// fakeScheduler stands in for the scheduler: it records the guards and the
// steps registered with it and every session asked for, and answers each
// request with the next scripted session, calling the request's Accept
// before a session completes, as the session service does, and recording
// what it answered. A request nothing is scripted for ends interrupted.
// It counts how often it was woken, records the failures it was given and
// the decisions it was to open for two of them, holds the items a test
// pauses, and keeps what is to be called at a resume.
type fakeScheduler struct {
	mu       sync.Mutex
	requests []sched.Request
	answers  []error
	script   []func(req sched.Request) (session.RunResult, error)
	guards   map[string]sched.Guard
	steps    map[string]sched.StepFunc
	wakes    int
	// seen, when set, is told of each request as it is asked.
	seen func(req sched.Request)

	failures []failure
	opened   []failure
	// open, when set, opens the decision of two failures in a row.
	open    func(ctx context.Context, n int64, step string, failures []sched.Failure) (inbox.Decision, error)
	held    map[int64]bool
	resumes []func(ctx context.Context, it item.Item) error
	// asking, when set, is told of each question whether an item is paused,
	// once it is answered.
	asking func(n int64)
}

// failure is a failure of an item's step the service gave the scheduler:
// one with RecordFailure, or the ones in a row it opened a decision for.
type failure struct {
	item    int64
	step    string
	reasons []string
	stream  string
}

func (s *fakeScheduler) RecordFailure(_ context.Context, n int64, step, reason, streamPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = append(s.failures, failure{item: n, step: step, reasons: []string{reason}, stream: streamPath})
	return nil
}

func (s *fakeScheduler) OpenSessionFailed(ctx context.Context, n int64, step string, failures []sched.Failure) (inbox.Decision, error) {
	f := failure{item: n, step: step}
	for _, one := range failures {
		f.reasons = append(f.reasons, one.Reason)
	}
	s.mu.Lock()
	s.opened = append(s.opened, f)
	open := s.open
	s.mu.Unlock()
	if open == nil {
		return inbox.Decision{}, nil
	}
	return open(ctx, n, step, failures)
}

func (s *fakeScheduler) Paused(n int64) bool {
	s.mu.Lock()
	held, asking := s.held[n], s.asking
	s.mu.Unlock()
	if asking != nil {
		asking(n)
	}
	return held
}

func (s *fakeScheduler) OnResume(fn func(ctx context.Context, it item.Item) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumes = append(s.resumes, fn)
}

// pause holds the item n, or lets it go.
func (s *fakeScheduler) pause(n int64, held bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held == nil {
		s.held = map[int64]bool{}
	}
	s.held[n] = held
}

// resume lets the item it go and calls what was registered for a resume.
func (s *fakeScheduler) resume(ctx context.Context, it item.Item) error {
	s.pause(it.Number, false)
	s.mu.Lock()
	fns := slices.Clone(s.resumes)
	s.mu.Unlock()
	for _, fn := range fns {
		if err := fn(ctx, it); err != nil {
			return err
		}
	}
	return nil
}

// recorded is the failures the service recorded, and failed the decisions
// it opened for failures in a row.
func (s *fakeScheduler) recorded() (failures, opened []failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.failures), slices.Clone(s.opened)
}

// then scripts the next session asked for.
func (s *fakeScheduler) then(run func(req sched.Request) (session.RunResult, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script = append(s.script, run)
}

func (s *fakeScheduler) RunSession(ctx context.Context, req sched.Request) (session.RunResult, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	var run func(sched.Request) (session.RunResult, error)
	if len(s.script) > 0 {
		run, s.script = s.script[0], s.script[1:]
	}
	seen := s.seen
	s.mu.Unlock()
	if seen != nil {
		seen(req)
	}
	if run == nil {
		return session.RunResult{Outcome: session.Interrupted}, nil
	}
	res, err := run(req)
	if err == nil && res.Outcome == session.Completed && req.Accept != nil {
		err := req.Accept(ctx, res)
		s.mu.Lock()
		s.answers = append(s.answers, err)
		s.mu.Unlock()
		if err != nil {
			res.Outcome, res.Reason = session.Failed, strings.SplitN(err.Error(), "\n", 2)[0]
		}
	}
	return res, err
}

func (s *fakeScheduler) RegisterStep(state string, fn sched.StepFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steps == nil {
		s.steps = map[string]sched.StepFunc{}
	}
	s.steps[state] = fn
}

func (s *fakeScheduler) RegisterGuard(name string, g sched.Guard) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.guards == nil {
		s.guards = map[string]sched.Guard{}
	}
	s.guards[name] = g
}

func (s *fakeScheduler) Wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wakes++
}

// step is the step registered for the state state, and guard the guard
// registered under name; each is nil for none.
func (s *fakeScheduler) step(state string) sched.StepFunc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steps[state]
}

func (s *fakeScheduler) guard(name string) sched.Guard {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.guards[name]
}

// woken is how often the service woke the scheduler.
func (s *fakeScheduler) woken() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wakes
}

// asked is the requests the service made, in order.
func (s *fakeScheduler) asked() []sched.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// accepted is what the accept function of each completed session
// answered, in order: nil for a session it took.
func (s *fakeScheduler) accepted() []error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.answers)
}

// testClock is a clock a test moves.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// advance moves the clock on by d.
func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// lockedBuffer is a buffer the service's goroutines and the test share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fixture is an impl service over a copy of the store template, with a
// real item service, inbox, event log and change service, against a fake
// hub that holds the workspace demo, with a stub of the plan service's
// kept packages and a stub scheduler. The service's steps and guard are
// registered with the stub scheduler. The store is a file the fixture can
// open again, as a daemon that is started again does. The service's
// commands find a fake speca of the fixture's own, and its gate is a
// stand-in that counts its calls and leaves no verdict until the fixture
// is gating.
type fixture struct {
	path     string
	store    *store.Store
	hub      *hubtest.Hub
	repo     *hubtest.Repository
	client   *hub.Client
	log      *event.Log
	inbox    *inbox.Inbox
	items    *item.Service
	changes  *change.Service
	plans    *keptPlans
	sessions *fakeScheduler
	clock    *testClock
	logs     *lockedBuffer
	svc      *impl.Service
	worker   string
	speca    *gatetest.Speca
	runner   *command.Runner
	// dir is the directory of the session user's files.
	dir string
	// real is whether the service's own gate runs, and gates how often
	// the stand-in was called in its place.
	real  bool
	gates atomic.Int64
	// own is the service's own gate.
	own func(context.Context, int64, hub.Change) error
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := &fixture{
		hub: h, client: hub.New(h.URL(), worker, approver), plans: &keptPlans{}, sessions: &fakeScheduler{},
		clock: &testClock{now: time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)}, logs: &lockedBuffer{},
		worker: worker, speca: gatetest.WriteSpeca(t, t.TempDir()), dir: t.TempDir(),
	}
	f.runner = f.speca.Runner(t)
	f.repo = h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	f.path = storetest.Path(t)
	f.open(t)
	return f
}

// open opens the fixture's store and makes the services over it.
func (f *fixture) open(t *testing.T) {
	t.Helper()
	st, err := store.Open(f.path)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	f.store = st
	log, err := event.Open(st, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	f.log = log
	ws := registered{"demo"}
	f.inbox = inbox.New(st, log, time.Now, ws)
	// An import reads the package the items implement from a tree of the
	// test's own.
	f.items = item.New(st, f.inbox, log, ws, time.Now, f.logs, item.WithHub(f.client),
		item.WithCheckout(func(context.Context, string) (string, error) {
			root := t.TempDir()
			for name, content := range greeting.files(t) {
				path := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					return "", err
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					return "", err
				}
			}
			return root, nil
		}))
	f.changes = change.New(st, log, f.client, f.items, f.inbox)
	f.changes.RegisterWith(f.items)
	f.svc = impl.New(impl.Config{
		Store: st, Log: log, Hub: f.client, Items: f.items, Inbox: f.inbox, Changes: f.changes,
		Plans: f.plans, Sessions: f.sessions, Clock: f.clock.Now, Logger: f.logs,
		Runner: f.runner, SessionsDir: f.dir, GateTimeout: 30 * time.Minute,
	})
	// The scheduler's decision of two failures in a row is a real one of
	// the item's thread, which nothing carries out.
	if err := f.inbox.RegisterKind(inbox.Kind{Name: sched.KindSessionFailed, Options: []inbox.Option{
		{Key: "retry", Does: "starts the step again"}, {Key: "abandon", Does: "ends the item"}}}); err != nil {
		t.Fatal(err)
	}
	f.sessions.mu.Lock()
	f.sessions.resumes = nil
	f.sessions.open = func(ctx context.Context, n int64, step string, _ []sched.Failure) (inbox.Decision, error) {
		it, err := f.items.Get(ctx, n)
		if err != nil {
			return inbox.Decision{}, err
		}
		return f.inbox.Open(ctx, inbox.OpenRequest{Kind: sched.KindSessionFailed, Thread: it.Thread,
			Question: "The step " + step + " failed twice in a row. Start it again?", Recommended: "retry", Blocks: "the step"})
	}
	f.sessions.mu.Unlock()
	if err := f.svc.RegisterDecisions(); err != nil {
		t.Fatalf("RegisterDecisions: %v", err)
	}
	f.svc.RegisterSteps()
	f.own = impl.SetGate(f.svc, func(context.Context, int64, hub.Change) error {
		f.gates.Add(1)
		return nil
	})
	if f.real {
		impl.SetGate(f.svc, f.own)
	}
}

// gating makes the service of f run its own gate, with the fake speca,
// from now on.
func (f *fixture) gating() {
	f.real = true
	impl.SetGate(f.svc, f.own)
}

// restart closes the store and makes the services again over what it
// kept, as a daemon that is started again does.
func (f *fixture) restart(t *testing.T) {
	t.Helper()
	if err := f.store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	f.open(t)
}

// planned creates a change request whose kept package is the greeting
// package, and moves it to ready.
func (f *fixture) planned(t *testing.T) item.Item {
	t.Helper()
	it := f.bare(t)
	f.plans.keep(it.Number, greetingDir)
	return it
}

// bare creates a change request no package is kept for, and moves it to
// ready.
func (f *fixture) bare(t *testing.T) item.Item {
	t.Helper()
	it, err := f.items.Create(context.Background(), item.NewItem{Workspace: "demo", Text: "Greet the person"})
	if err != nil {
		t.Fatalf("creating an item: %v", err)
	}
	return f.move(t, it.Number, item.StateReady)
}

// imported imports the greeting package as an item and moves it to ready.
func (f *fixture) imported(t *testing.T) item.Item {
	t.Helper()
	it, err := f.items.ImportSpec(context.Background(), "demo", greeting.id)
	if err != nil {
		t.Fatalf("ImportSpec: %v", err)
	}
	return f.move(t, it.Number, item.StateReady)
}

// move moves the item n to the state to.
func (f *fixture) move(t *testing.T, n int64, to string) item.Item {
	t.Helper()
	it, err := f.items.Transition(context.Background(), n, to, "")
	if err != nil {
		t.Fatalf("moving item %d to %s: %v", n, to, err)
	}
	return it
}

// get is the item n as it is stored now.
func (f *fixture) get(t *testing.T, n int64) item.Item {
	t.Helper()
	it, err := f.items.Get(context.Background(), n)
	if err != nil {
		t.Fatalf("Get(%d): %v", n, err)
	}
	return it
}

// drafted gives the item n its fork, pushes files to its branch there, as
// its planner did, and opens its draft change.
func (f *fixture) drafted(t *testing.T, n int64, files map[string]string) change.Record {
	t.Helper()
	rec, err := f.changes.EnsureFork(context.Background(), n)
	if err != nil {
		t.Fatalf("EnsureFork(%d): %v", n, err)
	}
	f.hub.Repository("acme", rec.Fork).AddCommitTo(t, rec.Branch, files, "Plan the item")
	rec, err = f.changes.OpenDraft(context.Background(), n, "Greet the person", "Greet the person.", "")
	if err != nil {
		t.Fatalf("OpenDraft(%d): %v", n, err)
	}
	return rec
}

// implemented is the tree an implementer pushes: the package p and the
// file its task touches.
func implemented(t testing.TB, p pkg) map[string]string {
	t.Helper()
	files := tree(t, p)
	files["greet.go"] = "package greet\n\n// Greet greets the person.\nfunc Greet() string { return \"hello\" }\n"
	return files
}

// pushing scripts a session that commits files to the branch of its fork,
// as an implementer's push does, none for no files, and completes with
// the result file result.
func (f *fixture) pushing(t *testing.T, files map[string]string, result string) func(sched.Request) (session.RunResult, error) {
	return func(req sched.Request) (session.RunResult, error) {
		if files != nil {
			f.hub.Repository("acme", req.Fork).AddCommitTo(t, req.Branch, files, "Implement the package")
		}
		return session.RunResult{ID: "s-1", Outcome: session.Completed, ResultFile: []byte(result)}, nil
	}
}

// working gives a planned item its fork and its change with the greeting
// package, and moves it to implementing. With finished the implementer's
// tree, every task done, is pushed as the change's version 2; without it
// the change stays at version 1, whose package has its task to do.
func (f *fixture) working(t *testing.T, finished bool) (item.Item, change.Record) {
	t.Helper()
	it := f.planned(t)
	rec := f.drafted(t, it.Number, greeting.files(t))
	if finished {
		f.push(t, rec, "hello")
	}
	return f.move(t, it.Number, item.StateImplementing), rec
}

// push commits the finished greeting package with a greeting of its own
// to the branch of the change rec names, which is a new version of it.
func (f *fixture) push(t *testing.T, rec change.Record, word string) {
	t.Helper()
	files := implemented(t, greeting.finished())
	files["greet.go"] = "package greet\n\n// Greet greets the person.\nfunc Greet() string { return \"" + word + "\" }\n"
	f.hub.Repository("acme", rec.Fork).AddCommitTo(t, rec.Branch, files, "Say "+word)
}

// version is the version the hub's change of rec has now.
func (f *fixture) version(t *testing.T, rec change.Record) int {
	t.Helper()
	c, ok := f.hub.Change(rec.Workspace, rec.Change)
	if !ok {
		t.Fatalf("the hub has no change %d of %s", rec.Change, rec.Workspace)
	}
	return c.Version
}

// step calls the step the service registered with the scheduler for the
// state the item n is in now.
func (f *fixture) step(t *testing.T, n int64) {
	t.Helper()
	it := f.get(t, n)
	step := f.sessions.step(it.State)
	if step == nil {
		t.Fatalf("the service registered no step for the state %s of item %d", it.State, n)
	}
	if err := step(context.Background(), it); err != nil {
		t.Fatalf("the step of item %d, which is %s: %v", n, it.State, err)
	}
}

// waiting is the findings that wait for the item n.
func (f *fixture) waiting(t *testing.T, n int64) []impl.Finding {
	t.Helper()
	w, err := f.svc.Waiting(context.Background(), n)
	if err != nil {
		t.Fatalf("Waiting(%d): %v", n, err)
	}
	return w
}

// ids is the ids of findings, in order.
func ids(findings []impl.Finding) []string {
	out := []string{}
	for _, f := range findings {
		out = append(out, f.ID)
	}
	return out
}

// evaluated is one call of the evaluation: the item, and the change and
// the version it was to evaluate.
type evaluated struct {
	item, change int64
	version      int
}

// evaluations makes the service record each call of its evaluation of a
// version before it runs, and returns the calls recorded.
func (f *fixture) evaluations() func() []evaluated {
	var mu sync.Mutex
	var seen []evaluated
	var evaluate func(context.Context, int64, hub.Change) error
	evaluate = impl.SetEvaluation(f.svc, func(ctx context.Context, n int64, ch hub.Change) error {
		mu.Lock()
		seen = append(seen, evaluated{item: n, change: ch.Number, version: ch.Version})
		mu.Unlock()
		return evaluate(ctx, n, ch)
	})
	return func() []evaluated {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

// children is the items linked to the item n, in the order they were
// created.
func (f *fixture) children(t *testing.T, n int64) []item.Item {
	t.Helper()
	var out []item.Item
	for _, c := range f.get(t, n).Children {
		out = append(out, f.get(t, c))
	}
	return out
}

// brief is the texts for a failure's message: each quoted, a long one cut
// and followed by its length in code points.
func brief(texts []string) string {
	out := make([]string, len(texts))
	for i, text := range texts {
		if r := []rune(text); len(r) > 80 {
			out[i] = fmt.Sprintf("%q... (%d code points)", string(r[:80]), len(r))
		} else {
			out[i] = fmt.Sprintf("%q", text)
		}
	}
	return "[" + strings.Join(out, ", ") + "]"
}

// entries is the entries of the kind kind of item n's thread, in order.
func (f *fixture) entries(t *testing.T, n int64, kind string) []inbox.Entry {
	t.Helper()
	all, err := f.inbox.Entries(context.Background(), f.get(t, n).Thread)
	if err != nil {
		t.Fatalf("Entries of item %d: %v", n, err)
	}
	var out []inbox.Entry
	for _, e := range all {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// eventually waits until ok holds, and fails the test with what when it
// does not within a few seconds.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("not within 5s: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// holding starts call while the hub never answers the route, waits until
// the hub holds its request, the one of method for a path that ends in
// suffix, and lets the hub answer the route again: that one request stays
// held, and call with it, until the test ends.
func (f *fixture) holding(t *testing.T, route, method, suffix string, call func(ctx context.Context)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-done
	})
	f.hub.SetError(route, &hubtest.ErrorAnswer{Status: hubtest.Hang})
	go func() {
		defer close(done)
		call(ctx)
	}()
	for deadline := time.Now().Add(10 * time.Second); len(f.hub.Sent(method, suffix)) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the hub saw no %s of %s to hold", method, suffix)
		}
	}
	f.hub.SetError(route, nil)
}

// answers runs call and fails the test when it has not returned after
// five seconds: it waits for something another item holds.
func answers(t *testing.T, what string, call func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		call()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return in 5s while the hub holds a request of another item", what)
	}
}
