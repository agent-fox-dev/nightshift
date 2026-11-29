package land_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

const landedSHA = "3333333333333333333333333333333333333333"

// lastEntry is the last of texts, empty for none.
func lastEntry(texts []string) string {
	if len(texts) == 0 {
		return ""
	}
	return texts[len(texts)-1]
}

// heldLand has the step of the item n ask for its land, holds the hub's
// answer, and ends the step's context while the hub holds it, so that the
// land request is sent and never answered.
func (f *fixture) heldLand(t *testing.T, n int64) {
	t.Helper()
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	f.hub.ScriptLand("demo", f.change(t, n), hubtest.LandAnswer{
		Status: http.StatusOK, Attempt: &hubtest.Attempt{Status: "landed"}, Hold: hold,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	it := f.get(t, n)
	step := f.landingStep(t)
	go func() { done <- step(ctx, it) }()
	before := f.lands(t, n)
	eventually(t, "the hub holds the land", func() bool { return f.lands(t, n) > before })
	cancel()
	<-done
}

// lastReleaseAndLand is the position in the hub's log of the last report
// of nightshift-release, with its body, and of the last land request; -1
// for none.
func (f *fixture) lastReleaseAndLand() (release, landed int, status string) {
	release, landed = -1, -1
	for i, r := range f.hub.Requests() {
		switch {
		case r.Method == http.MethodPut && strings.HasSuffix(r.Path, "/checks/"+land.ReleaseCheck):
			release, status = i, r.Body
		case r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/land"):
			landed = i
		}
	}
	return release, landed, status
}

func TestStep_ReportsTheReleaseAndLandsTheVersionItRead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.landingItemFrom(t, "demo", "s-1").Number

	f.step(t, n)
	want := []call{{Fn: "ReportCheck", Item: n, Name: land.ReleaseCheck, Status: hub.CheckPassed, Summary: "conditions hold"}}
	if got := f.released(); !reflect.DeepEqual(got, want) {
		t.Errorf("the step reported %+v, want %+v", got, want)
	}
	released := f.order(http.MethodPut, "/checks/"+land.ReleaseCheck)
	landed := f.order(http.MethodPost, fmt.Sprintf("/changes/%d/land", f.change(t, n)))
	if released < 0 || landed < released {
		t.Errorf("the hub saw the release at %d and the land at %d; want the release first", released, landed)
	}
	sent := f.hub.LandRequests("demo", f.change(t, n))
	if len(sent) != 1 {
		t.Fatalf("the hub saw %d land requests, want 1", len(sent))
	}
	// The version is the one the step read, and the session the change's.
	if got, want := sent[0].JSON(t), map[string]any{"expected_version": float64(2), "session_id": "s-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the land's body is %v, want %v", got, want)
	}
	if rec := f.landing(t, n); rec.ReleaseVersion != 2 || rec.Release != hub.CheckPassed {
		t.Errorf("Landing = version %d %q, want version 2 passed", rec.ReleaseVersion, rec.Release)
	}
	if got := lastEntry(f.entries(t, n, "land")); !strings.HasPrefix(got, "land of version 2: ") {
		t.Errorf("the last land entry is %q, want one of version 2", got)
	}
}

func TestStep_MovesALandedItemToVerifying(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.landingItem(t, "demo").Number
	f.hub.ScriptLand("demo", f.change(t, n), hubtest.LandAnswer{
		Status: http.StatusOK, Attempt: &hubtest.Attempt{Status: "landed", LandedSHA: landedSHA},
	})

	f.step(t, n)
	if got := f.get(t, n).State; got != item.StateVerifying {
		t.Errorf("the item is %s, want verifying", got)
	}
	if got := f.landing(t, n).LandedSHA; got != landedSHA {
		t.Errorf("Landing.LandedSHA = %q, want %q", got, landedSHA)
	}
	all, err := f.inbox.Entries(context.Background(), f.get(t, n).Thread)
	if err != nil {
		t.Fatal(err)
	}
	find := func(kind, text string) int {
		return slices.IndexFunc(all, func(e inbox.Entry) bool { return e.Kind == kind && e.Text == text })
	}
	entry := find("land", "land of version 2: landed as "+landedSHA)
	moved := find("state", "landing -> verifying: landed as "+landedSHA)
	if entry < 0 || moved < entry {
		t.Errorf("the thread holds the land entry at %d and the move at %d, want the land entry and then the move; entries %+v", entry, moved, all)
	}
	if entry >= 0 && all[entry].Unread {
		t.Errorf("the land entry is marked unread")
	}

	f.step(t, n)
	if got := f.lands(t, n); got != 1 {
		t.Errorf("the hub saw %d land requests, want 1", got)
	}
}

