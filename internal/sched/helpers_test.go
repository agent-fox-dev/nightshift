package sched_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

const clientToken = "client-token"

// t0 is the first time of the fixture's clock; at(n) is n minutes later.
var t0 = time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)

func at(n int) time.Time { return t0.Add(time.Duration(n) * time.Minute) }

// waitTimeout bounds how long a test waits for the scheduler's goroutines.
const waitTimeout = 5 * time.Second

// clock is a time the test sets by hand.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// registered is a workspace source holding the slugs it lists.
type registered []string

func (r registered) Get(_ context.Context, slug string) (workspace.Workspace, error) {
	if !slices.Contains(r, slug) {
		return workspace.Workspace{}, fmt.Errorf("workspace %s: %w", slug, workspace.ErrNotFound)
	}
	return workspace.Workspace{Slug: slug}, nil
}

func (r registered) Object(w workspace.Workspace) map[string]any {
	return map[string]any{"slug": w.Slug}
}

func (r registered) List(context.Context) ([]workspace.Workspace, error) {
	out := make([]workspace.Workspace, len(r))
	for i, slug := range r {
		out[i] = workspace.Workspace{Slug: slug}
	}
	return out, nil
}

// syncBuffer is the log the scheduler writes to while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// hubStub is the hub's availability as the test sets it.
type hubStub struct{ unavailable atomic.Bool }

func (h *hubStub) Available(hub.Credential) bool { return !h.unavailable.Load() }

// fakeSession is one call of the fake runner's Run, and its record as
// the session service would keep it.
type fakeSession struct {
	spec   session.Spec
	ctx    context.Context
	end    chan session.RunResult
	record session.Record
	// cancel ends the session as interrupted; done is closed once it
	// returned.
	cancel context.CancelFunc
	done   chan struct{}
}

// blocks is a scripted result that runs the session until the test ends
// it or its context ends, as a session that is still working does.
var blocks = session.RunResult{}

// fakeRunner runs sessions as the test says: a scripted result is
// returned at once, in order, but for blocks; once the script is used up,
// and for blocks, a session runs until the test ends it, its context ends
// or Interrupt ends it. It keeps the history of the
// sessions it ran, started at the time of its clock, and hands the tokens
// of a result to observe, when set, before it returns, as the session
// service hands its observer the tokens it read.
type fakeRunner struct {
	clock      func() time.Time
	mu         sync.Mutex
	script     []session.RunResult
	sessions   []*fakeSession
	running    int
	maxRunning int
	observe    func(session.UsageChange)
	// workspaces is the workspace of each item, for observe.
	workspaces map[int64]string
	// entering, when set, is called with each session before the runner
	// knows of it, as the session service prepares a session before it
	// records it as running.
	entering func(session.Spec)
}

func (r *fakeRunner) Run(ctx context.Context, spec session.Spec) (session.RunResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r.mu.Lock()
	entering := r.entering
	r.mu.Unlock()
	if entering != nil {
		entering(spec)
	}
	r.mu.Lock()
	s := &fakeSession{spec: spec, ctx: ctx, end: make(chan session.RunResult, 1), cancel: cancel, done: make(chan struct{})}
	defer close(s.done)
	s.record = session.Record{ID: fmt.Sprintf("session-%d", len(r.sessions)+1), Role: spec.Role, Step: spec.Step,
		Outcome: "running", StartedAt: r.clock()}
	r.sessions = append(r.sessions, s)
	r.running++
	r.maxRunning = max(r.maxRunning, r.running)
	var scripted *session.RunResult
	if len(r.script) > 0 {
		scripted = &r.script[0]
		r.script = r.script[1:]
	}
	observe, ws := r.observe, r.workspaces[spec.Item]
	if spec.Scope.Key != "" {
		ws = spec.Scope.Workspace
	}
	r.mu.Unlock()
	var res session.RunResult
	if scripted != nil && scripted.Outcome != "" {
		res = *scripted
	} else {
		select {
		case res = <-s.end:
		case <-ctx.Done():
			res = session.RunResult{Outcome: session.Interrupted, Reason: "interrupted"}
		}
	}
	if observe != nil && res.Usage.Tokens() > 0 {
		observe(session.UsageChange{Session: s.record.ID, Item: spec.Item, Workspace: ws, Role: spec.Role,
			Tokens: res.Usage.Tokens(), Delta: res.Usage.Tokens()})
	}
	res.ID = s.record.ID
	r.mu.Lock()
	r.running--
	s.record.Outcome, s.record.Reason, s.record.Tokens = res.Outcome, res.Reason, res.Usage.Tokens()
	r.mu.Unlock()
	return res, nil
}

