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

// fakeSession is one call of the fake runner's Run.
type fakeSession struct {
	spec session.Spec
	ctx  context.Context
	end  chan session.RunResult
}

// fakeRunner runs sessions as the test says: a scripted result is
// returned at once, in order; once the script is used up a session runs
// until the test ends it or its context ends.
type fakeRunner struct {
	mu         sync.Mutex
	script     []session.RunResult
	sessions   []*fakeSession
	running    int
	maxRunning int
}

func (r *fakeRunner) Run(ctx context.Context, spec session.Spec) (session.RunResult, error) {
	r.mu.Lock()
	s := &fakeSession{spec: spec, ctx: ctx, end: make(chan session.RunResult, 1)}
	r.sessions = append(r.sessions, s)
	r.running++
	r.maxRunning = max(r.maxRunning, r.running)
	var scripted *session.RunResult
	if len(r.script) > 0 {
		scripted = &r.script[0]
		r.script = r.script[1:]
	}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.running--
		r.mu.Unlock()
	}()
	if scripted != nil {
		return *scripted, nil
	}
	select {
	case res := <-s.end:
		return res, nil
	case <-ctx.Done():
		return session.RunResult{Outcome: session.Interrupted, Reason: "interrupted"}, nil
	}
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

// fixture is a scheduler over a fake runner and a hub stub, with a real
// item service and inbox over a copy of the store template, the workspace
// demo registered and the inbox's routes mounted.
type fixture struct {
	clock  *clock
	log    *event.Log
	inbox  *inbox.Inbox
	items  *item.Service
	srv    *api.Server
	runner *fakeRunner
	hub    *hubStub
	logged *syncBuffer
	sched  *sched.Scheduler
}

func newFixture(t *testing.T, maxParallel int) *fixture {
	t.Helper()
	st := storetest.Open(t)
	c := &clock{now: t0}
	log, err := event.Open(st, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	ws := registered{"demo"}
	f := &fixture{clock: c, log: log, runner: &fakeRunner{}, hub: &hubStub{}, logged: &syncBuffer{}}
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
	f.sched, err = sched.New(sched.Config{
		Log: log, Items: f.items, Inbox: f.inbox, Runner: f.runner, Hub: f.hub,
		MaxParallel: maxParallel, Clock: c.Now, Logger: f.logged,
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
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
	it, err := f.items.Create(context.Background(), item.NewItem{Workspace: "demo", Text: "an item in " + state})
	if err != nil {
		t.Fatal(err)
	}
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
