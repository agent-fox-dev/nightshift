package plan_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

func TestSteps_ReadyAnAgreedPlanThatNeedsNoApprovalAndAskThePersonOtherwise(t *testing.T) {
	t.Parallel()
	// agreed scripts a planner that pushes the package and a reviewer that
	// agrees; objected a reviewer that objects in each of the three rounds.
	agreed := func(t *testing.T, f *fixture, n int64) {
		f.thenPlanner(t, n, "s-1", plannerPackage(t, pkgGreeting), written())
		f.thenReview(session.VerdictAgree)
	}
	objected := func(t *testing.T, f *fixture, n int64) {
		f.thenPlanner(t, n, "s-1", plannerPackage(t, pkgGreeting), written())
		for range 3 {
			f.thenReview(session.VerdictObject, session.Finding{Text: "x"})
			f.thenRevision(t, n, nil)
		}
	}
	for _, r := range []struct {
		name string
		// make creates the item in new.
		make   func(t *testing.T, f *fixture) item.Item
		script func(t *testing.T, f *fixture, n int64)
		// wantReady is whether the item goes on without the person;
		// otherwise it waits on one plan decision that recommends
		// wantRecommended.
		wantReady       bool
		wantRecommended string
	}{
		{
			name: "an item created without the plan's approval, agreed to",
			make: func(t *testing.T, f *fixture) item.Item {
				return f.text(t, "demo", item.KindChangeRequest, withoutApproval)
			},
			script: agreed, wantReady: true,
		},
		{
			name: "a linked item whose plan was asked for without the approval, agreed to",
			make: func(t *testing.T, f *fixture) item.Item {
				it := f.linked(t, item.KindDefect)
				if a := f.post(t, planPath(it.Number), `{"no_plan_approval": true}`); a.status != http.StatusOK {
					t.Fatalf("asking for the plan of item %d answered %d %s", it.Number, a.status, a.raw)
				}
				return it
			},
			script: agreed, wantReady: true,
		},
		{
			name:   "an item whose plan needs the approval, agreed to",
			make:   func(t *testing.T, f *fixture) item.Item { return f.text(t, "demo", item.KindChangeRequest) },
			script: agreed, wantRecommended: "approve",
		},
		{
			name: "an item created without the plan's approval, objected to the end",
			make: func(t *testing.T, f *fixture) item.Item {
				return f.text(t, "demo", item.KindChangeRequest, withoutApproval)
			},
			script: objected, wantRecommended: "revise",
		},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, activating(t, &command.Runner{}))
			f.setSpecs(t, "01_a", "02_b", "03_c", "04_d")
			n := r.make(t, f).Number
			r.script(t, f, n)

			it := f.toRest(t, n)

			rec, err := f.changes.Get(context.Background(), n)
			if err != nil {
				t.Fatalf("the item's change: %v", err)
			}
			accepted := f.stored(t, n).Head
			head := f.hub.Ref(forkOf(n), branchOf(n))
			decisions := f.plans(t, n)
			if !r.wantReady {
				if it.State != item.StateAwaitingApproval {
					t.Errorf("the item is %s, want awaiting_approval", it.State)
				}
				if len(decisions) != 1 || decisions[0].State != inbox.StateOpen || decisions[0].Recommended != r.wantRecommended {
					t.Errorf("the item has the plan decisions %+v, want one open that recommends %s", decisions, r.wantRecommended)
				}
				if head != accepted {
					t.Errorf("the item's branch is at %s, want it left at the accepted %s: nothing is activated", head, accepted)
				}
				if got := f.entries(t, n, "plan_approved"); len(got) != 0 {
					t.Errorf("the thread holds the entries plan_approved %q, want none", got)
				}
				return
			}
			if it.State != item.StateReady {
				t.Fatalf("the item is %s, want ready", it.State)
			}
			if len(decisions) != 0 || it.WaitingOn != nil {
				t.Errorf("the item has the plan decisions %+v and waits on %+v, want no decision ever opened", decisions, it.WaitingOn)
			}
			if got, want := f.entries(t, n, "plan_approved"), []string{"plan approved at creation: " + rec.ChangeURL}; !slices.Equal(got, want) || rec.ChangeURL == "" {
				t.Errorf("the entries plan_approved are %q, want %q", got, want)
			}
			moves := f.entries(t, n, "state")
			if len(moves) == 0 || moves[len(moves)-1] != "planning -> ready: plan approved at creation" {
				t.Errorf("the item's moves are %q, want the last from planning to ready because the plan was approved at creation", moves)
			}
			for _, move := range moves {
				if strings.Contains(move, item.StateAwaitingApproval) {
					t.Errorf("the item moved %q, want it never in awaiting_approval", move)
				}
			}
			if head == accepted || f.forkGit(t, n, "rev-parse", head+"^") != accepted {
				t.Fatalf("the item's branch is at %s, want one commit on top of the accepted %s", head, accepted)
			}
			if spec := f.packageAt(t, n, head); spec.Status != "active" || spec.IntentHash == nil {
				t.Errorf("the package at the branch's head has the status %q and the intent hash %v, want it active with one", spec.Status, spec.IntentHash)
			}
			if p := f.stored(t, n); p.Answer != nil || p.Decision != 0 || len(p.Evidence) != 0 {
				t.Errorf("the plan holds the answer %+v, the decision %d and the evidence %+v, want none", p.Answer, p.Decision, p.Evidence)
			}
		})
	}
}

