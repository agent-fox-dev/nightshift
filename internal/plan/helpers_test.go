package plan_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
	"github.com/agent-fox-dev/spec/afspec"
)

const clientToken = "client-token"

// TestMain runs the activation of a package when the test binary was
// started as the program that activates one, as the plan service of these
// tests starts it, and the tests otherwise.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == plan.ActivateArg {
		os.Exit(plan.ActivateMain(os.Args[2:], os.Stderr))
	}
	os.Exit(m.Run())
}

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

// fakeSessions stands in for the scheduler's RunSession: it records every
// request and answers each with the next scripted session, calling the
// request's Accept before a session completes, as the session service
// does.
type fakeSessions struct {
	mu       sync.Mutex
	requests []sched.Request
	results  []session.RunResult
	script   []func(req sched.Request) (session.RunResult, error)
	// otherwise answers a request nothing is scripted for, when set.
	otherwise func(req sched.Request) (session.RunResult, error)
}

// then scripts the next session asked for.
func (s *fakeSessions) then(run func(req sched.Request) (session.RunResult, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script = append(s.script, run)
}

// thenResult scripts the next session to end as res.
func (s *fakeSessions) thenResult(res session.RunResult) {
	s.then(func(sched.Request) (session.RunResult, error) { return res, nil })
}

func (s *fakeSessions) RunSession(ctx context.Context, req sched.Request) (session.RunResult, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	var run func(sched.Request) (session.RunResult, error)
	if len(s.script) > 0 {
		run, s.script = s.script[0], s.script[1:]
	} else {
		run = s.otherwise
	}
	s.mu.Unlock()
	if run == nil {
		return session.RunResult{}, errors.New("the test scripted no session for this request")
	}
	res, err := run(req)
	if err == nil && res.Outcome == session.Completed && req.Accept != nil {
		if err := req.Accept(ctx, res); err != nil {
			res.Outcome, res.Reason = session.Failed, strings.SplitN(err.Error(), "\n", 2)[0]
		}
	}
	if err == nil {
		s.mu.Lock()
		s.results = append(s.results, res)
		s.mu.Unlock()
	}
	return res, err
}

// ended is the results of the sessions that ran, in order, as the service
// was given them: a session whose result its Accept refused is failed with
// the first line of the refusal as its reason.
func (s *fakeSessions) ended() []session.RunResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.results)
}

// asked is the requests the service made, in order.
func (s *fakeSessions) asked() []sched.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// branchTree stands in for the read of a workspace's default branch: it
// yields the directory the test set and counts the reads.
type branchTree struct {
	mu    sync.Mutex
	dir   string
	reads int
	err   error
}

func (b *branchTree) read(context.Context, item.Item) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reads++
	return b.dir, b.err
}

// count is how many times the tree was read.
func (b *branchTree) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reads
}

// forkTrees stands in for the read of an item's fork: it yields a
// directory that holds what the test pushed to the fork up to a commit,
// without a clone or a fetch, and counts the reads.
type forkTrees struct {
	mu sync.Mutex
	// files is what each fork holds by now, by slash-separated path, and
	// dirs the directory of each commit pushed.
	files map[string]map[string]string
	dirs  map[string]string
	reads int
}

// pushed notes that commit of fork added files to what the fork held.
func (ft *forkTrees) pushed(t *testing.T, fork, commit string, files map[string]string) {
	t.Helper()
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if ft.files == nil {
		ft.files, ft.dirs = map[string]map[string]string{}, map[string]string{}
	}
	if ft.files[fork] == nil {
		ft.files[fork] = map[string]string{}
	}
	maps.Copy(ft.files[fork], files)
	dir := t.TempDir()
	for name, content := range ft.files[fork] {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ft.dirs[commit] = dir
}

func (ft *forkTrees) read(_ context.Context, rec change.Record, commit string) (string, error) {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.reads++
	dir, ok := ft.dirs[commit]
	if !ok {
		return "", fmt.Errorf("the test pushed no commit %s to %s", commit, rec.Fork)
	}
	return dir, nil
}

// count is how many times a fork was read.
func (ft *forkTrees) count() int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return ft.reads
}

// fromTheFork makes the fixture's service read an item's fork as the
// daemon's does: fetched from the hub into its own clone of the fork.
func fromTheFork(c *plan.Config) { c.Fork = nil }

// fixture is a plan service over a copy of the store template, with a
// real item service, inbox and change service, against a fake hub that
// holds the workspace demo; the workspaces demo and other are registered.
// Its sessions are the fake's, the default branch's tree is the directory
// the test sets with setSpecs, without any, and an item's fork is read
// from what the test pushed to it, unless an option makes the service
// read the hub. The item, inbox and plan routes are mounted on srv.
type fixture struct {
	hub      *hubtest.Hub
	repo     *hubtest.Repository
	worker   string
	client   *hub.Client
	log      *event.Log
	inbox    *inbox.Inbox
	items    *item.Service
	changes  *change.Service
	sessions *fakeSessions
	tree     *branchTree
	forks    *forkTrees
	svc      *plan.Service
	srv      *api.Server
	// store is the store the services keep their state in, a file at
	// path, and clones the directory the plan service keeps its clones of
	// the forks in.
	store  *store.Store
	path   string
	clones string
	// approver is the approver token, and opts what the test made of the
	// service's configuration: both are what a service opened again over
	// the same store is given.
	approver string
	opts     []func(*plan.Config)
	// activation is what activates an approved package unless an option
	// makes the service activate it itself.
	activation *stubActivation
}

