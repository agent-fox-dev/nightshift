package publish_test

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/publish"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// t0 is the time the fixture's clock starts at.
var t0 = time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)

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

// set moves the clock to at.
func (c *testClock) set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = at
}

// fakeWorkspaces stands in for the workspace service: every workspace is
// in the state it was last set to, green at first, and every SetState and
// RunHealth is recorded. RunHealth answers as the test scripted it; while
// block is set it tells started that it runs and waits for a result on
// block or for the end of its context.
type fakeWorkspaces struct {
	mu      sync.Mutex
	states  map[string]workspace.State
	sets    []workspace.State
	runs    []healthCall
	result  command.Result
	block   chan command.Result
	started chan struct{}
}

// healthCall is one call of RunHealth.
type healthCall struct {
	Slug, Commit string
	Tail         int
}

// answer makes every later RunHealth answer res at once.
func (w *fakeWorkspaces) answer(res command.Result) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.result, w.block, w.started = res, nil, nil
}

// hang makes every later RunHealth wait for its result, and returns the
// channel it says it runs on and the one it takes its result from.
func (w *fakeWorkspaces) hang() (started <-chan struct{}, release chan<- command.Result) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.block, w.started = make(chan command.Result, 1), make(chan struct{}, 1)
	return w.started, w.block
}

// health is every RunHealth call, in order.
func (w *fakeWorkspaces) health() []healthCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.runs)
}

func (w *fakeWorkspaces) RunHealth(ctx context.Context, slug, commit string, tailLines int) (command.Result, error) {
	w.mu.Lock()
	w.runs = append(w.runs, healthCall{slug, commit, tailLines})
	res, block, started := w.result, w.block, w.started
	w.mu.Unlock()
	if block == nil {
		return res, nil
	}
	started <- struct{}{}
	select {
	case res := <-block:
		return res, nil
	case <-ctx.Done():
		return command.Result{}, ctx.Err()
	}
}

// set gives the workspace slug the state st without recording a call.
func (w *fakeWorkspaces) set(slug string, st workspace.State) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.states[slug] = st
}

// state is the state of the workspace slug.
func (w *fakeWorkspaces) state(slug string) workspace.State {
	w.mu.Lock()
	defer w.mu.Unlock()
	if st, ok := w.states[slug]; ok {
		return st
	}
	return workspace.Green
}

// setStates is the state of every SetState call, in order.
func (w *fakeWorkspaces) setStates() []workspace.State {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.sets)
}

func (w *fakeWorkspaces) Get(_ context.Context, slug string) (workspace.Workspace, error) {
	return workspace.Workspace{Slug: slug, State: w.state(slug)}, nil
}

func (w *fakeWorkspaces) SetState(_ context.Context, slug string, st workspace.State) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sets = append(w.sets, st)
	w.states[slug] = st
	return nil
}

// fakeChanges stands in for the change service: it gives each item the
// change the fixture opened for it.
type fakeChanges struct {
	mu      sync.Mutex
	records map[int64]change.Record
}

func (c *fakeChanges) set(rec change.Record) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records[rec.Item] = rec
}

func (c *fakeChanges) Get(_ context.Context, n int64) (change.Record, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec, ok := c.records[n]
	if !ok {
		return change.Record{}, fmt.Errorf("item %d: %w", n, change.ErrNotFound)
	}
	return rec, nil
}

// fakeHealth stands in for the health service: a workspace has a tip
// pending while the test says so, every VerifyTip is recorded and passes,
// a commit is verified once the test or a VerifyTip passed it, and an
// item has the repair items the test gave it.
type fakeHealth struct {
	mu       sync.Mutex
	pending  map[string]bool
	verifies []string
	passed   map[string]bool
	repairs  map[int64][]int64
}

// pass has the health command pass on commit of the workspace slug.
func (h *fakeHealth) pass(slug, commit string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.passed[slug+" "+commit] = true
}

// repaired gives the item n the repair items rs.
func (h *fakeHealth) repaired(n int64, rs ...int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.repairs[n] = rs
}

func (h *fakeHealth) Verified(_ context.Context, slug, commit string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.passed[slug+" "+commit], nil
}

func (h *fakeHealth) RepairsOf(_ context.Context, n int64) ([]int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.repairs[n]), nil
}

// verified is "<slug> <commit>" of every VerifyTip call, in order.
func (h *fakeHealth) verified() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.verifies)
}

func (h *fakeHealth) PendingTip(ctx context.Context, slug string) (string, bool, error) {
	pending, err := h.TipPending(ctx, slug)
	return "", pending, err
}

func (h *fakeHealth) VerifyTip(_ context.Context, slug, commit string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.verifies = append(h.verifies, slug+" "+commit)
	h.passed[slug+" "+commit] = true
	return nil
}

