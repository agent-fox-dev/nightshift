package health_test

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
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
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
	w.mu.Lock()
	real := w.real
	w.mu.Unlock()
	ws, err := real.Get(ctx, slug)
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
//
// LandChange answers what answerLand queued, in order, and a land that
// waits for an approval once the queue is used up. OpenApproval opens an
// approval decision on the item's thread, or returns the open one of the
// same request, as the landing does; the function registered with
// OnApprovalAnswered is kept for approve. Reopen moves the item to
// awaiting_approval, unless failReopen queued an error for it.
type recorder struct {
	mu       sync.Mutex
	calls    []string
	findings [][]impl.Finding
	fails    map[string]int
	before   func(fn string)

	items      *item.Service
	inbox      *inbox.Inbox
	lands      []landAnswer
	approvals  []land.ApprovalRequest
	answered   func(context.Context, land.Approval) error
	reopens    []reopenCall
	reopenErrs []error
}

// landAnswer is an answer of LandChange.
type landAnswer struct {
	out land.Outcome
	err error
}

// reopenCall is the arguments of a call of Reopen.
type reopenCall struct {
	N      int64
	Reason string
	Extra  []plan.Evidence
}

// answerLand queues answers of LandChange.
func (r *recorder) answerLand(answers ...landAnswer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lands = append(r.lands, answers...)
}

// landed is the answer of a land that landed as sha.
func landed(sha string) landAnswer {
	return landAnswer{out: land.Outcome{Kind: land.KindLanded, LandedSHA: sha}}
}

// failReopen queues err as the answer of the next Reopen.
func (r *recorder) failReopen(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reopenErrs = append(r.reopenErrs, err)
}

// reopened is the arguments of every Reopen, in order.
func (r *recorder) reopened() []reopenCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.reopens)
}

// approvalsAsked is every request of OpenApproval, in order.
func (r *recorder) approvalsAsked() []land.ApprovalRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.approvals)
}

// count is how many calls of fn were recorded.
func (r *recorder) count(fn string) int {
	n := 0
	for _, c := range r.called() {
		if c == fn || strings.HasPrefix(c, fn+" ") {
			n++
		}
	}
	return n
}

