package plan_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

func TestStepPlanning_AsksForTheReviewerOfTheAcceptedPackage(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it, head := f.reviewing(t, item.KindChangeRequest)
	f.thenReview(session.VerdictObject, session.Finding{Text: "REQ-1.2 has no contract", Criterion: "REQ-1.2"})
	revised := f.thenRevision(t, it.Number, plannerPackage(t, pkgRevised), reply("r1.1", "changed", "added the contract"))
	// The second review stops before its verdict.
	f.sessions.thenResult(session.RunResult{Outcome: session.Interrupted})

	f.steps(t, it.Number, 3)

	asked := f.sessions.asked()[1:]
	if len(asked) != 3 {
		t.Fatalf("three steps asked for %d sessions, want a review, a revision and a review", len(asked))
	}
	first := asked[0].Spec
	want := session.Spec{Item: it.Number, Role: session.RoleReviewer, Step: "plan_review", Fork: forkOf(it.Number), Commit: head, Prompt: first.Prompt}
	if !reflect.DeepEqual(first, want) {
		t.Errorf("the first review asked for is\n%+v, want\n%+v", first, want)
	}
	for _, part := range []string{"Sort the list", greetingDir, `"verdict"`, `"findings"`} {
		if !strings.Contains(first.Prompt, part) {
			t.Errorf("the first review's prompt does not hold %q:\n%s", part, first.Prompt)
		}
	}
	for _, part := range []string{"r1.1", "no reply"} {
		if strings.Contains(first.Prompt, part) {
			t.Errorf("the first review's prompt holds %q, want it to name no finding:\n%s", part, first.Prompt)
		}
	}
	second := asked[2].Spec
	if *revised == head || *revised == "" {
		t.Fatalf("the revision pushed the commit %q, want another than the first package's %s", *revised, head)
	}
	want = session.Spec{Item: it.Number, Role: session.RoleReviewer, Step: "plan_review", Fork: forkOf(it.Number), Commit: *revised, Prompt: second.Prompt}
	if !reflect.DeepEqual(second, want) {
		t.Errorf("the second review asked for is\n%+v, want\n%+v", second, want)
	}
	for _, part := range []string{"Sort the list", greetingDir, `"verdict"`, "r1.1", "REQ-1.2 has no contract", "added the contract"} {
		if !strings.Contains(second.Prompt, part) {
			t.Errorf("the second review's prompt does not hold %q:\n%s", part, second.Prompt)
		}
	}
}

func TestStepPlanning_ShowsALaterReviewAFindingThePlannerDidNotReplyTo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it, _ := f.reviewing(t, item.KindChangeRequest)
	f.thenReview(session.VerdictObject, session.Finding{Text: "the path has one step"})
	f.thenRevision(t, it.Number, nil)
	f.sessions.thenResult(session.RunResult{Outcome: session.Interrupted})

	f.steps(t, it.Number, 3)

	asked := f.sessions.asked()
	prompt := asked[len(asked)-1].Prompt
	for _, part := range []string{"r1.1", "the path has one step", "no reply"} {
		if !strings.Contains(prompt, part) {
			t.Errorf("the second review's prompt does not hold %q:\n%s", part, prompt)
		}
	}
}