func TestSteps_AskThePersonWhenAPlanThatNeedsNoApprovalCannotBeActivated(t *testing.T) {
	t.Parallel()
	f := newFixture(t, activating(t, &command.Runner{}))
	f.setSpecs(t, "01_a", "02_b", "03_c", "04_d")
	n := f.text(t, "demo", item.KindChangeRequest, withoutApproval).Number
	// A package without an intent validates and is accepted; it cannot be
	// activated.
	f.thenPlanner(t, n, "s-1", plannerPackage(t, pkgNoIntent), written())
	f.thenReview(session.VerdictAgree)

	it := f.toRest(t, n)

	if it.State != item.StateAwaitingApproval {
		t.Fatalf("the item is %s, want awaiting_approval", it.State)
	}
	if moves := f.entries(t, n, "state"); moves[len(moves)-1] != "planning -> awaiting_approval: activation failed" {
		t.Errorf("the item's moves are %q, want the last to awaiting_approval because the activation failed", moves)
	}
	ds := f.plans(t, n)
	if len(ds) != 1 || ds[0].State != inbox.StateOpen || ds[0].Recommended != "revise" {
		t.Fatalf("the item has the plan decisions %+v, want one open that recommends revise", ds)
	}
	if last := ds[0].Evidence[len(ds[0].Evidence)-1]; last.Label != "activation failed" || !strings.HasPrefix(last.Text, "activate-package: ") {
		t.Errorf("the decision's last evidence is %+v, want activation failed with the command's output", last)
	}
	if got := f.entries(t, n, "plan_approved"); len(got) != 0 {
		t.Errorf("the thread holds the entries plan_approved %q, want none", got)
	}
	if head, accepted := f.hub.Ref(forkOf(n), branchOf(n)), f.stored(t, n).Head; head != accepted {
		t.Errorf("the item's branch is at %s, want it left at the accepted %s", head, accepted)
	}
}

