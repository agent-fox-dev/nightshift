package takeover_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/review"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/takeover"
)

const clientToken = "client-token"

// t0 is the time of the fixture's clock when it starts.
var t0 = time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)

// clock is a time the test moves on.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) time() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// kinds are the decision kinds that offer the take-over, with the options
// their packages declare them with, and the kinds test and approval,
// which stand for kinds that offer no take-over.
var kinds = []inbox.Kind{
	{Name: sched.KindSessionFailed, Options: []inbox.Option{{Key: "retry", Does: "start the step again"},
		{Key: "abandon", Does: "end the item without landing"}}},
	{Name: sched.KindSessionLimit, Options: []inbox.Option{{Key: "continue", Does: "allow the item as many sessions again"},
		{Key: "abandon", Does: "end the item without landing"}}},
	{Name: review.KindDisagreement, Options: []inbox.Option{
		{Key: "side_with_reviewer", Does: "gives the implementer one more session with the findings as binding"},
		{Key: "side_with_implementer", Does: "passes the review on your word"},
		{Key: "abandon", Does: "ends the item without landing"}}},
	{Name: impl.KindBlocked, Options: []inbox.Option{{Key: "revise", Does: "starts the implementer with your comment", CommentRequired: true},
		{Key: "abandon", Does: "ends the item without landing"}}},
	{Name: land.KindConflict, Options: []inbox.Option{{Key: "retry", Does: "start the implementer on the conflict once more"},
		{Key: "abandon", Does: "end the item without landing"}}},
	{Name: "test", Options: []inbox.Option{{Key: "yes", Does: "goes on"}}},
	{Name: land.KindApproval, Options: []inbox.Option{{Key: "approve", Does: "approves the version"},
		{Key: "abandon", Does: "ends the item without landing"}}},
}

// waitTimeout bounds how long a test waits for the scheduler's goroutines.
const waitTimeout = 5 * time.Second

// changes answers package 05's record of an item, its fork demo--i<N>,
// or the error the test sets for it.
type changes struct {
	mu   sync.Mutex
	errs map[int64]error
	none map[int64]bool
}

func (c *changes) Get(_ context.Context, n int64) (change.Record, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.errs[n]; err != nil {
		return change.Record{}, err
	}
	rec := change.Record{Item: n, Workspace: "demo", Fork: fmt.Sprintf("demo--i%d", n),
		GitURL: fmt.Sprintf("https://hub.example/git/acme/demo--i%d.git", n), Branch: fmt.Sprintf("item-%d", n), Change: 4}
	if c.none[n] {
		rec.Change = 0
	}
	return rec, nil
}

// fail makes Get of the item n answer err.
func (c *changes) fail(n int64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.errs == nil {
		c.errs = map[int64]error{}
	}
	c.errs[n] = err
}

// noChange makes Get of the item n answer a record with no change.
func (c *changes) noChange(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.none == nil {
		c.none = map[int64]bool{}
	}
	c.none[n] = true
}

// versions answers package 06's current version with number, or err,
// and counts its calls. Once hang is set, a read signals entered and
// answers only when its context or release ends, as a hub that does not
// answer does.
type versions struct {
	mu      sync.Mutex
	number  int
	err     error
	calls   int
	hang    bool
	entered chan struct{}
	release chan struct{}
}

func (v *versions) Version(ctx context.Context, n int64) (impl.Version, error) {
	v.mu.Lock()
	v.calls++
	if v.hang {
		entered, release := v.entered, v.release
		v.mu.Unlock()
		entered <- struct{}{}
		select {
		case <-ctx.Done():
			return impl.Version{}, ctx.Err()
		case <-release:
			return impl.Version{}, errors.New("released by the test")
		}
	}
	defer v.mu.Unlock()
	if v.err != nil {
		return impl.Version{}, v.err
	}
	return impl.Version{Workspace: "demo", Change: 4, Number: v.number}, nil
}