func TestStepPlanning_EndsPlanningWhenTheReviewerAgreesOrObjectedToTheEnd(t *testing.T) {
	t.Parallel()
	const agree, object = session.VerdictAgree, session.VerdictObject
	tests := []struct {
		name string
		// rounds is the service's number of rounds, 0 for its default.
		rounds int
		// verdicts are the verdicts of the reviews, in order.
		verdicts []string
		// wantRevisions is how many revisions the planner is asked for,
		// wantVerdict and wantRound how planning ends.
		wantRevisions int
		wantVerdict   string
		wantRound     int
	}{
		{name: "the reviewer agrees at once", verdicts: []string{agree}, wantVerdict: agree, wantRound: 1},
		{name: "one objection", verdicts: []string{object, agree}, wantRevisions: 1, wantVerdict: agree, wantRound: 2},
		{name: "two objections", verdicts: []string{object, object, agree}, wantRevisions: 2, wantVerdict: agree, wantRound: 3},
		{name: "three objections", verdicts: []string{object, object, object}, wantRevisions: 3, wantVerdict: object, wantRound: 3},
		{name: "one objection of a service with one round", rounds: 1, verdicts: []string{object}, wantRevisions: 1, wantVerdict: object, wantRound: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, func(c *plan.Config) { c.Rounds = tt.rounds })
			it, _ := f.reviewing(t, item.KindChangeRequest)
			var wantEntries []string
			for i, verdict := range tt.verdicts {
				if verdict == agree {
					f.thenReview(agree)
					wantEntries = append(wantEntries, "reviewer: agree")
					continue
				}
				// Each objection has as many findings as its round counts.
				var findings []session.Finding
				for n := range i + 1 {
					findings = append(findings, session.Finding{Text: fmt.Sprintf("finding %d of review %d", n+1, i+1)})
				}
				f.thenReview(object, findings...)
				wantEntries = append(wantEntries, fmt.Sprintf("reviewer: object, %d findings", i+1))
				f.thenRevision(t, it.Number, nil, reply(fmt.Sprintf("r%d.1", i+1), "unchanged", fmt.Sprintf("reply of revision %d", i+1)))
			}

			p := f.toTheEnd(t, it.Number)
			// However often the step is called then, it asks for nothing.
			f.steps(t, it.Number, 2)

			asked := f.sessions.asked()[1:]
			if reviews, revisions := by(asked, session.RoleReviewer), by(asked, session.RolePlanner); len(reviews) != len(tt.verdicts) || len(revisions) != tt.wantRevisions {
				t.Errorf("the steps asked for %d reviews and %d revisions, want %d and %d", len(reviews), len(revisions), len(tt.verdicts), tt.wantRevisions)
			}
			if p.Verdict != tt.wantVerdict || p.Round != tt.wantRound {
				t.Errorf("planning ended with the verdict %q in round %d, want %q in round %d", p.Verdict, p.Round, tt.wantVerdict, tt.wantRound)
			}
			if got := f.entries(t, it.Number, "plan_review"); !slices.Equal(got, wantEntries) {
				t.Errorf("the thread's plan_review entries are %q, want %q", got, wantEntries)
			}
			if again := f.stored(t, it.Number); !reflect.DeepEqual(again, p) {
				t.Errorf("the plan after further steps is\n%+v, want it as it ended:\n%+v", again, p)
			}
			var want []plan.Finding
			if tt.wantVerdict == object {
				// The last review's findings, with the last revision's reply.
				last := len(tt.verdicts)
				want = append(want, plan.Finding{ID: fmt.Sprintf("r%d.1", last), Source: plan.SourceReview, Text: fmt.Sprintf("finding 1 of review %d", last),
					Action: "unchanged", Reply: fmt.Sprintf("reply of revision %d", last)})
				for n := 2; n <= last; n++ {
					want = append(want, plan.Finding{ID: fmt.Sprintf("r%d.%d", last, n), Source: plan.SourceReview,
						Text: fmt.Sprintf("finding %d of review %d", n, last), Reply: "no reply"})
				}
			}
			if len(p.Findings)+len(want) != 0 && !reflect.DeepEqual(p.Findings, want) {
				t.Errorf("the plan's findings at the end are\n%+v, want\n%+v", p.Findings, want)
			}
		})
	}
}

// objected is a fixture whose item's plan the first review objected to
// with two findings, after the person added one of their own: the plan
// waits for its revision. It returns the item and the first package's
// commit.
func objected(t *testing.T) (*fixture, item.Item, string) {
	t.Helper()
	f := newFixture(t)
	it, head := f.reviewing(t, item.KindChangeRequest)
	if err := f.svc.AddFinding(context.Background(), it.Number, "Keep the old log line"); err != nil {
		t.Fatalf("AddFinding = %v, want nil", err)
	}
	f.thenReview(session.VerdictObject, session.Finding{Text: "a", Criterion: "REQ-1.2"}, session.Finding{Text: "b", File: "prd.md", Line: 3})
	f.steps(t, it.Number, 1)
	return f, it, head
}

