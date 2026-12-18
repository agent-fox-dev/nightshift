package plan_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/spec/afspec"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

// rendered is the package of files under greetingDir as one document.
func rendered(t *testing.T, files map[string]string) string {
	t.Helper()
	spec, err := afspec.LoadSpec(writeUnder(t, files, greetingDir))
	if err != nil {
		t.Fatalf("loading the pushed package: %v", err)
	}
	return spec.RenderCombined()
}

// objectedToTheEnd creates an item of kind whose plan the reviewer
// objected to in each of its three rounds, the last time with the findings
// a and b, of which the planner replied to the first: it is in
// awaiting_approval, with no decision opened yet.
func (f *fixture) objectedToTheEnd(t *testing.T, alter ...func(*item.NewItem)) item.Item {
	t.Helper()
	it, _ := f.reviewingThe(t, f.planned(t, item.KindChangeRequest, alter...), plannerPackage(t, pkgGreeting), written())
	for range 2 {
		f.thenReview(session.VerdictObject, session.Finding{Text: "x"})
		f.thenRevision(t, it.Number, nil)
	}
	f.thenReview(session.VerdictObject, session.Finding{Text: "a"}, session.Finding{Text: "b"})
	f.thenRevision(t, it.Number, nil, reply("r3.1", "changed", "done"))
	f.toTheEnd(t, it.Number)
	f.steps(t, it.Number, 1)
	it = f.get(t, it.Number)
	if it.State != item.StateAwaitingApproval {
		t.Fatalf("item %d is %s after its plan was objected to the end, want awaiting_approval", it.Number, it.State)
	}
	return it
}

