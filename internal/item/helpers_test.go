package item_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

const clientToken = "client-token"

// t0 is the first time of the fixture's clock.
var t0 = time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)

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

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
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

// syncBuffer is the log the service writes to while the test reads it.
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

// change is what an OnChange hook was called with.
type change struct{ before, after item.Item }

// fixture is an item service and an inbox over a copy of the store
// template, with the workspaces demo and other registered, both mounted on
// one API server, and hooks that record every creation and transition.
type fixture struct {
	clock  *clock
	store  *store.Store
	log    *event.Log
	inbox  *inbox.Inbox
	items  *item.Service
	srv    *api.Server
	logged *syncBuffer

	mu      sync.Mutex
	created []item.Item
	changes []change
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return openFixture(t, storetest.Path(t), &clock{now: t0})
}

// openFixture is the fixture over the store file at path, closed when the
// test ends if the test has not closed it, so that a test can open one
// file twice as a restart does.
func openFixture(t *testing.T, path string, c *clock) *fixture {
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
	ws := registered{"demo", "other"}
	f := &fixture{clock: c, store: st, log: log, logged: &syncBuffer{}}
	f.inbox = inbox.New(st, log, c.Now, ws)
	f.items = item.New(st, f.inbox, log, ws, c.Now, f.logged)
	f.items.OnCreated(func(_ context.Context, it item.Item) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.created = append(f.created, it)
		return nil
	})
	f.items.OnChange(func(_ context.Context, before, after item.Item) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.changes = append(f.changes, change{before, after})
		return nil
	})
	if err := f.inbox.RegisterKind(inbox.Kind{Name: "test", Options: []inbox.Option{{Key: "yes", Does: "goes on"}}}); err != nil {
		t.Fatal(err)
	}
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.inbox.Mount(f.srv)
	f.items.Mount(f.srv)
	return f
}

// create creates a text item of the kind change_request in the workspace
// ws.
func (f *fixture) create(t *testing.T, ws, text string) item.Item {
	t.Helper()
	it, err := f.items.Create(context.Background(), item.NewItem{Workspace: ws, Text: text})
	if err != nil {
		t.Fatalf("Create(%s, %q): %v", ws, text, err)
	}
	return it
}

// walks are the allowed moves that take a new item to each state.
var walks = map[string][]string{
	"new":               nil,
	"planning":          {"planning"},
	"awaiting_approval": {"planning", "awaiting_approval"},
	"ready":             {"ready"},
	"implementing":      {"ready", "implementing"},
	"reviewing":         {"ready", "implementing", "reviewing"},
	"landing":           {"ready", "implementing", "reviewing", "landing"},
	"verifying":         {"ready", "implementing", "reviewing", "landing", "verifying"},
	"publishing":        {"ready", "implementing", "reviewing", "landing", "verifying", "publishing"},
	"done":              {"ready", "implementing", "reviewing", "landing", "verifying", "publishing", "done"},
	"abandoned":         {"abandoned"},
}

// states are the eleven states.
var states = []string{"new", "planning", "awaiting_approval", "ready", "implementing", "reviewing", "landing", "verifying", "publishing", "done", "abandoned"}

// walk moves the new item n to state through allowed transitions.
func (f *fixture) walk(t *testing.T, n int64, state string) {
	t.Helper()
	steps, ok := walks[state]
	if !ok {
		t.Fatalf("no walk to the state %q", state)
	}
	for _, to := range steps {
		if _, err := f.items.Transition(context.Background(), n, to, ""); err != nil {
			t.Fatalf("walking item %d to %s: Transition(%s): %v", n, state, to, err)
		}
	}
}

// in creates a text item in the workspace demo and walks it to state.
func (f *fixture) in(t *testing.T, state string) item.Item {
	t.Helper()
	it := f.create(t, "demo", "an item in "+state)
	f.walk(t, it.Number, state)
	return it
}

// get is the item n as the service reads it.
func (f *fixture) get(t *testing.T, n int64) item.Item {
	t.Helper()
	it, err := f.items.Get(context.Background(), n)
	if err != nil {
		t.Fatalf("Get(%d): %v", n, err)
	}
	return it
}