func TestStep_ReadsALandedChangeBeforeAnything(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// set prepares the item n, whose change the hub lands when landed.
		set func(t *testing.T, f *fixture, n int64)
		// landed is whether the hub's change landed before the step;
		// unanswered whether a land request is left unanswered.
		landed, unanswered bool
	}{
		{name: "an unanswered land in a red workspace", landed: true, unanswered: true, set: func(t *testing.T, f *fixture, n int64) {
			f.heldLand(t, n)
			f.setState(t, "demo", workspace.Red)
		}},
		{name: "a change landed by other means", landed: true, set: func(t *testing.T, f *fixture, n int64) {
			f.setState(t, "demo", workspace.Red)
			mark := len(f.hub.Requests())
			f.step(t, n)
			if got := f.requestsSince(mark); len(got) != 0 {
				t.Errorf("in a red workspace the step sent %+v, want nothing", got)
			}
			f.setState(t, "demo", workspace.Green)
		}},
		{name: "an unanswered land of a change still open", unanswered: true, set: func(t *testing.T, f *fixture, n int64) {
			f.heldLand(t, n)
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			number := f.change(t, n)
			r.set(t, f, n)
			if r.unanswered {
				if got := f.landing(t, n).LandSent; got != 2 {
					t.Fatalf("Landing.LandSent = %d after a land left unanswered, want 2", got)
				}
			}
			if r.landed {
				f.hub.SetLanded("demo", number, landedSHA)
			}
			mark, reported, landsBefore := len(f.hub.Requests()), len(f.released()), f.lands(t, n)

			f.step(t, n)
			sent := f.requestsSince(mark)
			if r.unanswered {
				if len(sent) == 0 || sent[0].Method != http.MethodGet || !strings.HasSuffix(sent[0].Path, fmt.Sprintf("/changes/%d", number)) {
					t.Errorf("the step's requests are %+v, want the read of the change first", sent)
				}
			}
			if got := f.get(t, n).State; got != item.StateVerifying {
				t.Errorf("the item is %s, want verifying", got)
			}
			if got := f.landing(t, n).LandSent; got != 0 {
				t.Errorf("Landing.LandSent = %d after the step, want 0", got)
			}
			if !r.landed {
				// The step went on with the conditions and landed.
				if got := f.lands(t, n); got != landsBefore+1 {
					t.Errorf("the hub saw %d land requests, want %d", got, landsBefore+1)
				}
				return
			}
			if got := f.landing(t, n).LandedSHA; got != landedSHA {
				t.Errorf("Landing.LandedSHA = %q, want %q", got, landedSHA)
			}
			if got := f.released()[reported:]; len(got) != 0 {
				t.Errorf("the step reported %+v, want no check", got)
			}
			for _, r := range sent {
				if r.Method == http.MethodPost {
					t.Errorf("the step sent %s %s, want no land and no sync", r.Method, r.Path)
				}
			}
		})
	}
}

func TestStep_ReadsTheChangeOfAnUnansweredLandAgainOnlyAfterTheWait(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.landingItem(t, "demo").Number
	f.heldLand(t, n)
	f.hub.SetError(hubtest.RouteChange, &hubtest.ErrorAnswer{Status: http.StatusInternalServerError, Name: "internal", Message: "boom"})

	f.step(t, n)
	before := f.hub.APIRequests()
	f.clock.advance(59 * time.Second)
	f.step(t, n)
	if asked := f.hub.APIRequests() - before; asked != 0 {
		t.Errorf("a step 59s after the failed read sent %d requests, want none", asked)
	}
	f.hub.SetError(hubtest.RouteChange, nil)
	f.hub.SetLanded("demo", f.change(t, n), landedSHA)
	f.clock.advance(2 * time.Second)
	f.step(t, n)
	if got := f.get(t, n).State; got != item.StateVerifying {
		t.Errorf("a step 61s after the failed read left the item %s, want verifying", got)
	}
}