func TestSteps_RecordAFailedActivationOnceWhenTheDaemonStopsBeforeTheItemMoves(t *testing.T) {
	t.Parallel()
	refusing := func(c *plan.Config) {
		c.Activate = func(_ context.Context, _ item.Item, p plan.Plan) (plan.Activation, error) {
			return plan.Activation{Package: "05_greeting", Refused: true, Output: []string{"activate-package: no intent", "second line"}}, nil
		}
	}
	a := newFixture(t, refusing)
	it, _ := a.reviewingThe(t, a.planned(t, item.KindChangeRequest, withoutApproval), plannerPackage(t, pkgGreeting), written())
	n := it.Number
	a.thenReview(session.VerdictAgree)
	a.steps(t, n, 1)
	// The daemon stops after it recorded the failure and before the item
	// moved before the person.
	moved := storetest.StopAt(t, a.store, "UPDATE OF state ON items", "NEW.state = 'awaiting_approval'")
	if err := a.step(t, n); err == nil {
		t.Fatal("StepPlanning = nil while the store refuses the item's move, want the store's error")
	}
	moved()
	if got := a.get(t, n); got.State != item.StatePlanning {
		t.Fatalf("the item is %s at the stop, want planning", got.State)
	}
	f := a.restarted(t)

	got := f.toRest(t, n)

	if got.State != item.StateAwaitingApproval {
		t.Fatalf("the item is %s, want awaiting_approval", got.State)
	}
	if failed := f.entries(t, n, "activation_failed"); !slices.Equal(failed, []string{"activate-package: no intent"}) {
		t.Errorf("the entries activation_failed are %q, want the one failure once", failed)
	}
	ds := f.open(t, n)
	if len(ds) != 1 || ds[0].Recommended != "revise" {
		t.Fatalf("the item has the open decisions %+v, want one that recommends revise", ds)
	}
	if last := ds[0].Evidence[len(ds[0].Evidence)-1]; last.Label != "activation failed" || last.Text != "activate-package: no intent\nsecond line" {
		t.Errorf("the decision's last evidence is %+v, want the failed activation's output", last)
	}
}

func TestReopen_AsksThePersonAgainWithTheFirstEvidenceAndWhatIsAdded(t *testing.T) {
	t.Parallel()
	const reason = "reverted after a failed health command"
	for _, r := range []struct {
		name string
		// alter changes what the item is created with.
		alter []func(*item.NewItem)
		extra []plan.Evidence
	}{
		{name: "a plan that needed no approval, with further evidence", alter: []func(*item.NewItem){withoutApproval},
			extra: []plan.Evidence{{Label: "health command output", Text: "FAIL greet_test"}, {Label: "revert", URL: "http://hub/changes/9", Text: "demo#9"}}},
		{name: "a plan the person approved, with nothing added"},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			n := f.planned(t, item.KindChangeRequest, r.alter...).Number
			f.thenPlanner(t, n, "s-1", plannerPackage(t, pkgGreeting), written())
			f.thenReview(session.VerdictAgree)
			var first []inbox.Evidence
			if it := f.toRest(t, n); it.State == item.StateAwaitingApproval {
				d := f.open(t, n)[0]
				first = d.Evidence
				f.answer(t, d, "approve", "")
				f.toRest(t, n)
			}
			f.walk(t, n, toVerifying...)

			if err := f.svc.Reopen(ctx, n, reason, r.extra); err != nil {
				t.Fatalf("Reopen = %v, want nil", err)
			}

			if got := f.get(t, n); got.State != item.StateAwaitingApproval {
				t.Fatalf("the item is %s after Reopen, want awaiting_approval", got.State)
			}
			if _, text := f.lastEntry(t, n); text != "verifying -> awaiting_approval: "+reason {
				t.Errorf("the item's last entry is %q, want its move to awaiting_approval for the reason given", text)
			}
			for i := range 2 {
				if err := f.await(t, n); err != nil {
					t.Fatalf("StepAwaiting, call %d = %v, want nil", i+1, err)
				}
			}
			ds := f.open(t, n)
			if len(ds) != 1 || ds[0].Kind != plan.DecisionKind {
				t.Fatalf("the item has the open decisions %+v, want its plan decision", ds)
			}
			d := ds[0]
			if d.Recommended != "revise" {
				t.Errorf("the decision recommends %q, want revise", d.Recommended)
			}
			var labels []string
			for _, e := range d.Evidence {
				labels = append(labels, e.Label)
			}
			wantFirst := []string{"plan", "draft change", "files the tasks expect to touch", "reviewer's verdict"}
			if len(labels) != len(wantFirst)+len(r.extra) || !slices.Equal(labels[:len(wantFirst)], wantFirst) {
				t.Fatalf("the decision's evidence is labelled %q, want %q and then what was added", labels, wantFirst)
			}
			if first != nil && !reflect.DeepEqual(d.Evidence[:len(wantFirst)], first) {
				t.Errorf("the decision's evidence starts %+v, want that of the first decision %+v", d.Evidence[:len(wantFirst)], first)
			}
			rec, err := f.changes.Get(ctx, n)
			if err != nil {
				t.Fatal(err)
			}
			if got := d.Evidence[1]; got.URL != rec.ChangeURL || got.Text != rec.ChangeRef {
				t.Errorf("the evidence draft change is %+v, want the item's change %s at %s", got, rec.ChangeRef, rec.ChangeURL)
			}
			if got := d.Evidence[3].Text; got != session.VerdictAgree {
				t.Errorf("the evidence reviewer's verdict is %q, want the stored agree", got)
			}
			for i, want := range r.extra {
				if got := d.Evidence[len(wantFirst)+i]; got != inbox.Evidence(want) {
					t.Errorf("the decision's evidence %d after the first is %+v, want %+v", i+1, got, want)
				}
			}

			// The approval of the plan that came back is carried out as
			// any other, and leaves nothing of the re-opening.
			f.answer(t, d, "approve", "")
			if got := f.toRest(t, n); got.State != item.StateReady {
				t.Errorf("the item is %s after the approval, want ready", got.State)
			}
			if p := f.stored(t, n); p.Answer != nil || p.Decision != 0 || len(p.Evidence) != 0 {
				t.Errorf("the plan holds the answer %+v, the decision %d and the evidence %+v after the approval, want none", p.Answer, p.Decision, p.Evidence)
			}
		})
	}
}

