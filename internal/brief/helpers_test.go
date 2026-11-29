package brief_test

import (
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/brief"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/stats"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

const clientToken = "client-token"

// zone is the daemon's time zone in these tests, two hours east of UTC.
var zone = time.FixedZone("", 2*3600)

// local is the time h:m on the day d of November 2026 in zone.
func local(d, h, m int) time.Time { return time.Date(2026, 11, d, h, m, 0, 0, zone) }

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

// registered is a workspace source holding the slugs it maps to their
// daily limits, listed in the order of slugs given.
type registered struct {
	slugs  []string
	limits map[string]int64
}

func (r registered) Get(_ context.Context, slug string) (workspace.Workspace, error) {
	if !slices.Contains(r.slugs, slug) {
		return workspace.Workspace{}, fmt.Errorf("workspace %s: %w", slug, workspace.ErrNotFound)
	}
	return workspace.Workspace{Slug: slug, DailyTokens: r.limits[slug]}, nil
}

func (r registered) List(context.Context) ([]workspace.Workspace, error) {
	out := make([]workspace.Workspace, len(r.slugs))
	for i, slug := range r.slugs {
		out[i] = workspace.Workspace{Slug: slug, DailyTokens: r.limits[slug]}
	}
	return out, nil
}

// notifier records the events it is told of.
type notifier struct {
	mu     sync.Mutex
	events []notify.Event
}

func (n *notifier) Notify(ev notify.Event) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.events = append(n.events, ev)
}

func (n *notifier) told() []notify.Event {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.events)
}

// fixture is the brief over a copy of the store template with the real
// item service, inbox, session records and outcome numbers, a recording
// notifier and the files outside a plan from a map, mounted on an API
// server. The workspaces demo (daily limit 50000000) and quiet (7000) are
// registered, listed out of order.
type fixture struct {
	st       *store.Store
	log      *event.Log
	clock    *clock
	ws       registered
	inbox    *inbox.Inbox
	items    *item.Service
	sessions *session.Service
	stats    *stats.Service
	notifier *notifier
	brief    *brief.Service
	srv      *api.Server

	mu      sync.Mutex
	outside map[int64][]string
	waits   map[int64]string
	markers map[string][]int64
	// seq numbers the sessions recorded.
	seq int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st := storetest.Open(t)
	c := &clock{now: local(27, 12, 0)}
	log, err := event.Open(st, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{
		st: st, log: log, clock: c,
		ws:       registered{slugs: []string{"quiet", "demo"}, limits: map[string]int64{"demo": 50000000, "quiet": 7000}},
		notifier: &notifier{}, outside: map[int64][]string{}, waits: map[int64]string{}, markers: map[string][]int64{},
	}
	f.inbox = inbox.New(st, log, c.Now, f.ws)
	f.items = item.New(st, f.inbox, log, f.ws, c.Now, io.Discard)
	// Registered in the daemon's order: the pause's marker before the
	// take-over's.
	for _, name := range []string{"paused", "taken over"} {
		f.items.RegisterMarker(name, func(_ context.Context, it item.Item) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return slices.Contains(f.markers[name], it.Number)
		})
	}
	f.items.RegisterWaits(func(_ context.Context, it item.Item) string {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.waits[it.Number]
	})
	for _, kind := range []string{"plan", "test"} {
		if err := f.inbox.RegisterKind(inbox.Kind{Name: kind, Options: []inbox.Option{{Key: "yes", Does: "goes on"}}}); err != nil {
			t.Fatal(err)
		}
	}
	f.sessions = session.NewService(session.Deps{Store: st})
	f.stats = stats.New(stats.Config{Workspaces: f.ws, Items: f.items, Inbox: f.inbox, Sessions: f.sessions, Clock: c.Now})
	f.brief = f.newBrief()
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.brief.Mount(f.srv)
	return f
}

// newBrief is a brief service over the fixture's store, as a daemon
// started again builds it.
func (f *fixture) newBrief() *brief.Service {
	return brief.New(brief.Config{
		Store: f.st, Log: f.log, Workspaces: f.ws, Items: f.items, Inbox: f.inbox, Sessions: f.sessions, Stats: f.stats,
		OutsidePlan: func(_ context.Context, n int64) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return slices.Clone(f.outside[n]), nil
		},
		Notifier: f.notifier, Clock: f.clock.Now,
	})
}