func TestStepPlanning_AsksThePlannerToAnswerTheFindings(t *testing.T) {
	t.Parallel()
	f, it, _ := objected(t)
	if kind, text := f.lastEntry(t, it.Number); kind != "plan_review" || text != "reviewer: object, 2 findings" {
		t.Errorf("the thread's last entry is %s %q, want plan_review \"reviewer: object, 2 findings\"", kind, text)
	}
	if p := f.stored(t, it.Number); p.Phase != plan.PhaseRevise || p.Round != 1 || p.Verdict != session.VerdictObject {
		t.Errorf("the plan after the objection is %+v, want it in revise after round 1 with the verdict object", p)
	}
	// The revision stops before it wrote anything.
	f.sessions.thenResult(session.RunResult{Outcome: session.Interrupted})

	f.steps(t, it.Number, 1)

	asked := f.sessions.asked()
	rv := asked[len(asked)-1].Spec
	if rv.Accept == nil {
		t.Fatal("the revision has no acceptance function, want the planner's")
	}
	accept := rv.Accept
	rv.Accept = nil
	want := session.Spec{Item: it.Number, Role: session.RolePlanner, Step: "plan", Fork: forkOf(it.Number), Branch: fmt.Sprintf("item-%d", it.Number),
		Prompt: "/af-spec .specs/05_greeting --unattended --findings {input:findings} --no-activate --result {result}",
		Inputs: map[string]string{"findings": rv.Inputs["findings"]}}
	if !reflect.DeepEqual(rv, want) {
		t.Errorf("the revision asked for is\n%+v, want\n%+v", rv, want)
	}
	wantFindings := []map[string]any{
		{"id": "r1.1", "source": "review", "text": "a", "criterion": "REQ-1.2"},
		{"id": "r1.2", "source": "review", "text": "b"},
		{"id": "p1", "source": "person", "text": "Keep the old log line"},
	}
	if got := findingsOf(t, asked[len(asked)-1]); !reflect.DeepEqual(got, wantFindings) {
		t.Errorf("the findings file is\n%v, want\n%v", got, wantFindings)
	}
	// A revision's result is accepted or refused as a first result is.
	err := accept(context.Background(), session.RunResult{Outcome: session.Completed, ResultFile: []byte(`{"outcome": "invalid"}`)})
	if err == nil || err.Error() != "planner: invalid" {
		t.Errorf("the revision's acceptance of the outcome invalid = %v, want the refusal \"planner: invalid\"", err)
	}
}

func TestStepPlanning_StoresTheRepliesOfARevisionAndHasItsPackageReviewed(t *testing.T) {
	t.Parallel()
	f, it, head := objected(t)
	revised := plannerPackage(t, pkgRevised)
	pushed := f.thenRevision(t, it.Number, revised, reply("r1.1", "changed", "fixed"), reply("p1", "changed", "kept"))

	f.steps(t, it.Number, 1)

	p := f.stored(t, it.Number)
	if p.Phase != plan.PhaseReview || p.Head != *pushed || p.Head == head || p.Round != 1 {
		t.Errorf("the plan after the revision is %+v, want it in review at the revision's commit %s, still in round 1", p, *pushed)
	}
	want := []plan.Finding{
		{ID: "r1.1", Source: plan.SourceReview, Text: "a", Criterion: "REQ-1.2", Action: "changed", Reply: "fixed"},
		{ID: "r1.2", Source: plan.SourceReview, Text: "b", File: "prd.md", Line: 3, Reply: "no reply"},
	}
	if !reflect.DeepEqual(p.Findings, want) {
		t.Errorf("the plan's findings are\n%+v, want\n%+v", p.Findings, want)
	}
	if len(p.Pending) != 0 {
		t.Errorf("the plan's pending findings are %+v, want none after the revision carried them", p.Pending)
	}
	f.wantKept(t, it.Number, *pushed, revised)
	if n := f.keptCommits(t, it.Number); n != 2 {
		t.Errorf("the store keeps the package at %d commits, want the first beside the revision", n)
	}

	// The finding of the person was delivered: the next revision does not
	// carry it, and a further one of the person gets the next id.
	if err := f.svc.AddFinding(context.Background(), it.Number, "And the old flag"); err != nil {
		t.Fatalf("AddFinding = %v, want nil", err)
	}
	f.thenReview(session.VerdictObject, session.Finding{Text: "c"})
	f.sessions.thenResult(session.RunResult{Outcome: session.Interrupted})
	f.steps(t, it.Number, 2)
	asked := f.sessions.asked()
	if review := asked[len(asked)-2]; review.Role != session.RoleReviewer || review.Commit != *pushed {
		t.Errorf("the next review is %+v, want a reviewer's of the revision's commit %s", review.Spec, *pushed)
	}
	wantFindings := []map[string]any{
		{"id": "r2.1", "source": "review", "text": "c"},
		{"id": "p2", "source": "person", "text": "And the old flag"},
	}
	if got := findingsOf(t, asked[len(asked)-1]); !reflect.DeepEqual(got, wantFindings) {
		t.Errorf("the next findings file is\n%v, want\n%v", got, wantFindings)
	}
}