func TestStepAwaiting_AsksThePersonOnceWithThePlanAndWhatWasSaidOfIt(t *testing.T) {
	t.Parallel()
	const files = "files the tasks expect to touch"
	for _, r := range []struct {
		name string
		// plan leaves an item in awaiting_approval and returns it with the
		// files of its package.
		plan            func(t *testing.T, f *fixture) (item.Item, map[string]string)
		wantLabels      []string
		wantFiles       string
		wantVerdict     string
		wantRecommended string
		wantFindings    []string
		wantSplit       func(f *fixture, t *testing.T, it item.Item) []string
	}{
		{
			name: "a plan the reviewer agreed to, of an item that needs the approval",
			plan: func(t *testing.T, f *fixture) (item.Item, map[string]string) {
				pkg := plannerPackage(t, pkgTwoTasks)
				it, _ := f.reviewingThe(t, f.planned(t, item.KindChangeRequest), pkg,
					written(`"remaining_scopes": [{"name": "logging", "summary": "the log", "text": "Log every greeting"}]`))
				return f.before(t, it), pkg
			},
			wantLabels:  []string{"plan", "draft change", files, "reviewer's verdict", "split off"},
			wantFiles:   "api/greet.go\napi/greet_test.go",
			wantVerdict: "agree", wantRecommended: "approve",
			wantSplit: func(f *fixture, t *testing.T, it item.Item) []string {
				if len(it.Children) != 1 {
					t.Fatalf("the item has the children %v, want the one split part", it.Children)
				}
				return []string{fmt.Sprintf("item %d: Log every greeting", it.Children[0])}
			},
		},
		{
			name: "a plan the reviewer objected to the end, of an item that needs no approval",
			plan: func(t *testing.T, f *fixture) (item.Item, map[string]string) {
				return f.objectedToTheEnd(t, withoutApproval), plannerPackage(t, pkgGreeting)
			},
			wantLabels:  []string{"plan", "draft change", files, "reviewer's verdict", "open finding", "open finding"},
			wantFiles:   "greet.go",
			wantVerdict: "object", wantRecommended: "revise",
			wantFindings: []string{"a\nplanner's reply: done", "b\nplanner's reply: no reply"},
		},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			it, pkg := r.plan(t, f)
			if _, text := f.lastEntry(t, it.Number); text != "planning -> awaiting_approval: plan ready for approval" {
				t.Errorf("the item's last entry is %q, want its move to awaiting_approval because the plan is ready", text)
			}

			for i := range 2 {
				if err := f.await(t, it.Number); err != nil {
					t.Fatalf("StepAwaiting, call %d = %v, want nil", i+1, err)
				}
			}

			ds := f.open(t, it.Number)
			if len(ds) != 1 {
				t.Fatalf("the item has %d open decisions after two calls of the step, want one", len(ds))
			}
			d := ds[0]
			if d.Kind != "plan" || d.Question != fmt.Sprintf("Approve the plan for item %d?", it.Number) || d.Blocks != fmt.Sprintf("item %d", it.Number) {
				t.Errorf("the decision is of the kind %q, asks %q and blocks %q, want the plan decision of the item", d.Kind, d.Question, d.Blocks)
			}
			wantOptions := []inbox.Option{
				{Key: "approve", Does: "activates the package and makes the item ready"},
				{Key: "revise", Does: "sends the plan back to the planner with your comment", CommentRequired: true},
				{Key: "abandon", Does: "ends the item without landing"},
			}
			if !reflect.DeepEqual(d.Options, wantOptions) {
				t.Errorf("the decision's options are %+v, want %+v", d.Options, wantOptions)
			}
			if d.Recommended != r.wantRecommended {
				t.Errorf("the decision recommends %q, want %q", d.Recommended, r.wantRecommended)
			}
			var labels []string
			for _, e := range d.Evidence {
				labels = append(labels, e.Label)
			}
			if !slices.Equal(labels, r.wantLabels) {
				t.Fatalf("the decision's evidence is labelled %q, want %q", labels, r.wantLabels)
			}
			if got, want := d.Evidence[0].Text, rendered(t, pkg); got != want {
				t.Errorf("the evidence plan is\n%s\nwant the accepted package rendered:\n%s", got, want)
			}
			rec, err := f.changes.Get(ctx, it.Number)
			if err != nil {
				t.Fatal(err)
			}
			if d.Evidence[1].URL != rec.ChangeURL || rec.ChangeURL == "" {
				t.Errorf("the evidence draft change has the URL %q, want the change's %q", d.Evidence[1].URL, rec.ChangeURL)
			}
			if d.Evidence[2].Text != r.wantFiles {
				t.Errorf("the files the tasks expect to touch are %q, want %q", d.Evidence[2].Text, r.wantFiles)
			}
			if d.Evidence[3].Text != r.wantVerdict {
				t.Errorf("the reviewer's verdict is shown as %q, want %q", d.Evidence[3].Text, r.wantVerdict)
			}
			if got := texts(labelled(d.Evidence, "open finding")); !slices.Equal(got, r.wantFindings) {
				t.Errorf("the open findings are %q, want %q", got, r.wantFindings)
			}
			var wantSplit []string
			if r.wantSplit != nil {
				wantSplit = r.wantSplit(f, t, f.get(t, it.Number))
			}
			if got := texts(labelled(d.Evidence, "split off")); !slices.Equal(got, wantSplit) {
				t.Errorf("the split parts are %q, want %q", got, wantSplit)
			}
			if waiting := f.get(t, it.Number).WaitingOn; waiting == nil || waiting.ID != d.ID {
				t.Errorf("the item waits on %+v, want the decision %d", waiting, d.ID)
			}
		})
	}
}

// manyOf is the first n paths the task of pkgManyPaths touches that do
// not start at the root.
func manyOf(n int) []string {
	paths := make([]string, 0, n)
	for i := range n {
		paths = append(paths, fmt.Sprintf("p%04d.go", i))
	}
	return paths
}