func TestReopen_RefusesAnItemWithoutAKeptPackageOrInAStateThatDoesNotAllowIt(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// make leaves an item in the state Reopen finds it in.
		make    func(t *testing.T, f *fixture) item.Item
		wantErr error
	}{
		{
			name: "an imported package in verifying, which has no kept package",
			make: func(t *testing.T, f *fixture) item.Item {
				it := f.spec(t)
				f.walk(t, it.Number, append([]string{item.StateReady}, toVerifying...)...)
				return f.get(t, it.Number)
			},
			wantErr: plan.ErrNotFound,
		},
		{
			name: "an item with a kept package in ready",
			make: func(t *testing.T, f *fixture) item.Item {
				n := f.planned(t, item.KindChangeRequest, withoutApproval).Number
				f.thenPlanner(t, n, "s-1", plannerPackage(t, pkgGreeting), written())
				f.thenReview(session.VerdictAgree)
				it := f.toRest(t, n)
				if it.State != item.StateReady {
					t.Fatalf("the item is %s, want ready", it.State)
				}
				return it
			},
			wantErr: item.ErrTransition,
		},
		{
			name:    "a number that is no item",
			make:    func(*testing.T, *fixture) item.Item { return item.Item{Number: 999} },
			wantErr: plan.ErrNotFound,
		},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			it := r.make(t, f)
			before := f.stored(t, it.Number)
			var entries []inbox.Entry
			if it.Thread != 0 {
				entries = f.all(t, it.Number)
			}

			err := f.svc.Reopen(ctx, it.Number, "reverted", []plan.Evidence{{Label: "health command output", Text: "FAIL"}})

			if !errors.Is(err, r.wantErr) {
				t.Fatalf("Reopen = %v, want %v", err, r.wantErr)
			}
			if got := f.stored(t, it.Number); !reflect.DeepEqual(got, before) {
				t.Errorf("the plan is %+v after the refusal, want it as before: %+v", got, before)
			}
			if it.Thread == 0 {
				return
			}
			if got := f.get(t, it.Number); got.State != it.State {
				t.Errorf("the item is %s after the refusal, want it left %s", got.State, it.State)
			}
			if after := f.all(t, it.Number); len(after) != len(entries) {
				t.Errorf("the thread got %d entries, want none", len(after)-len(entries))
			}
			if ds := f.open(t, it.Number); len(ds) != 0 {
				t.Errorf("the item has the open decisions %+v, want none", ds)
			}
		})
	}
}