func TestStep_SendsAVersionNotGatedAndReviewedBackToImplementing(t *testing.T) {
	t.Parallel()
	newVersion := func(t *testing.T, f *fixture, n int64) {
		rec, err := f.changes.Get(context.Background(), n)
		if err != nil {
			t.Fatal(err)
		}
		f.hub.Repository("acme", rec.Fork).AddCommitTo(t, rec.Branch, map[string]string{"other.go": "package main\n"}, "More")
	}
	for _, r := range []struct {
		name    string
		set     func(t *testing.T, f *fixture, n int64)
		version int
		lands   int
	}{
		{name: "a version 3 with no check on it", version: 3, set: newVersion},
		{name: "nightshift-review failed on version 2", version: 2, set: func(t *testing.T, f *fixture, n int64) {
			if err := f.client.ReportCheck(context.Background(), "demo", f.change(t, n), "nightshift-review", hub.CheckFailed, 2, ""); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "nightshift-gate passed on an earlier version only", version: 3, set: func(t *testing.T, f *fixture, n int64) {
			newVersion(t, f, n)
			if err := f.client.ReportCheck(context.Background(), "demo", f.change(t, n), "nightshift-review", hub.CheckPassed, 3, ""); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "the land answered version_mismatch", version: 2, lands: 1, set: func(t *testing.T, f *fixture, n int64) {
			f.hub.ScriptLand("demo", f.change(t, n), hubtest.LandAnswer{
				Status: http.StatusConflict, Name: "version_mismatch", Message: "the change is at version 3",
			})
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			r.set(t, f, n)

			f.step(t, n)
			if got := f.get(t, n).State; got != item.StateImplementing {
				t.Fatalf("the item is %s, want implementing", got)
			}
			want := fmt.Sprintf("landing -> implementing: version %d is not gated and reviewed", r.version)
			if got := lastEntry(f.entries(t, n, "state")); got != want {
				t.Errorf("the last state entry is %q, want %q", got, want)
			}
			want = fmt.Sprintf("land of version %d: the version is no longer current", r.version)
			if got := lastEntry(f.entries(t, n, "land")); got != want {
				t.Errorf("the last land entry is %q, want %q", got, want)
			}
			for _, c := range f.impl.called() {
				if c.Fn == "Rework" {
					t.Errorf("the step started a rework")
				}
			}
			if open, err := f.inbox.OpenDecisions(context.Background(), n); err != nil || len(open) != 0 {
				t.Errorf("OpenDecisions = %+v, %v; want none", open, err)
			}
			if r.lands == 0 {
				if got := f.released(); len(got) != 0 {
					t.Errorf("the step reported %+v, want no check", got)
				}
			}
			f.step(t, n)
			if got := f.lands(t, n); got != r.lands {
				t.Errorf("the hub saw %d land requests, want %d", got, r.lands)
			}
		})
	}
}

// failuresSeen records the failures the stub scheduler was to open a
// decision for.
type failuresSeen struct {
	calls atomic.Int32
	last  atomic.Pointer[[]sched.Failure]
}

func (f *fixture) recordFailures() *failuresSeen {
	seen := &failuresSeen{}
	f.sessions.OpenWith(func(_ context.Context, _ int64, _ string, failures []sched.Failure) (inbox.Decision, error) {
		seen.calls.Add(1)
		seen.last.Store(&failures)
		return inbox.Decision{}, nil
	})
	return seen
}

func TestStep_RetriesAFailedLandAMinuteApartThenAsksThePerson(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name   string
		answer hubtest.LandAnswer
		// approved is the version stored as approved, 0 for none.
		approved int
		reason   string
	}{
		{name: "land_failed", reason: "land_failed: contention", answer: hubtest.LandAnswer{
			Status: http.StatusServiceUnavailable, Name: "land_failed", Message: "the land failed",
			Attempt: &hubtest.Attempt{Status: "failed", Error: "contention"},
		}},
		{name: "a block no rule makes", reason: "policy_blocked: blocked: merge_commits", answer: hubtest.LandAnswer{
			Status: http.StatusConflict, Name: "policy_blocked", Message: "the landing policy is not satisfied: blocked",
			LandingReason: "merge_commits",
			Attempt: &hubtest.Attempt{Status: "blocked", Blocked: &hubtest.Blocked{Status: "blocked", Requirements: []hubtest.Required{
				{Rule: "default", Checks: []hubtest.RequiredCheck{{Name: "nightshift-gate", Status: "passed"}}, Satisfied: true},
			}}},
		}},
		{name: "a pending check", reason: "policy_blocked: check spell is pending under rule docs", answer: hubtest.LandAnswer{
			Status: http.StatusConflict, Name: "policy_blocked", Message: "the landing policy is not satisfied: pending",
			Attempt: &hubtest.Attempt{Status: "blocked", Blocked: &hubtest.Blocked{Status: "pending", Requirements: []hubtest.Required{
				{Rule: "default", Checks: []hubtest.RequiredCheck{{Name: "nightshift-gate", Status: "passed"}}, Satisfied: true},
				{Rule: "docs", Checks: []hubtest.RequiredCheck{{Name: "spell", Status: "pending"}}},
			}}},
		}},
		{name: "change_not_open", reason: "change_not_open: the change is draft", answer: hubtest.LandAnswer{
			Status: http.StatusConflict, Name: "change_not_open", Message: "the change is draft",
		}},
		{name: "forbidden", reason: "forbidden: the token may not land", answer: hubtest.LandAnswer{
			Status: http.StatusForbidden, Name: "forbidden", Message: "the token may not land",
		}},
		{name: "a pending approval for the version approved", approved: 2, answer: pendingApproval(),
			reason: "policy_blocked: 0 of 1 approvals count under rule nightshift-1"},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			for range 6 {
				f.hub.ScriptLand("demo", f.change(t, n), r.answer)
			}
			if r.approved > 0 {
				if err := f.svc.SetApprovedVersion(context.Background(), n, r.approved); err != nil {
					t.Fatal(err)
				}
			}
			seen := f.recordFailures()

			f.step(t, n)
			if got := f.lands(t, n); got != 1 {
				t.Fatalf("the hub saw %d land requests, want 1", got)
			}
			if got, want := lastEntry(f.entries(t, n, "land")), "land of version 2 failed: "+r.reason; got != want {
				t.Errorf("the last land entry is %q, want %q", got, want)
			}
			f.clock.advance(59 * time.Second)
			f.step(t, n)
			if got := f.lands(t, n); got != 1 {
				t.Errorf("a step 59s later: the hub saw %d land requests, want 1", got)
			}
			for i := range 5 {
				if got := seen.calls.Load(); got != 0 {
					t.Fatalf("after %d failed lands OpenSessionFailed was called %d times, want none", i+1, got)
				}
				f.clock.advance(61 * time.Second)
				f.step(t, n)
			}
			if got := f.lands(t, n); got != 6 {
				t.Errorf("the hub saw %d land requests, want 6", got)
			}
			_, opened := f.sessions.Recorded()
			if len(opened) != 1 || opened[0].Step != "land" || opened[0].Item != n {
				t.Fatalf("OpenSessionFailed was called with %+v, want once for the step land", opened)
			}
			failures := *seen.last.Load()
			want := slices.Repeat([]sched.Failure{{Reason: r.reason}}, 6)
			if !reflect.DeepEqual(failures, want) {
				t.Errorf("the failures are %+v, want six of %q with no stream", failures, r.reason)
			}
			if got := f.get(t, n).State; got != item.StateLanding {
				t.Errorf("the item is %s, want landing", got)
			}
			if got := f.landing(t, n).FailedLands; got != 0 {
				t.Errorf("Landing.FailedLands = %d after the decision, want 0", got)
			}

			// The answer retry lets the step run again; the hub lands.
			f.step(t, n)
			if got := f.get(t, n).State; got != item.StateVerifying {
				t.Errorf("after the decision the item is %s, want verifying", got)
			}
		})
	}
	t.Run("a land that succeeds at the third attempt", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := f.landingItem(t, "demo").Number
		f.landFails(t, n, 2)
		f.recordFailures()

		f.step(t, n)
		for range 2 {
			f.clock.advance(61 * time.Second)
			f.step(t, n)
		}
		if got := f.get(t, n).State; got != item.StateVerifying {
			t.Errorf("the item is %s, want verifying", got)
		}
		if _, opened := f.sessions.Recorded(); len(opened) != 0 {
			t.Errorf("OpenSessionFailed was called with %+v, want no decision", opened)
		}
		if rec := f.landing(t, n); rec.FailedLands != 0 || len(rec.FailureReasons) != 0 {
			t.Errorf("Landing = %d failures %q, want none", rec.FailedLands, rec.FailureReasons)
		}
	})
}

