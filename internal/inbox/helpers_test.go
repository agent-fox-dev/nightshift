package inbox_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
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
	log   *event.Log
	inbox *inbox.Inbox
	srv   *api.Server
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st := storetest.Open(t)
	c := &clock{now: t0}
	log, err := event.Open(st, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{clock: c, log: log, inbox: inbox.New(st, log, c.Now, registered{"demo", "other"})}
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.inbox.Mount(f.srv)
	return f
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

func (f *fixture) do(method, path string) answer {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	var m map[string]any
	json.Unmarshal(rec.Body.Bytes(), &m)
	return answer{status: rec.Code, body: m, raw: rec.Body.String()}
}
