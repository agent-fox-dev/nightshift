package stats_test

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/stats"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/takeover"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

const clientToken = "client-token"

// now is the time the numbers are counted back from; ago(d) is d before.
var now = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) time.Time { return now.Add(-d) }

const day = 24 * time.Hour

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

// registered is a workspace source holding the slugs it lists, in the
// order given.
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

// fixture is the stats service over a copy of the store template with
// the real item service, inbox and session records, mounted on an API
// server, the clock at now once seeded.
type fixture struct {
	clock    *clock
	inbox    *inbox.Inbox
	items    *item.Service
	sessions *session.Service
	stats    *stats.Service
	srv      *api.Server
	// seq numbers the sessions recorded.
	seq int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st := storetest.Open(t)
	c := &clock{now: now}
	log, err := event.Open(st, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	// Listed out of order: the numbers come in order of slug.
	ws := registered{"empty", "demo"}
	f := &fixture{clock: c, inbox: inbox.New(st, log, c.Now, ws), sessions: session.NewService(session.Deps{Store: st})}
	f.items = item.New(st, f.inbox, log, ws, c.Now, io.Discard)
	if err := f.inbox.RegisterKind(inbox.Kind{Name: "test", Options: []inbox.Option{{Key: "yes", Does: "goes on"}}}); err != nil {
		t.Fatal(err)
	}
	f.stats = stats.New(stats.Config{Workspaces: ws, Items: f.items, Inbox: f.inbox, Sessions: f.sessions, Clock: c.Now})
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.stats.Mount(f.srv)
	return f
}

// walks are the allowed moves that take an item on to each state: to
// ready, verifying, publishing or abandoned from new or from
// awaiting_approval, where a revert leaves it, and to done from
// publishing.
var walks = map[string][]string{
	"ready":      {"ready"},
	"publishing": {"ready", "implementing", "reviewing", "landing", "verifying", "publishing"},
	"verifying":  {"ready", "implementing", "reviewing", "landing", "verifying"},
	"abandoned":  {"abandoned"},
	"done":       {"done"},
}

// walk moves item n to state through allowed transitions at the time
// when.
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

// decision opens a decision of the kind test in the thread of it at
// opened and answers it at answered.
func (f *fixture) decision(t *testing.T, it item.Item, opened, answered time.Time) {
	t.Helper()
	ctx := context.Background()
	f.clock.Set(opened)
	d, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: "test", Thread: it.Thread, Question: "Go on?", Recommended: "yes"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	f.clock.Set(answered)
	if _, err := f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: "yes"}); err != nil {
		t.Fatalf("Answer(%d): %v", d.ID, err)
	}
}

// entry appends an entry of kind to the thread of it at when.
func (f *fixture) entry(t *testing.T, it item.Item, kind, text string, when time.Time) {
	t.Helper()
	f.clock.Set(when)
	if _, err := f.inbox.Append(context.Background(), it.Thread, inbox.Entry{Kind: kind, Text: text}); err != nil {
		t.Fatalf("Append(%s): %v", kind, err)
	}
}

// sessionOf records a finished session of it: its role, outcome and
// tokens, started at start and ended an hour later.
func (f *fixture) sessionOf(t *testing.T, it item.Item, role, outcome string, tokens int64, start time.Time) {
	t.Helper()
	f.seq++
	err := f.sessions.RecordEnded(context.Background(), session.Record{
		ID: fmt.Sprintf("s-%d", f.seq), Item: it.Number, Workspace: it.Workspace, Role: role, Step: "implement",
		Outcome: outcome, Tokens: tokens, StartedAt: start, EndedAt: start.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("RecordEnded: %v", err)
	}
}

// seeded is the fixture with the workspace demo holding:
//
//   - item A, created 27 hours ago and done 23 hours ago, after a
//     planner (100 tokens), an implementer (1000) and a reviewer (200)
//     session and one decision answered after 2 hours, 25 hours ago;
//   - item B, created 3 days ago and done 2 days ago, after a failed
//     implementer session (50), an implementer (500), a reviewer (100), a
//     second implementer started after the first completed one ended
//     (300) and a reviewer (100); two decisions waiting 1 and 3 hours,
//     answered 60 and 50 hours ago; a revert 53 hours ago and a take-over
//     51 hours ago;
//   - item C, abandoned 3 days ago;
//   - item D, created 40 days and 2 hours ago, done 40 days ago after one
//     implementer session (9000);
//   - item E, ready;
//
// and the workspace empty with no item. The clock is at now.
func seeded(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	const (
		planner, implementer, reviewer = session.RolePlanner, session.RoleImplementer, session.RoleReviewer
		completed, failed              = session.Completed, session.Failed
	)

	d := f.create(t, "item D", ago(40*day+2*time.Hour))
	f.walk(t, d.Number, "publishing", ago(40*day+time.Hour))
	f.walk(t, d.Number, "done", ago(40*day))
	f.sessionOf(t, d, implementer, completed, 9000, ago(40*day+90*time.Minute))

	c := f.create(t, "item C", ago(73*time.Hour))
	f.walk(t, c.Number, "abandoned", ago(72*time.Hour))

	b := f.create(t, "item B", ago(72*time.Hour))
	f.walk(t, b.Number, "verifying", ago(72*time.Hour))
	f.sessionOf(t, b, implementer, failed, 50, ago(71*time.Hour))
	f.sessionOf(t, b, implementer, completed, 500, ago(69*time.Hour))
	f.sessionOf(t, b, reviewer, completed, 100, ago(67*time.Hour))
	// Started after the first completed implementer session ended, an
	// hour after its start: a rework.
	f.sessionOf(t, b, implementer, completed, 300, ago(65*time.Hour))
	f.sessionOf(t, b, reviewer, completed, 100, ago(63*time.Hour))
	f.decision(t, b, ago(61*time.Hour), ago(60*time.Hour))
	f.move(t, b.Number, "awaiting_approval", "health command failed", ago(53*time.Hour))
	f.entry(t, b, takeover.EntryTakenOver, "taken over at version 2", ago(51*time.Hour))
	f.decision(t, b, ago(53*time.Hour), ago(50*time.Hour))
	f.walk(t, b.Number, "publishing", ago(49*time.Hour))
	f.walk(t, b.Number, "done", ago(48*time.Hour))

	a := f.create(t, "item A", ago(27*time.Hour))
	f.decision(t, a, ago(27*time.Hour), ago(25*time.Hour))
	f.sessionOf(t, a, planner, completed, 100, ago(27*time.Hour))
	f.sessionOf(t, a, implementer, completed, 1000, ago(26*time.Hour))
	f.sessionOf(t, a, reviewer, completed, 200, ago(25*time.Hour))
	f.walk(t, a.Number, "publishing", ago(24*time.Hour))
	f.walk(t, a.Number, "done", ago(23*time.Hour))

	e := f.create(t, "item E", ago(10*time.Hour))
	f.walk(t, e.Number, "ready", ago(10*time.Hour))

	f.clock.Set(now)
	return f
}

func intOf(v int) *int            { return &v }
func numberOf(v float64) *float64 { return &v }
