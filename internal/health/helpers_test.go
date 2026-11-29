package health_test

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// now is the time of the fixture's clock.
var now = time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)

// healthCall is one call of RunHealth.
type healthCall struct {
	Slug, Commit string
	Tail         int
}

// fakeWorkspaces stands in for the workspace service: it reads the
// stored workspace with the state it was last set to, green at first, and
// records every RunHealth and SetState, answering RunHealth as the test
// scripted it.
type fakeWorkspaces struct {
	real *workspace.Service

	mu     sync.Mutex
	states map[string]workspace.State
	runs   []healthCall
	sets   []workspace.State
	result command.Result
	err    error
}

// answer makes every later RunHealth answer res and err.
func (w *fakeWorkspaces) answer(res command.Result, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.result, w.err = res, err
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

// health is every RunHealth call, in order.
func (w *fakeWorkspaces) health() []healthCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.runs)
}

// setStates is every SetState call's state, in order.
func (w *fakeWorkspaces) setStates() []workspace.State {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.sets)
}

func (w *fakeWorkspaces) Get(ctx context.Context, slug string) (workspace.Workspace, error) {
	ws, err := w.real.Get(ctx, slug)
	if err != nil {
		return workspace.Workspace{}, err
	}
	ws.State = w.state(slug)
	return ws, nil
}