func TestStepAwaiting_ShowsThePolicyRulesTheTouchedPathsSelect(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		pkg  string
		// evaluation is what the hub answers for the paths, whatever they
		// are; without one it answers what rules, the workspace's policy,
		// selects for them.
		evaluation []hubtest.Evaluated
		rules      []hubtest.Rule
		wantPaths  []string // nil for no request
		wantPolicy []string
	}{
		{name: "the rules of the workspace's policy that select a touched path", pkg: pkgTwoTasks,
			rules: []hubtest.Rule{
				{Name: "api", Paths: []string{"api/**"}, Exclude: []string{"**/*_test.go"}, Require: hubtest.Requirement{Approvals: 1}},
				{Name: "tests", Paths: []string{"**/*_test.go"}, Require: hubtest.Requirement{Block: true}},
				{Name: "deploy", Paths: []string{"deploy/**"}, Require: hubtest.Requirement{Approvals: 2}},
			},
			wantPaths:  []string{"api/greet.go", "api/greet_test.go"},
			wantPolicy: []string{"likely to need your approval under rule api", "blocked by rule tests"}},
		{name: "more paths than the hub evaluates at once, one of them from the root", pkg: pkgManyPaths,
			evaluation: []hubtest.Evaluated{{Rule: "deploy", Approvals: 1}},
			wantPaths:  manyOf(2000),
			wantPolicy: []string{"likely to need your approval under rule deploy"}},
		{name: "a rule that needs an approval, one that blocks and one that asks for nothing", pkg: pkgGreeting,
			evaluation: []hubtest.Evaluated{{Rule: "deploy", Approvals: 1}, {Rule: "secrets", Block: true}, {Rule: "docs"}},
			wantPaths:  []string{"greet.go"},
			wantPolicy: []string{"likely to need your approval under rule deploy", "blocked by rule secrets"}},
		{name: "the default requirement", pkg: pkgGreeting,
			evaluation: []hubtest.Evaluated{{Rule: "default", Approvals: 2}},
			wantPaths:  []string{"greet.go"},
			wantPolicy: []string{"likely to need your approval under rule default"}},
		{name: "no requirement", pkg: pkgGreeting, wantPaths: []string{"greet.go"}},
		{name: "a package whose tasks touch nothing", pkg: pkgNoTouches,
			evaluation: []hubtest.Evaluated{{Rule: "secrets", Block: true}}},
		{name: "a path from the root and one named twice", pkg: pkgRooted,
			evaluation: []hubtest.Evaluated{{Rule: "deploy", Approvals: 1}},
			wantPaths:  []string{"a.go"},
			wantPolicy: []string{"likely to need your approval under rule deploy"}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.hub.SetEvaluation("demo", r.evaluation...)
			f.hub.SetPolicy("demo", hubtest.Policy{Rules: r.rules})
			it, _ := f.awaiting(t, r.pkg)

			d := f.asked(t, it.Number)

			if got := texts(labelled(d.Evidence, "policy")); !slices.Equal(got, r.wantPolicy) {
				t.Errorf("the policy entries are %q, want %q", got, r.wantPolicy)
			}
			var want [][]string
			if r.wantPaths != nil {
				want = [][]string{r.wantPaths}
			}
			if got := f.hub.Evaluations("demo"); len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
				t.Errorf("the hub evaluated the paths %q, want %q", got, want)
			}
			for _, req := range f.hub.Requests() {
				if strings.HasSuffix(req.Path, "/policy/evaluate") && req.Bearer != f.worker {
					t.Errorf("the evaluation bore %q, want the worker token", req.Bearer)
				}
			}
		})
	}
}

func TestStepAwaiting_OpensNoDecisionWhileThePolicyCannotBeEvaluated(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it, _ := f.awaiting(t, pkgGreeting)
	f.hub.SetError(hubtest.RouteEvaluatePolicy, &hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "bad_gateway", Message: "no"})

	if err := f.await(t, it.Number); err == nil {
		t.Error("StepAwaiting = nil while the hub does not evaluate the policy, want its error")
	}
	if ds := f.open(t, it.Number); len(ds) != 0 {
		t.Errorf("the item has %d open decisions, want none before the policy was evaluated", len(ds))
	}

	f.hub.SetError(hubtest.RouteEvaluatePolicy, nil)
	f.asked(t, it.Number)
}