// plansItself makes the sessions of f, and of the services opened over
// its store after it, those of one planning of item n, whichever service
// asks for them: a planner that pushes the package and leaves one part
// out, a reviewer that objects once and then agrees, and a revision that
// pushes the revised package and replies.
func (f *fixture) plansItself(t *testing.T, n int64) {
	t.Helper()
	var mu sync.Mutex
	reviews := 0
	f.sessions.otherwise = func(req sched.Request) (session.RunResult, error) {
		switch {
		case req.Role == session.RoleReviewer:
			mu.Lock()
			reviews++
			first := reviews == 1
			mu.Unlock()
			if first {
				return session.RunResult{ID: "s-review-1", Outcome: session.Completed,
					Verdict: &session.Verdict{Verdict: session.VerdictObject, Findings: []session.Finding{{Text: "name the person"}}}}, nil
			}
			return session.RunResult{ID: "s-review-2", Outcome: session.Completed, Verdict: &session.Verdict{Verdict: session.VerdictAgree}}, nil
		case strings.Contains(req.Prompt, "--findings"):
			f.push(t, n, plannerPackage(t, pkgRevised))
			return session.RunResult{ID: "s-revision", Outcome: session.Completed,
				ResultFile: json.RawMessage(written(`"replies": [` + reply("r1.1", "changed", "named") + `]`))}, nil
		}
		f.push(t, n, plannerPackage(t, pkgGreeting))
		return session.RunResult{ID: "s-1", Outcome: session.Completed, ResultFile: json.RawMessage(
			written(`"remaining_scopes": [{"name": "audit_log", "summary": "the log", "text": "Log every greeting"}]`))}, nil
	}
}