// hangs makes every later read hang, and the test's end release them.
func (v *versions) hangs(t *testing.T) (entered <-chan struct{}) {
	t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.hang, v.entered, v.release = true, make(chan struct{}, 8), make(chan struct{})
	t.Cleanup(func() { close(v.release) })
	return v.entered
}

func (v *versions) set(number int, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.number, v.err = number, err
}

func (v *versions) count() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls
}

// hubState is a hub the test makes unavailable.
type hubState struct{ down atomic.Bool }

func (h *hubState) Available(hub.Credential) bool { return !h.down.Load() }

// holder records the items held, and holds them with next when it is
// set, else writes what the hold is for in a transaction of log; before, when set, is called once, at the next hold, before
// anything else.
type holder struct {
	mu     sync.Mutex
	held   []int64
	next   takeover.Holder
	fails  error
	before func()
	log    *event.Log
}

func (h *holder) HoldItem(ctx context.Context, n int64, with func(tx *event.Tx) error) error {
	h.mu.Lock()
	h.held = append(h.held, n)
	next, fails, before := h.next, h.fails, h.before
	h.before = nil
	h.mu.Unlock()
	if before != nil {
		before()
	}
	if fails != nil {
		return fails
	}
	if next != nil {
		return next.HoldItem(ctx, n, with)
	}
	if with != nil {
		return h.log.Tx(ctx, with)
	}
	return nil
}

func (h *holder) calls() []int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.held)
}

// lander keeps the landing conditions registered with it.
type lander struct {
	mu         sync.Mutex
	conditions map[string]func(context.Context, int64) bool
}

func (l *lander) AddCondition(name string, fn func(context.Context, int64) bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conditions == nil {
		l.conditions = map[string]func(context.Context, int64) bool{}
	}
	l.conditions[name] = fn
	return nil
}

func (l *lander) condition(t *testing.T, name string) func(context.Context, int64) bool {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	fn := l.conditions[name]
	if fn == nil {
		t.Fatalf("no landing condition %q is registered", name)
	}
	return fn
}

// runner completes each session at once and records its item.
type runner struct {
	mu    sync.Mutex
	items []int64
}

func (r *runner) Run(_ context.Context, spec session.Spec) (session.RunResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, spec.Item)
	return session.RunResult{Outcome: session.Completed}, nil
}

func (r *runner) started(n int64) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	count := 0
	for _, m := range r.items {
		if m == n {
			count++
		}
	}
	return count
}

// counter counts a step's calls by item.
type counter struct {
	mu sync.Mutex
	n  map[int64]int
}

func (c *counter) add(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[int64]int{}
	}
	c.n[n]++
}

func (c *counter) get(n int64) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[n]
}

// fixture is a take-over service over a copy of the store template, with
// a real item service and inbox over the workspace demo, on which the
// kinds are declared, an injected clock and stubs of the change source,
// the version source, the hub, the holder and the lander, mounted on an
// API server with the item and inbox routes.
// With a scheduler, a real one over a fake session runner holds the
// items, its passes run every few milliseconds, its routes are mounted,
// the service's GiveBack is called at each resume, its step for
// implementing counts its calls and asks for a session, and its steps of
// the other states before verifying count their calls.
type fixture struct {
	path      string
	scheduled bool
	clock     *clock
	store     *store.Store
	log       *event.Log
	inbox     *inbox.Inbox
	items     *item.Service
	srv       *api.Server
	svc       *takeover.Service
	changes   *changes
	versions  *versions
	hub       *hubState
	holder    *holder
	lander    *lander
	sched     *sched.Scheduler
	runner    *runner
	steps     *counter
	logs      *logs
	stop      func()
}

// logs is what the service writes to its log.
type logs struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func newFixture(t *testing.T, scheduled bool) *fixture {
	t.Helper()
	f := &fixture{path: storetest.Path(t), scheduled: scheduled, clock: &clock{now: t0}, changes: &changes{}, versions: &versions{number: 3},
		hub: &hubState{}, runner: &runner{}, steps: &counter{}, logs: &logs{}}
	f.open(t)
	return f
}