func TestStepAwaiting_SendsThePlanBackWithThePersonsComment(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it := f.objectedToTheEnd(t)
	first := f.asked(t, it.Number)

	f.answer(t, first, "revise", "Use the existing router")
	if err := f.await(t, it.Number); err != nil {
		t.Fatalf("StepAwaiting = %v, want nil", err)
	}

	if got := f.get(t, it.Number); got.State != item.StatePlanning {
		t.Fatalf("the item is %s after revise, want planning", got.State)
	}
	if _, text := f.lastEntry(t, it.Number); text != "awaiting_approval -> planning: plan sent back" {
		t.Errorf("the item's last entry is %q, want its move to planning because the plan was sent back", text)
	}
	if p := f.stored(t, it.Number); p.Round != 0 || p.Phase != plan.PhaseRevise || p.Answer != nil || p.Decision != 0 {
		t.Errorf("the plan is %+v, want it in revise at round 0 with no answer and no decision left", p)
	}

	before := len(f.sessions.asked())
	f.thenRevision(t, it.Number, nil, reply("p1", "changed", "used it"))
	f.thenReview(session.VerdictAgree)
	f.steps(t, it.Number, 3)

	asked := f.sessions.asked()[before:]
	if len(asked) != 2 || asked[0].Role != session.RolePlanner || asked[1].Role != session.RoleReviewer {
		t.Fatalf("the plan sent back asked for %d sessions, want a revision and a review", len(asked))
	}
	want := []map[string]any{{"id": "p1", "source": "person", "text": "Use the existing router"}}
	if got := findingsOf(t, asked[0]); !reflect.DeepEqual(got, want) {
		t.Errorf("the revision's findings are %v, want the person's comment alone: %v", got, want)
	}
	if got := f.get(t, it.Number); got.State != item.StateAwaitingApproval {
		t.Fatalf("the item is %s after the revision was agreed to, want awaiting_approval again", got.State)
	}
	second := f.asked(t, it.Number)
	if second.ID == first.ID || second.Recommended != "approve" || len(labelled(second.Evidence, "open finding")) != 0 {
		t.Errorf("the second decision is %+v, want a new one that recommends approve and shows no open finding", second)
	}
	if d, err := f.inbox.Decision(context.Background(), first.ID); err != nil || d.State != inbox.StateAnswered {
		t.Errorf("the first decision is %+v, %v; want it answered", d, err)
	}
}

func TestRevise_SendsBackAPlanThatIsBeforeThePersonAlone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	it, _ := f.reviewing(t, item.KindChangeRequest)

	if err := f.svc.Revise(ctx, it.Number, "c"); !errors.Is(err, plan.ErrNotAwaiting) {
		t.Errorf("Revise of an item in planning = %v, want ErrNotAwaiting", err)
	}
	it = f.before(t, it)
	d := f.asked(t, it.Number)
	if err := f.svc.Revise(ctx, it.Number, " "); !errors.Is(err, plan.ErrInvalid) {
		t.Errorf("Revise with a blank comment = %v, want ErrInvalid", err)
	}
	if got := f.get(t, it.Number); got.State != item.StateAwaitingApproval {
		t.Fatalf("the item is %s after the refused calls, want it left in awaiting_approval", got.State)
	}
	var prepared []int64
	f.svc.RegisterPrepare("restore", func(_ context.Context, n int64) error {
		prepared = append(prepared, n)
		return nil
	})

	if err := f.svc.Revise(ctx, it.Number, "c"); err != nil {
		t.Fatalf("Revise = %v, want nil", err)
	}

	if got := f.get(t, it.Number); got.State != item.StatePlanning || got.WaitingOn != nil {
		t.Errorf("the item is %s and waits on %+v, want planning with no decision left open", got.State, got.WaitingOn)
	}
	if got, err := f.inbox.Decision(ctx, d.ID); err != nil || got.State != inbox.StateClosed {
		t.Errorf("the decision is %+v, %v; want it closed, since the plan it asked about is revised", got, err)
	}
	p := f.stored(t, it.Number)
	wantPending := []plan.Finding{{ID: "p1", Source: plan.SourcePerson, Text: "c"}}
	if p.Phase != plan.PhaseRevise || p.Round != 0 || !reflect.DeepEqual(p.Pending, wantPending) || len(p.Findings) != 0 {
		t.Errorf("the plan is %+v, want it in revise at round 0 with the comment pending and no finding of a review", p)
	}
	if !slices.Equal(prepared, []int64{it.Number}) {
		t.Errorf("the prepare function was called for %v, want once for the item", prepared)
	}
}