func (h *fakeHealth) set(slug string, pending bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pending[slug] = pending
}

func (h *fakeHealth) TipPending(_ context.Context, slug string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pending[slug], nil
}

// fakeTimers stands in for time.AfterFunc: a timer fires when the test
// fires it.
type fakeTimers struct {
	mu     sync.Mutex
	timers []*fakeTimer
}

// fakeTimer is one timer of fakeTimers.
type fakeTimer struct {
	timers         *fakeTimers
	d              time.Duration
	f              func()
	stopped, fired bool
}

func (ts *fakeTimers) AfterFunc(d time.Duration, f func()) publish.Timer {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	t := &fakeTimer{timers: ts, d: d, f: f}
	ts.timers = append(ts.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.timers.mu.Lock()
	defer t.timers.mu.Unlock()
	was := !t.stopped && !t.fired
	t.stopped = true
	return was
}

// pending is the duration of every timer neither stopped nor fired.
func (ts *fakeTimers) pending() []time.Duration {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	var out []time.Duration
	for _, t := range ts.timers {
		if !t.stopped && !t.fired {
			out = append(out, t.d)
		}
	}
	return out
}

// fire runs the function of the one timer neither stopped nor fired, in
// the test's goroutine, as its time had come.
func (ts *fakeTimers) fire(t *testing.T) {
	t.Helper()
	ts.mu.Lock()
	var due []*fakeTimer
	for _, tm := range ts.timers {
		if !tm.stopped && !tm.fired {
			due = append(due, tm)
		}
	}
	if len(due) != 1 {
		ts.mu.Unlock()
		t.Fatalf("%d timers are pending, want 1", len(due))
	}
	due[0].fired = true
	ts.mu.Unlock()
	due[0].f()
}

// fakeNotifier records the events it is given.
type fakeNotifier struct {
	mu     sync.Mutex
	events []notify.Event
}

func (n *fakeNotifier) Notify(e notify.Event) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, e)
}

// told is every event the notifier was given, in order.
func (n *fakeNotifier) told() []notify.Event {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.events)
}

// fixture is a publish service over a copy of the store template with the
// real item service, inbox and session table, the hub client against a
// fake hub that holds the workspace demo, the real landing's sync, and
// stand-ins for the workspace service, the change service, the health
// service's pending tips, the scheduler and the notifier, with a clock the
// test moves and timers it fires. With real health, the health service is the real one
// over the same store and stand-ins (tips).
type fixture struct {
	hub      *hubtest.Hub
	client   *hub.Client
	worker   string
	approver string
	repo     *hubtest.Repository
	path     string
	cfg      func(*publish.Config)
	store    *store.Store
	inbox    *inbox.Inbox
	items    *item.Service
	ws       *fakeWorkspaces
	changes  *fakeChanges
	health   *fakeHealth
	notifier *fakeNotifier
	clock    *testClock
	timers   *fakeTimers
	sched    *impltest.Scheduler
	real     bool
	tips     *health.Service
	svc      *publish.Service
}

// newFixture is a fixture whose service's configuration cfg changed, when
// given.
func newFixture(t *testing.T, cfg ...func(*publish.Config)) *fixture {
	t.Helper()
	return build(t, false, cfg...)
}

// newHealthFixture is a fixture with the real health service.
func newHealthFixture(t *testing.T) *fixture {
	t.Helper()
	return build(t, true)
}

// build is a fixture, with the real health service when real is set.
func build(t *testing.T, real bool, cfg ...func(*publish.Config)) *fixture {
	t.Helper()
	h := hubtest.New(t)
	f := &fixture{
		hub: h, repo: h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"}), path: storetest.Path(t),
		ws: &fakeWorkspaces{states: map[string]workspace.State{}}, changes: &fakeChanges{records: map[int64]change.Record{}},
		health: &fakeHealth{pending: map[string]bool{}, passed: map[string]bool{}, repairs: map[int64][]int64{}}, notifier: &fakeNotifier{}, clock: &testClock{now: t0},
		timers: &fakeTimers{}, sched: &impltest.Scheduler{}, real: real, cfg: func(*publish.Config) {},
	}
	if len(cfg) > 0 {
		f.cfg = cfg[0]
	}
	// The head demo was added with passed the health command.
	f.health.pass("demo", f.repo.Head(t))
	f.open(t)
	return f
}

