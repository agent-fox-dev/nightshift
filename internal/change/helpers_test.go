package change_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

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

// fixture is a change service over a copy of the store template, with a
// real item service and inbox, against a fake hub that holds the workspace
// demo. The items 1 to 9 of demo exist, none with a fork, and the
// service's abandon hook is registered with the item service.
type fixture struct {
	hub    *hubtest.Hub
	repo   *hubtest.Repository
	worker string
	client *hub.Client
	inbox  *inbox.Inbox
	items  *item.Service
	svc    *change.Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := &fixture{hub: h, worker: worker, client: hub.New(h.URL(), worker, approver)}
	f.repo = h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	st := storetest.Open(t)
	log, err := event.Open(st, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	ws := registered{"demo"}
	f.inbox = inbox.New(st, log, time.Now, ws)
	f.items = item.New(st, f.inbox, log, ws, time.Now, io.Discard)
	f.svc = change.New(st, log, f.client, f.items, f.inbox)
	f.svc.RegisterWith(f.items)
	for n := int64(1); n <= 9; n++ {
		it, err := f.items.Create(context.Background(), item.NewItem{Workspace: "demo", Text: titleOf(n)})
		if err != nil || it.Number != n {
			t.Fatalf("creating item %d: %+v, %v", n, it, err)
		}
	}
	return f
}

// titleOf is the title of the fixture's item n.
func titleOf(n int64) string { return fmt.Sprintf("Sort the list of item %d", n) }

// forkURL is the git URL the fake hub serves the fork slug at.
func (f *fixture) forkURL(slug string) string { return f.hub.URL() + "/git/acme/" + slug + ".git" }

// fork ensures the fork of item n.
func (f *fixture) fork(t *testing.T, n int64) change.Record {
	t.Helper()
	rec, err := f.svc.EnsureFork(context.Background(), n)
	if err != nil {
		t.Fatalf("EnsureFork(%d): %v", n, err)
	}
	return rec
}

// push commits to the item's branch on its fork, as a session's push
// does, and returns the commit.
func (f *fixture) push(t *testing.T, rec change.Record) string {
	t.Helper()
	repo := f.hub.Repository("acme", rec.Fork)
	if repo == nil {
		t.Fatalf("the hub holds no repository of %s", rec.Fork)
	}
	return repo.AddCommitTo(t, rec.Branch, map[string]string{"plan.md": "a plan\n"}, "Plan the item")
}

// draft ensures the fork of item n, pushes to its branch and opens its
// draft change.
func (f *fixture) draft(t *testing.T, n int64) change.Record {
	t.Helper()
	f.push(t, f.fork(t, n))
	rec, err := f.svc.OpenDraft(context.Background(), n, "Sort the list", "Because it is unsorted", "")
	if err != nil {
		t.Fatalf("OpenDraft(%d): %v", n, err)
	}
	return rec
}

// entries is the entries of item n's thread.
func (f *fixture) entries(t *testing.T, n int64) []inbox.Entry {
	t.Helper()
	it, err := f.items.Get(context.Background(), n)
	if err != nil {
		t.Fatalf("Get(%d): %v", n, err)
	}
	entries, err := f.inbox.Entries(context.Background(), it.Thread)
	if err != nil {
		t.Fatalf("Entries of item %d: %v", n, err)
	}
	return entries
}

// lastEntry is the kind and the text of the newest entry of item n's
// thread.
func (f *fixture) lastEntry(t *testing.T, n int64) (kind, text string) {
	t.Helper()
	entries := f.entries(t, n)
	if len(entries) == 0 {
		t.Fatalf("the thread of item %d has no entry", n)
	}
	e := entries[len(entries)-1]
	return e.Kind, e.Text
}

// unread reports whether item n's thread is unread.
func (f *fixture) unread(t *testing.T, n int64) bool {
	t.Helper()
	it, err := f.items.Get(context.Background(), n)
	if err != nil {
		t.Fatalf("Get(%d): %v", n, err)
	}
	th, err := f.inbox.Thread(context.Background(), it.Thread)
	if err != nil {
		t.Fatalf("Thread of item %d: %v", n, err)
	}
	return th.Unread
}

// sent is the requests the hub saw with method whose path ends in suffix.
func (f *fixture) sent(method, suffix string) []hubtest.Request {
	var out []hubtest.Request
	for _, r := range f.hub.Requests() {
		if r.Method == method && strings.HasSuffix(r.Path, suffix) {
			out = append(out, r)
		}
	}
	return out
}

// body is a request's JSON body.
func body(t *testing.T, r hubtest.Request) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(r.Body), &out); err != nil {
		t.Fatalf("the body %q of %s %s is not a JSON object: %v", r.Body, r.Method, r.Path, err)
	}
	return out
}

// loseHub makes the client's monitor mark the hub unreachable, as a
// request that got no answer does, and brings the hub back, so that a
// request sent all the same would be logged.
func (f *fixture) loseHub(t *testing.T) {
	t.Helper()
	f.hub.Stop()
	if err := f.client.Ready(context.Background()); err == nil {
		t.Fatal("Ready of a stopped hub returned nil")
	}
	f.hub.Start(t)
	if f.client.Available(hub.Worker) {
		t.Fatal("the hub is available to the worker token after a request without an answer")
	}
}