func TestReviseWith_ClosesThePlanDecisionWithTheReasonGiven(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	it, _ := f.awaiting(t, pkgGreeting)
	d := f.asked(t, it.Number)

	if err := f.svc.ReviseWith(ctx, it.Number, "Use the existing router", "superseded by a note"); err != nil {
		t.Fatalf("ReviseWith = %v, want nil", err)
	}

	if got, err := f.inbox.Decision(ctx, d.ID); err != nil || got.State != inbox.StateClosed || got.ClosedReason != "superseded by a note" {
		t.Errorf("the decision is %s closed as %q (%v), want it closed as superseded by a note", got.State, got.ClosedReason, err)
	}
	if got := f.get(t, it.Number); got.State != item.StatePlanning || got.WaitingOn != nil {
		t.Errorf("the item is %s and waits on %+v, want planning with no decision left open", got.State, got.WaitingOn)
	}
	want := []plan.Finding{{ID: "p1", Source: plan.SourcePerson, Text: "Use the existing router"}}
	if p := f.stored(t, it.Number); p.Phase != plan.PhaseRevise || !reflect.DeepEqual(p.Pending, want) {
		t.Errorf("the plan is %+v, want it in revise with the comment pending", p)
	}
}

func TestReviseWith_LeavesNoPlanDecisionOpenForAStepThatRunsMeanwhile(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	it, _ := f.awaiting(t, pkgGreeting)
	f.asked(t, it.Number)
	stepped := make(chan error, 1)
	plan.OnSentBack(f.svc, func(int64) {
		// The step of a pass that read the item before it was sent back.
		go func() { stepped <- f.svc.StepAwaiting(ctx, it) }()
		select {
		case err := <-stepped:
			stepped <- err
		case <-time.After(200 * time.Millisecond):
		}
	})

	if err := f.svc.ReviseWith(ctx, it.Number, "Use the existing router", "superseded by a note"); err != nil {
		t.Fatalf("ReviseWith = %v, want nil", err)
	}

	if err := <-stepped; err != nil {
		t.Errorf("StepAwaiting = %v, want nil", err)
	}
	if got := f.get(t, it.Number); got.State != item.StatePlanning || got.WaitingOn != nil {
		t.Errorf("the item is %s and waits on %+v, want planning with no plan decision opened meanwhile", got.State, got.WaitingOn)
	}
}

func TestStepAwaiting_AbandonsTheItemWithoutPreparing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	it, _ := f.awaiting(t, pkgGreeting)
	d := f.asked(t, it.Number)
	prepared := 0
	f.svc.RegisterPrepare("restore", func(context.Context, int64) error {
		prepared++
		return nil
	})

	f.answer(t, d, "abandon", "")
	if err := f.await(t, it.Number); err != nil {
		t.Fatalf("StepAwaiting = %v, want nil", err)
	}

	if got := f.get(t, it.Number); got.State != item.StateAbandoned {
		t.Errorf("the item is %s, want abandoned", got.State)
	}
	if _, text := f.lastEntry(t, it.Number); text != "awaiting_approval -> abandoned: plan abandoned" {
		t.Errorf("the item's last entry is %q, want it abandoned because the plan was", text)
	}
	rec, err := f.changes.Get(ctx, it.Number)
	if err != nil {
		t.Fatal(err)
	}
	if ch, ok := f.hub.Change("demo", rec.Change); !ok || ch.State != "abandoned" {
		t.Errorf("the hub's change is %+v, want it abandoned", ch)
	}
	if _, err := f.svc.Kept(ctx, it.Number); !errors.Is(err, plan.ErrNotFound) {
		t.Errorf("Kept after the abandon = %v, want ErrNotFound", err)
	}
	if prepared != 0 {
		t.Errorf("the prepare function was called %d times, want none for an abandon", prepared)
	}
	if n := f.activation.count(); n != 0 {
		t.Errorf("the package was activated %d times, want never", n)
	}
}