func TestPass_WithdrawsTheReleaseOfAnItemWhoseConditionStoppedHolding(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// set makes the condition stop holding for the item n, and unset
		// makes it hold again; pass is whether Pass is what finds it.
		set, unset func(t *testing.T, f *fixture, n int64, holds *atomic.Bool)
		pass       bool
		want       string
	}{
		{name: "the item paused", want: "paused",
			set: func(t *testing.T, f *fixture, n int64, _ *atomic.Bool) {
				if err := f.sessions.Suspend(context.Background(), f.get(t, n)); err != nil {
					t.Fatalf("the pause: %v", err)
				}
			},
			unset: func(_ *testing.T, f *fixture, n int64, _ *atomic.Bool) { f.sessions.Let(n) }},
		{name: "the workspace paused", want: "paused", pass: true,
			set:   func(_ *testing.T, f *fixture, n int64, _ *atomic.Bool) { f.sessions.Pause(n) },
			unset: func(_ *testing.T, f *fixture, n int64, _ *atomic.Bool) { f.sessions.Let(n) }},
		{name: "the workspace red", want: "workspace red", pass: true,
			set:   func(t *testing.T, f *fixture, _ int64, _ *atomic.Bool) { f.setState(t, "demo", workspace.Red) },
			unset: func(t *testing.T, f *fixture, _ int64, _ *atomic.Bool) { f.setState(t, "demo", workspace.Green) }},
		{name: "the workspace held", want: "workspace held", pass: true,
			set:   func(t *testing.T, f *fixture, _ int64, _ *atomic.Bool) { f.setState(t, "demo", workspace.Held) },
			unset: func(t *testing.T, f *fixture, _ int64, _ *atomic.Bool) { f.setState(t, "demo", workspace.Green) }},
		{name: "a registered condition", want: "taken over", pass: true,
			set:   func(_ *testing.T, _ *fixture, _ int64, holds *atomic.Bool) { holds.Store(false) },
			unset: func(_ *testing.T, _ *fixture, _ int64, holds *atomic.Bool) { holds.Store(true) }},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			var holds atomic.Bool
			holds.Store(true)
			if err := f.svc.AddCondition("taken over", func(context.Context, int64) bool { return holds.Load() }); err != nil {
				t.Fatal(err)
			}
			n := f.landingItem(t, "demo").Number
			f.hub.ScriptLand("demo", f.change(t, n), pendingApproval())
			f.step(t, n)
			if rec := f.landing(t, n); rec.Release != hub.CheckPassed || f.get(t, n).State != item.StateLanding {
				t.Fatalf("after a land pending on an approval: release %q, item %s; want passed and landing", rec.Release, f.get(t, n).State)
			}

			r.set(t, f, n, &holds)
			if r.pass {
				if err := f.svc.Pass(ctx); err != nil {
					t.Fatalf("Pass: %v", err)
				}
			}
			reports := f.released()
			want := call{Fn: "ReportCheck", Item: n, Name: land.ReleaseCheck, Status: hub.CheckFailed, Summary: r.want}
			if len(reports) == 0 || reports[len(reports)-1] != want {
				t.Fatalf("the reports are %+v, want the last %+v", reports, want)
			}
			for range 2 {
				if err := f.svc.Pass(ctx); err != nil {
					t.Fatalf("Pass: %v", err)
				}
			}
			if got := f.released(); len(got) != len(reports) {
				t.Errorf("two more passes reported %+v, want nothing more", got[len(reports):])
			}
			if got := f.landing(t, n).Release; got != hub.CheckFailed {
				t.Errorf("Landing.Release = %q, want failed", got)
			}

			r.unset(t, f, n, &holds)
			f.step(t, n)
			release, landed, status := f.lastReleaseAndLand()
			if f.lands(t, n) != 2 || release > landed || !strings.Contains(status, `"passed"`) {
				t.Errorf("the hub saw %d lands, the last release %s at %d and the last land at %d; want passed before the second land",
					f.lands(t, n), status, release, landed)
			}
		})
	}
	t.Run("an item with no release reported", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := f.landingItem(t, "demo").Number
		f.setState(t, "demo", workspace.Red)
		if err := f.svc.Pass(context.Background()); err != nil {
			t.Fatalf("Pass: %v", err)
		}
		if got := f.landing(t, n).Release; got != "" {
			t.Errorf("Landing.Release = %q, want none", got)
		}
		if got := f.released(); len(got) != 0 {
			t.Errorf("the pass reported %+v, want nothing", got)
		}
	})
	for _, r := range []struct {
		name string
		set  func(t *testing.T, f *fixture, n int64)
	}{
		{name: "a repair whose release passed", set: func(t *testing.T, f *fixture, n int64) {
			f.hub.ScriptLand("demo", f.change(t, n), pendingApproval())
			f.step(t, n)
			if err := f.svc.SetRepair(context.Background(), n, true); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a landed item", set: func(t *testing.T, f *fixture, n int64) { f.step(t, n) }},
	} {
		t.Run(r.name+" in a red workspace", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			r.set(t, f, n)
			before := f.released()
			f.setState(t, "demo", workspace.Red)
			if err := f.svc.Pass(context.Background()); err != nil {
				t.Fatalf("Pass: %v", err)
			}
			if got := f.released(); len(got) != len(before) || len(before) != 1 {
				t.Errorf("the reports are %+v, want the one passed alone", got)
			}
		})
	}
}

func TestStep_ContinuesALandingAfterARestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	failing := f.landingItem(t, "demo").Number
	conflicting := f.landingItem(t, "demo").Number
	repair := f.landingItem(t, "demo").Number
	approving := f.landingItem(t, "demo").Number
	unanswered := f.landingItem(t, "demo").Number
	waiting := f.landingItem(t, "demo").Number
	syncing := f.landingItem(t, "other").Number
	conflict := hubtest.LandAnswer{
		Status: http.StatusConflict, Name: "land_conflict", Message: "a commit did not apply",
		Attempt: &hubtest.Attempt{Status: "conflict", Conflict: &hubtest.ConflictReport{
			TargetSHA: localSHA, CommitSHA: originSHA,
			Files:         []hubtest.ConflictFile{{Path: "greet.go", Kind: "content", LandedBy: []int64{9}}},
			LandedChanges: []hubtest.LandedChange{{Number: 9, Title: "Greet louder", LandedSHA: landedSHA}},
		}},
	}

	f.landFails(t, failing, 6)
	f.step(t, failing)
	for range 2 {
		f.clock.advance(61 * time.Second)
		f.step(t, failing)
	}
	f.hub.ScriptLand("demo", f.change(t, conflicting), conflict, conflict)
	f.step(t, conflicting)
	if err := f.svc.SetRepair(ctx, repair, true); err != nil {
		t.Fatal(err)
	}
	f.hub.ScriptLand("demo", f.change(t, approving), pendingApproval())
	f.step(t, approving)
	if err := f.carryOut(t, f.approvalOf(t, approving), land.OptionApprove, ""); err != nil {
		t.Fatalf("the handler of approve: %v", err)
	}
	f.heldLand(t, unanswered)
	f.hub.UpdateWorkspace("other", func(w *hubtest.Workspace) {
		w.SyncError = &hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "upstream_error", Message: "origin is down"}
	})
	f.step(t, syncing)
	f.hub.SetError(hubtest.RouteChange, &hubtest.ErrorAnswer{Status: http.StatusInternalServerError, Name: "internal", Message: "boom"})
	f.step(t, waiting)
	f.hub.SetError(hubtest.RouteChange, nil)

	items := []int64{failing, conflicting, repair, approving, unanswered, waiting, syncing}
	before := map[int64]land.Record{}
	for _, n := range items {
		before[n] = f.landing(t, n)
	}
	if rec := before[failing]; rec.FailedLands != 3 || rec.NextLand.IsZero() {
		t.Fatalf("before the restart Landing = %d failures before %v, want 3 with a time", rec.FailedLands, rec.NextLand)
	}
	if rec := before[conflicting]; rec.Conflicts != 1 || rec.LastConflict == nil {
		t.Fatalf("before the restart Landing = %d conflicts, report %+v; want 1 with the report", rec.Conflicts, rec.LastConflict)
	}
	if rec := before[unanswered]; rec.LandSent != 2 {
		t.Fatalf("before the restart Landing.LandSent = %d, want 2", rec.LandSent)
	}
	if rec := before[approving]; rec.ApprovedVersion != 2 {
		t.Fatalf("before the restart Landing.ApprovedVersion = %d, want 2", rec.ApprovedVersion)
	}
	if rec := before[waiting]; rec.HubWaitUntil.IsZero() {
		t.Fatal("before the restart the item whose change read failed has no wait")
	}

	f.restart(t)
	for _, n := range items {
		if got := f.landing(t, n); !reflect.DeepEqual(got, before[n]) {
			t.Errorf("after the restart Landing(%d) = %+v, want %+v", n, got, before[n])
		}
	}

	f.step(t, failing)
	if got := f.lands(t, failing); got != 3 {
		t.Errorf("a step within the minute sent a land: the hub saw %d, want 3", got)
	}
	mark := f.hub.APIRequests()
	f.step(t, waiting)
	if asked := f.hub.APIRequests() - mark; asked != 0 {
		t.Errorf("a step within the minute after the failed read sent %d requests, want none", asked)
	}
	// The approval given before the restart counts: a land pending on one
	// again is a failed land, not a second decision.
	f.hub.ScriptLand("demo", f.change(t, approving), pendingApproval())
	f.step(t, approving)
	if got, want := lastEntry(f.entries(t, approving, "land")), "land of version 2 failed: policy_blocked: 0 of 1 approvals count under rule nightshift-1"; got != want {
		t.Errorf("the last land entry of the approved item is %q, want %q", got, want)
	}
	f.approvalOf(t, approving)
	if got := f.svc.Waiting(syncing); got != string(land.CondOriginSync) {
		t.Errorf("Waiting of the item of other = %q, want origin sync", got)
	}
	f.step(t, syncing)
	if got := f.syncs("other"); got != 1 {
		t.Errorf("a step within the minute synced other again: the hub saw %d syncs, want 1", got)
	}
	seen := f.recordFailures()
	for range 3 {
		f.clock.advance(61 * time.Second)
		f.step(t, failing)
	}
	if got := seen.calls.Load(); got != 1 || seen.last.Load() == nil || len(*seen.last.Load()) != 6 {
		t.Errorf("OpenSessionFailed was called %d times, want once with six failures", got)
	}

	f.step(t, conflicting)
	if got := f.landing(t, conflicting).Conflicts; got != 2 {
		t.Errorf("after a second conflict Landing.Conflicts = %d, want 2", got)
	}
	if open := f.conflictsOf(t, conflicting); len(open) != 1 {
		t.Errorf("after a second conflict the open conflict decisions are %+v, want one", open)
	}
	if got := len(f.impl.reworks()); got != 0 {
		t.Errorf("the second conflict started a rework of the new services: %d, want none", got)
	}

	f.hub.SetLanded("demo", f.change(t, unanswered), landedSHA)
	f.step(t, unanswered)
	if got := f.get(t, unanswered).State; got != item.StateVerifying {
		t.Errorf("the item whose land was unanswered is %s, want verifying", got)
	}

	f.setState(t, "demo", workspace.Red)
	if got := f.conditions(t, repair); got != "" {
		t.Errorf("Conditions of the repair in a red workspace = %q, want none", got)
	}
	if err := f.svc.Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}
	want := call{Fn: "ReportCheck", Item: approving, Name: land.ReleaseCheck, Status: hub.CheckFailed, Summary: "workspace red"}
	if !slices.Contains(f.released(), want) {
		t.Errorf("the reports after the restart are %+v, want %+v among them", f.released(), want)
	}
}

