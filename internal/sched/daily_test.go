package sched_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/stats/statstest"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

// dailyFixture is a fixture over a store file it can close and open
// again, with the daily limits lim.
type dailyFixture struct {
	*fixture
	path string
	lim  *limits
}

func newDailyFixture(t *testing.T, c *statstest.Clock, lim *limits) *dailyFixture {
	t.Helper()
	d := &dailyFixture{path: storetest.Path(t), lim: lim}
	d.open(t, c)
	return d
}

// open opens the store file and builds the fixture over it.
func (d *dailyFixture) open(t *testing.T, c *statstest.Clock) {
	t.Helper()
	st, err := store.Open(d.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	d.fixture = newFixtureOn(t, st, c, 5, func(cfg *sched.Config) { cfg.Workspaces = d.lim })
}

// reopen closes the store and builds a fixture over it opened again, as a
// restart of the daemon does.
func (d *dailyFixture) reopen(t *testing.T) {
	t.Helper()
	if err := d.store.Close(); err != nil {
		t.Fatal(err)
	}
	d.open(t, d.clock)
}

// observe hands the scheduler n tokens of a session of the workspace
// slug.
func (f *fixture) observe(slug string, n int64) {
	f.sched.ObserveUsage(session.UsageChange{Session: "s", Item: 1, Workspace: slug, Role: session.RoleImplementer, Tokens: n, Delta: n})
}

func TestObserveUsage_CountsAWorkspacesTokensByLocalDay(t *testing.T) {
	t.Parallel()
	east := time.FixedZone("UTC+2", 2*60*60)
	lateEvening := time.Date(2026, 11, 28, 23, 59, 0, 0, east)
	afterMidnight := time.Date(2026, 11, 29, 0, 1, 0, 0, east)
	f := newDailyFixture(t, statstest.NewClock(lateEvening), &limits{})

	f.observe("demo", 100)
	f.clock.Set(afterMidnight)
	f.observe("demo", 40)

	counts := func(t *testing.T) {
		t.Helper()
		if got := f.sched.TokensToday("demo"); got != 40 {
			t.Errorf("TokensToday(demo) = %d, want 40", got)
		}
		if got := f.sched.TokensOn("demo", lateEvening); got != 100 {
			t.Errorf("the count of the day before = %d, want 100", got)
		}
		if got := f.sched.TokensToday("other"); got != 0 {
			t.Errorf("TokensToday(other) = %d, want 0", got)
		}
	}
	counts(t)
	f.reopen(t)
	counts(t)

	f.runner.observe = f.sched.ObserveUsage
	it := f.in(t, "implementing")
	repair := f.ask(t, context.Background(), it.Number, sched.ClassRepair)
	f.passUntil(t, "the repair session starts", func() bool { return len(f.runner.started()) == 1 })
	f.runner.session(t, 0).end <- session.RunResult{Outcome: session.Completed, Tokens: 5}
	if err := <-repair; err != nil {
		t.Fatal(err)
	}
	if got := f.sched.TokensToday("demo"); got != 45 {
		t.Errorf("TokensToday(demo) = %d after a repair session of 5 tokens, want 45", got)
	}
}

func TestRunSession_HoldsAWorkspacesSessionsAtItsDailyLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		release func(f *dailyFixture)
	}{
		{name: "the clock moves past local midnight", release: func(f *dailyFixture) {
			f.clock.Set(time.Date(2026, 11, 29, 0, 0, 1, 0, time.UTC))
		}},
		{name: "the limit is raised above the count", release: func(f *dailyFixture) { f.lim.set("demo", 2000) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			lim := &limits{}
			lim.set("demo", 1000)
			lim.set("other", 1000)
			f := newDailyFixture(t, statstest.NewClock(t0), lim)
			steps := &counter{}
			f.sched.RegisterStep(item.StatePlanning, func(_ context.Context, it item.Item) error {
				steps.add(it.Number)
				return nil
			})

			running := f.in(t, "implementing")
			f.ask(t, ctx, running.Number, sched.ClassItem)
			f.passUntil(t, "the first session of demo starts", func() bool { return len(f.runner.started()) == 1 })
			f.observe("demo", 1000)

			planning := f.in(t, "planning")
			held := f.in(t, "ready")
			other := f.inWorkspace(t, "other", "ready")
			heldErr := f.ask(t, ctx, held.Number, sched.ClassItem)
			f.ask(t, ctx, other.Number, sched.ClassItem)
			f.passUntil(t, "the session of other starts", func() bool { return slices.Contains(f.runner.started(), other.Number) })
			f.passUntil(t, "the step of the planning item of demo is called", func() bool { return steps.get(planning.Number) > 0 })
			f.sched.Pass(ctx)

			if slices.Contains(f.runner.started(), held.Number) {
				t.Fatalf("the session of demo's item %d started at the daily limit", held.Number)
			}
			if got := f.sched.Waiting(held.Number); got != "the daily limit" {
				t.Errorf("Waiting(%d) = %q, want %q", held.Number, got, "the daily limit")
			}
			if err := f.runner.session(t, 0).ctx.Err(); err != nil {
				t.Errorf("the running session of demo was ended: %v", err)
			}

			repair := f.in(t, "implementing")
			f.ask(t, ctx, repair.Number, sched.ClassRepair)
			f.passUntil(t, "the repair session of demo starts", func() bool { return slices.Contains(f.runner.started(), repair.Number) })
			if slices.Contains(f.runner.started(), held.Number) {
				t.Fatalf("the session of demo's item %d started at the daily limit", held.Number)
			}

			tc.release(f)
			f.sched.Pass(ctx)
			waitFor(t, "the held session starts", func() bool { return slices.Contains(f.runner.started(), held.Number) })
			select {
			case err := <-heldErr:
				t.Fatalf("the held request returned %v while its session runs", err)
			default:
			}
		})
	}
}

