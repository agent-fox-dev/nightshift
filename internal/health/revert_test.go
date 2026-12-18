package health_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// reverting is an incident in reverting: the item whose landing failed,
// its change and the commit it landed as, the repair item and, for a
// repair that landed, its change and the commit it landed as.
type reverting struct {
	it           item.Item
	change       int64
	commit       string
	repair       int64
	repairChange int64
	repaired     string
}

// endedRepair breaks demo with an item whose health command fails with
// the output tail and ends its repair: through a decision of kind on the
// repair item, or by abandoning it when kind is empty. The repair's
// change never landed.
func (f *fixture) endedRepair(t *testing.T, kind string, tail []string) reverting {
	t.Helper()
	ctx := context.Background()
	it, number, inc := f.broken(t, tail)
	if kind == "" {
		if _, err := f.items.Abandon(ctx, inc.RepairItem, "the person gave up on it"); err != nil {
			t.Fatalf("Abandon: %v", err)
		}
	} else {
		if err := f.inbox.RegisterKind(inbox.Kind{Name: kind, Options: []inbox.Option{{Key: "go", Does: "goes on"}}}); err != nil {
			t.Fatalf("RegisterKind(%s): %v", kind, err)
		}
		r := f.walk(t, inc.RepairItem, item.StateImplementing)
		if _, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: kind, Thread: r.Thread, Question: "Go on?", Recommended: "go"}); err != nil {
			t.Fatalf("opening the %s decision: %v", kind, err)
		}
	}
	if err := f.svc.VerifyStep(ctx, f.get(t, it.Number)); err != nil {
		t.Fatalf("VerifyStep that ends the repair: %v", err)
	}
	if now, _ := f.incident(t); now.Phase != health.PhaseReverting {
		t.Fatalf("the incident is %s, want reverting", now.Phase)
	}
	return reverting{it: f.get(t, it.Number), change: number, commit: inc.Commit, repair: inc.RepairItem}
}

// failedRepair breaks demo with an item whose health command fails with
// the output tail, lands its repair item's change and has the health
// command exit 2 on the commit it landed as.
func (f *fixture) failedRepair(t *testing.T, tail []string) reverting {
	t.Helper()
	it, number, inc := f.broken(t, tail)
	r := inc.RepairItem
	f.walk(t, r, item.StateImplementing, item.StateReviewing, item.StateLanding, item.StateVerifying)
	repairChange := f.openChange(t, r)
	repaired := f.hub.LandOnDefault(t, "demo", repairChange)
	f.ws.answer(command.Result{ExitCode: 2, Tail: []string{"still broken"}}, nil)
	if err := f.svc.VerifyStep(context.Background(), f.get(t, r)); err != nil {
		t.Fatalf("VerifyStep of the repair item: %v", err)
	}
	if now, _ := f.incident(t); now.Phase != health.PhaseReverting {
		t.Fatalf("the incident is %s, want reverting", now.Phase)
	}
	return reverting{it: f.get(t, it.Number), change: number, commit: inc.Commit, repair: r, repairChange: repairChange, repaired: repaired}
}

// drive calls the step of each of the items ns that is verifying, three
// times over, and fails the test at an error.
func (f *fixture) drive(t *testing.T, ns ...int64) {
	t.Helper()
	for range 3 {
		for _, n := range ns {
			it := f.get(t, n)
			if it.State != item.StateVerifying {
				continue
			}
			if err := f.svc.VerifyStep(context.Background(), it); err != nil {
				t.Fatalf("VerifyStep of item %d: %v", n, err)
			}
		}
	}
}

// revertsAsked is the changes of demo whose revert the hub was asked for,
// in order.
func (f *fixture) revertsAsked() []int64 {
	var out []int64
	for _, r := range f.hub.Sent(http.MethodPost, "/revert") {
		rest, ok := strings.CutPrefix(r.Path, "/api/v1/workspaces/demo/changes/")
		if !ok {
			continue
		}
		n, _ := strconv.ParseInt(strings.TrimSuffix(rest, "/revert"), 10, 64)
		out = append(out, n)
	}
	return out
}

