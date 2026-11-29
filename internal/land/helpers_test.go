package land_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/policy"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// clientToken is the token of the fixture's API server.
const clientToken = "test-client-token"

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

// call is one call of a function of the implementation the service made.
type call struct {
	Fn                    string
	Item                  int64
	Name, Status, Summary string
}

// fakeImpl stands in for the implementation: it records every call, and
// reports a check on the current version of the item's change on the hub,
// as the implementation does. OnAnswer registers the handler with the
// inbox as it is, and keeps it for the test.
type fakeImpl struct {
	f     *fixture
	mu    sync.Mutex
	calls []call
	// findings are the findings of each Rework, and blocks the
	// requirements of each OpenBlocked, in order.
	findings [][]impl.Finding
	blocks   [][]impl.Requirement
	handlers map[[2]string]inbox.Handler
	// restore, when set, is what RestoreFork does once it is recorded,
	// and openBlocked what OpenBlocked does.
	restore     func(ctx context.Context, n int64) error
	openBlocked func(ctx context.Context, n int64, reqs []impl.Requirement) (inbox.Decision, error)
	// reported, when set, is called with each check report once the hub
	// took it.
	reported func(ctx context.Context, c call)
}

func (m *fakeImpl) record(c call) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, c)
}

// called is every call recorded, in order.
func (m *fakeImpl) called() []call {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls)
}

// reports is the ReportCheck calls recorded, in order.
func (m *fakeImpl) reports() []call {
	var out []call
	for _, c := range m.called() {
		if c.Fn == "ReportCheck" {
			out = append(out, c)
		}
	}
	return out
}

// reworks is the findings of each Rework, in order.
func (m *fakeImpl) reworks() [][]impl.Finding {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.findings)
}

// blocked is the requirements of each OpenBlocked, in order.
func (m *fakeImpl) blocked() [][]impl.Requirement {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.blocks)
}

// handler is the handler registered through OnAnswer for the option of
// the kind; the test fails when there is none.
func (m *fakeImpl) handler(t *testing.T, kind, option string) inbox.Handler {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	fn := m.handlers[[2]string{kind, option}]
	if fn == nil {
		t.Fatalf("no handler is registered for the answer %s of a decision %s", option, kind)
	}
	return fn
}

// keep keeps fn as the handler of the option of the kind.
func (m *fakeImpl) keep(kind, option string, fn inbox.Handler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.handlers == nil {
		m.handlers = map[[2]string]inbox.Handler{}
	}
	m.handlers[[2]string{kind, option}] = fn
}

func (m *fakeImpl) Rework(_ context.Context, n int64, findings []impl.Finding) error {
	m.record(call{Fn: "Rework", Item: n})
	m.mu.Lock()
	defer m.mu.Unlock()
	m.findings = append(m.findings, slices.Clone(findings))
	return nil
}

func (m *fakeImpl) ReportCheck(ctx context.Context, n int64, name, status, summary string) error {
	m.record(call{Fn: "ReportCheck", Item: n, Name: name, Status: status, Summary: summary})
	rec, err := m.f.changes.Get(ctx, n)
	if err != nil {
		return err
	}
	ch, err := m.f.client.Change(ctx, rec.Workspace, rec.Change)
	if err != nil {
		return err
	}
	if err := m.f.client.ReportCheck(ctx, rec.Workspace, rec.Change, name, status, ch.Version, summary); err != nil {
		return err
	}
	m.mu.Lock()
	reported := m.reported
	m.mu.Unlock()
	if reported != nil {
		reported(ctx, call{Fn: "ReportCheck", Item: n, Name: name, Status: status, Summary: summary})
	}
	return nil
}

func (m *fakeImpl) OpenBlocked(ctx context.Context, n int64, reqs []impl.Requirement) (inbox.Decision, error) {
	m.record(call{Fn: "OpenBlocked", Item: n})
	m.mu.Lock()
	m.blocks = append(m.blocks, slices.Clone(reqs))
	open := m.openBlocked
	m.mu.Unlock()
	if open == nil {
		return inbox.Decision{}, nil
	}
	return open(ctx, n, reqs)
}

func (m *fakeImpl) RestoreFork(ctx context.Context, n int64) error {
	m.record(call{Fn: "RestoreFork", Item: n})
	m.mu.Lock()
	restore := m.restore
	m.mu.Unlock()
	if restore == nil {
		return nil
	}
	return restore(ctx, n)
}

func (m *fakeImpl) OnAnswer(kind, option string, fn inbox.Handler) {
	m.keep(kind, option, fn)
	m.f.inbox.OnAnswer(kind, option, fn)
}