// open opens a decision of the kind test in the thread th.
func (f *fixture) open(t *testing.T, th int64, question string) inbox.Decision {
	t.Helper()
	d, err := f.inbox.Open(context.Background(), inbox.OpenRequest{Kind: "test", Thread: th, Question: question, Recommended: "yes",
		Evidence: []inbox.Evidence{{Label: "log", Text: "the last lines"}}})
	if err != nil {
		t.Fatalf("Open(%d, %q): %v", th, question, err)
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

// thread is the thread id.
func (f *fixture) thread(t *testing.T, id int64) inbox.Thread {
	t.Helper()
	th, err := f.inbox.Thread(context.Background(), id)
	if err != nil {
		t.Fatalf("Thread(%d): %v", id, err)
	}
	return th
}

// lastEvent is the newest event of the log.
func (f *fixture) lastEvent(t *testing.T) event.Event {
	t.Helper()
	events, err := f.log.After(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("the log holds no event")
	}
	return events[len(events)-1]
}

// stored is how many items, threads and events the store holds.
func (f *fixture) stored(t *testing.T) (items, threads int, events int64) {
	t.Helper()
	list, err := f.items.List(context.Background(), item.Filter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	page, err := f.inbox.Threads(context.Background(), inbox.Query{})
	if err != nil {
		t.Fatalf("Threads: %v", err)
	}
	return len(list), len(page.Threads), f.log.Newest()
}

// hooks is how many creations and transitions the recording hooks saw.
func (f *fixture) hooks() (created, changes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.created), len(f.changes)
}

// lastChange is the last transition the recording hook saw.
func (f *fixture) lastChange(t *testing.T) change {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.changes) == 0 {
		t.Fatal("the OnChange hook was not called")
	}
	return f.changes[len(f.changes)-1]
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

// itemObject is an item as the API answers it.
type itemObject struct {
	Number       int64          `json:"number"`
	Workspace    string         `json:"workspace"`
	Kind         string         `json:"kind"`
	Title        string         `json:"title"`
	State        string         `json:"state"`
	StateSince   time.Time      `json:"state_since"`
	CreatedAt    time.Time      `json:"created_at"`
	PlanApproval bool           `json:"plan_approval"`
	Source       map[string]any `json:"source"`
	Parent       *int64         `json:"parent"`
	Children     []int64        `json:"children"`
	Thread       string         `json:"thread"`
	WaitingOn    *struct {
		ID       int64  `json:"id"`
		Kind     string `json:"kind"`
		Question string `json:"question"`
	} `json:"waiting_on"`
	Markers []string `json:"markers"`
}

// itemMembers are the members of an item object.
var itemMembers = []string{"children", "created_at", "kind", "markers", "number", "parent", "plan_approval", "source",
	"state", "state_since", "thread", "title", "waiting_on", "workspace"}

// decodeItem reads an item object, failing the test unless it has exactly
// the members of one.
func decodeItem(t *testing.T, raw []byte) itemObject {
	t.Helper()
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		t.Fatalf("%s is not an object: %v", raw, err)
	}
	var names []string
	for name := range members {
		names = append(names, name)
	}
	slices.Sort(names)
	if !slices.Equal(names, itemMembers) {
		t.Errorf("an item has the members %v, want %v", names, itemMembers)
	}
	var obj itemObject
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("%s is not an item: %v", raw, err)
	}
	return obj
}

// threadID is the id of the thread at path.
func threadID(t *testing.T, path string) int64 {
	t.Helper()
	id, err := strconv.ParseInt(strings.TrimPrefix(path, "/api/v1/threads/"), 10, 64)
	if err != nil || !strings.HasPrefix(path, "/api/v1/threads/") {
		t.Fatalf("thread %q is not a thread's path", path)
	}
	return id
}

// itemPath is the path of the item n.
func itemPath(n int64) string { return "/api/v1/items/" + itoa(n) }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