func TestVerifyStep_RevertsTheLandingTheRepairDidNotHeal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// kind ends the repair through a decision of that kind; landed
		// lands the repair's change instead, on which the health command
		// fails.
		kind   string
		landed bool
		// reverted is whether the hub holds the reverting change of the
		// item's change before the incident asks for it.
		reverted bool
		reason   string
	}{
		{name: "a session that failed twice", kind: "session_failed", reason: "session failed twice"},
		{name: "a review that ended in disagreement", kind: "review_disagreement", reason: "review disagreement"},
		{name: "a repair that landed and did not heal main", landed: true, reason: "health command exited 2"},
		{name: "a reverting change the hub already holds", kind: "session_failed", reverted: true, reason: "session failed twice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			var rv reverting
			if tc.landed {
				rv = f.failedRepair(t, []string{"broken"})
			} else {
				rv = f.endedRepair(t, tc.kind, []string{"broken"})
			}
			var held hub.Change
			if tc.reverted {
				var err error
				if held, err = f.client.Revert(ctx, "demo", rv.change); err != nil {
					t.Fatalf("Revert: %v", err)
				}
			}
			asked := len(f.revertsAsked())
			// The number of revert requests sent when each land was asked.
			var landsAt []int
			f.others.before = func(fn string) {
				if fn == "LandChange" {
					landsAt = append(landsAt, len(f.revertsAsked())-asked)
				}
			}
			f.others.answerLand(landed("reverted-first"), landed("reverted-second"))
			f.ws.answer(command.Result{ExitCode: 0}, nil)

			f.drive(t, rv.it.Number, rv.repair)

			wantAsked, wantLandsAt := []int64{rv.change}, []int{1}
			text := fmt.Sprintf("repair did not help (%s); reverting change %d", tc.reason, rv.change)
			if tc.landed {
				wantAsked, wantLandsAt = []int64{rv.repairChange, rv.change}, []int{1, 2}
				text = fmt.Sprintf("repair did not help (%s); reverting change %d and change %d", tc.reason, rv.repairChange, rv.change)
			}
			if got := f.revertsAsked()[asked:]; !slices.Equal(got, wantAsked) {
				t.Errorf("the hub was asked to revert the changes %v, want %v", got, wantAsked)
			}
			if !slices.Equal(landsAt, wantLandsAt) {
				t.Errorf("the lands were asked after %v revert requests, want after %v", landsAt, wantLandsAt)
			}
			entries := f.entriesOf(t, rv.it.Number, "revert")
			if len(entries) != 1 || entries[0].Text != text || !entries[0].Unread {
				t.Errorf("the item's thread holds the revert entries %+v, want the one unread %q", entries, text)
			}
			if tc.reverted {
				want := fmt.Sprintf("LandChange demo %d %d", held.Number, held.Version)
				if !slices.Contains(f.others.called(), want) {
					t.Errorf("the landing was asked %q, want %q for the reverting change the hub held", f.others.called(), want)
				}
			}
		})
	}
}