func (m *fakeImpl) CarryOutKept(_ context.Context, n int64) (int, error) {
	m.record(call{Fn: "CarryOutKept", Item: n})
	return 0, nil
}

// answersKept is the stand-in for the implementation whose handlers of
// answers are the real implementation's, which keeps the answers of a
// paused item and carries them out at its resume.
type answersKept struct {
	*fakeImpl
	real *impl.Service
}

func (a answersKept) OnAnswer(kind, option string, fn inbox.Handler) {
	a.keep(kind, option, fn)
	a.real.OnAnswer(kind, option, fn)
}

func (a answersKept) CarryOutKept(ctx context.Context, n int64) (int, error) {
	return a.real.CarryOutKept(ctx, n)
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
	if c.records == nil {
		c.records = map[int64]change.Record{}
	}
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

// logBuffer is a logger a test reads.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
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

// notified is the events named event the notifier was given, in order.
func (f *fixture) notified(event string) []notify.Event {
	f.notifier.mu.Lock()
	defer f.notifier.mu.Unlock()
	var out []notify.Event
	for _, e := range f.notifier.events {
		if e.Event == event {
			out = append(out, e)
		}
	}
	return out
}

// fixture is a land service over a copy of the store template with a
// clock the test moves, the real item service, inbox and workspace
// service, the hub client against a fake hub that holds the workspaces
// demo and other, the stub scheduler and stand-ins for the change
// service, the implementation and the notifier. Both workspaces are
// stored green, and their policy's default requires nightshift's three
// checks on the version itself. The item routes are mounted on srv.
type fixture struct {
	hub        *hubtest.Hub
	client     *hub.Client
	worker     string
	approver   string
	store      *store.Store
	inbox      *inbox.Inbox
	items      *item.Service
	workspaces *workspace.Service
	sessions   *impltest.Scheduler
	changes    *fakeChanges
	impl       *fakeImpl
	notifier   *fakeNotifier
	clock      *testClock
	logs       *logBuffer
	srv        *api.Server
	svc        *land.Service
	// path is the store's file.
	path string
	// keeps is whether the service's handlers of answers are registered
	// through the real implementation, real; through the inbox when not.
	keeps bool
	real  *impl.Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return buildFixture(t, false)
}

// newFixtureKeepingAnswers is newFixture with the real implementation's
// OnAnswer and CarryOutKept in place of the stand-in's, over the same
// store, inbox and stub scheduler.
func newFixtureKeepingAnswers(t *testing.T) *fixture {
	t.Helper()
	return buildFixture(t, true)
}

func buildFixture(t *testing.T, keeps bool) *fixture {
	t.Helper()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := &fixture{
		hub: h, client: hub.New(h.URL(), worker, approver), worker: worker, approver: approver,
		changes: &fakeChanges{}, notifier: &fakeNotifier{}, logs: &logBuffer{},
		clock: &testClock{now: time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)},
		path:  storetest.Path(t), keeps: keeps,
	}
	f.open(t)
	t.Cleanup(func() { f.store.Close() })
	for _, slug := range []string{"demo", "other"} {
		h.AddWorkspace(t, hubtest.Workspace{Slug: slug})
		h.SetPolicy(slug, hubtest.Policy{Default: hubtest.Requirement{Checks: policy.Checks, FreshChecks: true}})
		f.insertWorkspace(t, slug)
	}
	return f
}

// open opens the fixture's store file and builds over it what a daemon
// builds at its start: the item service, the inbox, the workspace
// service and the land service, with a new stub scheduler and a new
// stand-in for the implementation.
func (f *fixture) open(t *testing.T) {
	t.Helper()
	st, err := store.Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.store = st
	f.sessions = &impltest.Scheduler{}
	f.impl = &fakeImpl{f: f}
	log, err := event.Open(f.store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	f.workspaces = workspace.New(f.store, f.client, nil, t.TempDir())
	f.inbox = inbox.New(f.store, log, time.Now, f.workspaces)
	f.items = item.New(f.store, f.inbox, log, f.workspaces, time.Now, io.Discard)
	var implementation land.Impl = f.impl
	if f.keeps {
		f.real = impl.New(impl.Config{Store: f.store, Log: log, Hub: f.client, Items: f.items, Inbox: f.inbox, Sessions: f.sessions})
		if err := f.real.RegisterDecisions(); err != nil {
			t.Fatalf("the implementation's RegisterDecisions: %v", err)
		}
		implementation = answersKept{fakeImpl: f.impl, real: f.real}
	}
	f.svc = land.New(land.Config{
		Hub: f.client, Store: f.store, Items: f.items, Inbox: f.inbox, Workspaces: f.workspaces,
		Sessions: f.sessions, Changes: f.changes, Impl: implementation, Notifier: f.notifier,
		Logger: f.logs, Now: f.clock.Now, PollInterval: time.Millisecond,
	})
	// The scheduler's marker paused comes before the service's, as the
	// daemon registers them.
	f.items.RegisterMarker(sched.MarkerPaused, func(_ context.Context, it item.Item) bool { return f.sessions.Paused(it.Number) })
	f.svc.RegisterMarkers()
	if err := f.svc.RegisterDecisions(); err != nil {
		t.Fatalf("RegisterDecisions: %v", err)
	}
	f.svc.RegisterSteps()
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.items.Mount(f.srv)
}

// restart closes the store, as a daemon that stops does, and opens it
// again with new services over it; the hub, the clock, the change
// service's records and the notifier stay.
func (f *fixture) restart(t *testing.T) {
	t.Helper()
	if err := f.store.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}
	f.open(t)
}

