package health_test

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// broken lands an item of demo whose health command fails with tail, and
// calls its step once; it returns the item, its change and the incident
// the step opened, which has a repair item.
func (f *fixture) broken(t *testing.T, tail []string) (item.Item, int64, health.Incident) {
	t.Helper()
	it, _ := f.verifyingItem(t)
	rec, err := f.changes.Get(context.Background(), it.Number)
	if err != nil {
		t.Fatalf("the item's change: %v", err)
	}
	f.ws.answer(command.Result{ExitCode: 1, Tail: tail}, nil)
	if err := f.svc.VerifyStep(context.Background(), it); err != nil {
		t.Fatalf("VerifyStep of the item that breaks demo: %v", err)
	}
	inc, ok := f.incident(t)
	if !ok || inc.RepairItem == 0 {
		t.Fatalf("demo has the incident %+v (%v), want one with a repair item", inc, ok)
	}
	return f.get(t, it.Number), rec.Change, inc
}

// revertsSent is the revert requests the fake hub saw.
func (f *fixture) revertsSent() int { return len(f.hub.Sent(http.MethodPost, "/revert")) }

func TestVerifyStep_StartsOneRepairItemForTheFailedLanding(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// failRework makes the first Rework fail, so that a second call of
		// the step goes on from where the first stopped.
		failRework bool
	}{
		{name: "every call succeeds"},
		{name: "a Rework that fails once", failRework: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			it, landed := f.verifyingItem(t)
			rec, err := f.changes.Get(ctx, it.Number)
			if err != nil {
				t.Fatalf("the item's change: %v", err)
			}
			tail := lines(250)
			f.ws.answer(command.Result{ExitCode: 1, Tail: tail}, nil)
			if tc.failRework {
				f.others.failNext("Rework", 1)
			}
			// The repair item the incident named when the first thing was
			// asked of it, -1 until then.
			named := int64(-1)
			f.others.before = func(string) {
				if named == -1 {
					inc, _, _ := f.svc.Incident(ctx, "demo")
					named = inc.RepairItem
				}
			}

			err = f.svc.VerifyStep(ctx, it)
			if tc.failRework {
				if err == nil {
					t.Fatal("VerifyStep = nil with a Rework that fails, want its error")
				}
				inc, _ := f.incident(t)
				if allowed, _, err := f.svc.RepairGuard(ctx, f.get(t, inc.RepairItem)); allowed || err != nil {
					t.Errorf("RepairGuard = %v, %v before the repair has its finding, want it held", allowed, err)
				}
				err = f.svc.VerifyStep(ctx, it)
			}
			if err != nil {
				t.Fatalf("VerifyStep: %v", err)
			}
			// A later call asks nothing more of anyone.
			if err := f.svc.VerifyStep(ctx, f.get(t, it.Number)); err != nil {
				t.Fatalf("VerifyStep called again: %v", err)
			}

			inc, ok := f.incident(t)
			r := inc.RepairItem
			if !ok || r == 0 || inc.Phase != health.PhaseRepairing {
				t.Fatalf("demo has an incident %v, in %s with the repair item %d; want one in repairing with a repair item", ok, inc.Phase, r)
			}
			if named != r {
				t.Errorf("the incident named the repair item %d when the first call was asked of it, want %d", named, r)
			}
			rep := f.get(t, r)
			if rep.State != item.StateReady || rep.Parent != it.Number || rep.Kind != item.KindDefect {
				t.Errorf("the repair item is %s, of item %d, a %s; want a ready defect of item %d", rep.State, rep.Parent, rep.Kind, it.Number)
			}
			if head := fmt.Sprintf("Repair main after change %s: the health command failed on %s", rec.ChangeRef, landed); !strings.HasPrefix(rep.Source.Text, head) ||
				!strings.HasSuffix(rep.Source.Text, "line 250") {
				t.Errorf("the repair item's text is %q, want %q followed by the output", rep.Source.Text, head)
			}
			if got := f.get(t, it.Number).Children; !reflect.DeepEqual(got, []int64{r}) {
				t.Errorf("the item has the linked items %v, want the repair item %d alone", got, r)
			}
			wantCalls := []string{
				fmt.Sprintf("UsePackageOf %d %d", r, it.Number), fmt.Sprintf("SetClass %d %v", r, sched.ClassRepair),
				fmt.Sprintf("SetRepair %d true", r), fmt.Sprintf("Rework %d", r),
			}
			if tc.failRework {
				wantCalls = append(wantCalls, fmt.Sprintf("Rework %d", r))
			}
			if got := f.others.called(); !reflect.DeepEqual(got, wantCalls) {
				t.Errorf("the implementation and the landing were asked\n%q, want\n%q", got, wantCalls)
			}
			want := impl.Finding{Source: impl.SourceHealth, Text: "health command failed on " + landed + " after change " + rec.ChangeRef + " landed",
				Output: strings.Join(tail[len(tail)-health.TailLines:], "\n")}
			for i, findings := range f.others.reworked() {
				if len(findings) != 1 {
					t.Errorf("Rework %d was given %d findings, want one", i+1, len(findings))
					continue
				}
				got := findings[0]
				if got.ID == "" || got.ID != f.others.reworked()[0][0].ID {
					t.Errorf("Rework %d was given the finding id %q, want one that is the same at every call", i+1, got.ID)
				}
				if got.ID = ""; !reflect.DeepEqual(got, want) {
					t.Errorf("Rework %d was given\n%+v, want\n%+v", i+1, got, want)
				}
			}
			entries := f.entriesOf(t, it.Number, "repair")
			wantText := fmt.Sprintf("workspace demo is red; repair started for change %d", rec.Change)
			if len(entries) != 1 || entries[0].Text != wantText || !entries[0].Unread {
				t.Errorf("the item's thread holds the repair entries %+v, want the one unread %q", entries, wantText)
			}
			if allowed, reason, err := f.svc.RepairGuard(ctx, rep); !allowed || err != nil {
				t.Errorf("RepairGuard = %v, %q, %v once the repair has its finding, want it allowed", allowed, reason, err)
			}
			if n := f.revertsSent(); n != 0 {
				t.Errorf("the hub saw %d revert requests, want none", n)
			}
			for n, want := range map[int64][]int64{it.Number: {r}, r: nil} {
				if got, err := f.svc.RepairsOf(ctx, n); err != nil || !slices.Equal(got, want) {
					t.Errorf("RepairsOf(%d) = %v, %v; want %v", n, got, err, want)
				}
			}
		})
	}
}

