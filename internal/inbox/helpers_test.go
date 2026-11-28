package inbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

const clientToken = "client-token"

// t0 is the first time of the fixture's clock; at(n) is n minutes later.
var t0 = time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)

func at(n int) time.Time { return t0.Add(time.Duration(n) * time.Minute) }

// clock is a time the test moves by hand.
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

// fixture is an inbox over a copy of the store template, with the
// workspaces demo and other registered, mounted on an API server.
type fixture struct {
	clock *clock
	store *store.Store
	log   *event.Log
	inbox *inbox.Inbox
	srv   *api.Server
}

func newFixture(t *testing.T, settings ...inbox.Setting) *fixture {
	t.Helper()
	return openFixture(t, storetest.Path(t), &clock{now: t0}, settings...)
}

// openFixture is the fixture over the store file at path, closed when the
// test ends if the test has not closed it, so that a test can open one
// file twice as a restart does.
func openFixture(t *testing.T, path string, c *clock, settings ...inbox.Setting) *fixture {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log, err := event.Open(st, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{clock: c, store: st, log: log, inbox: inbox.New(st, log, c.Now, registered{"demo", "other"}, settings...)}
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.inbox.Mount(f.srv)
	return f
}

// declareTest declares the decision kind test: yes goes on, no sends it
// back and needs a comment.
func (f *fixture) declareTest(t *testing.T) {
	t.Helper()
	err := f.inbox.RegisterKind(inbox.Kind{Name: "test", Options: []inbox.Option{
		{Key: "yes", Does: "goes on"},
		{Key: "no", Does: "sends it back", CommentRequired: true},
	}})
	if err != nil {
		t.Fatalf("RegisterKind(test): %v", err)
	}
}

// open opens a decision of the kind test on the thread th at the clock's
// time, recommending yes.
func (f *fixture) open(t *testing.T, th int64, question string) inbox.Decision {
	t.Helper()
	d, err := f.inbox.Open(context.Background(), inbox.OpenRequest{Kind: "test", Thread: th, Question: question, Recommended: "yes"})
	if err != nil {
		t.Fatalf("Open(%d, %q): %v", th, question, err)
	}
	return d
}

// answer answers the decision id.
func (f *fixture) answer(t *testing.T, id int64, a inbox.Answer) inbox.Decision {
	t.Helper()
	d, err := f.inbox.Answer(context.Background(), id, a)
	if err != nil {
		t.Fatalf("Answer(%d, %+v): %v", id, a, err)
	}
	return d
}

// decision is the decision id as the inbox reads it.
func (f *fixture) decision(t *testing.T, id int64) inbox.Decision {
	t.Helper()
	d, err := f.inbox.Decision(context.Background(), id)
	if err != nil {
		t.Fatalf("Decision(%d): %v", id, err)
	}
	return d
}

// entries is the entries of the thread id.
func (f *fixture) entries(t *testing.T, id int64) []inbox.Entry {
	t.Helper()
	entries, err := f.inbox.Entries(context.Background(), id)
	if err != nil {
		t.Fatalf("Entries(%d): %v", id, err)
	}
	return entries
}

// lastEntry is the newest entry of the thread id.
func (f *fixture) lastEntry(t *testing.T, id int64) inbox.Entry {
	t.Helper()
	entries := f.entries(t, id)
	if len(entries) == 0 {
		t.Fatalf("thread %d has no entry", id)
	}
	return entries[len(entries)-1]
}

// entriesOf counts the entries of kind in the thread id.
func (f *fixture) entriesOf(t *testing.T, id int64, kind string) int {
	t.Helper()
	n := 0
	for _, e := range f.entries(t, id) {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

// lastEvent is the newest event of the log.
func (f *fixture) lastEvent(t *testing.T) event.Event {
	t.Helper()
	events := f.eventsAfter(t, 0)
	if len(events) == 0 {
		t.Fatal("the log holds no event")
	}
	return events[len(events)-1]
}

// pending is the inbox's count of answers not carried out.
func (f *fixture) pending(t *testing.T) int {
	t.Helper()
	n, err := f.inbox.Pending(context.Background())
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	return n
}

// run runs the inbox's loop until the test ends, and fails the test when
// the loop does not return within a second of its context's end.
func (f *fixture) run(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.inbox.Run(ctx)
	}()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("Run did not return within a second of its context's end")
		}
	}
	t.Cleanup(cancel)
	return stop
}