func TestVerifyStep_ReportsTheChecksOfAReversionBeforeItsLand(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	rv := f.failedRepair(t, []string{"broken"})
	// The number of checks reported when each land was asked.
	var checksAt []int
	f.others.before = func(fn string) {
		if fn == "LandChange" {
			checksAt = append(checksAt, len(f.hub.Sent(http.MethodPut, "")))
		}
	}
	f.others.answerLand(landAnswer{err: errors.New("the hub gave no answer")}, landed("reverted-repair"))

	if err := f.svc.VerifyStep(ctx, f.get(t, rv.it.Number)); err == nil {
		t.Fatal("VerifyStep = nil with a land the hub did not answer, want its error")
	}
	if err := f.svc.VerifyStep(ctx, f.get(t, rv.it.Number)); err != nil {
		t.Fatalf("VerifyStep: %v", err)
	}

	inc, ok := f.incident(t)
	if !ok || len(inc.Reverts) != 2 {
		t.Fatalf("demo has the incident %+v (%v), want one with two reverting changes", inc, ok)
	}
	first, second := inc.Reverts[0], inc.Reverts[1]
	if first.Of != rv.repairChange || first.LandedSHA != "reverted-repair" || second.Of != rv.change || second.Change == 0 {
		t.Errorf("the incident's reverting changes are %+v, want the repair's change reverted and landed first, then the item's", inc.Reverts)
	}
	wantLands := []string{
		fmt.Sprintf("LandChange demo %d 1", first.Change), fmt.Sprintf("LandChange demo %d 1", first.Change),
		fmt.Sprintf("LandChange demo %d 1", second.Change),
	}
	var lands []string
	for _, c := range f.others.called() {
		if strings.HasPrefix(c, "LandChange") {
			lands = append(lands, c)
		}
	}
	if !slices.Equal(lands, wantLands) {
		t.Errorf("the lands asked are %q, want %q", lands, wantLands)
	}
	if want := []int{3, 3, 6}; !slices.Equal(checksAt, want) {
		t.Errorf("the lands were asked after %v checks were reported, want after %v", checksAt, want)
	}
	summary := "revert after failed health command on " + rv.commit
	for _, n := range []int64{first.Change, second.Change} {
		want := []hubtest.Check{
			{Name: "nightshift-gate", Status: hub.CheckPassed, Version: 1, Summary: summary},
			{Name: "nightshift-release", Status: hub.CheckPassed, Version: 1, Summary: summary},
			{Name: "nightshift-review", Status: hub.CheckPassed, Version: 1, Summary: summary},
		}
		if got := f.hub.Checks("demo", n); !reflect.DeepEqual(got, want) {
			t.Errorf("the checks of the reverting change %d are %+v, want %+v", n, got, want)
		}
	}
}

func TestVerifyStep_AsksAnUrgentApprovalOfAReversionThePolicyHolds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	rv := f.endedRepair(t, "", []string{"broken"})
	reqs := []hub.Requirement{{Rule: "nightshift-1", Approvals: hub.Approvals{Required: 1}}}
	f.others.answerLand(landAnswer{out: land.Outcome{Kind: land.KindPendingApproval, Requirements: reqs}}, landed("reverted"))
	f.ws.answer(command.Result{ExitCode: 0}, nil)

	if err := f.svc.VerifyStep(ctx, f.get(t, rv.it.Number)); err != nil {
		t.Fatalf("VerifyStep: %v", err)
	}

	inc, _ := f.incident(t)
	if len(inc.Reverts) != 1 || inc.Reverts[0].Change == 0 {
		t.Fatalf("the incident's reverting changes are %+v, want the one of change %d", inc.Reverts, rv.change)
	}
	reverting := inc.Reverts[0].Change
	want := []land.ApprovalRequest{{Item: rv.it.Number, Workspace: "demo", Change: reverting, Version: 1, Requirements: reqs, Owner: "revert"}}
	if got := f.others.approvalsAsked(); !reflect.DeepEqual(got, want) {
		t.Errorf("OpenApproval was asked %+v, want %+v", got, want)
	}
	open, err := f.inbox.OpenDecisions(ctx, rv.it.Number)
	if err != nil || len(open) != 1 || open[0].Kind != land.KindApproval || !open[0].Urgent {
		t.Fatalf("the item has the open decisions %+v (%v), want one urgent approval", open, err)
	}
	if st := f.ws.state("demo"); st != workspace.Red {
		t.Errorf("demo is %s while the approval is open, want red", st)
	}
	if err := f.svc.VerifyStep(ctx, f.get(t, rv.it.Number)); err != nil {
		t.Fatalf("VerifyStep while the approval is open: %v", err)
	}
	if a, l := f.others.count("OpenApproval"), f.others.count("LandChange"); a != 1 || l != 1 {
		t.Errorf("while the approval is open OpenApproval was asked %d times and LandChange %d, want once each", a, l)
	}

	if _, err := f.inbox.Answer(ctx, open[0].ID, inbox.Answer{Option: land.OptionApprove}); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	f.others.answer(t, rv.it.Number, reverting, 1, land.OptionApprove)
	if err := f.svc.VerifyStep(ctx, f.get(t, rv.it.Number)); err != nil {
		t.Fatalf("VerifyStep after the approval: %v", err)
	}

	land := fmt.Sprintf("LandChange demo %d 1", reverting)
	var lands []string
	for _, c := range f.others.called() {
		if strings.HasPrefix(c, "LandChange") {
			lands = append(lands, c)
		}
	}
	if !slices.Equal(lands, []string{land, land}) {
		t.Errorf("the lands asked are %q, want the same land twice: %q", lands, land)
	}
	if n := f.others.count("OpenApproval"); n != 1 {
		t.Errorf("OpenApproval was asked %d times, want once", n)
	}
}