func TestAddFinding_HasAnAgreedPlanRevisedWithThePersonsFindingsAndReviewedAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	it, _ := f.reviewing(t, item.KindChangeRequest)
	for _, text := range []string{"n1", "n2"} {
		if err := f.svc.AddFinding(ctx, it.Number, text); err != nil {
			t.Fatalf("AddFinding(%q) = %v, want nil", text, err)
		}
	}
	if asked := f.sessions.asked(); len(asked) != 1 {
		t.Errorf("after two findings of the person %d sessions were asked for, want the planner's one alone", len(asked))
	}
	f.thenReview(session.VerdictAgree)
	f.thenRevision(t, it.Number, nil, reply("p1", "changed", "done"))
	f.thenReview(session.VerdictAgree)

	f.steps(t, it.Number, 2)

	asked := f.sessions.asked()
	rv := asked[len(asked)-1]
	if rv.Role != session.RolePlanner {
		t.Fatalf("the session after the agreeing review is %+v, want the planner's revision", rv.Spec)
	}
	want := []map[string]any{
		{"id": "p1", "source": "person", "text": "n1"},
		{"id": "p2", "source": "person", "text": "n2"},
	}
	if got := findingsOf(t, rv); !reflect.DeepEqual(got, want) {
		t.Errorf("the findings file is\n%v, want the person's findings alone:\n%v", got, want)
	}
	if p := f.stored(t, it.Number); p.Phase != plan.PhaseReview || len(p.Pending) != 0 || len(p.Findings) != 0 {
		t.Errorf("the plan after the revision is %+v, want it in review with no finding left", p)
	}

	f.steps(t, it.Number, 1)

	asked = f.sessions.asked()
	if last := asked[len(asked)-1]; len(asked) != 4 || last.Role != session.RoleReviewer {
		t.Fatalf("the sessions asked for are %d, the last a %s's, want a further review as the fourth", len(asked), last.Role)
	}
	if p := f.stored(t, it.Number); p.Phase != plan.PhaseEnded || p.Verdict != session.VerdictAgree || p.Round != 2 {
		t.Errorf("the plan is %+v, want it ended as agreed after its second review", p)
	}
	if got, want := f.entries(t, it.Number, "plan_review"), []string{"reviewer: agree", "reviewer: agree"}; !slices.Equal(got, want) {
		t.Errorf("the thread's plan_review entries are %q, want %q", got, want)
	}
}

func TestStepPlanning_RevisesForAFindingOfThePersonBeforePlanningEnds(t *testing.T) {
	t.Parallel()
	f := newFixture(t, func(c *plan.Config) { c.Rounds = 1 })
	it, _ := f.reviewing(t, item.KindChangeRequest)
	f.thenReview(session.VerdictObject, session.Finding{Text: "a"})
	f.thenRevision(t, it.Number, nil, reply("r1.1", "changed", "fixed"))
	f.steps(t, it.Number, 2)
	if p := f.stored(t, it.Number); p.Phase != plan.PhaseEnded {
		t.Fatalf("the plan is %+v after its last round, want it ended", p)
	}
	// The person's finding comes after the last round, before the item
	// moved on.
	if err := f.svc.AddFinding(context.Background(), it.Number, "Keep the old log line"); err != nil {
		t.Fatalf("AddFinding = %v, want nil", err)
	}
	f.thenRevision(t, it.Number, nil, reply("p1", "changed", "kept"))
	f.thenReview(session.VerdictAgree)

	f.steps(t, it.Number, 3)

	if got := f.get(t, it.Number); got.State != item.StatePlanning {
		t.Fatalf("the item is %s, want it still planning: planning ends only once no finding of the person waits", got.State)
	}
	revisions := by(f.sessions.asked(), session.RolePlanner)
	want := []map[string]any{{"id": "p1", "source": "person", "text": "Keep the old log line"}}
	if got := findingsOf(t, revisions[len(revisions)-1]); len(revisions) != 3 || !reflect.DeepEqual(got, want) {
		t.Errorf("the planner was asked %d times, the last with the findings %v, want a third time with the person's alone: %v", len(revisions), got, want)
	}
	if p := f.stored(t, it.Number); p.Phase != plan.PhaseEnded || p.Verdict != session.VerdictAgree || len(p.Pending) != 0 {
		t.Errorf("the plan is %+v, want it ended as agreed with nothing pending", p)
	}
}