// open builds the store, the services and the publish service over the
// fixture's store file, as a start of the daemon does.
func (f *fixture) open(t *testing.T) {
	t.Helper()
	st, err := store.Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if f.worker == "" {
		f.worker, f.approver = f.hub.GoodTokens()
	}
	f.store, f.client = st, hub.New(f.hub.URL(), f.worker, f.approver)
	log, err := event.Open(st, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	ws := impltest.Registered{"demo"}
	f.inbox = inbox.New(st, log, f.clock.Now, ws)
	f.items = item.New(st, f.inbox, log, ws, f.clock.Now, io.Discard)
	landing := land.New(land.Config{Hub: f.client})
	// A daemon started again has no function registered for a resume yet.
	f.sched.ForgetResumes()
	cfg := publish.Config{
		Store: st, Log: log, Sched: f.sched, Items: f.items, Inbox: f.inbox, Workspaces: f.ws, Changes: f.changes,
		Sessions: session.NewService(session.Deps{Store: st}), Health: f.health,
		Land: landing, Hub: f.client, Notifier: f.notifier, Now: f.clock.Now, AfterFunc: f.timers.AfterFunc,
	}
	if f.real {
		f.tips = health.New(health.Config{Store: st, Log: log, Items: f.items, Inbox: f.inbox, Workspaces: f.ws,
			Land: landing, Hub: f.client, Notifier: f.notifier, Now: f.clock.Now})
		if err := f.tips.RegisterDecisions(); err != nil {
			t.Fatalf("health.RegisterDecisions: %v", err)
		}
		cfg.Health = f.tips
	}
	f.cfg(&cfg)
	f.svc = publish.New(cfg)
	if err := f.svc.RegisterDecisions(); err != nil {
		t.Fatalf("RegisterDecisions: %v", err)
	}
}

// restart closes the store and builds the services and the publish
// service again over its file, as a stop and a start of the daemon do.
func (f *fixture) restart(t *testing.T) {
	t.Helper()
	if err := f.store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	f.open(t)
}

// publishingItem creates an item of demo, walks it to publishing, gives
// it a change of demo landed on main and a session for each count of
// tokens, input, cache-creation and output, with cache reads beside them
// that are not counted. It returns the item, its change's number and the
// commit the change landed as.
func (f *fixture) publishingItem(t *testing.T, tokens ...int64) (item.Item, int64, string) {
	t.Helper()
	it := f.walkedItem(t, item.StatePublishing)
	branch := fmt.Sprintf("item-%d", it.Number)
	f.repo.AddCommitTo(t, branch, map[string]string{fmt.Sprintf("greet%d.go", it.Number): "package main\n"}, "Greet")
	ch, err := f.client.OpenChange(context.Background(), "demo", hub.NewChange{Source: hub.ChangeSource{Branch: branch}, Title: "Greet", Intent: "Because"})
	if err != nil {
		t.Fatalf("OpenChange: %v", err)
	}
	f.changes.set(change.Record{Item: it.Number, Workspace: "demo", Fork: fmt.Sprintf("demo--i%d", it.Number), Branch: branch,
		Change: ch.Number, ChangeRef: ch.Ref})
	landed := f.hub.LandOnDefault(t, "demo", ch.Number)
	// The step of verifying moved it on: the health command passed on it.
	f.health.pass("demo", landed)
	f.spent(t, it.Number, tokens...)
	return it, ch.Number, landed
}

// spent gives the item n a session for each count of tokens, input,
// cache-creation and output, with cache reads beside them that are not
// counted.
func (f *fixture) spent(t *testing.T, n int64, tokens ...int64) {
	t.Helper()
	for _, c := range tokens {
		if _, err := f.store.DB().Exec(`INSERT INTO sessions (id, item, workspace, fork, role, model, step, status,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, started_at)
			SELECT 's-' || ? || '-' || count(*), ?, 'demo', ?, 'implementer', 'm', 'implement', 'completed', ?, ?, ?, ?, ?
			FROM sessions WHERE item = ?`,
			n, n, fmt.Sprintf("demo--i%d", n), c-2*(c/10), c/10, c/10, 10*c, t0.UnixNano(), n); err != nil {
			t.Fatalf("inserting a session: %v", err)
		}
	}
}

// walkedItem creates an item of demo and walks it to the state to.
func (f *fixture) walkedItem(t *testing.T, to string) item.Item {
	t.Helper()
	ctx := context.Background()
	it, err := f.items.Create(ctx, item.NewItem{Workspace: "demo", Text: "Greet the person"})
	if err != nil {
		t.Fatalf("creating an item: %v", err)
	}
	for _, st := range []string{item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding,
		item.StateVerifying, item.StatePublishing} {
		if it, err = f.items.Transition(ctx, it.Number, st, ""); err != nil {
			t.Fatalf("moving item %d to %s: %v", it.Number, st, err)
		}
		if st == to {
			break
		}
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

// step calls the step of the item n as the scheduler does, with the item
// as it is stored now, and fails the test on an error.
func (f *fixture) step(t *testing.T, n int64) {
	t.Helper()
	if err := f.svc.PublishStep(context.Background(), f.get(t, n)); err != nil {
		t.Fatalf("PublishStep(%d): %v", n, err)
	}
}

// entries is the entries of the thread of the item n, in order.
func (f *fixture) entries(t *testing.T, n int64) []inbox.Entry {
	t.Helper()
	all, err := f.inbox.Entries(context.Background(), f.get(t, n).Thread)
	if err != nil {
		t.Fatalf("the entries of item %d: %v", n, err)
	}
	return all
}

// texts is "<kind> <text>" of each entry of the thread of the item n of
// one of kinds, in order.
func (f *fixture) texts(t *testing.T, n int64, kinds ...string) []string {
	t.Helper()
	var out []string
	for _, e := range f.entries(t, n) {
		if slices.Contains(kinds, e.Kind) {
			out = append(out, e.Kind+" "+e.Text)
		}
	}
	return out
}

// pushes is every push of demo's main the hub saw, in order.
func (f *fixture) pushes() []hubtest.Request {
	return f.hub.Sent("POST", "/api/v1/workspaces/demo/branches/main/push")
}

// origin is "push" or "sync" for each push and sync of demo the hub saw,
// in order.
func (f *fixture) origin() []string {
	var out []string
	for _, r := range f.hub.Requests() {
		switch {
		case r.Method == "POST" && strings.HasPrefix(r.Path, "/api/v1/workspaces/demo/branches/") && strings.HasSuffix(r.Path, "/push"):
			out = append(out, "push")
		case r.Method == "POST" && r.Path == "/api/v1/workspaces/demo/sync":
			out = append(out, "sync")
		}
	}
	return out
}

// decisions is every open decision of kind origin.
func (f *fixture) decisions(t *testing.T) []inbox.Decision {
	t.Helper()
	page, err := f.inbox.Decisions(context.Background(), inbox.DecisionQuery{})
	if err != nil {
		t.Fatalf("Decisions: %v", err)
	}
	var out []inbox.Decision
	for _, d := range page.Decisions {
		if d.Kind == publish.KindOrigin {
			out = append(out, d)
		}
	}
	return out
}

// failedPushes is the count of failed pushes in a row the store keeps for
// demo, 0 for none.
func (f *fixture) failedPushes(t *testing.T) int {
	t.Helper()
	var n int
	err := f.store.DB().QueryRow(`SELECT coalesce(max(push_failures), 0) FROM publish_workspaces WHERE workspace = 'demo'`).Scan(&n)
	if err != nil {
		t.Fatalf("reading the count of failed pushes: %v", err)
	}
	return n
}

// workspaceThread is the thread of demo.
func (f *fixture) workspaceThread(t *testing.T) inbox.Thread {
	t.Helper()
	th, err := f.inbox.WorkspaceThread(context.Background(), "demo")
	if err != nil {
		t.Fatalf("WorkspaceThread: %v", err)
	}
	return th
}

// workspaceDecisions is every open decision on the thread of demo.
func (f *fixture) workspaceDecisions(t *testing.T) []inbox.Decision {
	t.Helper()
	th := f.workspaceThread(t)
	page, err := f.inbox.Decisions(context.Background(), inbox.DecisionQuery{})
	if err != nil {
		t.Fatalf("Decisions: %v", err)
	}
	var out []inbox.Decision
	for _, d := range page.Decisions {
		if d.Thread == th.ID && d.State == inbox.StateOpen {
			out = append(out, d)
		}
	}
	return out
}

// syncs is every sync of demo the hub saw.
func (f *fixture) syncs() []hubtest.Request {
	return f.hub.Sent("POST", "/api/v1/workspaces/demo/sync")
}

// failedSyncs is the count of failed syncs in a row the store keeps for
// demo, 0 for none.
func (f *fixture) failedSyncs(t *testing.T) int {
	t.Helper()
	var n int
	err := f.store.DB().QueryRow(`SELECT coalesce(max(sync_failures), 0) FROM publish_workspaces WHERE workspace = 'demo'`).Scan(&n)
	if err != nil {
		t.Fatalf("reading the count of failed syncs: %v", err)
	}
	return n
}

// threadPath is the API path of the thread id.
func threadPath(id int64) string { return fmt.Sprintf("/api/v1/threads/%d", id) }

// stopAt makes the store refuse a statement, as a stop of the daemon
// there leaves it undone: on is the trigger's event and table, such as
// "UPDATE OF state ON items", and when its condition. The statement is
// refused until the function returned is called.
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