func TestStepAwaiting_KeepsAnAnswerUntilItCanBeCarriedOut(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	it, head := f.awaiting(t, pkgGreeting)
	d := f.asked(t, it.Number)
	answered, err := f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: "approve"})
	if err != nil {
		t.Fatal(err)
	}

	// The inbox calls the handler of approve, loses the mark of that call,
	// as a daemon that stops right after it does, and calls it again.
	marked := storetest.StopAt(t, f.store, "UPDATE OF carried_out ON decisions", "NEW.carried_out = 1")
	if err := f.inbox.Dispatch(ctx); err == nil {
		t.Fatal("Dispatch = nil while the store refuses the mark of the handler's call, want the store's error")
	}
	marked()
	if pending, err := f.inbox.Pending(ctx); err != nil || pending != 1 {
		t.Fatalf("the inbox has %d answers to carry out (%v), want the one whose mark was lost", pending, err)
	}
	if err := f.inbox.Dispatch(ctx); err != nil {
		t.Fatalf("the second Dispatch = %v, want nil", err)
	}

	// unchanged fails the test unless the answer is stored and nothing of
	// it was carried out.
	unchanged := func(when string) {
		t.Helper()
		if got := f.get(t, it.Number); got.State != item.StateAwaitingApproval {
			t.Errorf("%s the item is %s, want awaiting_approval", when, got.State)
		}
		if got := f.hub.Ref(forkOf(it.Number), branchOf(it.Number)); got != head {
			t.Errorf("%s the item's branch is at %s, want the accepted %s", when, got, head)
		}
		if ds := f.open(t, it.Number); len(ds) != 0 {
			t.Errorf("%s the item has %d open decisions, want none", when, len(ds))
		}
		want := &plan.Answer{Decision: d.ID, Option: "approve"}
		if p := f.stored(t, it.Number); !reflect.DeepEqual(p.Answer, want) {
			t.Errorf("%s the plan holds the answer %+v, want %+v", when, p.Answer, want)
		}
		if n := f.activation.count(); n != 0 {
			t.Errorf("%s the package was activated %d times, want never", when, n)
		}
	}
	unchanged("after the handler ran twice")
	if got := len(f.plans(t, it.Number)); got != 1 {
		t.Errorf("the item has %d plan decisions, want the answered one alone", got)
	}

	var calls []string
	failing := errors.New("fork expired")
	f.svc.RegisterPrepare("a", func(_ context.Context, n int64) error {
		calls = append(calls, fmt.Sprintf("a %d", n))
		return nil
	})
	f.svc.RegisterPrepare("b", func(_ context.Context, n int64) error {
		calls = append(calls, fmt.Sprintf("b %d", n))
		return failing
	})
	err = f.await(t, it.Number)
	if err == nil || err.Error() != "prepare b: fork expired" {
		t.Errorf("StepAwaiting = %v, want the error prepare b: fork expired", err)
	}
	if want := []string{fmt.Sprintf("a %d", it.Number), fmt.Sprintf("b %d", it.Number)}; !slices.Equal(calls, want) {
		t.Errorf("the prepare functions were called as %q, want %q", calls, want)
	}
	unchanged("while a prepare function fails")

	failing = nil
	if err := f.await(t, it.Number); err != nil {
		t.Fatalf("StepAwaiting once every prepare function returns nil = %v, want nil", err)
	}
	if got := f.get(t, it.Number); got.State != item.StateReady {
		t.Errorf("the item is %s, want ready", got.State)
	}
	if _, text := f.lastEntry(t, it.Number); text != "awaiting_approval -> ready: plan approved" {
		t.Errorf("the item's last entry is %q, want its move to ready because the plan was approved", text)
	}
	if got := f.entries(t, it.Number, "plan_approved"); !slices.Equal(got, []string{"package 05_greeting activated"}) {
		t.Errorf("the entries plan_approved are %q, want the one of the activated package", got)
	}
	if p := f.stored(t, it.Number); p.Answer != nil || p.Decision != 0 {
		t.Errorf("the plan still holds the answer %+v and the decision %d, want neither once the answer is carried out", p.Answer, p.Decision)
	}
	if n := f.activation.count(); n != 1 {
		t.Errorf("the package was activated %d times, want once", n)
	}
	// A handler called once more for the answer carried out, by an inbox
	// that lost its mark, stores nothing.
	if _, err := f.store.DB().Exec(`UPDATE decisions SET carried_out = 0 WHERE id = ?`, answered.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.inbox.Dispatch(ctx); err != nil {
		t.Errorf("Dispatch after the answer was carried out = %v, want nil", err)
	}
	if pending, err := f.inbox.Pending(ctx); err != nil || pending != 0 {
		t.Errorf("the inbox has %d answers to carry out (%v), want none: the handler returned nil", pending, err)
	}
	if p := f.stored(t, it.Number); p.Answer != nil {
		t.Errorf("the plan holds the answer %+v again, want an answer carried out to stay so", p.Answer)
	}
}