func TestAddFinding_TakesAFindingForAPlanThatIsDueAtWorkOrBeforeThePerson(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// make gives the number of the item and the text to add.
		make func(t *testing.T, f *fixture) (int64, string)
		// want is what the error is, nil for none.
		want error
	}{
		{name: "an empty text", make: func(t *testing.T, f *fixture) (int64, string) {
			return f.planned(t, item.KindChangeRequest).Number, ""
		}, want: plan.ErrInvalid},
		{name: "a blank text", make: func(t *testing.T, f *fixture) (int64, string) {
			return f.planned(t, item.KindDefect).Number, " \n\t"
		}, want: plan.ErrInvalid},
		{name: "an item that is ready", make: func(t *testing.T, f *fixture) (int64, string) {
			it := f.planned(t, item.KindChangeRequest)
			f.walk(t, it.Number, item.StateReady)
			return it.Number, "n"
		}, want: plan.ErrNotPlanning},
		{name: "a spec package", make: func(t *testing.T, f *fixture) (int64, string) { return f.spec(t).Number, "n" }, want: plan.ErrNotPlanning},
		{name: "no item", make: func(*testing.T, *fixture) (int64, string) { return 999, "n" }, want: item.ErrNotFound},
		{name: "a linked item that is new", make: func(t *testing.T, f *fixture) (int64, string) {
			return f.linked(t, item.KindDefect).Number, "n"
		}},
		{name: "an item in planning", make: func(t *testing.T, f *fixture) (int64, string) {
			return f.planned(t, item.KindDefect).Number, "n"
		}},
		{name: "an item that awaits its approval", make: func(t *testing.T, f *fixture) (int64, string) {
			it := f.planned(t, item.KindChangeRequest)
			f.walk(t, it.Number, item.StateAwaitingApproval)
			return it.Number, "n"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n, text := tt.make(t, f)

			err := f.svc.AddFinding(context.Background(), n, text)

			if !errors.Is(err, tt.want) || (tt.want == nil && err != nil) {
				t.Fatalf("AddFinding(%d, %q) = %v, want %v", n, text, err, tt.want)
			}
			var want []plan.Finding
			if tt.want == nil {
				want = []plan.Finding{{ID: "p1", Source: plan.SourcePerson, Text: text}}
			}
			if got := f.stored(t, n).Pending; len(got)+len(want) != 0 && !reflect.DeepEqual(got, want) {
				t.Errorf("the plan's pending findings are %+v, want %+v", got, want)
			}
			if asked := f.sessions.asked(); len(asked) != 0 {
				t.Errorf("AddFinding asked for the sessions %+v, want none", asked)
			}
		})
	}
}

func TestPendingFindings_CountsThePersonsFindingsNoRevisionWasGivenYet(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	it, _ := f.reviewing(t, item.KindDefect)
	pending := func(n int64) int {
		t.Helper()
		count, err := f.svc.PendingFindings(ctx, n)
		if err != nil {
			t.Fatalf("PendingFindings(%d): %v", n, err)
		}
		return count
	}
	if got := pending(it.Number); got != 0 {
		t.Errorf("before a finding of the person PendingFindings = %d, want 0", got)
	}
	for _, text := range []string{"n1", "n2"} {
		if err := f.svc.AddFinding(ctx, it.Number, text); err != nil {
			t.Fatalf("AddFinding(%q) = %v", text, err)
		}
	}
	if got := pending(it.Number); got != 2 {
		t.Errorf("after two findings of the person PendingFindings = %d, want 2", got)
	}
	f.thenReview(session.VerdictAgree)
	f.thenRevision(t, it.Number, nil, reply("p1", "changed", "done"), reply("p2", "changed", "done"))

	f.steps(t, it.Number, 2)

	if got := pending(it.Number); got != 0 {
		t.Errorf("after the revision that was given them PendingFindings = %d, want 0", got)
	}
	if got := pending(999); got != 0 {
		t.Errorf("for an item with no plan PendingFindings = %d, want 0", got)
	}
}