func TestVerifyStep_VerifiesTheCommitTheRepairLandedAs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		result command.Result
		// healed is whether the repair makes main healthy; otherwise the
		// incident goes on to the revert with reason.
		healed bool
		reason string
		// fail makes the first call of the landing of that name fail once
		// the repair item's step found main healthy, after which the
		// item's step and the repair item's are called again.
		fail string
	}{
		{name: "a repair that heals main", result: command.Result{ExitCode: 0}, healed: true},
		{name: "a repair that heals main, with a removal of the repair mark that fails once", result: command.Result{ExitCode: 0},
			healed: true, fail: "SetRepair"},
		{name: "a repair whose health command fails", result: command.Result{ExitCode: 2, Tail: []string{"still broken"}}, reason: "health command exited 2"},
		{name: "a repair whose health command times out", result: command.Result{ExitCode: 137, TimedOut: true, Tail: []string{"slow"}},
			reason: "health command timed out"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			it, _, inc := f.broken(t, []string{"broken"})
			r := inc.RepairItem
			f.walk(t, r, item.StateImplementing, item.StateReviewing, item.StateLanding, item.StateVerifying)
			repaired := f.hub.LandOnDefault(t, "demo", f.openChange(t, r))
			ran, asked := len(f.ws.health()), len(f.others.called())

			// The item's own step while the repair waits to be verified.
			if err := f.svc.VerifyStep(ctx, f.get(t, it.Number)); err != nil {
				t.Fatalf("VerifyStep of the item: %v", err)
			}
			if got := f.ws.health()[ran:]; len(got) != 0 {
				t.Errorf("the item's step ran the health command %+v, want no run", got)
			}
			if got := f.others.called()[asked:]; len(got) != 0 {
				t.Errorf("the item's step asked %q, want nothing", got)
			}
			if now, _ := f.incident(t); now.Phase != health.PhaseRepairing || len(now.Runs) != len(inc.Runs) {
				t.Errorf("the item's step left the incident %+v, want it as it was", now)
			}

			f.ws.answer(tc.result, nil)
			if tc.fail != "" {
				f.others.failNext(tc.fail, 1)
				if err := f.svc.VerifyStep(ctx, f.get(t, r)); err == nil {
					t.Fatalf("VerifyStep of the repair item = nil with a %s that fails, want its error", tc.fail)
				}
				for _, n := range []int64{it.Number, r} {
					if it := f.get(t, n); it.State == item.StateVerifying {
						if err := f.svc.VerifyStep(ctx, it); err != nil {
							t.Fatalf("VerifyStep of item %d called again: %v", n, err)
						}
					}
				}
			} else if err := f.svc.VerifyStep(ctx, f.get(t, r)); err != nil {
				t.Fatalf("VerifyStep of the repair item: %v", err)
			}
			if got, want := f.ws.health()[ran:], []healthCall{{"demo", repaired, health.TailLines}}; !reflect.DeepEqual(got, want) {
				t.Errorf("RunHealth was called %+v, want once on the commit the repair landed as", got)
			}
			if n := f.revertsSent(); n != 0 {
				t.Errorf("the hub saw %d revert requests, want none", n)
			}
			if !tc.healed {
				now, ok := f.incident(t)
				last := now.Runs[len(now.Runs)-1]
				if !ok || now.Phase != health.PhaseReverting || now.Reason != tc.reason || last.Commit != repaired ||
					!reflect.DeepEqual(last.Output, tc.result.Tail) {
					t.Errorf("demo has the incident %+v (%v), want one in reverting with the reason %q and the run on %s with its output",
						now, ok, tc.reason, repaired)
				}
				if got := f.ws.state("demo"); got != workspace.Red {
					t.Errorf("demo is %s, want red", got)
				}
				for _, n := range []int64{it.Number, r} {
					if st := f.get(t, n).State; st != item.StateVerifying {
						t.Errorf("item %d is %s, want verifying", n, st)
					}
				}
				if f.verified(t, repaired) {
					t.Errorf("the repair's commit %s is named verified, want it not named", repaired)
				}
				return
			}
			if !f.verified(t, repaired) {
				t.Errorf("the repair's commit %s is not named verified, want it named", repaired)
			}
			if got, want := f.ws.setStates(), []workspace.State{workspace.Red, workspace.Green}; !reflect.DeepEqual(got, want) {
				t.Errorf("demo was set %v, want red and then green", got)
			}
			for _, n := range []int64{it.Number, r} {
				if st := f.get(t, n).State; st != item.StatePublishing {
					t.Errorf("item %d is %s, want publishing", n, st)
				}
			}
			if got := f.others.called(); got[len(got)-1] != fmt.Sprintf("SetRepair %d false", r) {
				t.Errorf("the last call asked is %q, want the repair mark removed", got[len(got)-1])
			}
			if now, ok := f.incident(t); ok {
				t.Errorf("demo has the incident %+v, want it closed", now)
			}
			if got, want := f.entries(t, it.Number, "health"), []string{"health command passed on " + repaired}; !reflect.DeepEqual(got, want) {
				t.Errorf("the item's thread holds the health entries %q, want %q", got, want)
			}
			if got, want := f.entries(t, it.Number, "workspace_green"), []string{"workspace demo is green again"}; !reflect.DeepEqual(got, want) {
				t.Errorf("the item's thread holds the workspace_green entries %q, want %q", got, want)
			}
		})
	}
}