// insertWorkspace stores the workspace slug as green, without its
// registration.
func (f *fixture) insertWorkspace(t *testing.T, slug string) {
	t.Helper()
	_, err := f.store.DB().Exec(`INSERT INTO workspaces
		(slug, git_url, health_command, health_timeout_ns, daily_tokens, state, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		slug, "http://hub/git/acme/"+slug+".git", "true", int64(time.Minute), 1000, string(workspace.Green),
		time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		t.Fatalf("inserting %s: %v", slug, err)
	}
}

// setState stores state as the state of the workspace slug.
func (f *fixture) setState(t *testing.T, slug string, state workspace.State) {
	t.Helper()
	if err := f.workspaces.SetState(context.Background(), slug, state); err != nil {
		t.Fatalf("SetState(%s, %s): %v", slug, state, err)
	}
}

// landingItem creates an item of the workspace slug and walks it to
// landing, and gives it an open change on the hub at version 2 with
// nightshift-gate and nightshift-review passed on version 2.
func (f *fixture) landingItem(t *testing.T, slug string) item.Item {
	t.Helper()
	return f.landingItemFrom(t, slug, "")
}

// landingItemFrom is landingItem with a change that names the agent
// session session, none when empty.
func (f *fixture) landingItemFrom(t *testing.T, slug, session string) item.Item {
	t.Helper()
	ctx := context.Background()
	it, err := f.items.Create(ctx, item.NewItem{Workspace: slug, Text: "Greet the person"})
	if err != nil {
		t.Fatalf("creating an item: %v", err)
	}
	for _, to := range []string{item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding} {
		if it, err = f.items.Transition(ctx, it.Number, to, ""); err != nil {
			t.Fatalf("moving item %d to %s: %v", it.Number, to, err)
		}
	}
	name := fmt.Sprintf("i%d", it.Number)
	branch := fmt.Sprintf("item-%d", it.Number)
	fork, err := f.client.CreateFork(ctx, slug, name, "")
	if err != nil {
		t.Fatalf("CreateFork: %v", err)
	}
	repo := f.hub.Repository("acme", fork.Workspace.Slug)
	file := fmt.Sprintf("greet%d.go", it.Number)
	repo.AddCommitTo(t, branch, map[string]string{file: "package main // hello\n"}, "Greet")
	ch, err := f.client.OpenChange(ctx, slug, hub.NewChange{
		Source: hub.ChangeSource{WorkspaceSlug: fork.Workspace.Slug, Branch: branch}, Title: "Greet", Intent: "Because",
		SessionID: session,
	})
	if err != nil {
		t.Fatalf("OpenChange: %v", err)
	}
	repo.AddCommitTo(t, branch, map[string]string{file: "package main // hello again\n"}, "Greet again")
	if c, ok := f.hub.Change(slug, ch.Number); !ok || c.Version != 2 {
		t.Fatalf("the change of item %d is %+v, want version 2", it.Number, c)
	}
	for _, check := range []string{"nightshift-gate", "nightshift-review"} {
		if err := f.client.ReportCheck(ctx, slug, ch.Number, check, hub.CheckPassed, 2, ""); err != nil {
			t.Fatalf("reporting %s: %v", check, err)
		}
	}
	f.changes.set(change.Record{Item: it.Number, Workspace: slug, Fork: fork.Workspace.Slug, Branch: branch, Change: ch.Number})
	return it
}

// workspaceOf is the workspace of the change of the item n, empty for an
// item with none; it reads no item.
func (f *fixture) workspaceOf(n int64) string {
	rec, _ := f.changes.Get(context.Background(), n)
	return rec.Workspace
}

// change is the number of the change of the item n.
func (f *fixture) change(t *testing.T, n int64) int64 {
	t.Helper()
	rec, err := f.changes.Get(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	return rec.Change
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

// landingStep is the step the service registered for landing.
func (f *fixture) landingStep(t *testing.T) sched.StepFunc {
	t.Helper()
	step := f.sessions.Step(item.StateLanding)
	if step == nil {
		t.Fatal("the service registered no step for landing")
	}
	return step
}

// step calls the step the service registered for landing with the item n.
func (f *fixture) step(t *testing.T, n int64) {
	t.Helper()
	if err := f.landingStep(t)(context.Background(), f.get(t, n)); err != nil {
		t.Fatalf("the step of item %d: %v", n, err)
	}
}

// conditions is the first landing condition of the item n that does not
// hold.
func (f *fixture) conditions(t *testing.T, n int64) land.Condition {
	t.Helper()
	got, err := f.svc.Conditions(context.Background(), n)
	if err != nil {
		t.Fatalf("Conditions(%d): %v", n, err)
	}
	return got
}

// lands is the land requests the hub saw for the change of the item n.
func (f *fixture) lands(t *testing.T, n int64) int {
	t.Helper()
	rec, err := f.changes.Get(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	return len(f.hub.LandRequests(rec.Workspace, rec.Change))
}

// syncs is the syncs the hub saw for the workspace slug.
func (f *fixture) syncs(slug string) int {
	return len(f.hub.Sent(http.MethodPost, "/workspaces/"+slug+"/sync"))
}

// released is the reports of nightshift-release the implementation was
// asked for.
func (f *fixture) released() []call {
	var out []call
	for _, c := range f.impl.reports() {
		if c.Name == land.ReleaseCheck {
			out = append(out, c)
		}
	}
	return out
}

// markers is the markers the item routes answer for the item n.
func (f *fixture) markers(t *testing.T, n int64) []string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/items/%d", n), nil)
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET item %d: %d %s", n, rec.Code, rec.Body)
	}
	var obj struct {
		Markers []string `json:"markers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
		t.Fatalf("the item object: %v", err)
	}
	return obj.Markers
}