func TestStepPlanning_ShowsALaterReviewEveryEarlierFindingWithItsReply(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	it, _ := f.reviewing(t, item.KindChangeRequest)
	n := it.Number
	if err := f.svc.AddFinding(ctx, n, "Keep the old log line"); err != nil {
		t.Fatalf("AddFinding = %v, want nil", err)
	}
	f.thenReview(session.VerdictObject, session.Finding{Text: "the contract is missing"}, session.Finding{Text: "the path has one step"})
	f.thenRevision(t, n, nil, reply("r1.1", "changed", "added the contract"), reply("p1", "unchanged", "the line stays"))
	f.thenReview(session.VerdictObject, session.Finding{Text: "the task names no file"})
	f.thenRevision(t, n, nil, reply("r2.1", "changed", "named the file"))
	// The third review stops before its verdict.
	f.sessions.thenResult(session.RunResult{Outcome: session.Interrupted})

	f.steps(t, n, 5)

	reviews := by(f.sessions.asked(), session.RoleReviewer)
	if len(reviews) != 3 {
		t.Fatalf("the steps asked for %d reviews, want three", len(reviews))
	}
	// holds fails the test unless prompt holds each finding of ids as one
	// entry with its text and its reply, and none of absent.
	holds := func(which, prompt string, entries, absent []string) {
		t.Helper()
		for _, entry := range entries {
			if !strings.Contains(prompt, entry) {
				t.Errorf("the %s review's prompt does not hold %q:\n%s", which, entry, prompt)
			}
		}
		for _, id := range absent {
			if strings.Contains(prompt, id) {
				t.Errorf("the %s review's prompt holds %q, want no finding made after it:\n%s", which, id, prompt)
			}
		}
	}
	first := []string{
		"- r1.1: the contract is missing\n  Reply: added the contract\n",
		"- r1.2: the path has one step\n  Reply: no reply\n",
		"- p1: Keep the old log line\n  Reply: the line stays\n",
	}
	holds("second", reviews[1].Prompt, first, []string{"r2.1"})
	holds("third", reviews[2].Prompt, append(first, "- r2.1: the task names no file\n  Reply: named the file\n"), []string{"r3.1"})

	// The plan shows the last review's findings alone, and stores the reply
	// to the person's finding with it.
	p := f.stored(t, n)
	wantLast := []plan.Finding{{ID: "r2.1", Source: plan.SourceReview, Text: "the task names no file", Action: "changed", Reply: "named the file"}}
	if !reflect.DeepEqual(p.Findings, wantLast) {
		t.Errorf("the plan's findings are\n%+v, want the last review's:\n%+v", p.Findings, wantLast)
	}
	wantPerson := plan.Finding{ID: "p1", Source: plan.SourcePerson, Text: "Keep the old log line", Action: "unchanged", Reply: "the line stays"}
	if !slices.Contains(p.History, wantPerson) {
		t.Errorf("the plan's history is\n%+v, want it to hold the person's finding with its reply:\n%+v", p.History, wantPerson)
	}
}

func TestStepPlanning_ShowsAReviewThePersonsFindingAfterThePlanWasSentBack(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it, _ := f.reviewing(t, item.KindChangeRequest)
	n := it.Number
	f.thenReview(session.VerdictObject, session.Finding{Text: "the contract is missing"})
	f.thenRevision(t, n, nil, reply("r1.1", "changed", "added the contract"))
	f.thenReview(session.VerdictAgree)
	f.toTheEnd(t, n)
	f.steps(t, n, 1)
	f.answer(t, f.asked(t, n), "revise", "Use the existing router")
	if err := f.await(t, n); err != nil {
		t.Fatalf("StepAwaiting = %v, want nil", err)
	}
	if p := f.stored(t, n); len(p.History) != 0 {
		t.Fatalf("the plan's history is %+v once the rounds are counted from zero, want none", p.History)
	}
	f.thenRevision(t, n, nil, reply("p1", "changed", "used it"))
	f.sessions.thenResult(session.RunResult{Outcome: session.Interrupted})

	f.steps(t, n, 2)

	asked := f.sessions.asked()
	review := asked[len(asked)-1]
	if review.Role != session.RoleReviewer {
		t.Fatalf("the last session asked for is a %s's, want the review of the revision", review.Role)
	}
	if want := "- p1: Use the existing router\n  Reply: used it\n"; !strings.Contains(review.Prompt, want) {
		t.Errorf("the review's prompt does not hold %q:\n%s", want, review.Prompt)
	}
	// What was found before the plan was sent back is the person's to
	// have weighed: the rounds, and their findings, start again.
	if strings.Contains(review.Prompt, "r1.1") {
		t.Errorf("the review's prompt holds r1.1, a finding from before the rounds were counted from zero:\n%s", review.Prompt)
	}
}

