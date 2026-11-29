package impl_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/gate/gatetest"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

// pkg is a package of the fixtures: a full package with one task that
// touches greet.go, active unless sealed.
type pkg = impltest.Package

// The packages of the fixtures: the one an item implements, and the ones
// it may depend on.
var (
	greeting = pkg{ID: "12", Name: "greeting"}
	alpha    = pkg{ID: "02", Name: "alpha"}
	beta     = pkg{ID: "03", Name: "beta"}
	gamma    = pkg{ID: "04", Name: "gamma"}
)

// greetingDir is the directory of the package the fixtures' items
// implement.
const greetingDir = ".specs/12_greeting"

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
	sessions *impltest.Scheduler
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
		hub: h, client: hub.New(h.URL(), worker, approver), plans: &keptPlans{}, sessions: &impltest.Scheduler{},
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
	ws := impltest.Registered{"demo"}
	f.inbox = inbox.New(st, log, time.Now, ws)
	// An import reads the package the items implement from a tree of the
	// test's own.
	f.items = item.New(st, f.inbox, log, ws, time.Now, f.logs, item.WithHub(f.client),
		item.WithCheckout(func(context.Context, string) (string, error) {
			root := t.TempDir()
			for name, content := range greeting.Files(t) {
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
	f.sessions.ForgetResumes()
	f.sessions.OpenWith(func(ctx context.Context, n int64, step string, _ []sched.Failure) (inbox.Decision, error) {
		it, err := f.items.Get(ctx, n)
		if err != nil {
			return inbox.Decision{}, err
		}
		return f.inbox.Open(ctx, inbox.OpenRequest{Kind: sched.KindSessionFailed, Thread: it.Thread,
			Question: "The step " + step + " failed twice in a row. Start it again?", Recommended: "retry", Blocks: "the step"})
	})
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
	it, err := f.items.ImportSpec(context.Background(), "demo", greeting.ID)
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
	files := impltest.Tree(t, p)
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
	rec := f.drafted(t, it.Number, greeting.Files(t))
	if finished {
		f.push(t, rec, "hello")
	}
	return f.move(t, it.Number, item.StateImplementing), rec
}

// push commits the finished greeting package with a greeting of its own
// to the branch of the change rec names, which is a new version of it.
func (f *fixture) push(t *testing.T, rec change.Record, word string) {
	t.Helper()
	files := implemented(t, greeting.Finished())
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
	step := f.sessions.Step(it.State)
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