func TestWithdraw_ReportsTheReleaseFailedUntilTheNextLand(t *testing.T) {
	t.Parallel()
	const summary = "note from the owner"
	failed := call{Fn: "ReportCheck", Name: land.ReleaseCheck, Status: hub.CheckFailed, Summary: summary}
	for _, r := range []struct {
		name string
		set  func(t *testing.T, f *fixture, n int64)
		// landsAfter is whether the item lands at the next step.
		landsAfter bool
	}{
		{name: "an item whose land waits on an approval", landsAfter: true, set: func(t *testing.T, f *fixture, n int64) {
			f.hub.ScriptLand("demo", f.change(t, n), pendingApproval())
			f.step(t, n)
		}},
		{name: "an item of a red workspace with nothing reported", set: func(t *testing.T, f *fixture, _ int64) {
			f.setState(t, "demo", workspace.Red)
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			r.set(t, f, n)

			if err := f.svc.Withdraw(context.Background(), n, summary); err != nil {
				t.Fatalf("Withdraw: %v", err)
			}
			want := failed
			want.Item = n
			reports := f.released()
			if len(reports) == 0 || reports[len(reports)-1] != want {
				t.Fatalf("the reports are %+v, want the last %+v", reports, want)
			}
			if got := f.landing(t, n).Release; got != hub.CheckFailed {
				t.Errorf("Landing.Release = %q, want failed", got)
			}
			if !r.landsAfter {
				return
			}
			f.step(t, n)
			got := f.released()[len(reports):]
			if len(got) != 1 || got[0].Status != hub.CheckPassed {
				t.Errorf("the next land reported %+v, want passed first", got)
			}
			if state := f.get(t, n).State; state != item.StateVerifying {
				t.Errorf("the item is %s, want verifying", state)
			}
		})
	}
	t.Run("an item whose land is being answered", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := f.landingItem(t, "demo").Number
		hold := make(chan struct{})
		f.hub.ScriptLand("demo", f.change(t, n), hubtest.LandAnswer{
			Status: http.StatusOK, Attempt: &hubtest.Attempt{Status: "landed"}, Hold: hold,
		})
		it := f.get(t, n)
		stepped := make(chan error, 1)
		go func() { stepped <- f.landingStep(t)(context.Background(), it) }()
		eventually(t, "the hub holds the land", func() bool { return f.lands(t, n) == 1 })
		withdrawn := make(chan error, 1)
		go func() { withdrawn <- f.svc.Withdraw(context.Background(), n, summary) }()
		time.Sleep(20 * time.Millisecond)
		select {
		case err := <-withdrawn:
			t.Fatalf("Withdraw returned %v while the land was answered", err)
		default:
		}
		close(hold)
		if err := <-withdrawn; !errors.Is(err, land.ErrLanded) {
			t.Errorf("Withdraw = %v, want ErrLanded", err)
		}
		if err := <-stepped; err != nil {
			t.Errorf("the step: %v", err)
		}
		for _, c := range f.released() {
			if c.Status == hub.CheckFailed {
				t.Errorf("Withdraw reported %+v", c)
			}
		}
	})
	t.Run("a verifying item", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := f.landingItem(t, "demo").Number
		f.step(t, n)
		if err := f.svc.Withdraw(context.Background(), n, summary); !errors.Is(err, land.ErrLanded) {
			t.Errorf("Withdraw = %v, want ErrLanded", err)
		}
	})
	t.Run("a reviewing item", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		ctx := context.Background()
		it, err := f.items.Create(ctx, item.NewItem{Workspace: "demo", Text: "Greet"})
		if err != nil {
			t.Fatal(err)
		}
		for _, to := range []string{item.StateReady, item.StateImplementing, item.StateReviewing} {
			if _, err := f.items.Transition(ctx, it.Number, to, ""); err != nil {
				t.Fatal(err)
			}
		}
		err = f.svc.Withdraw(ctx, it.Number, summary)
		if err == nil || errors.Is(err, land.ErrLanded) {
			t.Errorf("Withdraw = %v, want an error that is not ErrLanded", err)
		}
		if got := f.impl.reports(); len(got) != 0 {
			t.Errorf("Withdraw reported %+v, want nothing", got)
		}
	})
}