func TestService_ContinuesAPlanFromTheStoreAfterARestart(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// alter changes what the item is created with.
		alter []func(*item.NewItem)
		// steps is how many calls of the step of planning the first
		// service makes, and then what it does besides, before it stops.
		steps int
		then  func(t *testing.T, f *fixture, n int64)
		// wantPhase is the plan's phase at the stop, and wantDecisions how
		// many plan decisions the item has in the end.
		wantPhase     string
		wantDecisions int
	}{
		{name: "after the fork was created", wantPhase: plan.PhaseDraft, wantDecisions: 1,
			then: func(t *testing.T, f *fixture, n int64) {
				if _, err := f.changes.EnsureFork(context.Background(), n); err != nil {
					t.Fatalf("EnsureFork: %v", err)
				}
			}},
		{name: "after the number was given", wantPhase: plan.PhaseDraft, wantDecisions: 1,
			then: func(t *testing.T, f *fixture, n int64) { f.number(t, n) }},
		{name: "after the first result was accepted", steps: 1, wantPhase: plan.PhaseReview, wantDecisions: 1},
		{name: "after a review objected", steps: 2, wantPhase: plan.PhaseRevise, wantDecisions: 1},
		{name: "after a revision was accepted", steps: 3, wantPhase: plan.PhaseReview, wantDecisions: 1},
		{name: "after planning ended", steps: 4, wantPhase: plan.PhaseEnded, wantDecisions: 1},
		{name: "after the decision was opened", steps: 5, wantPhase: plan.PhaseEnded, wantDecisions: 1,
			then: func(t *testing.T, f *fixture, n int64) { f.asked(t, n) }},
		{name: "after approve was stored and before it was carried out", steps: 5, wantPhase: plan.PhaseEnded, wantDecisions: 1,
			then: func(t *testing.T, f *fixture, n int64) { f.approve(t, n) }},
		{name: "after planning ended, of a plan that needs no approval", alter: []func(*item.NewItem){withoutApproval},
			steps: 4, wantPhase: plan.PhaseEnded},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			a := newFixture(t)
			n := a.planned(t, item.KindChangeRequest, r.alter...).Number
			a.plansItself(t, n)
			a.steps(t, n, r.steps)
			if r.then != nil {
				r.then(t, a, n)
			}
			stopped := a.stored(t, n)
			if stopped.Phase != r.wantPhase {
				t.Fatalf("the plan is in the phase %s when the first service stops, want %s", stopped.Phase, r.wantPhase)
			}

			b := a.restarted(t)
			for range 20 {
				it := b.get(t, n)
				if it.State == item.StateReady {
					break
				}
				switch open := b.open(t, n); {
				case it.State == item.StatePlanning:
					b.steps(t, n, 1)
				case len(open) == 1:
					b.answer(t, open[0], "approve", "")
				default:
					if err := b.await(t, n); err != nil {
						t.Fatalf("StepAwaiting of the second service = %v, want nil", err)
					}
				}
			}

			it := b.get(t, n)
			if it.State != item.StateReady {
				t.Fatalf("the item is %s after the second service's steps, want ready", it.State)
			}
			if forks := b.hub.Sent(http.MethodPost, "/forks"); len(forks) != 1 {
				t.Errorf("the hub was asked for %d forks, want the one of the item", len(forks))
			}
			if changes := b.hub.Changes("demo"); len(changes) != 1 || changes[0].Source.WorkspaceSlug != forkOf(n) {
				t.Errorf("the hub holds the changes %+v, want the one of the item", changes)
			}
			if got := b.stored(t, n).Number; got != "05" || stopped.Number != "" && stopped.Number != got {
				t.Errorf("the item's package number is %q after the restart and was %q before, want 05 both times it was given", got, stopped.Number)
			}
			asked := append(a.sessions.asked(), b.sessions.asked()...)
			if planners, reviewers := len(by(asked, session.RolePlanner)), len(by(asked, session.RoleReviewer)); planners != 2 || reviewers != 2 {
				t.Errorf("the two services asked for %d planner and %d reviewer sessions, want 2 and 2 as a run without a stop does", planners, reviewers)
			}
			if got := len(b.plans(t, n)); got != r.wantDecisions {
				t.Errorf("the item has %d plan decisions, want %d", got, r.wantDecisions)
			}
			if len(it.Children) != 1 {
				t.Errorf("the item has the children %v, want the one split part", it.Children)
			}
			if got := b.entries(t, n, "plan_approved"); len(got) != 1 {
				t.Errorf("the thread holds the entries plan_approved %q, want one", got)
			}
			if got := b.activation.count(); got != 1 {
				t.Errorf("the package was activated %d times, want once", got)
			}
			if got := b.keptCommits(t, n); got != 2 {
				t.Errorf("the store keeps the package's text of %d commits, want the first and the revised", got)
			}
		})
	}
}