func TestVerifyStep_MakesTheWorkspaceGreenOnceTheRevertsHealIt(t *testing.T) {
	t.Parallel()
	imported := "item %d was reverted; its package was imported and has no plan to approve again: abandon it and import a corrected package"
	cases := []struct {
		name string
		// landed is a repair whose change landed and is reverted too.
		landed bool
		// reopen is the error of the first Reopen, nil for none.
		reopen error
	}{
		{name: "the reverts of the repair and of the item heal main", landed: true},
		{name: "a Reopen the hub fails once", reopen: &hub.Error{Status: http.StatusBadGateway, ErrorType: "upstream_error"}},
		{name: "an item whose package was imported", reopen: fmt.Errorf("item 1: %w", plan.ErrNotFound)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			tail := []string{"broken", "really"}
			var rv reverting
			if tc.landed {
				rv = f.failedRepair(t, tail)
				f.others.answerLand(landed("reverted-repair"))
			} else {
				rv = f.endedRepair(t, "", tail)
			}
			f.others.answerLand(landed("healthy"))
			f.ws.answer(command.Result{ExitCode: 0}, nil)
			if tc.reopen != nil {
				f.others.failReopen(tc.reopen)
			}
			n := rv.it.Number

			err := f.svc.VerifyStep(ctx, f.get(t, n))
			if tc.reopen != nil && !errors.Is(tc.reopen, plan.ErrNotFound) {
				if err == nil {
					t.Fatal("VerifyStep = nil with a Reopen that fails, want its error")
				}
				if _, ok := f.incident(t); !ok {
					t.Fatal("the incident is closed after a Reopen that failed, want it open")
				}
				err = f.svc.VerifyStep(ctx, f.get(t, n))
			}
			if err != nil {
				t.Fatalf("VerifyStep: %v", err)
			}
			f.drive(t, n, rv.repair)

			runs := f.ws.health()
			if got, want := runs[len(runs)-1], (healthCall{"demo", "healthy", health.TailLines}); got != want {
				t.Errorf("the last health command ran %+v, want %+v", got, want)
			}
			if st := f.ws.state("demo"); st != workspace.Green {
				t.Errorf("demo is %s, want green", st)
			}
			// Once the reverts healed main nothing turns it red again.
			sets := f.ws.setStates()
			if i := slices.Index(sets, workspace.Green); i < 0 || slices.Contains(sets[i:], workspace.Red) {
				t.Errorf("demo was set %v, want it never red after green", sets)
			}
			if !f.verified(t, "healthy") {
				t.Error("the commit the last revert landed as is not named verified, want it named")
			}
			if inc, ok := f.incident(t); ok {
				t.Errorf("demo has the incident %+v, want it closed", inc)
			}
			if st := f.get(t, n).State; st != item.StateAwaitingApproval {
				t.Errorf("the item is %s, want awaiting_approval", st)
			}
			if st := f.get(t, rv.repair).State; st != item.StateAbandoned {
				t.Errorf("the repair item is %s, want abandoned", st)
			}
			if got := f.others.called(); !slices.Contains(got, fmt.Sprintf("SetRepair %d false", rv.repair)) {
				t.Errorf("the landing was asked %q, want the repair mark removed", got)
			}
			if got, want := f.entries(t, n, "health"), []string{"health command passed on healthy"}; !reflect.DeepEqual(got, want) {
				t.Errorf("the item's thread holds the health entries %q, want %q", got, want)
			}
			if got, want := f.entries(t, n, "workspace_green"), []string{"workspace demo is green again"}; !reflect.DeepEqual(got, want) {
				t.Errorf("the item's thread holds the workspace_green entries %q, want %q", got, want)
			}
			wantReopen := reopenCall{n, "reverted after failed health command", []plan.Evidence{
				{Label: "health command output", Text: "broken\nreally"}, {Label: "failed on", Text: rv.commit},
			}}
			calls := 1
			if tc.reopen != nil && !errors.Is(tc.reopen, plan.ErrNotFound) {
				calls = 2
			}
			got := f.others.reopened()
			if len(got) != calls {
				t.Fatalf("Reopen was called %d times, want %d", len(got), calls)
			}
			for _, c := range got {
				if !reflect.DeepEqual(c, wantReopen) {
					t.Errorf("Reopen was called with %+v, want %+v", c, wantReopen)
				}
			}
			reverts := f.entriesOf(t, n, "revert")
			if errors.Is(tc.reopen, plan.ErrNotFound) {
				if want := fmt.Sprintf(imported, n); len(reverts) == 0 || reverts[len(reverts)-1].Text != want || !reverts[len(reverts)-1].Unread {
					t.Errorf("the item's revert entries are %+v, want the last one the unread %q", reverts, want)
				}
			} else if len(reverts) != 1 {
				t.Errorf("the item's thread holds the revert entries %+v, want one", reverts)
			}
		})
	}
}