func TestStep_KeepsTheStoredReleaseAsTheHubHoldsIt(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// earlier is whether a first land failed with the release passed
		// on version 2, so that the step reports it on a version 3.
		earlier bool
		// during runs while the step's report of the release passed is
		// at the hub and not yet stored, and returns what to wait for
		// before the hub and the store are compared; end ends the step's
		// context.
		during func(t *testing.T, f *fixture, end context.CancelFunc) <-chan error
	}{
		{name: "a pass that finds the workspace red meanwhile", earlier: true, during: func(t *testing.T, f *fixture, _ context.CancelFunc) <-chan error {
			f.setState(t, "demo", workspace.Red)
			waits := make(chan struct{})
			f.svc.OnReleaseWait(func(int64) { close(waits) })
			done := make(chan error, 1)
			go func() { done <- f.svc.Pass(context.Background()) }()
			select {
			case <-done:
				// The pass did not wait for the report: it is over.
				over := make(chan error, 1)
				close(over)
				return over
			case <-waits:
				return done
			}
		}},
		{name: "the step's context ending", during: func(t *testing.T, f *fixture, end context.CancelFunc) <-chan error {
			end()
			done := make(chan error, 1)
			close(done)
			return done
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			number := f.change(t, n)
			version := 2
			if r.earlier {
				f.landFails(t, n, 1)
				f.step(t, n)
				rec, err := f.changes.Get(context.Background(), n)
				if err != nil {
					t.Fatal(err)
				}
				f.hub.Repository("acme", rec.Fork).AddCommitTo(t, rec.Branch, map[string]string{"more.go": "package main\n"}, "More")
				version = 3
				for _, check := range []string{"nightshift-gate", "nightshift-review"} {
					if err := f.client.ReportCheck(context.Background(), "demo", number, check, hub.CheckPassed, version, ""); err != nil {
						t.Fatal(err)
					}
				}
				f.clock.advance(61 * time.Second)
			}

			ctx, end := context.WithCancel(context.Background())
			defer end()
			var wait <-chan error
			var once atomic.Bool
			f.impl.reported = func(_ context.Context, c call) {
				if c.Name == land.ReleaseCheck && c.Status == hub.CheckPassed && once.CompareAndSwap(false, true) {
					wait = r.during(t, f, end)
				}
			}
			_ = f.landingStep(t)(ctx, f.get(t, n))
			if wait == nil {
				t.Fatal("the step reported no release passed")
			}
			if err := <-wait; err != nil {
				t.Fatalf("Pass: %v", err)
			}
			held, _ := f.hub.Check("demo", number, land.ReleaseCheck)
			if stored := f.landing(t, n); held.Version != version || stored.ReleaseVersion != version || stored.Release != held.Status {
				t.Fatalf("the hub holds the release %s on version %d, the store %q on version %d; want the same on version %d",
					held.Status, held.Version, stored.Release, stored.ReleaseVersion, version)
			}

			// What the store says decides what is withdrawn.
			f.setState(t, "demo", workspace.Red)
			if err := f.svc.Pass(context.Background()); err != nil {
				t.Fatalf("Pass: %v", err)
			}
			held, _ = f.hub.Check("demo", number, land.ReleaseCheck)
			if stored := f.landing(t, n); held.Status != hub.CheckFailed || stored.Release != hub.CheckFailed {
				t.Errorf("in a red workspace the hub holds the release %s, the store %q; want failed in both", held.Status, stored.Release)
			}
		})
	}
}