func TestStepAwaiting_AsksAgainWhenItsDecisionWasClosedWithoutAnAnswer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it, _ := f.awaiting(t, pkgGreeting)
	first := f.asked(t, it.Number)
	if _, err := f.inbox.Close(context.Background(), first.ID, "closed by hand"); err != nil {
		t.Fatal(err)
	}

	second := f.asked(t, it.Number)

	if second.ID == first.ID || second.Kind != "plan" {
		t.Errorf("the open decision is %+v, want a new plan decision in place of the closed %d", second, first.ID)
	}
	if p := f.stored(t, it.Number); p.Decision != second.ID || p.Answer != nil {
		t.Errorf("the plan holds the decision %d and the answer %+v, want the new decision %d and no answer", p.Decision, p.Answer, second.ID)
	}
}

func TestStepAwaiting_CarriesOutTheAnswerOfADecisionThePlanDidNotRecord(t *testing.T) {
	t.Parallel()
	a := newFixture(t)
	it, _ := a.awaiting(t, pkgGreeting)
	n := it.Number
	// The daemon stops after the decision was opened and before the plan
	// recorded it.
	recorded := storetest.StopAt(t, a.store, "UPDATE OF decision ON plans", "NEW.decision <> 0")
	if err := a.await(t, n); err == nil {
		t.Fatal("StepAwaiting = nil while the store refuses the plan's record of its decision, want the store's error")
	}
	recorded()
	if p := a.stored(t, n); p.Decision != 0 {
		t.Fatalf("the plan records the decision %d, want none: the daemon stopped before", p.Decision)
	}
	f := a.restarted(t)
	open := f.open(t, n)
	if len(open) != 1 || open[0].Kind != plan.DecisionKind {
		t.Fatalf("the item has the open decisions %+v after the stop, want the plan decision that was opened", open)
	}

	// The scheduler calls no step for an item with an open decision: the
	// next thing that happens is the person's answer.
	f.answer(t, open[0], "approve", "")
	if err := f.await(t, n); err != nil {
		t.Fatalf("StepAwaiting after the answer = %v, want nil", err)
	}

	if got := f.get(t, n); got.State != item.StateReady || got.WaitingOn != nil {
		t.Errorf("the item is %s and waits on %+v, want ready: the approval is carried out", got.State, got.WaitingOn)
	}
	if ds := f.plans(t, n); len(ds) != 1 || ds[0].State != inbox.StateAnswered {
		t.Errorf("the item has the plan decisions %+v, want the answered one and no second", ds)
	}
	if got := f.activation.count(); got != 1 {
		t.Errorf("the package was activated %d times, want once", got)
	}
	if pending, err := f.inbox.Pending(context.Background()); err != nil || pending != 0 {
		t.Errorf("the inbox has %d answers to carry out (%v), want none", pending, err)
	}
}