// stubActivation stands in for the activation of a package: it reports
// success without a clone or a push, and counts its calls.
type stubActivation struct {
	mu    sync.Mutex
	calls int
}

func (a *stubActivation) run(_ context.Context, _ item.Item, p plan.Plan) (plan.Activation, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	return plan.Activation{Package: path.Base(p.PackageDir)}, nil
}

// count is how many times a package was activated.
func (a *stubActivation) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

// activating makes the fixture's service activate a package as the
// daemon's does: in its clone of the fork, by the test binary started as
// the program that activates one, with git run by runner.
func activating(t *testing.T, runner *command.Runner) func(*plan.Config) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return func(c *plan.Config) { c.Activate, c.Fork, c.Executable, c.Runner = nil, nil, exe, runner }
}

// started is one process a recording runner started: its arguments joined
// and its environment.
type started struct {
	line string
	env  []string
}

// recordingRunner is a runner that records every process it starts, and
// gives each the variables the session helper gives a command and no
// other: PATH and a home directory of the test's own, beside the
// command's.
func recordingRunner(t *testing.T) (*command.Runner, func() []started) {
	t.Helper()
	home := t.TempDir()
	var mu sync.Mutex
	var seen []started
	runner := &command.Runner{}
	runner.SetIdentity(func(cmd *exec.Cmd) (func(), error) {
		cmd.Env = append(cmd.Env, "PATH="+os.Getenv("PATH"), "HOME="+home)
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, started{line: strings.Join(cmd.Args, " "), env: slices.Clone(cmd.Env)})
		return nil, nil
	})
	return runner, func() []started {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

// throughTheHub makes the fixture's service read the default branch as
// the daemon's does: through the item's clone under the clones directory
// clones, with git run by a real runner.
func throughTheHub(clones string) func(*plan.Config) {
	return func(c *plan.Config) { c.Tree, c.Runner, c.ClonesDir = nil, &command.Runner{}, clones }
}

func newFixture(t *testing.T, opts ...func(*plan.Config)) *fixture {
	t.Helper()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := &fixture{hub: h, worker: worker, approver: approver, sessions: &fakeSessions{}, tree: &branchTree{dir: t.TempDir()}, forks: &forkTrees{},
		activation: &stubActivation{}, path: storetest.Path(t), clones: filepath.Join(t.TempDir(), "clones"), opts: opts}
	f.repo = h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	f.start(t)
	return f
}

// start opens the store file of f and makes the services over it, as a
// daemon does at its start.
func (f *fixture) start(t *testing.T) {
	t.Helper()
	st, err := store.Open(f.path)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	f.client = hub.New(f.hub.URL(), f.worker, f.approver)
	log, err := event.Open(st, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	f.log = log
	ws := registered{"demo", "other"}
	f.inbox = inbox.New(st, log, time.Now, ws)
	f.items = item.New(st, f.inbox, log, ws, time.Now, io.Discard, item.WithHub(f.client),
		item.WithCheckout(func(context.Context, string) (string, error) { return packageTree(t), nil }))
	f.changes = change.New(st, log, f.client, f.items, f.inbox)
	f.changes.RegisterWith(f.items)
	cfg := plan.Config{Store: st, Log: log, Items: f.items, Inbox: f.inbox, Changes: f.changes, Hub: f.client,
		Sessions: f.sessions, Runner: &command.Runner{}, ClonesDir: f.clones, Tree: f.tree.read, Fork: f.forks.read,
		Activate: f.activation.run}
	for _, opt := range f.opts {
		opt(&cfg)
	}
	f.svc = plan.New(cfg)
	f.svc.RegisterWith(f.items)
	if err := f.svc.RegisterDecision(); err != nil {
		t.Fatalf("RegisterDecision: %v", err)
	}
	f.store, f.clones = st, cfg.ClonesDir
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.inbox.Mount(f.srv)
	f.items.Mount(f.srv)
	f.svc.Mount(f.srv)
}

// restarted closes the store of f, as a daemon that stops does, and
// returns the services a daemon started next has: opened over the same
// store file, against the same hub, with the same clones and nothing kept
// in memory. Its sessions are a scheduler of its own, which answers what
// nothing is scripted for as f's does.
func (f *fixture) restarted(t *testing.T) *fixture {
	t.Helper()
	if err := f.store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	g := &fixture{hub: f.hub, repo: f.repo, worker: f.worker, approver: f.approver,
		sessions: &fakeSessions{otherwise: f.sessions.otherwise}, tree: f.tree, forks: f.forks, activation: f.activation,
		path: f.path, clones: f.clones, opts: f.opts}
	g.start(t)
	return g
}

// loseHub makes the client's monitor mark the hub unreachable, as a
// request that got no answer does, and brings the hub back, so that a
// request sent all the same would be logged.
func (f *fixture) loseHub(t *testing.T) {
	t.Helper()
	f.hub.Lose(t, f.client.Ready)
	if f.client.Available(hub.Worker) {
		t.Fatal("the hub is available to the worker token after a request without an answer")
	}
}

// findHub has the client's monitor probe the hub, which answers again.
func (f *fixture) findHub(t *testing.T) {
	t.Helper()
	if err := f.client.Monitor().Probe(context.Background()); err != nil {
		t.Fatalf("the probe of the hub that is back: %v", err)
	}
	if !f.client.Available(hub.Worker) {
		t.Fatal("the hub is not available to the worker token after it answered")
	}
}

// plans is every plan decision of item n, whatever its state.
func (f *fixture) plans(t *testing.T, n int64) []inbox.Decision {
	t.Helper()
	page, err := f.inbox.Decisions(context.Background(), inbox.DecisionQuery{All: true})
	if err != nil {
		t.Fatalf("the decisions: %v", err)
	}
	var out []inbox.Decision
	for _, d := range page.Decisions {
		if d.Item == n && d.Kind == plan.DecisionKind {
			out = append(out, d)
		}
	}
	return out
}

// text creates an item of kind from a text in the workspace ws, after
// alter changed what it is created with.
func (f *fixture) text(t *testing.T, ws, kind string, alter ...func(*item.NewItem)) item.Item {
	t.Helper()
	n := item.NewItem{Workspace: ws, Kind: kind, Text: "Sort the list"}
	for _, change := range alter {
		change(&n)
	}
	it, err := f.items.Create(context.Background(), n)
	if err != nil {
		t.Fatalf("Create(%s, %s): %v", ws, kind, err)
	}
	return it
}

// issue imports an issue of demo labelled bug, which makes a defect.
func (f *fixture) issue(t *testing.T) item.Item {
	t.Helper()
	f.hub.AddIssue("demo", hubtest.Issue{Number: 7, Title: "Crash on start", Labels: []string{"bug"}})
	it, err := f.items.ImportIssue(context.Background(), item.IssueImport{Workspace: "demo", Issue: 7})
	if err != nil {
		t.Fatalf("ImportIssue: %v", err)
	}
	return it
}

// linked creates an item of kind from a new text item of demo, as a
// planner's split part is made.
func (f *fixture) linked(t *testing.T, kind string) item.Item {
	t.Helper()
	parent := f.text(t, "demo", item.KindChangeRequest)
	it, err := f.items.CreateLinked(context.Background(), parent.Number, kind, "The part left out")
	if err != nil {
		t.Fatalf("CreateLinked(%d, %s): %v", parent.Number, kind, err)
	}
	return it
}

// spec imports the active package 04 of the package tree into demo.
func (f *fixture) spec(t *testing.T) item.Item {
	t.Helper()
	it, err := f.items.ImportSpec(context.Background(), "demo", "04")
	if err != nil {
		t.Fatalf("ImportSpec: %v", err)
	}
	return it
}

// walk moves the item n through states, one allowed transition each.
func (f *fixture) walk(t *testing.T, n int64, states ...string) {
	t.Helper()
	for _, to := range states {
		if _, err := f.items.Transition(context.Background(), n, to, ""); err != nil {
			t.Fatalf("moving item %d to %s: %v", n, to, err)
		}
	}
}

// The moves that take an item in planning to done.
var toDone = []string{item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding, item.StateVerifying,
	item.StatePublishing, item.StateDone}

// get is the item n as the item service reads it.
func (f *fixture) get(t *testing.T, n int64) item.Item {
	t.Helper()
	it, err := f.items.Get(context.Background(), n)
	if err != nil {
		t.Fatalf("Get(%d): %v", n, err)
	}
	return it
}

// stored is the plan of item n as the service reads it.
func (f *fixture) stored(t *testing.T, n int64) plan.Plan {
	t.Helper()
	p, err := f.svc.Get(context.Background(), n)
	if err != nil {
		t.Fatalf("plan.Get(%d): %v", n, err)
	}
	return p
}

// needsApproval is NeedsApproval of item n.
func (f *fixture) needsApproval(t *testing.T, n int64) bool {
	t.Helper()
	needs, err := f.svc.NeedsApproval(context.Background(), n)
	if err != nil {
		t.Fatalf("NeedsApproval(%d): %v", n, err)
	}
	return needs
}

// lastEntry is the kind and the text of the newest entry of item n's
// thread.
func (f *fixture) lastEntry(t *testing.T, n int64) (kind, text string) {
	t.Helper()
	entries, err := f.inbox.Entries(context.Background(), f.get(t, n).Thread)
	if err != nil || len(entries) == 0 {
		t.Fatalf("the entries of item %d's thread: %d, %v", n, len(entries), err)
	}
	e := entries[len(entries)-1]
	return e.Kind, e.Text
}

// setSpecs makes the default branch's tree one that holds the directories
// names under .specs, each with a prd.md; a name that ends in "/" is a
// bare directory, and one that starts with "archive/" lies under
// .specs/archive. Without names the tree has no .specs.
func (f *fixture) setSpecs(t *testing.T, names ...string) {
	t.Helper()
	root := t.TempDir()
	for _, name := range names {
		dir := filepath.Join(root, ".specs", filepath.FromSlash(strings.TrimSuffix(name, "/")))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, "/") {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, "prd.md"), []byte("# A package\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.tree.mu.Lock()
	defer f.tree.mu.Unlock()
	f.tree.dir = root
}

// number is Number of item n.
func (f *fixture) number(t *testing.T, n int64) string {
	t.Helper()
	number, err := f.svc.Number(context.Background(), n)
	if err != nil {
		t.Fatalf("Number(%d): %v", n, err)
	}
	return number
}

// answer is the API's answer: its status and its JSON body.
type answer struct {
	status int
	body   map[string]any
	raw    string
}

// post sends a POST for path with body, bearing the client token.
func (f *fixture) post(t *testing.T, path, body string) answer {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("POST %s answered %d with a body that is no JSON object: %v: %s", path, rec.Code, err, rec.Body.String())
	}
	return answer{status: rec.Code, body: m, raw: rec.Body.String()}
}

// planPath is the path of the plan route of item n.
func planPath(n int64) string { return fmt.Sprintf("/api/v1/items/%d/plan", n) }

// packageFiles is the files of a tree whose .specs holds the active
// package 04_greeting with its one task open, built through afspec once
// per test process, by slash-separated path.
var packageFiles = sync.OnceValues(func() (map[string]string, error) {
	root, err := os.MkdirTemp("", "plan-specs-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	dir := filepath.Join(root, ".specs", "04_greeting")
	spec, err := writePackage(dir, "04", "greeting", "Greeting")
	if err != nil {
		return nil, err
	}
	if _, err := spec.Transition("active", dir); err != nil {
		return nil, err
	}
	return readTree(root)
})

// packageTree writes the package tree into a directory of the test's and
// returns it.
func packageTree(t *testing.T) string {
	t.Helper()
	files, err := packageFiles()
	if err != nil {
		t.Fatalf("building the package tree: %v", err)
	}
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// writePackage saves in dir a draft package with one requirement, one
// path and one task that touches greet.go, which validates, after alter
// changed it.
func writePackage(dir, id, name, title string, alter ...func(*afspec.Spec)) (*afspec.Spec, error) {
	spec := afspec.CreateSpec(id, name)
	spec.Title, spec.CreatedAt, spec.Source = title, "2026-11-28T00:00:00Z", "docs/prd/greeting.md"
	spec.PRDBody = "# " + title + "\n\n## Intent\n\nGreet the person.\n\n## Goals\n\n- Say hello.\n\n## Non-goals\n\n- Say more.\n"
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
	tasks, err := afspec.AddTask(*spec.Tasks, afspec.Task{Id: 1, Title: "Greet", Criteria: []string{"REQ-1"},
		Steps: []string{"write greet"}, Touches: []string{"greet.go"}})
	if err != nil {
		return nil, err
	}
	tasks.TestCommands = afspec.TestCommands{AllTests: "go test ./...", Linter: "go vet ./..."}
	spec.Requirements, spec.Tasks = &req, &tasks
	for _, change := range alter {
		change(spec)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return spec, spec.Save(dir)
}

// fixtureIntent is the intent of the packages writePackage saves.
const fixtureIntent = "Greet the person."

// The packages a planner of these tests pushes, each the files of a tree
// by slash-separated path, built through afspec once per test process.
const (
	// pkgGreeting is the valid draft package .specs/05_greeting.
	pkgGreeting = "greeting"
	// pkgRevised is pkgGreeting with another prd.md, as a revision leaves it.
	pkgRevised = "revised"
	// pkgWarned is 05_greeting whose validation has a warning and no error.
	pkgWarned = "warned"
	// pkgNoIntent is 05_greeting whose PRD has no intent section.
	pkgNoIntent = "no intent"
	// pkgUnknownCriterion is 05_greeting whose task names a criterion the
	// package does not have.
	pkgUnknownCriterion = "unknown criterion"
	// pkgCutOff is 05_greeting whose requirements.json ends half way.
	pkgCutOff = "cut off"
	// pkgOther is the valid draft package .specs/06_other.
	pkgOther = "other"
	// pkgTwoTasks is 05_greeting with two tasks, which touch api/greet.go
	// and api/greet_test.go, and api/greet.go again.
	pkgTwoTasks = "two tasks"
	// pkgNoTouches is 05_greeting whose task names no path it touches.
	pkgNoTouches = "no touches"
	// pkgRooted is 05_greeting whose task touches /abs and a.go twice.
	pkgRooted = "rooted"
	// pkgManyPaths is 05_greeting whose task touches /abs and then
	// manyPaths paths, p0000.go and so on.
	pkgManyPaths = "many paths"
	// pkgLongPrefix is the valid draft package .specs/007_greeting.
	pkgLongPrefix = "long prefix"
	// pkgTen and pkgHundred are the valid draft packages .specs/10_greeting
	// and .specs/100_greeting.
	pkgTen     = "ten"
	pkgHundred = "hundred"
)

// manyPaths is how many paths, beside one from the root, the task of
// pkgManyPaths touches: more than the hub evaluates in one request.
const manyPaths = 2003

var plannerPackages = sync.OnceValues(func() (map[string]map[string]string, error) {
	build := func(id, name string, alter ...func(*afspec.Spec)) (map[string]string, error) {
		root, err := os.MkdirTemp("", "plan-package-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(root)
		if _, err := writePackage(filepath.Join(root, ".specs", id+"_"+name), id, name, "Greeting", alter...); err != nil {
			return nil, err
		}
		return readTree(root)
	}
	out := map[string]map[string]string{}
	var err error
	if out[pkgGreeting], err = build("05", "greeting"); err != nil {
		return nil, err
	}
	if out[pkgOther], err = build("06", "other"); err != nil {
		return nil, err
	}
	out[pkgWarned], err = build("05", "greeting", func(s *afspec.Spec) {
		// An error outcome without a contract is a hint, not an error.
		s.Requirements.Requirements[0].Criteria[0] = afspec.EventDrivenCriterion("REQ-1.1", "a person asks", "greeter", "reject the request").
			WithCheck(afspec.CheckKindUnit, nil, "assert greet() fails")
	})
	if err != nil {
		return nil, err
	}
	out[pkgNoIntent], err = build("05", "greeting", func(s *afspec.Spec) {
		s.PRDBody = "# Greeting\n\n## Goals\n\n- Say hello.\n"
	})
	if err != nil {
		return nil, err
	}
	out[pkgUnknownCriterion], err = build("05", "greeting", func(s *afspec.Spec) {
		s.Tasks.Tasks[0].Criteria = []string{"REQ-1", "REQ-9"}
	})
	if err != nil {
		return nil, err
	}
	out[pkgRevised], err = build("05", "greeting", func(s *afspec.Spec) {
		s.PRDBody = strings.Replace(s.PRDBody, "- Say hello.", "- Say hello and the name.", 1)
	})
	if err != nil {
		return nil, err
	}
	out[pkgTwoTasks], err = build("05", "greeting", func(s *afspec.Spec) {
		rationale := "a person likes to be greeted twice"
		req, rerr := afspec.AddRequirement(*s.Requirements, afspec.Requirement{Id: "REQ-2", Title: "Greeting again", Rationale: &rationale,
			Criteria: []afspec.Criterion{afspec.EventDrivenCriterion("REQ-2.1", "a person asks again", "greeter", "say hello again").
				WithContract("the text hello again").WithCheck(afspec.CheckKindUnit, nil, "assert greetAgain() == 'hello again'")}})
		s.Tasks.Tasks[0].Touches = []string{"api/greet.go", "api/greet_test.go"}
		tasks, terr := afspec.AddTask(*s.Tasks, afspec.Task{Id: 2, Title: "Greet again", Criteria: []string{"REQ-2"},
			Steps: []string{"write greetAgain"}, Touches: []string{"api/greet.go"}})
		if err = errors.Join(rerr, terr); err == nil {
			s.Requirements, s.Tasks = &req, &tasks
		}
	})
	if err != nil {
		return nil, err
	}
	out[pkgNoTouches], err = build("05", "greeting", func(s *afspec.Spec) { s.Tasks.Tasks[0].Touches = nil })
	if err != nil {
		return nil, err
	}
	out[pkgRooted], err = build("05", "greeting", func(s *afspec.Spec) { s.Tasks.Tasks[0].Touches = []string{"/abs", "a.go", "a.go"} })
	if err != nil {
		return nil, err
	}
	out[pkgManyPaths], err = build("05", "greeting", func(s *afspec.Spec) {
		touches := []string{"/abs"}
		for i := range manyPaths {
			touches = append(touches, fmt.Sprintf("p%04d.go", i))
		}
		s.Tasks.Tasks[0].Touches = touches
	})
	if err != nil {
		return nil, err
	}
	for name, id := range map[string]string{pkgLongPrefix: "007", pkgTen: "10", pkgHundred: "100"} {
		if out[name], err = build(id, "greeting"); err != nil {
			return nil, err
		}
	}
	const requirements = ".specs/05_greeting/requirements.json"
	cut := maps.Clone(out[pkgGreeting])
	cut[requirements] = cut[requirements][:len(cut[requirements])/2]
	out[pkgCutOff] = cut
	return out, nil
})

// readTree is the regular files under root by slash-separated path.
func readTree(root string) (map[string]string, error) {
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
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

// plannerPackage is the files of the planner's package name.
func plannerPackage(t *testing.T, name string) map[string]string {
	t.Helper()
	all, err := plannerPackages()
	if err != nil {
		t.Fatalf("building the planner's packages: %v", err)
	}
	return all[name]
}

// written is the result file of a planner that wrote its package, with
// the members more, each as JSON.
func written(more ...string) string {
	return `{"skill": "af-spec", "mode": "unattended", "outcome": "written"` + strings.Join(append([]string{""}, more...), ", ") + `}`
}

// planned creates an item of kind in demo and moves it to planning, with
// a default branch that holds the packages 01 to 04, so that its package
// number is 05.
func (f *fixture) planned(t *testing.T, kind string, alter ...func(*item.NewItem)) item.Item {
	t.Helper()
	f.setSpecs(t, "01_a", "02_b", "03_c", "04_d")
	it := f.text(t, "demo", kind, alter...)
	f.walk(t, it.Number, item.StatePlanning)
	return f.get(t, it.Number)
}

// step calls the step of planning for the item n as it is now.
func (f *fixture) step(t *testing.T, n int64) error {
	t.Helper()
	return f.svc.StepPlanning(context.Background(), f.get(t, n))
}

// forkOf is the slug of the first fork of item n.
func forkOf(n int64) string { return fmt.Sprintf("demo--i%d", n) }

// push commits files to the branch of item n on its fork, as a planner's
// push does, and returns the commit.
func (f *fixture) push(t *testing.T, n int64, files map[string]string) string {
	t.Helper()
	fork, ok := f.hub.Fork(forkOf(n))
	if !ok {
		t.Fatalf("the hub holds no fork %s to push to", forkOf(n))
	}
	head := f.hub.Repository(fork.OrgSlug, fork.Slug).AddCommitTo(t, fmt.Sprintf("item-%d", n), files, "Plan the item")
	f.forks.pushed(t, fork.Slug, head, files)
	return head
}

// thenPlanner scripts the next session as a planner of item n with the
// session id: it pushes files, when there are any, to the item's branch
// and ends with result as its result file, none when result is empty. The
// commit pushed is in what it returns once the session ran.
func (f *fixture) thenPlanner(t *testing.T, n int64, id string, files map[string]string, result string) *string {
	t.Helper()
	head := new(string)
	f.sessions.then(func(sched.Request) (session.RunResult, error) {
		if len(files) > 0 {
			*head = f.push(t, n, files)
		}
		res := session.RunResult{ID: id, Outcome: session.Completed}
		if result != "" {
			res.ResultFile = json.RawMessage(result)
		}
		return res, nil
	})
	return head
}

// entries is the texts of the entries of kind in the thread of item n.
func (f *fixture) entries(t *testing.T, n int64, kind string) []string {
	t.Helper()
	entries, err := f.inbox.Entries(context.Background(), f.get(t, n).Thread)
	if err != nil {
		t.Fatalf("the entries of item %d's thread: %v", n, err)
	}
	var texts []string
	for _, e := range entries {
		if e.Kind == kind {
			texts = append(texts, e.Text)
		}
	}
	return texts
}

// keptCommits is how many commits of item n's branch the store keeps the
// package's text of.
func (f *fixture) keptCommits(t *testing.T, n int64) int {
	t.Helper()
	var count int
	if err := f.store.DB().QueryRow(`SELECT COUNT(DISTINCT head) FROM plan_texts WHERE item = ?`, n).Scan(&count); err != nil {
		t.Fatalf("counting the kept texts of item %d: %v", n, err)
	}
	return count
}

// cloneOf is the directory of the plan service's own clone of item n's
// fork.
func (f *fixture) cloneOf(n int64) string { return filepath.Join(f.clones, forkOf(n)+".plan") }

// gitUsedItsOwnTokens fails the test unless git fetched fork alone, at
// least once, each time with a token that is not the worker token, and
// every token minted is revoked.
func (f *fixture) gitUsedItsOwnTokens(t *testing.T, fork string) {
	t.Helper()
	var fetched int
	for _, fetch := range f.hub.Fetches() {
		if fetch.Repository != "/git/acme/"+fork+".git" {
			t.Errorf("git fetched %s, want the item's fork alone", fetch.Repository)
		}
		for _, req := range fetch.Requests {
			fetched++
			if req.Basic == "" || req.Basic == f.worker {
				t.Errorf("git sent %s %s with the credential %q, want a token of the fetch's own, not the worker token", req.Method, req.Path, req.Basic)
			}
		}
	}
	if fetched == 0 {
		t.Error("the hub saw no git request, want the fork fetched")
	}
	for _, tok := range f.hub.MintedTokens() {
		if !tok.Revoked {
			t.Errorf("the token %+v is still valid after the fetch, want it revoked", tok)
		}
	}
}

// thenReview scripts the next session as a review that completes with the
// verdict and its findings.
func (f *fixture) thenReview(verdict string, findings ...session.Finding) {
	f.sessions.thenResult(session.RunResult{Outcome: session.Completed, Verdict: &session.Verdict{Verdict: verdict, Findings: findings}})
}

// reply is one entry of the replies of a revision's result file.
func reply(id, action, text string) string {
	return fmt.Sprintf(`{"id": %q, "action": %q, "text": %q}`, id, action, text)
}

// thenRevision scripts the next session as a planner's revision of item
// n's package: it pushes files, when there are any, and ends with a result
// that says written and holds replies, each made with reply. The commit
// pushed is in what it returns once the session ran.
func (f *fixture) thenRevision(t *testing.T, n int64, files map[string]string, replies ...string) *string {
	t.Helper()
	return f.thenPlanner(t, n, "s-revision", files, written(`"replies": [`+strings.Join(replies, ", ")+`]`))
}

// reviewing creates an item of kind in planning whose planner pushed the
// package 05_greeting, which was accepted: its plan waits for its first
// review at the commit returned.
func (f *fixture) reviewing(t *testing.T, kind string) (item.Item, string) {
	t.Helper()
	return f.reviewingThe(t, f.planned(t, kind), plannerPackage(t, pkgGreeting), written())
}

// reviewingThe has the planner of the item it, which is in planning, push
// files and end with result: the accepted plan waits for its first review
// at the commit returned.
func (f *fixture) reviewingThe(t *testing.T, it item.Item, files map[string]string, result string) (item.Item, string) {
	t.Helper()
	head := f.thenPlanner(t, it.Number, "s-1", files, result)
	if err := f.step(t, it.Number); err != nil {
		t.Fatalf("the planner's StepPlanning = %v, want nil", err)
	}
	if p := f.stored(t, it.Number); p.Phase != plan.PhaseReview {
		t.Fatalf("the plan is %+v after the planner, want it in review", p)
	}
	return f.get(t, it.Number), *head
}

// steps calls the step of planning for item n count times, each of which
// must return nil.
func (f *fixture) steps(t *testing.T, n int64, count int) {
	t.Helper()
	for i := range count {
		if err := f.step(t, n); err != nil {
			t.Fatalf("StepPlanning, call %d = %v, want nil", i+1, err)
		}
	}
}

// toTheEnd calls the step of planning for item n until its plan has
// ended, and fails the test when it does not within the sessions scripted.
func (f *fixture) toTheEnd(t *testing.T, n int64) plan.Plan {
	t.Helper()
	for range 12 {
		if p := f.stored(t, n); p.Phase == plan.PhaseEnded {
			return p
		}
		f.steps(t, n, 1)
	}
	p := f.stored(t, n)
	if p.Phase != plan.PhaseEnded {
		t.Fatalf("the plan is %+v after twelve steps, want it ended", p)
	}
	return p
}

// by is the requests among asked that carry the role.
func by(asked []sched.Request, role string) []sched.Request {
	var out []sched.Request
	for _, req := range asked {
		if req.Role == role {
			out = append(out, req)
		}
	}
	return out
}

// findingsOf is the findings file of the planner request req, as the
// planner reads it.
func findingsOf(t *testing.T, req sched.Request) []map[string]any {
	t.Helper()
	var list []map[string]any
	if err := json.Unmarshal([]byte(req.Inputs["findings"]), &list); err != nil {
		t.Fatalf("the findings file %q is no JSON array of objects: %v", req.Inputs["findings"], err)
	}
	return list
}

// withoutApproval creates an item whose plan needs no approval.
func withoutApproval(n *item.NewItem) { n.NoPlanApproval = true }

// before moves the item it, whose plan waits for its first review, before
// the person: the reviewer agrees, planning ends, and the item is in
// awaiting_approval, which it returns it in.
func (f *fixture) before(t *testing.T, it item.Item) item.Item {
	t.Helper()
	f.thenReview(session.VerdictAgree)
	f.steps(t, it.Number, 2)
	it = f.get(t, it.Number)
	if it.State != item.StateAwaitingApproval {
		t.Fatalf("item %d is %s after its plan was agreed to, want awaiting_approval", it.Number, it.State)
	}
	return it
}

// awaiting creates a change request whose planner pushed the package
// name and whose reviewer agreed: it is in awaiting_approval, with no
// decision opened yet, and its package was accepted at the commit
// returned.
func (f *fixture) awaiting(t *testing.T, name string) (item.Item, string) {
	t.Helper()
	it, head := f.reviewingThe(t, f.planned(t, item.KindChangeRequest), plannerPackage(t, name), written())
	return f.before(t, it), head
}

// await calls the step of awaiting_approval for the item n as it is now.
func (f *fixture) await(t *testing.T, n int64) error {
	t.Helper()
	return f.svc.StepAwaiting(context.Background(), f.get(t, n))
}

// open is the open decisions of item n.
func (f *fixture) open(t *testing.T, n int64) []inbox.Decision {
	t.Helper()
	ds, err := f.inbox.OpenDecisions(context.Background(), n)
	if err != nil {
		t.Fatalf("OpenDecisions(%d): %v", n, err)
	}
	return ds
}

// asked calls the step of awaiting_approval for item n, which must open
// the item's one decision, and returns it.
func (f *fixture) asked(t *testing.T, n int64) inbox.Decision {
	t.Helper()
	if err := f.await(t, n); err != nil {
		t.Fatalf("StepAwaiting = %v, want nil and the plan decision opened", err)
	}
	ds := f.open(t, n)
	if len(ds) != 1 {
		t.Fatalf("item %d has %d open decisions after StepAwaiting, want its plan decision", n, len(ds))
	}
	return ds[0]
}

// answer answers the decision d with option and comment and has the inbox
// carry the answer out, which calls the handler of the option.
func (f *fixture) answer(t *testing.T, d inbox.Decision, option, comment string) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: option, Comment: comment}); err != nil {
		t.Fatalf("answering the decision %d with %s: %v", d.ID, option, err)
	}
	if err := f.inbox.Dispatch(ctx); err != nil {
		t.Fatalf("carrying out the answer %s of the decision %d: %v", option, d.ID, err)
	}
}

// labelled is the entries of evidence that carry label, in order.
func labelled(evidence []inbox.Evidence, label string) []inbox.Evidence {
	var out []inbox.Evidence
	for _, e := range evidence {
		if e.Label == label {
			out = append(out, e)
		}
	}
	return out
}

// texts is the texts of evidence, in order.
func texts(evidence []inbox.Evidence) []string {
	out := make([]string, 0, len(evidence))
	for _, e := range evidence {
		out = append(out, e.Text)
	}
	return out
}

// writeUnder writes the files of files that lie under prefix into a new
// directory named as prefix's last element, by their paths below it, and
// returns the directory.
func writeUnder(t *testing.T, files map[string]string, prefix string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), path.Base(prefix))
	for name, content := range files {
		rel, ok := strings.CutPrefix(name, prefix+"/")
		if !ok {
			continue
		}
		file := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// branchOf is the branch of item n on its fork.
func branchOf(n int64) string { return fmt.Sprintf("item-%d", n) }

// toRest calls the step of the state item n is in, again and again, until
// a call changes neither the item's state nor its plan nor its open
// decisions, and returns the item. A step's error fails the test.
func (f *fixture) toRest(t *testing.T, n int64) item.Item {
	t.Helper()
	ctx := context.Background()
	for range 40 {
		before, plan, open := f.get(t, n), f.stored(t, n), len(f.open(t, n))
		var err error
		switch before.State {
		case item.StateNew:
			err = f.svc.StepNew(ctx, before)
		case item.StatePlanning:
			err = f.svc.StepPlanning(ctx, before)
		case item.StateAwaitingApproval:
			err = f.svc.StepAwaiting(ctx, before)
		default:
			return before
		}
		if err != nil {
			t.Fatalf("the step of %s for item %d = %v, want nil", before.State, n, err)
		}
		after := f.get(t, n)
		if after.State == before.State && reflect.DeepEqual(f.stored(t, n), plan) && len(f.open(t, n)) == open {
			return after
		}
	}
	t.Fatalf("item %d did not come to rest within forty steps; it is %s", n, f.get(t, n).State)
	return item.Item{}
}

// toVerifying are the moves that take a ready item to verifying.
var toVerifying = []string{item.StateImplementing, item.StateReviewing, item.StateLanding, item.StateVerifying}

// all is every entry of the thread of item n, whatever its kind.
func (f *fixture) all(t *testing.T, n int64) []inbox.Entry {
	t.Helper()
	entries, err := f.inbox.Entries(context.Background(), f.get(t, n).Thread)
	if err != nil {
		t.Fatalf("the entries of item %d's thread: %v", n, err)
	}
	return entries
}

// stopAt makes the store refuse the statement a trigger of the test's
// names, as a daemon that stops right before it leaves the statement
// undone: on is the trigger's event and table, such as "UPDATE OF state
// ON items", and when its condition. The statement is refused until the
// function returned is called.
func (f *fixture) stopAt(t *testing.T, on, when string) (resume func()) {
	t.Helper()
	if _, err := f.store.DB().Exec(`CREATE TRIGGER stopped BEFORE ` + on + ` WHEN ` + when + `
		BEGIN SELECT RAISE(ABORT, 'the daemon stopped here'); END`); err != nil {
		t.Fatalf("making the store stop at %s: %v", on, err)
	}
	return func() {
		t.Helper()
		if _, err := f.store.DB().Exec(`DROP TRIGGER stopped`); err != nil {
			t.Fatalf("letting the store go on: %v", err)
		}
	}
}
