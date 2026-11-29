package brief_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/publish"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// until is the end of the period of the seeded brief, 07:00 UTC, and since
// its start, 24 hours before.
var (
	until = local(28, 9, 0)
	since = until.Add(-24 * time.Hour)
)

// seeded is the fixture with the workspace demo holding, by number:
//
//  1. done in the period, with two published entries (the last one
//     "change 41 is on origin as 7c1e9a2; 54200 tokens spent") and two
//     files outside its plan, after a planner (1200 tokens), an
//     implementer (50000) and a reviewer (3000) session that ended in it;
//  2. reverted in the period, by the state entry "verifying ->
//     awaiting_approval: health command failed";
//  3. abandoned in the period;
//  4. awaiting_approval with the open decision 1 of kind plan, opened 27
//     hours before until;
//  5. ready, its next session waiting for the daily limit;
//  6. implementing and paused, its session waiting for the resume;
//  7. implementing, waiting for nothing;
//  8. done before the period, after an implementer session (7000) that
//     ended before it and a decision answered after an hour;
//  9. implementing, paused and taken over;
//  10. done in the period, with no published entry;
//
// the open decision 2 of kind test in demo's own thread, opened 30
// minutes before until; and the workspace quiet with no item. The clock
// is at until.
func seeded(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	ctx := context.Background()
	const planner, implementer, reviewer = session.RolePlanner, session.RoleImplementer, session.RoleReviewer
	hours := func(h float64) time.Duration { return time.Duration(h * float64(time.Hour)) }

	greeting := f.Create(t, "Add a greeting endpoint", until.Add(-hours(10)))
	cache := f.Create(t, "Cache the greeting", since.Add(-hours(5)))
	rename := f.Create(t, "Rename the endpoint", since.Add(-hours(5)))
	planned := f.Create(t, "Plan the farewell", since.Add(-hours(4)))
	limited := f.Create(t, "Count the visits", since.Add(-hours(4)))
	paused := f.Create(t, "Log the visits", since.Add(-hours(4)))
	working := f.Create(t, "Sort the visits", since.Add(-hours(4)))
	old := f.Create(t, "Fix the typo", since.Add(-hours(3)))
	taken := f.Create(t, "Store the visits", since.Add(-hours(4)))
	french := f.Create(t, "Say hello in French", until.Add(-hours(2)))

	decision := f.Open(t, "plan", planned.Thread, "Approve the plan for item 4?", until.Add(-hours(27)))
	own, err := f.Inbox.WorkspaceThread(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	f.Open(t, "test", own.ID, "Go on?", until.Add(-hours(0.5)))
	answered := f.Open(t, "test", old.Thread, "Fix it?", since.Add(-hours(2.5)))
	f.Answer(t, answered.ID, since.Add(-hours(1.5)))

	f.Entry(t, greeting.Thread, publish.EntryPublished, "change 40 is on origin as 1111111; 9 tokens spent", until.Add(-hours(6)))
	f.Walk(t, greeting.Number, "done", until.Add(-hours(5)))
	f.Entry(t, greeting.Thread, publish.EntryPublished, "change 41 is on origin as 7c1e9a2; 54200 tokens spent", until.Add(-hours(5)))
	f.outside[greeting.Number] = []string{"docs/api.md", "internal/api/server.go"}
	f.Session(t, greeting, planner, session.Completed, 1200, until.Add(-hours(10)))
	f.Session(t, greeting, implementer, session.Completed, 50000, until.Add(-hours(9)))
	f.Session(t, greeting, reviewer, session.Completed, 3000, until.Add(-hours(7)))

	f.Walk(t, cache.Number, "verifying", since.Add(-hours(1)))
	f.Move(t, cache.Number, "awaiting_approval", "health command failed", until.Add(-hours(4)))
	f.Walk(t, rename.Number, "abandoned", until.Add(-hours(3)))
	f.Walk(t, planned.Number, "awaiting_approval", since.Add(-hours(4)))
	f.Walk(t, limited.Number, "ready", since.Add(-hours(4)))
	f.waits[limited.Number] = "the daily limit"
	f.Walk(t, paused.Number, "implementing", since.Add(-hours(4)))
	f.markers["paused"] = []int64{paused.Number, taken.Number}
	f.waits[paused.Number] = "the resume"
	f.Walk(t, working.Number, "implementing", since.Add(-hours(4)))
	f.Walk(t, old.Number, "done", since.Add(-hours(1)))
	f.Session(t, old, implementer, session.Completed, 7000, since.Add(-hours(3)))
	f.Walk(t, taken.Number, "implementing", since.Add(-hours(4)))
	f.markers["taken over"] = []int64{taken.Number}
	f.waits[taken.Number] = "the resume"
	f.Walk(t, french.Number, "done", until.Add(-hours(1)))

	if decision.ID != 1 {
		t.Fatalf("the plan decision is %d, want 1", decision.ID)
	}
	f.Clock.Set(until)
	return f
}

// seededText is the text of the brief of the seeded fixture from since to
// until.
const seededText = `brief 2026-11-27T07:00:00Z to 2026-11-28T07:00:00Z

demo
  done:
    #1 Add a greeting endpoint: change 41 is on origin as 7c1e9a2; 54200 tokens spent
      outside the plan: docs/api.md, internal/api/server.go
    #10 Say hello in French
  reverted:
    #2 Cache the greeting
  abandoned:
    #3 Rename the endpoint
  decisions open:
    1 plan 1d 3h: Approve the plan for item 4?
    2 test 30m: Go on?
  waiting:
    #4 awaiting_approval: decision 1 (plan)
    #5 ready: the daily limit
    #6 implementing: paused
    #9 implementing: taken over
  tokens: planner 1200, implementer 50000, reviewer 3000, total 54200 of 50000000 a day
  last 30 days:
    done 3, abandoned 1
    first pass 100%, sessions per item 1
    reverted 1, taken over 0
    decisions per done item 0.3, decision wait 1h 0m
    creation to done 2h 0m
    tokens per done item 7000

quiet
  tokens: planner 0, implementer 0, reviewer 0, total 0 of 7000 a day
  last 30 days:
    done 0, abandoned 0
    first pass -, sessions per item -
    reverted 0, taken over 0
    decisions per done item -, decision wait -
    creation to done -
    tokens per done item -`

func TestBuild_ListsWhatEachWorkspaceDidWaitsForAndSpentInThePeriod(t *testing.T) {
	t.Parallel()
	f := seeded(t)

	b, err := f.brief.Build(context.Background(), since, until)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if b.Text != seededText {
		t.Errorf("Build text =\n%s\n\nwant\n%s", b.Text, seededText)
	}
	if !b.Since.Equal(since) || !b.Until.Equal(until) {
		t.Errorf("Build period = %v to %v, want %v to %v", b.Since, b.Until, since, until)
	}
	// The item waiting for nothing and the one done before the period are
	// nowhere.
	for _, absent := range []string{"#7 ", "#8 ", "Sort the visits", "Fix the typo"} {
		if strings.Contains(b.Text, absent) {
			t.Errorf("Build text holds %q, want it nowhere", absent)
		}
	}
}
