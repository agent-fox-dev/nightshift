package stats_test

import (
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/stats"
	"github.com/agent-fox-dev/nightshift/internal/stats/statstest"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/takeover"
)

const clientToken = "client-token"

// now is the time the numbers are counted back from; ago(d) is d before.
var now = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) time.Time { return now.Add(-d) }

const day = 24 * time.Hour

// fixture is the stats service over a copy of the store template with
// the seed's item service, inbox and session records, mounted on an API
// server, the clock at now once seeded.
type fixture struct {
	*statstest.Seed
	stats *stats.Service
	srv   *api.Server
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	// Listed out of order: the numbers come in order of slug.
	ws := impltest.Registered{"empty", "demo"}
	f := &fixture{Seed: statstest.New(t, storetest.Open(t), ws, now)}
	f.stats = stats.New(stats.Config{Workspaces: ws, Items: f.Items, Inbox: f.Inbox, Sessions: f.Sessions, Clock: f.Clock.Now})
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.stats.Mount(f.srv)
	return f
}

// decision opens a decision of the kind test in the thread of it at
// opened and answers it at answered.
func (f *fixture) decision(t *testing.T, it item.Item, opened, answered time.Time) {
	t.Helper()
	d := f.Open(t, "test", it.Thread, "Go on?", opened)
	f.Answer(t, d.ID, answered)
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

	d := f.Create(t, "item D", ago(40*day+2*time.Hour))
	f.Walk(t, d.Number, "publishing", ago(40*day+time.Hour))
	f.Walk(t, d.Number, "done", ago(40*day))
	f.Session(t, d, implementer, completed, 9000, ago(40*day+90*time.Minute))

	c := f.Create(t, "item C", ago(73*time.Hour))
	f.Walk(t, c.Number, "abandoned", ago(72*time.Hour))

	b := f.Create(t, "item B", ago(72*time.Hour))
	f.Walk(t, b.Number, "verifying", ago(72*time.Hour))
	f.Session(t, b, implementer, failed, 50, ago(71*time.Hour))
	f.Session(t, b, implementer, completed, 500, ago(69*time.Hour))
	f.Session(t, b, reviewer, completed, 100, ago(67*time.Hour))
	// Started after the first completed implementer session ended, an
	// hour after its start: a rework.
	f.Session(t, b, implementer, completed, 300, ago(65*time.Hour))
	f.Session(t, b, reviewer, completed, 100, ago(63*time.Hour))
	f.decision(t, b, ago(61*time.Hour), ago(60*time.Hour))
	f.Move(t, b.Number, "awaiting_approval", "health command failed", ago(53*time.Hour))
	f.Entry(t, b.Thread, takeover.EntryTakenOver, "taken over at version 2", ago(51*time.Hour))
	f.decision(t, b, ago(53*time.Hour), ago(50*time.Hour))
	f.Walk(t, b.Number, "publishing", ago(49*time.Hour))
	f.Walk(t, b.Number, "done", ago(48*time.Hour))

	a := f.Create(t, "item A", ago(27*time.Hour))
	f.decision(t, a, ago(27*time.Hour), ago(25*time.Hour))
	f.Session(t, a, planner, completed, 100, ago(27*time.Hour))
	f.Session(t, a, implementer, completed, 1000, ago(26*time.Hour))
	f.Session(t, a, reviewer, completed, 200, ago(25*time.Hour))
	f.Walk(t, a.Number, "publishing", ago(24*time.Hour))
	f.Walk(t, a.Number, "done", ago(23*time.Hour))

	e := f.Create(t, "item E", ago(10*time.Hour))
	f.Walk(t, e.Number, "ready", ago(10*time.Hour))

	f.Clock.Set(now)
	return f
}

func intOf(v int) *int            { return &v }
func numberOf(v float64) *float64 { return &v }