func TestStepPlanning_ReviewsAgainAfterAReviewWithoutAVerdictItCanActOn(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name    string
		verdict *session.Verdict
		// stored makes the plan one an earlier daemon stored in revise with
		// nothing to answer, in place of the review.
		stored bool
	}{
		{name: "no verdict"},
		{name: "a verdict that is neither", verdict: &session.Verdict{Verdict: "maybe"}},
		{name: "an objection without a finding", verdict: &session.Verdict{Verdict: session.VerdictObject}},
		{name: "a plan stored in revise with no finding", stored: true},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, _ := f.reviewing(t, item.KindChangeRequest)
			n := it.Number
			before := f.stored(t, n)
			if r.stored {
				if _, err := f.store.DB().Exec(`UPDATE plans SET phase = 'revise' WHERE item = ?`, n); err != nil {
					t.Fatal(err)
				}
			} else {
				f.sessions.thenResult(session.RunResult{ID: "s-review", Outcome: session.Completed, Verdict: r.verdict})
			}

			if err := f.step(t, n); err != nil {
				t.Fatalf("StepPlanning = %v, want nil", err)
			}

			if got := f.stored(t, n); !reflect.DeepEqual(got, before) {
				t.Errorf("the plan is\n%+v, want it in review as before, no round counted:\n%+v", got, before)
			}
			if !r.stored {
				if got := f.entries(t, n, "plan_review_unusable"); len(got) != 1 {
					t.Errorf("the thread's plan_review_unusable entries are %q, want one that says what the reviewer left", got)
				}
			}
			if got := f.entries(t, n, "plan_review"); len(got) != 0 {
				t.Errorf("the thread's plan_review entries are %q, want none", got)
			}
			// The next call has the package reviewed again, and goes on.
			f.thenReview(session.VerdictAgree)
			if err := f.step(t, n); err != nil {
				t.Fatalf("the next StepPlanning = %v, want nil", err)
			}
			asked := f.sessions.asked()
			if last := asked[len(asked)-1]; last.Role != session.RoleReviewer {
				t.Errorf("the next session asked for is a %s's, want a reviewer's", last.Role)
			}
			if p := f.stored(t, n); p.Phase != plan.PhaseEnded || p.Round != 1 {
				t.Errorf("the plan is %+v, want it ended after its first counted round", p)
			}
		})
	}
}

func TestStepPlanning_TakesARevisionTheBranchHoldsWithoutASecondPlanner(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// pushed is the package the branch holds beyond the accepted head.
		pushed string
		// wantTaken is whether it is taken as the revision's result;
		// otherwise the planner is asked for.
		wantTaken bool
	}{
		{name: "a revised draft that was not stored", pushed: pkgRevised, wantTaken: true},
		{name: "a package that is not accepted", pushed: pkgUnknownCriterion},
		{name: "the accepted package again", pushed: pkgGreeting},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f, it, accepted := objected(t)
			n := it.Number
			// A revision pushed and the daemon stopped before it stored the
			// result: the branch is ahead of the accepted head.
			files := plannerPackage(t, r.pushed)
			files = maps.Clone(files)
			files["notes.md"] = "a note\n"
			head := f.push(t, n, files)
			sessions := len(f.sessions.asked())
			f.sessions.thenResult(session.RunResult{Outcome: session.Interrupted})

			if err := f.step(t, n); err != nil {
				t.Fatalf("StepPlanning = %v, want nil", err)
			}

			asked := f.sessions.asked()[sessions:]
			p := f.stored(t, n)
			if !r.wantTaken {
				if len(asked) != 1 || asked[0].Role != session.RolePlanner || p.Phase != plan.PhaseRevise || p.Head != accepted {
					t.Errorf("the step asked for %d sessions and the plan is %+v, want the planner's revision asked for and the plan as it was", len(asked), p)
				}
				return
			}
			if len(asked) != 0 {
				t.Fatalf("the step asked for the sessions %+v, want none: the revision is on the branch", asked)
			}
			if p.Phase != plan.PhaseReview || p.Head != head || p.Round != 1 {
				t.Errorf("the plan is %+v, want it in review at the branch's head %s, still in round 1", p, head)
			}
			want := []plan.Finding{
				{ID: "r1.1", Source: plan.SourceReview, Text: "a", Criterion: "REQ-1.2", Reply: "no reply"},
				{ID: "r1.2", Source: plan.SourceReview, Text: "b", File: "prd.md", Line: 3, Reply: "no reply"},
			}
			if !reflect.DeepEqual(p.Findings, want) {
				t.Errorf("the plan's findings are\n%+v, want each without a reply:\n%+v", p.Findings, want)
			}
			// Whether that revision was given the person's finding is not
			// known: the next one is.
			if wantPending := []plan.Finding{{ID: "p1", Source: plan.SourcePerson, Text: "Keep the old log line"}}; !reflect.DeepEqual(p.Pending, wantPending) {
				t.Errorf("the plan's pending findings are %+v, want the person's kept: %+v", p.Pending, wantPending)
			}
			f.wantKept(t, n, head, files)
		})
	}
}