func (w *fakeWorkspaces) RunHealth(_ context.Context, slug, commit string, tailLines int) (command.Result, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runs = append(w.runs, healthCall{slug, commit, tailLines})
	return w.result, w.err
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

// drop forgets the change of the item n and returns it.
func (c *fakeChanges) drop(n int64) change.Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec := c.records[n]
	delete(c.records, n)
	return rec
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

// recorder stands in for the plan, implementation and landing services:
// it records every call with the item and the arguments that say what
// was asked, keeps the findings of each Rework, and asks nothing of them.
// A call the test made fail fails before it is recorded as done; the
// hook before, when set, is called first with the call's name.
type recorder struct {
	mu       sync.Mutex
	calls    []string
	findings [][]impl.Finding
	fails    map[string]int
	before   func(fn string)
}

// failNext makes the next count calls of fn fail.
func (r *recorder) failNext(fn string, count int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fails == nil {
		r.fails = map[string]int{}
	}
	r.fails[fn] = count
}

// record records the call of fn with args, and returns the error of a
// call the test made fail.
func (r *recorder) record(fn string, args ...any) error {
	r.mu.Lock()
	before := r.before
	r.mu.Unlock()
	if before != nil {
		before(fn)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	call := fn
	for _, a := range args {
		call += fmt.Sprintf(" %v", a)
	}
	r.calls = append(r.calls, call)
	if r.fails[fn] > 0 {
		r.fails[fn]--
		return fmt.Errorf("%s: scripted failure", fn)
	}
	return nil
}

// called is every call recorded, in order.
func (r *recorder) called() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// reworked is the findings of every Rework, in order.
func (r *recorder) reworked() [][]impl.Finding {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.findings)
}

func (r *recorder) Reopen(_ context.Context, n int64, _ string, _ []plan.Evidence) error {
	return r.record("Reopen", n)
}

func (r *recorder) UsePackageOf(_ context.Context, n, of int64) error {
	return r.record("UsePackageOf", n, of)
}

func (r *recorder) Rework(_ context.Context, n int64, findings []impl.Finding) error {
	r.mu.Lock()
	r.findings = append(r.findings, slices.Clone(findings))
	r.mu.Unlock()
	return r.record("Rework", n)
}

func (r *recorder) SetClass(_ context.Context, n int64, class sched.Class) error {
	return r.record("SetClass", n, class)
}

func (r *recorder) SetRepair(_ context.Context, n int64, on bool) error {
	return r.record("SetRepair", n, on)
}

func (r *recorder) LandChange(_ context.Context, req land.Request) (land.Outcome, error) {
	return land.Outcome{}, r.record("LandChange", req.Change)
}

func (r *recorder) OpenApproval(_ context.Context, req land.ApprovalRequest) (inbox.Decision, error) {
	return inbox.Decision{}, r.record("OpenApproval", req.Item)
}

func (r *recorder) OnApprovalAnswered(string, func(context.Context, land.Approval) error) {
	_ = r.record("OnApprovalAnswered", 0)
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

// fixture is a health service over a copy of the store template with the
// real item service and inbox, the hub client against a fake hub that
// holds the workspace demo, stored green, and stand-ins for the workspace
// service, the change service, the plan, implementation and landing
// services and the notifier.
type fixture struct {
	hub      *hubtest.Hub
	client   *hub.Client
	repo     *hubtest.Repository
	store    *store.Store
	inbox    *inbox.Inbox
	items    *item.Service
	ws       *fakeWorkspaces
	changes  *fakeChanges
	others   *recorder
	notifier *fakeNotifier
	svc      *health.Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := &fixture{
		hub: h, client: hub.New(h.URL(), worker, approver), repo: h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"}),
		store: storetest.Open(t), changes: &fakeChanges{records: map[int64]change.Record{}}, others: &recorder{},
		notifier: &fakeNotifier{},
	}
	log, err := event.Open(f.store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	real := workspace.New(f.store, f.client, nil, t.TempDir())
	f.ws = &fakeWorkspaces{real: real, states: map[string]workspace.State{}}
	f.inbox = inbox.New(f.store, log, time.Now, real)
	f.items = item.New(f.store, f.inbox, log, real, time.Now, io.Discard)
	if _, err := f.store.DB().Exec(`INSERT INTO workspaces
		(slug, git_url, health_command, health_timeout_ns, daily_tokens, state, created_at)
		VALUES ('demo', ?, 'true', ?, 1000, 'green', ?)`,
		f.repo.URL(), int64(time.Minute), now.Format(time.RFC3339)); err != nil {
		t.Fatalf("inserting demo: %v", err)
	}
	f.svc = health.New(health.Config{
		Store: f.store, Log: log, Items: f.items, Inbox: f.inbox, Workspaces: f.ws, Changes: f.changes,
		Plans: f.others, Impl: f.others, Land: f.others, Hub: f.client, Notifier: f.notifier,
		Now: func() time.Time { return now },
	})
	return f
}

// openItem creates an item of demo, walks it to verifying and gives it an
// open change of demo, which has not landed; it returns the item and the
// change's number.
func (f *fixture) openItem(t *testing.T) (item.Item, int64) {
	t.Helper()
	ctx := context.Background()
	it, err := f.items.Create(ctx, item.NewItem{Workspace: "demo", Text: "Greet the person"})
	if err != nil {
		t.Fatalf("creating an item: %v", err)
	}
	it = f.walk(t, it.Number, item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding, item.StateVerifying)
	return it, f.openChange(t, it.Number)
}

// walk moves the item n through the states to, in order, and returns it.
func (f *fixture) walk(t *testing.T, n int64, to ...string) item.Item {
	t.Helper()
	it := f.get(t, n)
	for _, st := range to {
		var err error
		if it, err = f.items.Transition(context.Background(), n, st, ""); err != nil {
			t.Fatalf("moving item %d to %s: %v", n, st, err)
		}
	}
	return it
}

// openChange gives the item n an open change of demo from a branch of its
// own, which has not landed, and returns the change's number.
func (f *fixture) openChange(t *testing.T, n int64) int64 {
	t.Helper()
	branch := fmt.Sprintf("item-%d", n)
	f.repo.AddCommitTo(t, branch, map[string]string{fmt.Sprintf("greet%d.go", n): "package main\n"}, "Greet")
	ch, err := f.client.OpenChange(context.Background(), "demo", hub.NewChange{Source: hub.ChangeSource{Branch: branch}, Title: "Greet", Intent: "Because"})
	if err != nil {
		t.Fatalf("OpenChange: %v", err)
	}
	f.changes.set(change.Record{Item: n, Workspace: "demo", Branch: branch, Change: ch.Number, ChangeRef: ch.Ref})
	return ch.Number
}

// verifyingItem is openItem with the change landed on demo's main; it
// returns the item and the landed commit.
func (f *fixture) verifyingItem(t *testing.T) (item.Item, string) {
	t.Helper()
	it, number := f.openItem(t)
	return it, f.hub.LandOnDefault(t, "demo", number)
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

// entries is the texts of the entries of kind kind of the thread of the
// item n, in order.
func (f *fixture) entries(t *testing.T, n int64, kind string) []string {
	t.Helper()
	var out []string
	for _, e := range f.entriesOf(t, n, kind) {
		out = append(out, e.Text)
	}
	return out
}

// entriesOf is the entries of kind kind of the thread of the item n, in
// order.
func (f *fixture) entriesOf(t *testing.T, n int64, kind string) []inbox.Entry {
	t.Helper()
	all, err := f.inbox.Entries(context.Background(), f.get(t, n).Thread)
	if err != nil {
		t.Fatalf("the entries of item %d: %v", n, err)
	}
	var out []inbox.Entry
	for _, e := range all {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// incident is the open incident of demo, and whether there is one.
func (f *fixture) incident(t *testing.T) (health.Incident, bool) {
	t.Helper()
	inc, ok, err := f.svc.Incident(context.Background(), "demo")
	if err != nil {
		t.Fatalf("Incident: %v", err)
	}
	return inc, ok
}

// threadPath is the API path of the thread id.
func threadPath(id int64) string { return fmt.Sprintf("/api/v1/threads/%d", id) }