// landingOf is the hub's requests of the workspace slug that sync it or
// land one of its changes, as "sync" and "land", in order.
func (f *fixture) landingOf(slug string) []string {
	var out []string
	prefix := "/api/v1/workspaces/" + slug + "/"
	for _, r := range f.hub.Requests() {
		switch {
		case r.Method != http.MethodPost || !strings.HasPrefix(r.Path, prefix):
		case strings.HasSuffix(r.Path, "/sync"):
			out = append(out, "sync")
		case strings.HasSuffix(r.Path, "/land"):
			out = append(out, "land")
		}
	}
	return out
}

// entries is the texts of the entries of kind kind of the thread of the
// item n, in order.
func (f *fixture) entries(t *testing.T, n int64, kind string) []string {
	t.Helper()
	all, err := f.inbox.Entries(context.Background(), f.get(t, n).Thread)
	if err != nil {
		t.Fatalf("the entries of item %d: %v", n, err)
	}
	var out []string
	for _, e := range all {
		if e.Kind == kind {
			out = append(out, e.Text)
		}
	}
	return out
}

// landing is what the service keeps of the landing of the item n.
func (f *fixture) landing(t *testing.T, n int64) land.Record {
	t.Helper()
	rec, err := f.svc.Landing(context.Background(), n)
	if err != nil {
		t.Fatalf("Landing(%d): %v", n, err)
	}
	return rec
}

// requestsSince is the hub's requests after the first mark of them.
func (f *fixture) requestsSince(mark int) []hubtest.Request {
	return f.hub.Requests()[mark:]
}

// landFails scripts n land answers of the change of the item it: 503
// land_failed with the attempt's error contention.
func (f *fixture) landFails(t *testing.T, it int64, n int) {
	t.Helper()
	for range n {
		f.hub.ScriptLand("demo", f.change(t, it), hubtest.LandAnswer{
			Status: http.StatusServiceUnavailable, Name: "land_failed", Message: "the land failed",
			Attempt: &hubtest.Attempt{Status: "failed", Error: "contention"},
		})
	}
}

// pendingApproval is a land answer of the hub that the rule nightshift-1
// lacks one approval.
func pendingApproval() hubtest.LandAnswer {
	return hubtest.LandAnswer{
		Status: http.StatusConflict, Name: "policy_blocked", Message: "the landing policy is not satisfied: pending",
		Attempt: &hubtest.Attempt{Status: "blocked", Blocked: &hubtest.Blocked{Status: "pending", Requirements: []hubtest.Required{
			{Rule: "nightshift-1", Paths: []string{"deploy/config.yaml"}, Approvals: 1},
		}}},
	}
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
		time.Sleep(2 * time.Millisecond)
	}
}