func TestSteps_DoNothingWhileTheHubIsNotAvailable(t *testing.T) {
	t.Parallel()
	// interrupted has the next session stop before it did anything, so
	// that the step returns once it asked.
	interrupted := func(f *fixture) { f.sessions.thenResult(session.RunResult{Outcome: session.Interrupted}) }
	for _, r := range []struct {
		name string
		// make leaves an item in planning or awaiting_approval.
		make func(t *testing.T, f *fixture) item.Item
		// back scripts what the step asks for once the hub is back.
		back func(f *fixture)
	}{
		{name: "a plan with no fork yet", back: interrupted,
			make: func(t *testing.T, f *fixture) item.Item { return f.planned(t, item.KindChangeRequest) }},
		{name: "a plan in draft", back: interrupted,
			make: func(t *testing.T, f *fixture) item.Item {
				it := f.planned(t, item.KindChangeRequest)
				if _, err := f.changes.EnsureFork(context.Background(), it.Number); err != nil {
					t.Fatalf("EnsureFork: %v", err)
				}
				f.number(t, it.Number)
				return it
			}},
		{name: "a plan in review", back: interrupted,
			make: func(t *testing.T, f *fixture) item.Item {
				it, _ := f.reviewing(t, item.KindChangeRequest)
				return it
			}},
		{name: "a plan that ended and needs no approval",
			make: func(t *testing.T, f *fixture) item.Item {
				it, _ := f.reviewingThe(t, f.planned(t, item.KindChangeRequest, withoutApproval), plannerPackage(t, pkgGreeting), written())
				f.thenReview(session.VerdictAgree)
				f.steps(t, it.Number, 1)
				return f.get(t, it.Number)
			}},
		{name: "a plan that ended and needs a decision",
			make: func(t *testing.T, f *fixture) item.Item {
				it, _ := f.awaiting(t, pkgGreeting)
				return it
			}},
		{name: "a plan whose approval is stored",
			make: func(t *testing.T, f *fixture) item.Item {
				it, _ := f.awaiting(t, pkgGreeting)
				f.approve(t, it.Number)
				return f.get(t, it.Number)
			}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			it := r.make(t, f)
			n := it.Number
			step := f.svc.StepPlanning
			if it.State == item.StateAwaitingApproval {
				step = f.svc.StepAwaiting
			}
			f.loseHub(t)
			before, requests, asked, reads := f.stored(t, n), len(f.hub.Requests()), len(f.sessions.asked()), f.forks.count()
			entries := f.all(t, n)

			for i := range 2 {
				if err := step(ctx, f.get(t, n)); err != nil {
					t.Fatalf("the step of %s, call %d = %v, want nil", it.State, i+1, err)
				}
			}

			if got := len(f.hub.Requests()) - requests; got != 0 {
				t.Errorf("the hub saw %d requests while it was not available, want none", got)
			}
			// The fixture reads a fork without the hub: a read would be a
			// fetch the hub does not see here.
			if got := f.forks.count() - reads; got != 0 {
				t.Errorf("the step read the item's fork %d times while the hub was not available, want never", got)
			}
			if got := len(f.sessions.asked()) - asked; got != 0 {
				t.Errorf("the step asked for %d sessions while the hub was not available, want none", got)
			}
			if got := f.stored(t, n); !reflect.DeepEqual(got, before) {
				t.Errorf("the plan is %+v, want it left as it was: %+v", got, before)
			}
			if got := f.get(t, n); got.State != it.State {
				t.Errorf("the item is %s, want it left %s", got.State, it.State)
			}
			if after := f.all(t, n); len(after) != len(entries) || len(f.open(t, n)) != 0 {
				t.Errorf("the thread got %d entries and the item has %d open decisions, want neither", len(after)-len(entries), len(f.open(t, n)))
			}

			// The hub is back: the step goes on from where the plan was.
			f.findHub(t)
			requests = len(f.hub.Requests())
			if r.back != nil {
				r.back(f)
			}
			if err := step(ctx, f.get(t, n)); err != nil {
				t.Fatalf("the step of %s once the hub is back = %v, want nil", it.State, err)
			}
			if len(f.hub.Requests()) == requests && len(f.sessions.asked()) == asked && f.get(t, n).State == it.State {
				t.Error("the step sent the hub nothing, asked for no session and left the item where it was once the hub was back, want it to go on")
			}
			if got := f.stored(t, n); got.Phase != before.Phase || got.Round != before.Round || got.Number != before.Number && before.Number != "" {
				t.Errorf("the plan went on as %+v, want it from the phase it was in: %+v", got, before)
			}
		})
	}
}