// Interrupt ends the running sessions of the item n as interrupted and
// waits until they returned, as the session service does.
func (r *fakeRunner) Interrupt(ctx context.Context, n int64) error {
	r.mu.Lock()
	var running []*fakeSession
	for _, s := range r.sessions {
		if s.spec.Item == n && s.record.Outcome == "running" {
			s.cancel()
			running = append(running, s)
		}
	}
	r.mu.Unlock()
	for _, s := range running {
		select {
		case <-s.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// outcome is the outcome of the i-th session the runner was called for,
// "running" while it runs.
func (r *fakeRunner) outcome(t *testing.T, i int) string {
	t.Helper()
	s := r.session(t, i)
	r.mu.Lock()
	defer r.mu.Unlock()
	return s.record.Outcome
}

// Started is the history of the sessions the runner ran for the item n
// since that time, of one of roles.
func (r *fakeRunner) Started(_ context.Context, n int64, since time.Time, roles ...string) ([]session.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []session.Record
	for _, s := range r.sessions {
		if s.spec.Item == n && !s.record.StartedAt.Before(since) && (len(roles) == 0 || slices.Contains(roles, s.spec.Role)) {
			out = append(out, s.record)
		}
	}
	return out, nil
}

// started is the items of the sessions the runner was called for, in
// order.
func (r *fakeRunner) started() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]int64, len(r.sessions))
	for i, s := range r.sessions {
		out[i] = s.spec.Item
	}
	return out
}

// startedAs is what each session the runner was called for belongs to,
// in order: "item <n>", or "scope <key>" for a session of a scope.
func (r *fakeRunner) startedAs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.sessions))
	for i, s := range r.sessions {
		out[i] = fmt.Sprintf("item %d", s.spec.Item)
		if s.spec.Scope.Key != "" {
			out[i] = "scope " + s.spec.Scope.Key
		}
	}
	return out
}

// session is the i-th session the runner was called for.
func (r *fakeRunner) session(t *testing.T, i int) *fakeSession {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if i >= len(r.sessions) {
		t.Fatalf("the runner was called %d times, not for the session %d", len(r.sessions), i)
	}
	return r.sessions[i]
}

// endSession completes the i-th session.
func (r *fakeRunner) endSession(t *testing.T, i int) {
	t.Helper()
	r.session(t, i).end <- session.RunResult{Outcome: session.Completed}
}

// idle reports whether no session runs.
func (r *fakeRunner) idle() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running == 0
}

func (r *fakeRunner) peak() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxRunning
}

// limits is the daily limit of each workspace, as the test sets it, in
// the stead of the workspace service.
type limits struct {
	mu    sync.Mutex
	daily map[string]int64
}

func (l *limits) Get(_ context.Context, slug string) (workspace.Workspace, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return workspace.Workspace{Slug: slug, DailyTokens: l.daily[slug]}, nil
}

func (l *limits) Object(w workspace.Workspace) map[string]any {
	return map[string]any{"slug": w.Slug, "daily_tokens": w.DailyTokens}
}

func (l *limits) set(slug string, n int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.daily == nil {
		l.daily = map[string]int64{}
	}
	l.daily[slug] = n
}