func TestStepPlanning_GivesTheRevisionOfAReopenedPlanTheDraftThatWasApproved(t *testing.T) {
	t.Parallel()
	runner, _ := recordingRunner(t)
	f := newFixture(t, activating(t, runner))
	ctx := context.Background()
	it, accepted := f.awaiting(t, pkgGreeting)
	n := it.Number
	f.approve(t, n)
	if got := f.toRest(t, n); got.State != item.StateReady {
		t.Fatalf("the item is %s after the approval, want ready", got.State)
	}
	// The package was implemented on the branch, landed and reverted: the
	// branch holds it active, and code beside it.
	implemented := f.push(t, n, map[string]string{"greet.go": "package greet\n"})
	f.walk(t, n, toVerifying...)
	if err := f.svc.Reopen(ctx, n, "reverted after failed health command", []plan.Evidence{{Label: "health command output", Text: "FAIL greet_test"}}); err != nil {
		t.Fatalf("Reopen = %v, want nil", err)
	}
	f.toRest(t, n)
	f.answer(t, f.open(t, n)[0], "revise", "Keep the old greeting")
	if err := f.await(t, n); err != nil {
		t.Fatalf("StepAwaiting carrying out revise = %v, want nil", err)
	}

	// The first revision is interrupted, and the daemon asks for it again:
	// each finds the package a draft, holding the text that was approved.
	var given []string
	planner := func() (session.RunResult, error) {
		head := f.hub.Ref(forkOf(n), branchOf(n))
		given = append(given, f.packageAt(t, n, head).Status)
		if diff := f.forkGit(t, n, "diff", "--name-only", accepted, head, "--", greetingDir); diff != "" {
			t.Errorf("the package the planner is given differs from the accepted one in %q, want the text that was approved", diff)
		}
		return session.RunResult{Outcome: session.Interrupted}, nil
	}
	f.sessions.then(func(sched.Request) (session.RunResult, error) { return planner() })
	f.sessions.then(func(sched.Request) (session.RunResult, error) { return planner() })
	revised := plannerPackage(t, pkgRevised)
	pushed := f.thenRevision(t, n, revised, reply("p1", "changed", "kept"))
	revisions := len(f.sessions.asked())

	f.steps(t, n, 1)
	f.steps(t, n, 1)
	if got := by(f.sessions.asked()[revisions:], session.RolePlanner); len(got) != 2 ||
		!strings.HasPrefix(got[0].Prompt, "/af-spec "+greetingDir+" --unattended --findings ") {
		t.Fatalf("the steps asked for the planner sessions %+v, want two revisions of %s", got, greetingDir)
	}
	if !slices.Equal(given, []string{"draft", "draft"}) {
		t.Fatalf("the revisions were given the package with the statuses %q, want a draft each time", given)
	}
	head := f.hub.Ref(forkOf(n), branchOf(n))
	if got := f.forkGit(t, n, "log", "--format=%s|%an <%ae>", implemented+".."+head); got != "chore: return package 05_greeting to draft|nightshift <nightshift@localhost>" {
		t.Errorf("the branch holds the commits %q since the implementation, want one by nightshift that returns the package to draft", got)
	}
	if names := f.forkGit(t, n, "diff", "--name-only", implemented, head); names == "" || slices.ContainsFunc(strings.Fields(names), func(name string) bool {
		return !strings.HasPrefix(name, greetingDir+"/")
	}) {
		t.Errorf("returning the package to draft changed %q, want files of the package's directory alone", names)
	}

	// The revision is taken, reviewed and approved, and its package is
	// activated as a first one is.
	f.steps(t, n, 1)
	if p := f.stored(t, n); p.Phase != plan.PhaseReview || p.Head != *pushed {
		t.Fatalf("the plan after the revision is %+v, want it in review at the revision's commit %s", p, *pushed)
	}
	f.before(t, f.get(t, n))
	f.approve(t, n)
	if got := f.toRest(t, n); got.State != item.StateReady {
		t.Fatalf("the item is %s after the revised plan was approved, want ready", got.State)
	}
	if spec := f.packageAt(t, n, f.hub.Ref(forkOf(n), branchOf(n))); spec.Status != "active" {
		t.Errorf("the revised package has the status %q after its approval, want active", spec.Status)
	}
}