func TestVerifyStep_GoesOnWithAnIncidentAfterARestart(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	rv := f.failedRepair(t, []string{"broken"})
	// The daemon stops once the repair's reverting change has landed,
	// before the item's change is reverted: the hub is gone at the next
	// request.
	stopped := false
	f.others.before = func(fn string) {
		if fn == "LandChange" && !stopped {
			stopped = true
			f.hub.Stop()
		}
	}
	f.others.answerLand(landed("reverted-repair"))
	if err := f.svc.VerifyStep(ctx, f.get(t, rv.it.Number)); err == nil {
		t.Fatal("VerifyStep = nil with the hub gone, want an error")
	}
	before, ok := f.incident(t)
	if !ok || len(before.Reverts) == 0 || before.Reverts[0].LandedSHA != "reverted-repair" {
		t.Fatalf("before the restart demo has the incident %+v (%v), want the repair's revert landed", before, ok)
	}
	asked := len(f.revertsAsked())

	f.restart(t)
	if err := f.svc.VerifyStep(ctx, f.get(t, rv.it.Number)); err != nil {
		t.Fatalf("VerifyStep after the restart: %v", err)
	}

	items, err := f.items.List(ctx, item.Filter{Workspace: "demo"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var numbers []int64
	for _, it := range items {
		numbers = append(numbers, it.Number)
	}
	slices.Sort(numbers)
	if want := []int64{rv.it.Number, rv.repair}; !slices.Equal(numbers, want) {
		t.Errorf("demo holds the items %v, want the item and its repair item %v", numbers, want)
	}
	if got := f.revertsAsked()[asked:]; !slices.Equal(got, []int64{rv.change}) {
		t.Errorf("after the restart the hub was asked to revert %v, want the item's change %d alone", got, rv.change)
	}
	if got := f.revertsAsked(); !slices.Equal(got, []int64{rv.repairChange, rv.change}) {
		t.Errorf("the hub was asked to revert %v, want each change once: %v", got, []int64{rv.repairChange, rv.change})
	}
	after, ok := f.incident(t)
	if !ok || after.Phase != health.PhaseReverting || after.ID != before.ID || !reflect.DeepEqual(after.Output, before.Output) ||
		!reflect.DeepEqual(after.Runs, before.Runs) || after.RepairItem != before.RepairItem {
		t.Errorf("after the restart demo has the incident %+v (%v), want the one of before %+v, reverting", after, ok, before)
	}
	if len(after.Reverts) != 2 || after.Reverts[0] != before.Reverts[0] || after.Reverts[1].Of != rv.change || after.Reverts[1].Change == 0 {
		t.Errorf("after the restart the reverting changes are %+v, want the landed one of before and one of the item's change", after.Reverts)
	}
}

func TestVerifyStep_ClosesAnIncidentWhoseItemsLeftVerifying(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// stop heals demo's incident and leaves it open with its items out
		// of verifying, as a stop before its close does; it returns
		// another item of demo in verifying and what lets the store go on.
		stop func(t *testing.T, f *fixture) (item.Item, func())
	}{
		{"a revert that healed main, its item reopened", func(t *testing.T, f *fixture) (item.Item, func()) {
			rv := f.endedRepair(t, "", []string{"broken"})
			other, _ := f.verifyingItem(t)
			f.others.answerLand(landed("healthy"))
			f.ws.answer(command.Result{ExitCode: 0}, nil)
			f.others.failReopen(errors.New("the daemon stopped"))
			if err := f.svc.VerifyStep(context.Background(), f.get(t, rv.it.Number)); err == nil {
				t.Fatal("VerifyStep = nil with a Reopen that fails, want its error")
			}
			// The item left verifying, as a Reopen that succeeded moves it,
			// and the daemon stopped before the incident was closed.
			f.walk(t, rv.it.Number, item.StateAwaitingApproval)
			return other, func() {}
		}},
		{"a repair that healed main, both items publishing", func(t *testing.T, f *fixture) (item.Item, func()) {
			_, _, inc := f.broken(t, []string{"broken"})
			other, _ := f.verifyingItem(t)
			r := inc.RepairItem
			f.walk(t, r, item.StateImplementing, item.StateReviewing, item.StateLanding, item.StateVerifying)
			f.hub.LandOnDefault(t, "demo", f.openChange(t, r))
			f.ws.answer(command.Result{ExitCode: 0}, nil)
			resume := storetest.StopAt(t, f.store, "UPDATE OF phase ON health_incidents", "NEW.phase = 'closed'")
			if err := f.svc.VerifyStep(context.Background(), f.get(t, r)); err == nil {
				t.Fatal("VerifyStep of the repair item = nil with a close the store refused, want its error")
			}
			for _, n := range []int64{inc.Item, r} {
				if st := f.get(t, n).State; st != item.StatePublishing {
					t.Fatalf("item %d is %s after the stop, want publishing", n, st)
				}
			}
			return other, resume
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			other, resume := tc.stop(t, f)
			resume()
			if _, ok := f.incident(t); !ok {
				t.Fatal("demo has no open incident after the stop, want the one the stop left")
			}
			ran := len(f.ws.health())

			if err := f.svc.VerifyStep(ctx, f.get(t, other.Number)); err != nil {
				t.Fatalf("VerifyStep of another item: %v", err)
			}

			if inc, ok := f.incident(t); ok {
				t.Errorf("demo has the incident %+v, want it closed", inc)
			}
			if got := f.ws.health()[ran:]; len(got) != 0 {
				t.Errorf("the other item's step ran the health command %+v, want it to wait one more call", got)
			}
			head, err := f.client.Workspace(ctx, "demo")
			if err != nil {
				t.Fatalf("Workspace: %v", err)
			}
			if err := f.svc.VerifyStep(ctx, f.get(t, other.Number)); err != nil {
				t.Fatalf("VerifyStep of another item again: %v", err)
			}
			if got := f.ws.health()[ran:]; len(got) != 1 || got[0].Commit != head.HeadSHA {
				t.Errorf("the other item's next step ran the health command %+v, want once on the head %s", got, head.HeadSHA)
			}
			if st := f.get(t, other.Number).State; st != item.StatePublishing {
				t.Errorf("the other item is %s, want publishing", st)
			}
		})
	}
}