func TestRevise_LeavesNoOpenDecisionWhoseAnswerNothingTakes(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// on and when are where the daemon stops or the store fails, as
		// the trigger's event and condition, empty for a run without
		// either.
		on, when string
		// unrecorded is whether the plan does not record its open
		// decision, as after a stop right after the decision was opened.
		unrecorded bool
		// wantErr is whether Revise fails, which leaves the decision open
		// and its answer to be carried out.
		wantErr bool
	}{
		{name: "the daemon stops when it closes the decision", on: "UPDATE OF state ON decisions", when: "NEW.state = 'closed'", wantErr: true},
		{name: "the store refuses the plan's change after the close", on: "UPDATE OF phase ON plans", when: "NEW.phase = 'revise'", wantErr: true},
		{name: "the store refuses the item's move to planning after the close", on: "UPDATE OF state ON items", when: "NEW.state = 'planning'", wantErr: true},
		{name: "a decision the plan did not record", unrecorded: true},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			it, _ := f.awaiting(t, pkgGreeting)
			n := it.Number
			if r.unrecorded {
				recorded := storetest.StopAt(t, f.store, "UPDATE OF decision ON plans", "NEW.decision <> 0")
				if err := f.await(t, n); err == nil {
					t.Fatal("StepAwaiting = nil while the store refuses the plan's record of its decision, want the store's error")
				}
				recorded()
			} else {
				f.asked(t, n)
			}
			d := f.open(t, n)[0]
			resume := func() {}
			if r.on != "" {
				resume = storetest.StopAt(t, f.store, r.on, r.when)
			}

			err := f.svc.Revise(ctx, n, "Use the existing router")
			resume()

			if (err != nil) != r.wantErr {
				t.Fatalf("Revise = %v, want an error: %t", err, r.wantErr)
			}
			if !r.wantErr {
				if got, err := f.inbox.Decision(ctx, d.ID); err != nil || got.State != inbox.StateClosed {
					t.Errorf("the decision is %+v, %v; want it closed: the plan it asked about is revised", got, err)
				}
				if got := f.get(t, n); got.State != item.StatePlanning || got.WaitingOn != nil {
					t.Errorf("the item is %s and waits on %+v, want planning with no decision open", got.State, got.WaitingOn)
				}
				return
			}
			// The decision is still open, and the plan still asks with it:
			// the person's answer to it is carried out.
			if p := f.stored(t, n); p.Phase != plan.PhaseEnded || p.Decision != d.ID || len(p.Pending) != 0 {
				t.Fatalf("the plan is %+v after the refused Revise, want it as it was, asking with the decision %d", p, d.ID)
			}
			f.answer(t, d, "approve", "")
			if err := f.await(t, n); err != nil {
				t.Fatalf("StepAwaiting after the answer = %v, want nil", err)
			}
			if got := f.get(t, n); got.State != item.StateReady {
				t.Errorf("the item is %s after the approval of the decision left open, want ready", got.State)
			}
		})
	}
}

func TestRevise_RefusesAPlanWhoseAnswerIsNotCarriedOutYet(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// dispatched is whether the inbox called the handler, which stores
		// the answer with the plan.
		dispatched bool
	}{
		{name: "an answer stored with the plan", dispatched: true},
		{name: "an answer the inbox has not carried to the plan yet"},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			it, _ := f.awaiting(t, pkgGreeting)
			n := it.Number
			d := f.asked(t, n)
			if _, err := f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: "approve"}); err != nil {
				t.Fatal(err)
			}
			if r.dispatched {
				if err := f.inbox.Dispatch(ctx); err != nil {
					t.Fatal(err)
				}
			}
			before := f.stored(t, n)
			prepared := 0
			f.svc.RegisterPrepare("restore", func(context.Context, int64) error {
				prepared++
				return nil
			})

			err := f.svc.Revise(ctx, n, "Use the existing router")

			if !errors.Is(err, plan.ErrAnswered) {
				t.Fatalf("Revise = %v, want ErrAnswered", err)
			}
			if got := f.stored(t, n); !reflect.DeepEqual(got, before) || prepared != 0 {
				t.Errorf("the plan is\n%+v and %d prepare functions ran, want it as before and none:\n%+v", got, prepared, before)
			}
			// The answer is what happens to the plan.
			if err := f.inbox.Dispatch(ctx); err != nil {
				t.Fatal(err)
			}
			if err := f.await(t, n); err != nil {
				t.Fatalf("StepAwaiting = %v, want nil", err)
			}
			if got := f.get(t, n); got.State != item.StateReady {
				t.Errorf("the item is %s, want ready: the approval is carried out", got.State)
			}
		})
	}
}