// walks are the allowed moves that take a new item on to each state.
var walks = map[string][]string{
	"awaiting_approval": {"planning", "awaiting_approval"},
	"ready":             {"ready"},
	"implementing":      {"ready", "implementing"},
	"verifying":         {"ready", "implementing", "reviewing", "landing", "verifying"},
	"done":              {"ready", "implementing", "reviewing", "landing", "verifying", "publishing", "done"},
	"abandoned":         {"abandoned"},
}

// create creates an item in the workspace demo at when.
func (f *fixture) create(t *testing.T, title string, when time.Time) item.Item {
	t.Helper()
	f.clock.Set(when)
	it, err := f.items.Create(context.Background(), item.NewItem{Workspace: "demo", Text: title})
	if err != nil {
		t.Fatalf("Create(%q): %v", title, err)
	}
	return it
}

// walk moves the new item n to state through allowed transitions at when.
func (f *fixture) walk(t *testing.T, n int64, state string, when time.Time) {
	t.Helper()
	f.clock.Set(when)
	for _, to := range walks[state] {
		if _, err := f.items.Transition(context.Background(), n, to, ""); err != nil {
			t.Fatalf("walking item %d to %s: Transition(%s): %v", n, state, to, err)
		}
	}
}

// move makes the one move of item n to state with the reason at when.
func (f *fixture) move(t *testing.T, n int64, to, reason string, when time.Time) {
	t.Helper()
	f.clock.Set(when)
	if _, err := f.items.Transition(context.Background(), n, to, reason); err != nil {
		t.Fatalf("Transition(%d, %s): %v", n, to, err)
	}
}

// open opens a decision of kind in thread at when.
func (f *fixture) open(t *testing.T, kind string, thread int64, question string, when time.Time) inbox.Decision {
	t.Helper()
	f.clock.Set(when)
	d, err := f.inbox.Open(context.Background(), inbox.OpenRequest{Kind: kind, Thread: thread, Question: question, Recommended: "yes"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return d
}

// answer answers the decision id at when.
func (f *fixture) answer(t *testing.T, id int64, when time.Time) {
	t.Helper()
	f.clock.Set(when)
	if _, err := f.inbox.Answer(context.Background(), id, inbox.Answer{Option: "yes"}); err != nil {
		t.Fatalf("Answer(%d): %v", id, err)
	}
}

// entry appends an entry of kind to thread at when.
func (f *fixture) entry(t *testing.T, thread int64, kind, text string, when time.Time) {
	t.Helper()
	f.clock.Set(when)
	if _, err := f.inbox.Append(context.Background(), thread, inbox.Entry{Kind: kind, Text: text}); err != nil {
		t.Fatalf("Append(%s): %v", kind, err)
	}
}

// sessionOf records a completed session of it of role with tokens that
// ended at end, an hour after it started.
func (f *fixture) sessionOf(t *testing.T, it item.Item, role string, tokens int64, end time.Time) {
	t.Helper()
	f.seq++
	err := f.sessions.RecordEnded(context.Background(), session.Record{
		ID: fmt.Sprintf("s-%d", f.seq), Item: it.Number, Workspace: it.Workspace, Role: role, Step: role,
		Outcome: session.Completed, Tokens: tokens, StartedAt: end.Add(-time.Hour), EndedAt: end,
	})
	if err != nil {
		t.Fatalf("RecordEnded: %v", err)
	}
}

// briefThread is the brief thread and its entries, read without marking
// it read.
func (f *fixture) briefThread(t *testing.T) (inbox.Thread, []inbox.Entry) {
	t.Helper()
	ctx := context.Background()
	th, err := f.inbox.BriefThread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if th, err = f.inbox.Thread(ctx, th.ID); err != nil {
		t.Fatal(err)
	}
	entries, err := f.inbox.Entries(ctx, th.ID)
	if err != nil {
		t.Fatal(err)
	}
	return th, entries
}

// get sends GET path as an authenticated client does and returns the
// status and the body.
func (f *fixture) get(t *testing.T, path string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}