// fixture is a scheduler over a fake runner, its history and a hub stub,
// with a real item service and inbox over a copy of the store template,
// the workspaces demo and other registered and the inbox's and the
// scheduler's routes mounted. The scheduler is told when an item becomes
// ready, and is stopped when the test ends.
type fixture struct {
	clock  *clock
	store  *store.Store
	log    *event.Log
	inbox  *inbox.Inbox
	items  *item.Service
	srv    *api.Server
	runner *fakeRunner
	hub    *hubStub
	logged *syncBuffer
	sched  *sched.Scheduler
}

// newFixture is a fixture over a copy of the store template whose
// scheduler runs maxParallel sessions at once, its configuration changed
// by opts.
func newFixture(t *testing.T, maxParallel int, opts ...func(*sched.Config)) *fixture {
	t.Helper()
	return newFixtureOn(t, storetest.Open(t), &clock{now: t0}, maxParallel, opts...)
}

// newFixtureOn is a fixture over the store st with the clock c.
func newFixtureOn(t *testing.T, st *store.Store, c *clock, maxParallel int, opts ...func(*sched.Config)) *fixture {
	t.Helper()
	log, err := event.Open(st, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	ws := registered{"demo", "other"}
	f := &fixture{clock: c, store: st, log: log, runner: &fakeRunner{clock: c.Now, workspaces: map[int64]string{}},
		hub: &hubStub{}, logged: &syncBuffer{}}
	f.inbox = inbox.New(st, log, c.Now, ws)
	f.items = item.New(st, f.inbox, log, ws, c.Now, f.logged)
	if err := f.inbox.RegisterKind(inbox.Kind{Name: "test", Options: []inbox.Option{{Key: "yes", Does: "goes on"}}}); err != nil {
		t.Fatal(err)
	}
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.inbox.Mount(f.srv)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the scheduler's log: %q", f.logged.String())
		}
	})
	cfg := sched.Config{
		Log: log, Store: st, Items: f.items, Inbox: f.inbox, Runner: f.runner, Hub: f.hub, History: f.runner,
		Workspaces: ws, MaxParallel: maxParallel, Clock: c.Now, Logger: f.logged,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	f.sched, err = sched.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.sched.RegisterWith(f.items)
	f.sched.Mount(f.srv)
	// The sessions still running end as interrupted, before the store
	// closes.
	t.Cleanup(f.sched.Stop)
	return f
}

// newFixtureAt is a fixture over the store file at path, opened for it and
// closed when the test ends.
func newFixtureAt(t *testing.T, path string, c *clock, maxParallel int, opts ...func(*sched.Config)) *fixture {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return newFixtureOn(t, st, c, maxParallel, opts...)
}

// reopen closes f's store and returns a fixture over the file at path
// opened again, as a restart of the daemon does; f's scheduler is left as
// it is, as a daemon that died leaves it.
func (f *fixture) reopen(t *testing.T, path string, opts ...func(*sched.Config)) *fixture {
	t.Helper()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	return newFixtureAt(t, path, f.clock, 3, opts...)
}

// post sends POST path through the router and returns the status and the
// JSON object answered.
func (f *fixture) post(t *testing.T, path string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", path, nil)
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("POST %s answered %d %q, not a JSON object", path, rec.Code, rec.Body)
	}
	return rec.Code, body
}