// open opens the fixture's store file and builds the services over it,
// as a start of the daemon does.
func (f *fixture) open(t *testing.T) {
	t.Helper()
	st, err := store.Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log, err := event.Open(st, f.clock.time)
	if err != nil {
		t.Fatal(err)
	}
	ws := impltest.Registered{"demo"}
	f.store, f.log = st, log
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.inbox = inbox.New(st, log, f.clock.time, ws)
	f.inbox.Mount(f.srv)
	f.items = item.New(st, f.inbox, log, ws, f.clock.time, io.Discard)
	f.items.Mount(f.srv)
	f.holder, f.lander = &holder{log: log}, &lander{}
	if f.scheduled {
		f.sched, err = sched.New(sched.Config{Log: log, Store: st, Items: f.items, Inbox: f.inbox, Runner: f.runner,
			Workspaces: ws, MaxParallel: 3, Interval: 2 * time.Millisecond, Clock: f.clock.time, Logger: io.Discard})
		if err != nil {
			t.Fatal(err)
		}
		f.sched.RegisterWith(f.items)
		f.sched.RegisterStep(item.StateImplementing, func(ctx context.Context, it item.Item) error {
			f.steps.add(it.Number)
			_, err := f.sched.RunSession(ctx, sched.Request{Spec: session.Spec{Item: it.Number, Role: session.RoleImplementer, Step: "implement"}})
			return err
		})
		for _, state := range []string{item.StatePlanning, item.StateAwaitingApproval, item.StateReady, item.StateReviewing, item.StateLanding} {
			f.sched.RegisterStep(state, func(_ context.Context, it item.Item) error {
				f.steps.add(it.Number)
				return nil
			})
		}
		f.sched.Mount(f.srv)
		f.holder.next = f.sched
	}
	for _, k := range kinds {
		// The scheduler declares its own kinds.
		if _, ok := f.inbox.Kind(k.Name); ok {
			continue
		}
		if err := f.inbox.RegisterKind(k); err != nil {
			t.Fatal(err)
		}
	}
	f.svc = takeover.New(takeover.Config{Store: st, Log: log, Items: f.items, Inbox: f.inbox, Changes: f.changes,
		Versions: f.versions, Hub: f.hub, Holder: f.holder, Clock: f.clock.time, Logger: f.logs, GiveBackTimeout: 50 * time.Millisecond})
	f.svc.RegisterMarker()
	if err := f.svc.RegisterCondition(f.lander); err != nil {
		t.Fatal(err)
	}
	f.svc.Mount(f.srv)
	if f.scheduled {
		f.sched.OnResume(f.svc.GiveBack)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.sched.Run(ctx)
		}()
		f.stop = func() {
			cancel()
			<-done
		}
		t.Cleanup(f.stop)
	}
}