func TestObserveUsage_WritesTheDailyLimitReachedOncePerDay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lim := &limits{}
	lim.set("demo", 1000)
	f := newDailyFixture(t, statstest.NewClock(t0), lim)
	reached := func(t *testing.T) ([]string, bool) {
		t.Helper()
		th, err := f.inbox.WorkspaceThread(ctx, "demo")
		if err != nil {
			t.Fatal(err)
		}
		entries, err := f.inbox.Entries(ctx, th.ID)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			if e.Kind == "daily_limit" {
				out = append(out, e.Text)
			}
		}
		return out, th.Unread
	}

	f.observe("demo", 600)
	if got, _ := reached(t); len(got) != 0 {
		t.Fatalf("entries below the limit = %q, want none", got)
	}
	f.observe("demo", 500)
	got, unread := reached(t)
	if !slices.Equal(got, []string{"daily limit reached: 1100 of 1000 tokens"}) || !unread {
		t.Fatalf("entries = %q, unread %t; want the one entry of 1100 of 1000 tokens, unread", got, unread)
	}
	if _, err := f.inbox.MarkRead(ctx, mustThread(t, f.inbox, "demo")); err != nil {
		t.Fatal(err)
	}

	f.observe("demo", 50)
	lim.set("demo", 2000)
	f.observe("demo", 900)
	f.reopen(t)
	f.observe("demo", 10)
	if got, unread := reached(t); len(got) != 1 || unread {
		t.Fatalf("entries = %q, unread %t; want still the one entry, read", got, unread)
	}

	f.clock.Set(t0.Add(24 * time.Hour))
	f.observe("demo", 2000)
	got, unread = reached(t)
	if !slices.Equal(got, []string{"daily limit reached: 1100 of 1000 tokens", "daily limit reached: 2000 of 2000 tokens"}) || !unread {
		t.Fatalf("entries = %q, unread %t; want a second entry for the next day, unread", got, unread)
	}
}

// mustThread is the id of the workspace slug's thread.
func mustThread(t *testing.T, in *inbox.Inbox, slug string) int64 {
	t.Helper()
	th, err := in.WorkspaceThread(context.Background(), slug)
	if err != nil {
		t.Fatal(err)
	}
	return th.ID
}

func TestPass_WritesTheDailyLimitReachedThatWasNotWritten(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lim := &limits{}
	f := newDailyFixture(t, statstest.NewClock(t0), lim)
	// The count is above the limit with the day's entry unwritten, as
	// after a failure between the two.
	f.observe("demo", 700)
	lim.set("demo", 500)
	f.observe("other", 700)

	for range 2 {
		f.sched.Pass(ctx)
	}

	if got := f.entries(t, "demo", "daily_limit"); !slices.Equal(got, []string{"daily limit reached: 700 of 500 tokens"}) {
		t.Errorf("entries = %q, want the one entry of 700 of 500 tokens", got)
	}
	if got := f.entries(t, "other", "daily_limit"); len(got) != 0 {
		t.Errorf("entries of the workspace without a limit = %q, want none", got)
	}
}