func TestVerifyStep_EndsARepairThatWaitsOnADecisionOrIsAbandoned(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// to is the states the repair item is walked through from ready.
		to []string
		// kind is the decision the repair item waits on, empty for none.
		kind    string
		abandon bool
		// reason is the incident's reason once the repair ended; empty for
		// a repair that is left alone.
		reason string
	}{
		{name: "a session that failed twice", to: []string{item.StateImplementing}, kind: "session_failed", reason: "session failed twice"},
		{name: "a review that ended in disagreement", to: []string{item.StateImplementing, item.StateReviewing}, kind: "review_disagreement",
			reason: "review disagreement"},
		{name: "a blocked implementation", to: []string{item.StateImplementing}, kind: "blocked", reason: "repair stopped: blocked"},
		{name: "a repair the person abandoned", abandon: true, reason: "repair abandoned"},
		{name: "an approval of its landing", to: []string{item.StateImplementing, item.StateReviewing, item.StateLanding}, kind: "approval"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			for _, kind := range []string{"session_failed", "review_disagreement", "blocked", "approval"} {
				if err := f.inbox.RegisterKind(inbox.Kind{Name: kind, Options: []inbox.Option{{Key: "go", Does: "goes on"}}}); err != nil {
					t.Fatalf("RegisterKind(%s): %v", kind, err)
				}
			}
			it, number, inc := f.broken(t, []string{"broken"})
			r := f.walk(t, inc.RepairItem, tc.to...)
			var d inbox.Decision
			if tc.kind != "" {
				var err error
				if d, err = f.inbox.Open(ctx, inbox.OpenRequest{Kind: tc.kind, Thread: r.Thread, Question: "Go on?", Recommended: "go"}); err != nil {
					t.Fatalf("opening the %s decision: %v", tc.kind, err)
				}
			}
			if tc.abandon {
				if _, err := f.items.Abandon(ctx, r.Number, "the person gave up on it"); err != nil {
					t.Fatalf("Abandon: %v", err)
				}
			}

			if err := f.svc.VerifyStep(ctx, f.get(t, it.Number)); err != nil {
				t.Fatalf("VerifyStep: %v", err)
			}
			if n := f.revertsSent(); n != 0 {
				t.Errorf("the call that ends the repair sent %d revert requests, want none", n)
			}
			// The next call goes on to the revert, of the item's change
			// alone, since the repair's never landed.
			if err := f.svc.VerifyStep(ctx, f.get(t, it.Number)); err != nil {
				t.Fatalf("VerifyStep called again: %v", err)
			}

			now, ok := f.incident(t)
			if got := f.get(t, it.Number).Children; !reflect.DeepEqual(got, []int64{r.Number}) {
				t.Errorf("the item has the linked items %v, want the repair item %d alone", got, r.Number)
			}
			wantReverts := []int64{number}
			if tc.reason == "" {
				wantReverts = nil
			}
			if got := f.revertsAsked(); !slices.Equal(got, wantReverts) {
				t.Errorf("the hub was asked to revert the changes %v, want %v", got, wantReverts)
			}
			if tc.reason == "" {
				if got, err := f.inbox.Decision(ctx, d.ID); err != nil || got.State != inbox.StateOpen {
					t.Errorf("the %s decision is %+v (%v), want it open", tc.kind, got, err)
				}
				if st := f.get(t, r.Number).State; st != tc.to[len(tc.to)-1] {
					t.Errorf("the repair item is %s, want it left %s", st, tc.to[len(tc.to)-1])
				}
				if !ok || now.Phase != health.PhaseRepairing {
					t.Errorf("demo has the incident %+v (%v), want it repairing", now, ok)
				}
				return
			}
			if open, err := f.inbox.OpenDecisions(ctx, r.Number); err != nil || len(open) != 0 {
				t.Errorf("the repair item has the open decisions %+v (%v), want none", open, err)
			}
			if tc.kind != "" {
				if got, err := f.inbox.Decision(ctx, d.ID); err != nil || got.State != inbox.StateClosed ||
					got.ClosedReason != "repair ended; the landing is reverted" {
					t.Errorf("the %s decision is %s with the reason %q (%v), want it closed with %q", tc.kind, got.State, got.ClosedReason, err,
						"repair ended; the landing is reverted")
				}
			}
			if st := f.get(t, r.Number).State; st != item.StateAbandoned {
				t.Errorf("the repair item is %s, want abandoned", st)
			}
			if !ok || now.Phase != health.PhaseReverting || now.Reason != tc.reason {
				t.Errorf("demo has the incident %+v (%v), want it reverting with the reason %q", now, ok, tc.reason)
			}
		})
	}
}
