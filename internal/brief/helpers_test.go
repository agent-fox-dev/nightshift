package brief_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/brief"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/stats"
	"github.com/agent-fox-dev/nightshift/internal/stats/statstest"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

const clientToken = "client-token"

// zone is the daemon's time zone in these tests, two hours east of UTC.
var zone = time.FixedZone("", 2*3600)

// local is the time h:m on the day d of November 2026 in zone.
func local(d, h, m int) time.Time { return time.Date(2026, 11, d, h, m, 0, 0, zone) }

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

// fixture is the brief over a copy of the store template with the seed's
// item service, inbox and session records, the real outcome numbers, a
// recording notifier and the files outside a plan from a map, mounted on
// an API server. The workspaces demo (daily limit 50000000) and quiet
// (7000) are registered, listed out of order.
type fixture struct {
	*statstest.Seed
	st       *store.Store
	ws       registered
	stats    *stats.Service
	notifier *notifier
	brief    *brief.Service
	srv      *api.Server

	mu      sync.Mutex
	outside map[int64][]string
	waits   map[int64]string
	markers map[string][]int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st := storetest.Open(t)
	ws := registered{slugs: []string{"quiet", "demo"}, limits: map[string]int64{"demo": 50000000, "quiet": 7000}}
	f := &fixture{
		Seed: statstest.New(t, st, ws, local(27, 12, 0)), st: st, ws: ws,
		notifier: &notifier{}, outside: map[int64][]string{}, waits: map[int64]string{}, markers: map[string][]int64{},
	}
	// Registered in the daemon's order: the pause's marker before the
	// take-over's.
	for _, name := range []string{"paused", "taken over"} {
		f.Items.RegisterMarker(name, func(_ context.Context, it item.Item) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return slices.Contains(f.markers[name], it.Number)
		})
	}
	f.Items.RegisterWaits(func(_ context.Context, it item.Item) string {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.waits[it.Number]
	})
	if err := f.Inbox.RegisterKind(inbox.Kind{Name: "plan", Options: []inbox.Option{{Key: "yes", Does: "goes on"}}}); err != nil {
		t.Fatal(err)
	}
	f.stats = stats.New(stats.Config{Workspaces: ws, Items: f.Items, Inbox: f.Inbox, Sessions: f.Sessions, Clock: f.Clock.Now})
	f.brief = f.newBrief(f.Items)
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.brief.Mount(f.srv)
	return f
}

// newBrief is a brief service over the fixture's store reading items, as
// a daemon started again builds it.
func (f *fixture) newBrief(items brief.Items) *brief.Service {
	return brief.New(brief.Config{
		Store: f.st, Log: f.Log, Workspaces: f.ws, Items: items, Inbox: f.Inbox, Sessions: f.Sessions, Stats: f.stats,
		OutsidePlan: func(_ context.Context, n int64) ([]string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return slices.Clone(f.outside[n]), nil
		},
		Notifier: f.notifier, Clock: f.Clock.Now,
	})
}

// briefThread is the brief thread and its entries, read without marking
// it read.
func (f *fixture) briefThread(t *testing.T) (inbox.Thread, []inbox.Entry) {
	t.Helper()
	ctx := context.Background()
	th, err := f.Inbox.BriefThread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if th, err = f.Inbox.Thread(ctx, th.ID); err != nil {
		t.Fatal(err)
	}
	entries, err := f.Inbox.Entries(ctx, th.ID)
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