// events is every event the log holds, in order.
func (f *fixture) events(t *testing.T) []event.Event {
	t.Helper()
	evs, err := f.log.After(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// walks are the allowed moves that take a new item to each state.
var walks = map[string][]string{
	"new":          nil,
	"planning":     {"planning"},
	"ready":        {"ready"},
	"implementing": {"ready", "implementing"},
	"reviewing":    {"ready", "implementing", "reviewing"},
	"landing":      {"ready", "implementing", "reviewing", "landing"},
}

// in creates an item in the workspace demo and walks it to state.
func (f *fixture) in(t *testing.T, state string) item.Item {
	t.Helper()
	return f.inWorkspace(t, "demo", state)
}

// inWorkspace creates an item in the workspace slug and walks it to
// state.
func (f *fixture) inWorkspace(t *testing.T, slug, state string) item.Item {
	t.Helper()
	it, err := f.items.Create(context.Background(), item.NewItem{Workspace: slug, Text: "an item in " + state})
	if err != nil {
		t.Fatal(err)
	}
	f.runner.mu.Lock()
	f.runner.workspaces[it.Number] = slug
	f.runner.mu.Unlock()
	f.walk(t, it.Number, state)
	return f.get(t, it.Number)
}

// walk moves the new item n to state.
func (f *fixture) walk(t *testing.T, n int64, state string) {
	t.Helper()
	steps, ok := walks[state]
	if !ok {
		t.Fatalf("no walk to the state %q", state)
	}
	for _, to := range steps {
		if _, err := f.items.Transition(context.Background(), n, to, ""); err != nil {
			t.Fatalf("walking item %d to %s: %v", n, state, err)
		}
	}
}

func (f *fixture) get(t *testing.T, n int64) item.Item {
	t.Helper()
	it, err := f.items.Get(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

// openDecisions is the open decisions of the item n.
func (f *fixture) openDecisions(t *testing.T, n int64) []inbox.Decision {
	t.Helper()
	open, err := f.inbox.OpenDecisions(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	return open
}

// ask asks for a session of the item n in a goroutine of its own, once
// the requests asked before it are queued, and waits until it is queued.
// Its result arrives on the returned channel.
func (f *fixture) ask(t *testing.T, ctx context.Context, n int64, class sched.Class) <-chan error {
	t.Helper()
	queued := f.sched.Queued()
	errc := make(chan error, 1)
	go func() {
		_, err := f.sched.RunSession(ctx, sched.Request{Spec: session.Spec{Item: n, Role: session.RoleImplementer, Step: "implement"}, Class: class})
		errc <- err
	}()
	waitFor(t, fmt.Sprintf("the request of item %d is queued", n), func() bool { return f.sched.Queued() == queued+1 })
	return errc
}

// askScope asks for a planner session of the scope key of the workspace
// slug, which belongs to no item, as ask does for an item's.
func (f *fixture) askScope(t *testing.T, ctx context.Context, slug, key string) <-chan error {
	t.Helper()
	queued := f.sched.Queued()
	errc := make(chan error, 1)
	go func() {
		_, err := f.sched.RunSession(ctx, sched.Request{Spec: session.Spec{
			Role: session.RolePlanner, Step: "rule", Scope: session.Scope{Workspace: slug, Thread: 1, Key: key},
		}})
		errc <- err
	}()
	waitFor(t, fmt.Sprintf("the request of the scope %s is queued", key), func() bool { return f.sched.Queued() == queued+1 })
	return errc
}

// passUntil runs passes until cond holds.
func (f *fixture) passUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitFor(t, what, func() bool {
		f.sched.Pass(context.Background())
		return cond()
	})
}

// drive runs passes, each followed by the wait until the item n's step
// has returned or waits in the queue.
func (f *fixture) drive(t *testing.T, n int64, passes int) {
	t.Helper()
	for range passes {
		f.sched.Pass(context.Background())
		waitFor(t, fmt.Sprintf("the step of item %d returns or waits", n), func() bool {
			return !f.sched.Stepping(n) || f.sched.QueuedFor(n) > 0
		})
	}
}

// decisionsAnswer is GET /api/v1/decisions as the API answers it.
func (f *fixture) decisionsAnswer(t *testing.T) []map[string]any {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/v1/decisions", nil)
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	var body struct {
		Items []map[string]any `json:"items"`
	}
	if rec.Code != 200 {
		t.Fatalf("GET /api/v1/decisions = %d %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Items
}

// evidenceText is the labels and texts of a decision's evidence, one per
// line.
func evidenceText(d inbox.Decision) string {
	var b strings.Builder
	for _, e := range d.Evidence {
		fmt.Fprintf(&b, "%s: %s%s\n", e.Label, e.Text, e.URL)
	}
	return b.String()
}

// answer answers the decision id with option through the API, and has
// the inbox carry the answer out.
func (f *fixture) answer(t *testing.T, id int64, option string) {
	t.Helper()
	f.answerOnly(t, id, option)
	if err := f.inbox.Dispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// answerOnly answers the decision id with option through the API; the
// answer is stored and not carried out, as it is until the inbox's loop
// comes to it.
func (f *fixture) answerOnly(t *testing.T, id int64, option string) {
	t.Helper()
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/decisions/%d/answer", id), strings.NewReader(`{"option": "`+option+`"}`))
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST /api/v1/decisions/%d/answer = %d %s", id, rec.Code, rec.Body)
	}
}

// hookedItems is an item service that calls what a test hooks into it:
// listed once a List was read, before it is answered, get before a Get is
// read, and abandon in the stead of an Abandon while it returns an error.
type hookedItems struct {
	sched.Items
	mu      sync.Mutex
	listed  func(item.Filter)
	get     func(n int64)
	abandon func() error
}

// hook sets the functions the service calls from now on.
func (h *hookedItems) hook(set func(h *hookedItems)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	set(h)
}

func (h *hookedItems) List(ctx context.Context, f item.Filter) ([]item.Item, error) {
	items, err := h.Items.List(ctx, f)
	h.mu.Lock()
	listed := h.listed
	h.mu.Unlock()
	if listed != nil {
		listed(f)
	}
	return items, err
}

func (h *hookedItems) Get(ctx context.Context, n int64) (item.Item, error) {
	h.mu.Lock()
	get := h.get
	h.mu.Unlock()
	if get != nil {
		get(n)
	}
	return h.Items.Get(ctx, n)
}

func (h *hookedItems) Abandon(ctx context.Context, n int64, reason string) (item.Item, error) {
	h.mu.Lock()
	abandon := h.abandon
	h.mu.Unlock()
	if abandon != nil {
		if err := abandon(); err != nil {
			return item.Item{}, err
		}
	}
	return h.Items.Abandon(ctx, n, reason)
}

// withHooks gives the scheduler of a fixture its item service through
// hooked.
func withHooks(hooked **hookedItems) func(*sched.Config) {
	return func(c *sched.Config) {
		*hooked = &hookedItems{Items: c.Items}
		c.Items = *hooked
	}
}

// request asks for an implement session of the item n in a goroutine of
// its own, without waiting until it is queued, for a request that may be
// refused at once.
func (f *fixture) request(ctx context.Context, n int64) <-chan error {
	errc := make(chan error, 1)
	go func() {
		_, err := f.sched.RunSession(ctx, sched.Request{Spec: session.Spec{Item: n, Role: session.RoleImplementer, Step: "implement"}})
		errc <- err
	}()
	return errc
}

// returns runs passes until the request behind errc returned, and gives
// its error.
func (f *fixture) returns(t *testing.T, what string, errc <-chan error) error {
	t.Helper()
	var err error
	f.passUntil(t, what, func() bool {
		select {
		case err = <-errc:
			return true
		default:
			return false
		}
	})
	return err
}

// entries is the texts of the entries of kind on the workspace slug's
// thread.
func (f *fixture) entries(t *testing.T, slug, kind string) []string {
	t.Helper()
	th, err := f.inbox.WorkspaceThread(context.Background(), slug)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := f.inbox.Entries(context.Background(), th.ID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if e.Kind == kind {
			out = append(out, e.Text)
		}
	}
	return out
}

// waitFor fails the test unless cond becomes true within waitTimeout.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// counter counts calls by item, safe for the steps' goroutines.
type counter struct {
	mu sync.Mutex
	n  map[int64]int
}

func (c *counter) add(n int64) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[int64]int{}
	}
	c.n[n]++
	return c.n[n]
}

func (c *counter) get(n int64) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[n]
}