// answer hands the answer option to the approval of the change number at
// its version to the function registered for the owner revert, as the
// landing does once the person answered.
func (r *recorder) answer(t *testing.T, n int64, change int64, version int, option string) {
	t.Helper()
	r.mu.Lock()
	fn := r.answered
	r.mu.Unlock()
	if fn == nil {
		t.Fatal("no function is registered for the approvals of the owner revert")
	}
	if err := fn(context.Background(), land.Approval{Item: n, Workspace: "demo", Change: change, Version: version, Option: option}); err != nil {
		t.Fatalf("the function of the owner revert, for %s: %v", option, err)
	}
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

func (r *recorder) Reopen(ctx context.Context, n int64, reason string, extra []plan.Evidence) error {
	r.mu.Lock()
	r.reopens = append(r.reopens, reopenCall{n, reason, slices.Clone(extra)})
	var err error
	if len(r.reopenErrs) > 0 {
		err, r.reopenErrs = r.reopenErrs[0], r.reopenErrs[1:]
	}
	r.mu.Unlock()
	if rerr := r.record("Reopen", n); rerr != nil {
		return rerr
	}
	if err != nil {
		return err
	}
	_, err = r.items.Transition(ctx, n, item.StateAwaitingApproval, reason)
	return err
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
	if err := r.record("LandChange", req.Workspace, req.Change, req.Version); err != nil {
		return land.Outcome{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.lands) == 0 {
		return land.Outcome{Kind: land.KindPendingApproval}, nil
	}
	a := r.lands[0]
	r.lands = r.lands[1:]
	return a.out, a.err
}

func (r *recorder) OpenApproval(ctx context.Context, req land.ApprovalRequest) (inbox.Decision, error) {
	r.mu.Lock()
	r.approvals = append(r.approvals, req)
	r.mu.Unlock()
	if err := r.record("OpenApproval", req.Item, req.Workspace, req.Change, req.Version, req.Owner); err != nil {
		return inbox.Decision{}, err
	}
	// A test may have declared the kind with options of its own; the first
	// is recommended.
	k, ok := r.inbox.Kind(land.KindApproval)
	if !ok {
		k = inbox.Kind{Name: land.KindApproval, Options: []inbox.Option{
			{Key: land.OptionApprove, Does: "approves"}, {Key: land.OptionReject, Does: "rejects"}, {Key: land.OptionAbandon, Does: "abandons"},
		}}
		if err := r.inbox.RegisterKind(k); err != nil {
			return inbox.Decision{}, err
		}
	}
	question := fmt.Sprintf("Approve version %d of change %s#%d?", req.Version, req.Workspace, req.Change)
	open, err := r.inbox.OpenDecisions(ctx, req.Item)
	if err != nil {
		return inbox.Decision{}, err
	}
	for _, d := range open {
		if d.Kind == land.KindApproval && d.Question == question {
			return d, nil
		}
	}
	it, err := r.items.Get(ctx, req.Item)
	if err != nil {
		return inbox.Decision{}, err
	}
	return r.inbox.Open(ctx, inbox.OpenRequest{Kind: land.KindApproval, Thread: it.Thread, Question: question, Recommended: k.Options[0].Key})
}

func (r *recorder) OnApprovalAnswered(owner string, fn func(context.Context, land.Approval) error) {
	if owner != "revert" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answered = fn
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
// services, the scheduler's pauses and the notifier.
type fixture struct {
	hub      *hubtest.Hub
	client   *hub.Client
	repo     *hubtest.Repository
	path     string
	store    *store.Store
	inbox    *inbox.Inbox
	items    *item.Service
	ws       *fakeWorkspaces
	changes  *fakeChanges
	others   *recorder
	notifier *fakeNotifier
	sched    *impltest.Scheduler
	svc      *health.Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	h := hubtest.New(t)
	f := &fixture{
		hub: h, repo: h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"}), path: storetest.Path(t),
		changes: &fakeChanges{records: map[int64]change.Record{}}, others: &recorder{}, notifier: &fakeNotifier{},
		ws: &fakeWorkspaces{states: map[string]workspace.State{}}, sched: &impltest.Scheduler{},
	}
	f.open(t)
	if _, err := f.store.DB().Exec(`INSERT INTO workspaces
		(slug, git_url, health_command, health_timeout_ns, daily_tokens, state, created_at)
		VALUES ('demo', ?, 'true', ?, 1000, 'green', ?)`,
		f.repo.URL(), int64(time.Minute), now.Format(time.RFC3339)); err != nil {
		t.Fatalf("inserting demo: %v", err)
	}
	return f
}

// open builds the store, the services and the health service of the
// fixture over its store file, as a start of the daemon does.
func (f *fixture) open(t *testing.T) {
	t.Helper()
	st, err := store.Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	worker, approver := f.hub.GoodTokens()
	f.store, f.client = st, hub.New(f.hub.URL(), worker, approver)
	log, err := event.Open(f.store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	real := workspace.New(f.store, f.client, nil, t.TempDir())
	f.ws.mu.Lock()
	f.ws.real = real
	f.ws.mu.Unlock()
	f.inbox = inbox.New(f.store, log, time.Now, real)
	f.items = item.New(f.store, f.inbox, log, real, time.Now, io.Discard)
	f.others.mu.Lock()
	f.others.items, f.others.inbox = f.items, f.inbox
	f.others.mu.Unlock()
	// A daemon started again has no function registered for a resume yet.
	f.sched.ForgetResumes()
	f.svc = health.New(health.Config{
		Store: f.store, Log: log, Items: f.items, Inbox: f.inbox, Workspaces: f.ws, Changes: f.changes,
		Plans: f.others, Impl: f.others, Land: f.others, Hub: f.client, Notifier: f.notifier, Sched: f.sched,
		Now: func() time.Time { return now },
	})
	if err := f.svc.RegisterDecisions(); err != nil {
		t.Fatalf("RegisterDecisions: %v", err)
	}
}

// restart closes the store and builds the services and the health
// service again over its file, as a stop and a start of the daemon do,
// with the hub started again if it was stopped.
func (f *fixture) restart(t *testing.T) {
	t.Helper()
	if err := f.store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	f.hub.Start(t)
	f.open(t)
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

// verified reports whether the service names commit of demo as one the
// health command passed on.
func (f *fixture) verified(t *testing.T, commit string) bool {
	t.Helper()
	ok, err := f.svc.Verified(context.Background(), "demo", commit)
	if err != nil {
		t.Fatalf("Verified(%s): %v", commit, err)
	}
	return ok
}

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