// eventually fails the test unless cond holds within 5 seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not within 5 seconds: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// errHub is the error of a recorder's failing calls.
var errHub = errors.New("hub unavailable")

// recorder is a handler that records the decisions it is called with and
// fails its first fails calls with errHub.
type recorder struct {
	fails  int
	called chan inbox.Decision
	mu     sync.Mutex
	seen   []inbox.Decision
}

func newRecorder(fails int) *recorder {
	return &recorder{fails: fails, called: make(chan inbox.Decision, 100)}
}

func (r *recorder) handle(_ context.Context, d inbox.Decision) error {
	r.mu.Lock()
	r.seen = append(r.seen, d)
	n := len(r.seen)
	r.mu.Unlock()
	r.called <- d
	if n <= r.fails {
		return errHub
	}
	return nil
}

// calls is the number of calls so far.
func (r *recorder) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.seen)
}

// wait returns the decision of the next call, failing the test unless it
// comes within 5 seconds.
func (r *recorder) wait(t *testing.T) inbox.Decision {
	t.Helper()
	select {
	case d := <-r.called:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("the handler was not called within 5 seconds")
		return inbox.Decision{}
	}
}

// itemThreads creates, in one transaction, an item thread for each item
// of items in the workspace ws(item) titled "item <n>", each at the
// clock's time when(item), and returns them in that order.
func (f *fixture) itemThreads(t *testing.T, items []int64, ws func(int64) string, when func(int64) time.Time) []inbox.Thread {
	t.Helper()
	var out []inbox.Thread
	err := f.log.Tx(context.Background(), func(tx *event.Tx) error {
		for _, n := range items {
			f.clock.Set(when(n))
			th, err := f.inbox.CreateItemThread(tx, ws(n), n, fmt.Sprintf("item %d", n))
			if err != nil {
				return err
			}
			out = append(out, th)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("creating item threads: %v", err)
	}
	return out
}

// itemThread creates the thread of item n in the workspace demo.
func (f *fixture) itemThread(t *testing.T, n int64) inbox.Thread {
	t.Helper()
	return f.itemThreads(t, []int64{n}, func(int64) string { return "demo" }, func(int64) time.Time { return f.clock.Now() })[0]
}

// appendAt appends an entry to the thread id at the time when.
func (f *fixture) appendAt(t *testing.T, id int64, when time.Time, e inbox.Entry) inbox.Entry {
	t.Helper()
	f.clock.Set(when)
	got, err := f.inbox.Append(context.Background(), id, e)
	if err != nil {
		t.Fatalf("Append(%d, %+v): %v", id, e, err)
	}
	return got
}

// eventsAfter is the events of the log after seq.
func (f *fixture) eventsAfter(t *testing.T, seq int64) []event.Event {
	t.Helper()
	events, err := f.log.After(context.Background(), seq)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

// answer is the API's answer: its status and its JSON body.
type answer struct {
	status int
	body   map[string]any
	raw    string
}

func (f *fixture) do(method, path string) answer { return f.send(method, path, "") }

// send is do with body as the request's body.
func (f *fixture) send(method, path, body string) answer {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	var m map[string]any
	json.Unmarshal(rec.Body.Bytes(), &m)
	return answer{status: rec.Code, body: m, raw: rec.Body.String()}
}

// notified is a notifier that records the events it is told, calling
// during, when set, as each one comes.
type notified struct {
	during func(notify.Event)
	mu     sync.Mutex
	events []notify.Event
}

func (n *notified) Notify(ev notify.Event) {
	if n.during != nil {
		n.during(ev)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, ev)
}

// all is the events told so far.
func (n *notified) all() []notify.Event {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]notify.Event(nil), n.events...)
}
