package forge_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/forge"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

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

// fixture is a writer over a copy of the store template with the real
// item service and inbox, the fake hub holding the workspace demo with the
// issues 7, 8 and 9, and the item's change and landed commit from maps.
type fixture struct {
	st     *store.Store
	log    *event.Log
	clock  *clock
	inbox  *inbox.Inbox
	items  *item.Service
	hub    *hubtest.Hub
	client *hub.Client
	worker string
	w      *forge.Service

	mu      sync.Mutex
	changes map[int64]int64
	landed  map[int64]string
}

// newFixture is the fixture, with the writer's hook registered on the
// item service when hooked.
func newFixture(t *testing.T, hooked bool) *fixture {
	t.Helper()
	st := storetest.Open(t)
	c := &clock{now: time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)}
	log, err := event.Open(st, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	for _, n := range []int64{7, 8, 9} {
		h.AddIssue("demo", hubtest.Issue{Number: n, Title: fmt.Sprintf("Issue %d", n)})
	}
	f := &fixture{st: st, log: log, clock: c, hub: h, client: hub.New(h.URL(), worker, approver), worker: worker,
		changes: map[int64]int64{}, landed: map[int64]string{}}
	ws := impltest.Registered{"demo"}
	f.inbox = inbox.New(st, log, c.Now, ws)
	tree := t.TempDir()
	for path, content := range impltest.Tree(t, impltest.Package{ID: "03", Name: "greeting"}) {
		file := filepath.Join(tree, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.items = item.New(st, f.inbox, log, ws, c.Now, io.Discard, item.WithHub(f.client),
		item.WithCheckout(func(context.Context, string) (string, error) { return tree, nil }))
	f.w = f.newWriter()
	if hooked {
		f.w.RegisterWith(f.items)
	}
	return f
}

// newWriter is a writer over the fixture's store, as a daemon started
// again builds it.
func (f *fixture) newWriter() *forge.Service {
	return forge.New(forge.Config{
		Store: f.st, Log: f.log, Items: f.items, Inbox: f.inbox, Hub: f.client,
		Change: func(_ context.Context, n int64) (change.Record, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			number, ok := f.changes[n]
			if !ok {
				return change.Record{}, fmt.Errorf("item %d: %w", n, change.ErrNotFound)
			}
			return change.Record{Item: n, Workspace: "demo", Fork: fmt.Sprintf("demo--i%d", n), Change: number}, nil
		},
		Landing: func(_ context.Context, n int64) (land.Record, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return land.Record{Item: n, LandedSHA: f.landed[n]}, nil
		},
		Endpoint: f.hub.URL(), Clock: f.clock.Now,
	})
}

// setChange makes the change lookup answer number for the item n.
func (f *fixture) setChange(n, number int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.changes[n] = number
}

// setLanded makes the landing lookup answer the commit sha for the item n.
func (f *fixture) setLanded(n int64, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.landed[n] = sha
}

// issueItem imports the issue number of demo as an item.
func (f *fixture) issueItem(t *testing.T, number int64) item.Item {
	t.Helper()
	it, err := f.items.ImportIssue(context.Background(), item.IssueImport{Workspace: "demo", Issue: number})
	if err != nil {
		t.Fatalf("ImportIssue(%d): %v", number, err)
	}
	return it
}

// textItem creates an item of demo from a text.
func (f *fixture) textItem(t *testing.T) item.Item {
	t.Helper()
	it, err := f.items.Create(context.Background(), item.NewItem{Workspace: "demo", Text: "Greet the person"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return it
}

// specItem imports the package 03 of demo's tree as an item.
func (f *fixture) specItem(t *testing.T) item.Item {
	t.Helper()
	it, err := f.items.ImportSpec(context.Background(), "demo", "03")
	if err != nil {
		t.Fatalf("ImportSpec: %v", err)
	}
	return it
}

// move moves the item n through the states in order, a second apart.
func (f *fixture) move(t *testing.T, n int64, states ...string) {
	t.Helper()
	for _, to := range states {
		f.clock.Add(time.Second)
		if _, err := f.items.Transition(context.Background(), n, to, ""); err != nil {
			t.Fatalf("Transition(%d, %s): %v", n, to, err)
		}
	}
}

// pass runs a pass of the writer w.
func (f *fixture) pass(t *testing.T, w *forge.Service) {
	t.Helper()
	if err := w.Pass(context.Background()); err != nil {
		t.Fatalf("Pass: %v", err)
	}
}

// issueRequests are the requests the hub saw under the issues of demo.
func (f *fixture) issueRequests() []hubtest.Request {
	var out []hubtest.Request
	for _, r := range f.hub.Requests() {
		if strings.Contains(r.Path, "/issues/") {
			out = append(out, r)
		}
	}
	return out
}

// commentsSent is the comment requests the hub saw for the issue number.
func (f *fixture) commentsSent(number int64) []hubtest.Request {
	return f.hub.Sent("POST", fmt.Sprintf("/api/v1/workspaces/demo/issues/%d/comments", number))
}

// state is the state of the issue number as the hub holds it.
func (f *fixture) state(t *testing.T, number int64) string {
	t.Helper()
	is, ok := f.hub.Issue("demo", number)
	if !ok {
		t.Fatalf("the hub holds no issue %d", number)
	}
	return is.State
}

// thread is the item's thread and its entries, read without marking it
// read.
func (f *fixture) thread(t *testing.T, it item.Item) (inbox.Thread, []inbox.Entry) {
	t.Helper()
	ctx := context.Background()
	th, err := f.inbox.Thread(ctx, it.Thread)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := f.inbox.Entries(ctx, it.Thread)
	if err != nil {
		t.Fatal(err)
	}
	return th, entries
}

// entriesOf is the entries of kind among entries.
func entriesOf(entries []inbox.Entry, kind string) []inbox.Entry {
	var out []inbox.Entry
	for _, e := range entries {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}