// reopen stops the scheduler, closes the store and opens it again with
// new services, as a restart of the daemon does.
func (f *fixture) reopen(t *testing.T) {
	t.Helper()
	if f.stop != nil {
		f.stop()
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open(t)
}

// walks are the allowed moves that take a new item to each state.
var walks = map[string][]string{
	item.StateNew:              nil,
	item.StatePlanning:         {item.StatePlanning},
	item.StateAwaitingApproval: {item.StatePlanning, item.StateAwaitingApproval},
	item.StateReady:            {item.StateReady},
	item.StateImplementing:     {item.StateReady, item.StateImplementing},
	item.StateReviewing:        {item.StateReady, item.StateImplementing, item.StateReviewing},
	item.StateLanding:          {item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding},
	item.StateVerifying: {item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding,
		item.StateVerifying},
	item.StatePublishing: {item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding,
		item.StateVerifying, item.StatePublishing},
	item.StateDone: {item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding,
		item.StateVerifying, item.StatePublishing, item.StateDone},
	item.StateAbandoned: {item.StateAbandoned},
}

// in creates a text item in the workspace demo and walks it to state.
func (f *fixture) in(t *testing.T, state string) item.Item {
	t.Helper()
	ctx := context.Background()
	it, err := f.items.Create(ctx, item.NewItem{Workspace: "demo", Text: "an item in " + state})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	steps, ok := walks[state]
	if !ok {
		t.Fatalf("no walk to the state %q", state)
	}
	for _, to := range steps {
		if it, err = f.items.Transition(ctx, it.Number, to, ""); err != nil {
			t.Fatalf("walking item %d to %s: Transition(%s): %v", it.Number, state, to, err)
		}
	}
	return it
}

// get is the item n.
func (f *fixture) get(t *testing.T, n int64) item.Item {
	t.Helper()
	it, err := f.items.Get(context.Background(), n)
	if err != nil {
		t.Fatalf("Get(%d): %v", n, err)
	}
	return it
}

// openKind opens a decision of the kind kind on the thread th, with the
// kind's first option recommended.
func (f *fixture) openKind(t *testing.T, th int64, kind string) inbox.Decision {
	t.Helper()
	k, ok := f.inbox.Kind(kind)
	if !ok {
		t.Fatalf("the decision kind %s is not declared", kind)
	}
	d, err := f.inbox.Open(context.Background(), inbox.OpenRequest{Kind: kind, Thread: th, Question: "go on?", Recommended: k.Options[0].Key})
	if err != nil {
		t.Fatalf("Open(%s): %v", kind, err)
	}
	return d
}

// decision is the decision id as it is now.
func (f *fixture) decision(t *testing.T, id int64) inbox.Decision {
	t.Helper()
	d, err := f.inbox.Decision(context.Background(), id)
	if err != nil {
		t.Fatalf("Decision(%d): %v", id, err)
	}
	return d
}

// entries is the entries of the thread th.
func (f *fixture) entries(t *testing.T, th int64) []inbox.Entry {
	t.Helper()
	entries, err := f.inbox.Entries(context.Background(), th)
	if err != nil {
		t.Fatalf("Entries(%d): %v", th, err)
	}
	return entries
}

// read marks the thread th read.
func (f *fixture) read(t *testing.T, th int64) {
	t.Helper()
	if _, err := f.inbox.MarkRead(context.Background(), th); err != nil {
		t.Fatalf("MarkRead(%d): %v", th, err)
	}
}

// unread is whether the thread th is marked unread.
func (f *fixture) unread(t *testing.T, th int64) bool {
	t.Helper()
	thread, err := f.inbox.Thread(context.Background(), th)
	if err != nil {
		t.Fatalf("Thread(%d): %v", th, err)
	}
	return thread.Unread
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

// takeOvers is how many take-overs the store holds.
func (f *fixture) takeOvers(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.store.DB().QueryRow(`SELECT count(*) FROM takeovers`).Scan(&n); err != nil {
		t.Fatalf("counting the take-overs: %v", err)
	}
	return n
}

// answer is the API's answer: its status and its JSON body.
type answer struct {
	status int
	body   map[string]any
	raw    string
}

// send sends method path as an authenticated client does, with body as
// its JSON body when there is one.
func (f *fixture) send(t *testing.T, method, path string, body ...any) answer {
	t.Helper()
	var r io.Reader
	if len(body) > 0 {
		raw, err := json.Marshal(body[0])
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	a := answer{status: rec.Code, raw: rec.Body.String()}
	if strings.TrimSpace(a.raw) != "" {
		if err := json.Unmarshal(rec.Body.Bytes(), &a.body); err != nil {
			t.Fatalf("%s %s answered %d with %q, not a JSON object", method, path, rec.Code, a.raw)
		}
	}
	return a
}

// markers is the markers of an item object as the API answers it.
func markers(obj any) []string {
	m, _ := obj.(map[string]any)
	var out []string
	list, _ := m["markers"].([]any)
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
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
