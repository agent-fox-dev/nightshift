package review_test

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/review"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// longDiff is a diff of n characters, each line of which is its own.
func longDiff(n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "+line %07d of a long file\n", i)
	}
	return b.String()[:n]
}

// anonymous is findings without their ids.
func anonymous(findings []impl.Finding) []impl.Finding {
	out := make([]impl.Finding, len(findings))
	for i, f := range findings {
		f.ID = ""
		out[i] = f
	}
	return out
}

func TestStep_AsksForAReviewerOfTheGatedVersion(t *testing.T) {
	t.Parallel()
	long := longDiff(500_000)
	f := newFixture(t)
	it, rec := f.reviewing(t)
	// The cases are the reviews of one item, in order: each step but the
	// last ends with a session that is interrupted, so that the next asks
	// again.
	cases := []struct {
		name string
		// arrange brings the reviewing item to the review whose request is
		// read.
		arrange func(t *testing.T)
		holds   []string
		lacks   []string
	}{
		{
			name:  "a first review",
			holds: []string{packageDir, "api/greet.go", `+const Greeting = "hello 1"`, gateSummary, `"verdict"`},
			lacks: []string{"declined", "diff cut:"},
		},
		{
			name:    "a diff longer than a prompt takes, which the hub cut too",
			arrange: func(*testing.T) { f.hub.SetDiff(rec.Workspace, rec.Change, 2, long, true) },
			holds:   []string{long[:400_000] + "\ndiff cut: 100000 characters left out\nthe hub cut the diff at its own limit"},
			lacks:   []string{long[:400_001]},
		},
		{
			name: "a diff holding what the session service replaces in a prompt",
			arrange: func(*testing.T) {
				f.hub.SetDiff(rec.Workspace, rec.Change, 2, "+prompt := \"--rework {input:findings} --result {result}\"\n", false)
			},
			holds: []string{"+prompt := \"--rework {"},
			lacks: []string{"{input:", "{result}"},
		},
		{
			name: "a review after an objection the implementer answered",
			arrange: func(t *testing.T) {
				f.objected(t, it.Number, rec, "declined", "it is named", session.Finding{Text: "name the handler", File: "api/greet.go", Line: 3})
			},
			holds: []string{"name the handler", "declined", "it is named", `+const Greeting = "hello 2"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.arrange != nil {
				tc.arrange(t)
			}
			before := len(f.sessions.asked(session.RoleReviewer))

			f.step(t, it.Number)

			asked := f.sessions.asked(session.RoleReviewer)
			if len(asked) != before+1 {
				t.Fatalf("the step asked for %d reviewer sessions, want one", len(asked)-before)
			}
			req := asked[len(asked)-1]
			current, _ := f.hub.Change(rec.Workspace, rec.Change)
			if req.Item != it.Number || req.Step != "review" || req.Fork != rec.Fork || req.Commit != current.HeadSHA || req.Branch != "" {
				t.Errorf("the request is for item %d, step %q, fork %q, commit %q and branch %q; want item %d, step review, fork %q, commit %q and no branch",
					req.Item, req.Step, req.Fork, req.Commit, req.Branch, it.Number, rec.Fork, current.HeadSHA)
			}
			if req.Accept == nil {
				t.Error("the request has no accept function")
			}
			for _, text := range tc.holds {
				if !strings.Contains(req.Prompt, text) {
					t.Errorf("the prompt lacks %s", brief(text))
				}
			}
			for _, text := range tc.lacks {
				if strings.Contains(req.Prompt, text) {
					t.Errorf("the prompt holds %s, want it not to", brief(text))
				}
			}
			if t.Failed() && len(req.Prompt) < 4000 {
				t.Logf("the prompt:\n%s", req.Prompt)
			}
		})
	}
}

// brief is text quoted, a long one cut and followed by its length.
func brief(text string) string {
	if len(text) > 80 {
		return fmt.Sprintf("%q... (%d bytes)", text[:80], len(text))
	}
	return fmt.Sprintf("%q", text)
}

func TestStep_SendsAVersionNoGatePassedBackToItsImplementer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it, rec := f.reviewing(t)
	// A push outside any session: version 3, which no gate ran on.
	f.push(t, rec)

	f.step(t, it.Number)

	if state := f.get(t, it.Number).State; state != item.StateImplementing {
		t.Errorf("the item is %s, want it implementing", state)
	}
	if got, want := last(f.entries(t, it.Number, "state")), "reviewing -> implementing: version 3 is not gated"; got != want {
		t.Errorf("the item's last move is %q, want %q", got, want)
	}
	if asked := f.sessions.asked(session.RoleReviewer); len(asked) != 0 {
		t.Errorf("the step asked for %d reviewer sessions, want none", len(asked))
	}
	if held := f.reviews(rec); len(held) != 0 {
		t.Errorf("the hub holds the review results %+v, want none", held)
	}
}

func TestAccept_RefusesAnObjectionWhoseFindingNamesNoPlace(t *testing.T) {
	t.Parallel()
	const refusal = "finding names no file and line and no criterion"
	f := newFixture(t)
	it, rec := f.reviewing(t)
	// The session is interrupted: its request is all the test takes.
	f.step(t, it.Number)
	asked := f.sessions.asked(session.RoleReviewer)
	if len(asked) != 1 || asked[0].Accept == nil {
		t.Fatalf("the step asked for %d reviewer sessions, want one with an accept function", len(asked))
	}
	accept := asked[0].Accept

	cases := []struct {
		name     string
		verdict  string
		findings []session.Finding
		refused  bool
	}{
		{"an objection with a text only", session.VerdictObject, []session.Finding{{Text: "t"}}, true},
		{"an objection with a file and no line", session.VerdictObject, []session.Finding{{Text: "t", File: "a.go"}}, true},
		{"an objection with a line and no file", session.VerdictObject, []session.Finding{{Text: "t", Line: 3}}, true},
		{"an objection with one finding that names no place", session.VerdictObject,
			[]session.Finding{{Text: "t", File: "a.go", Line: 3}, {Text: "u"}}, true},
		{"an objection with a file and a line", session.VerdictObject, []session.Finding{{Text: "t", File: "a.go", Line: 3}}, false},
		{"an objection with a criterion", session.VerdictObject, []session.Finding{{Text: "t", Criterion: "REQ-1.2"}}, false},
		{"an agreement with a remark", session.VerdictAgree, []session.Finding{{Text: "nit"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := accept(context.Background(), session.RunResult{ID: "s-review", Outcome: session.Completed,
				Verdict: &session.Verdict{Verdict: tc.verdict, Findings: tc.findings}})
			if !tc.refused {
				if err != nil {
					t.Errorf("accept = %v, want nil", err)
				}
				return
			}
			if err == nil || err.Error() != refusal {
				t.Errorf("accept = %v, want the error %q", err, refusal)
			}
			if held := f.reviews(rec); len(held) != 0 {
				t.Errorf("the hub holds the review results %+v, want none", held)
			}
			if waiting := f.waiting(t, it.Number); len(waiting) != 0 {
				t.Errorf("the findings %+v wait, want none", waiting)
			}
			if state := f.get(t, it.Number).State; state != item.StateReviewing {
				t.Errorf("the item is %s, want it reviewing", state)
			}
		})
	}
}

func TestStep_RefusedReviewLeavesTheItemAsItIs(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it, rec := f.reviewing(t)
	f.verdict(session.VerdictObject, session.Finding{Text: "it is wrong somewhere"})

	f.step(t, it.Number)

	if held := f.reviews(rec); len(held) != 0 {
		t.Errorf("the hub holds the review results %+v after a refused session, want none", held)
	}
	if state, waiting := f.get(t, it.Number).State, f.waiting(t, it.Number); state != item.StateReviewing || len(waiting) != 0 {
		t.Errorf("the item is %s with the findings %+v, want it reviewing with none", state, waiting)
	}
	// The verdict of the next session counts as a first one.
	f.verdict(session.VerdictAgree)
	f.step(t, it.Number)
	if state := f.get(t, it.Number).State; state != item.StateLanding {
		t.Errorf("the item is %s after the reviewer agreed, want it landing", state)
	}
}

func TestReview_AgreementPassesTheCheckAndMovesTheItemToLanding(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it, rec := f.reviewing(t)
	f.verdict(session.VerdictAgree)

	f.step(t, it.Number)

	held := f.reviews(rec)
	if c := held[2]; len(held) != 1 || c.Status != "passed" || c.Summary != "reviewer agrees" {
		t.Errorf("the hub holds the review results %+v, want one that passed on version 2 with the summary reviewer agrees", held)
	}
	if got, want := last(f.entries(t, it.Number, "check")), "nightshift-review passed on version 2: reviewer agrees"; got != want {
		t.Errorf("the thread's last check entry is %q, want %q", got, want)
	}
	if state := f.get(t, it.Number).State; state != item.StateLanding {
		t.Errorf("the item is %s, want it landing", state)
	}
	f.approvedNothing(t)
}

func TestReview_ObjectionSendsItsFindingsBackToTheImplementer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it, rec := f.reviewing(t)
	n := it.Number
	findings := []session.Finding{
		{Text: "handler ignores the name", File: "api/greet.go", Line: 12},
		{Text: "criterion not met", Criterion: "REQ-1.2"},
	}
	want := []impl.Finding{
		{Source: "review", Text: "handler ignores the name", File: "api/greet.go", Line: 12},
		{Source: "review", Text: "criterion not met", Criterion: "REQ-1.2"},
	}
	// The first objection is to version 2, the second to the version its
	// rework pushed.
	for _, version := range []int{2, 3} {
		f.verdict(session.VerdictObject, findings...)

		f.step(t, n)

		c, ok := f.reviews(rec)[version]
		if !ok || c.Status != "failed" || !strings.HasPrefix(c.Summary, "reviewer objects: 2 findings") ||
			!strings.Contains(c.Summary, "handler ignores the name") || !strings.Contains(c.Summary, "criterion not met") {
			t.Errorf("the hub holds %+v for version %d, want a failed review whose summary starts with reviewer objects: 2 findings and holds both texts",
				c, version)
		}
		if waiting := anonymous(f.waiting(t, n)); !reflect.DeepEqual(waiting, want) {
			t.Errorf("after the objection to version %d the findings %+v wait, want %+v", version, waiting, want)
		}
		if state := f.get(t, n).State; state != item.StateImplementing {
			t.Fatalf("the item is %s after the objection to version %d, want it implementing", state, version)
		}
		if open := f.decisions(t, n); len(open) != 0 {
			t.Errorf("the decisions %+v are open after the objection to version %d, want none", open, version)
		}
		// The version the rework pushes is gated, and reviewed again.
		f.reworked(t, n, rec, "fixed", "done")
	}
	f.approvedNothing(t)
}

func TestReview_ThirdObjectionAsksThePerson(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it, rec, d := f.disagreed(t)
	n := it.Number

	kind, _ := f.inbox.Kind(review.KindDisagreement)
	wantOptions := []inbox.Option{
		{Key: "side_with_reviewer", Does: "gives the implementer one more session with the findings as binding"},
		{Key: "side_with_implementer", Does: "passes the review on your word"},
		{Key: "abandon", Does: "ends the item without landing"},
	}
	if !reflect.DeepEqual(kind.Options, wantOptions) {
		t.Errorf("the kind's options are %+v, want %+v", kind.Options, wantOptions)
	}
	if want := fmt.Sprintf("The reviewer objected to item %d 3 times. Whose side do you take?", n); d.Question != want {
		t.Errorf("the question is %q, want %q", d.Question, want)
	}
	if d.Recommended != "side_with_reviewer" || d.Blocks != fmt.Sprintf("item %d", n) || d.Thread != it.Thread {
		t.Errorf("the decision recommends %q, blocks %q and is on the thread %d; want side_with_reviewer, item %d and the item's thread %d",
			d.Recommended, d.Blocks, d.Thread, n, it.Thread)
	}
	var shown []string
	var linked bool
	for _, e := range d.Evidence {
		shown = append(shown, e.Text)
		linked = linked || (e.URL != "" && e.URL == rec.ChangeURL)
	}
	evidence := strings.Join(shown, "\n")
	for _, text := range []string{"still wrong", "name the handler", "declined: it is named", "the criterion is not met", "fixed: renamed"} {
		if !strings.Contains(evidence, text) {
			t.Errorf("the evidence lacks %q; it is %q", text, shown)
		}
	}
	if !linked {
		t.Errorf("the evidence %+v does not link the change %s", d.Evidence, rec.ChangeURL)
	}
	if it.State != item.StateReviewing || it.WaitingOn == nil || it.WaitingOn.ID != d.ID {
		t.Errorf("the item is %s and waits on %+v, want it reviewing and waiting on the decision %d", it.State, it.WaitingOn, d.ID)
	}
	if waiting := f.waiting(t, n); len(waiting) != 0 {
		t.Errorf("the findings %+v wait after the third objection, want none", waiting)
	}
	if c := f.reviews(rec)[4]; c.Status != "failed" || !strings.HasPrefix(c.Summary, "reviewer objects: 1 findings") {
		t.Errorf("the hub holds %+v for version 4, want a failed review", c)
	}
	// Two reworks, one after each of the first two objections.
	if reworks := len(f.sessions.asked(session.RoleImplementer)); reworks != 2 {
		t.Errorf("%d implementer sessions were asked for, want the 2 before the third review", reworks)
	}
	// A step of an item that waits on the person asks for nothing.
	f.step(t, n)
	if reviews := len(f.sessions.asked(session.RoleReviewer)); reviews != 3 {
		t.Errorf("%d reviewer sessions were asked for, want 3", reviews)
	}
}

func TestDisagreement_CarriesOutTheAnswer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		option string
		// paused answers while the item is paused, and resumes it after.
		paused bool
		state  string
	}{
		{name: "side with the reviewer", option: "side_with_reviewer", state: item.StateImplementing},
		{name: "side with the implementer", option: "side_with_implementer", state: item.StateLanding},
		{name: "side with the implementer of a paused item", option: "side_with_implementer", paused: true, state: item.StateLanding},
		{name: "abandon", option: "abandon", state: item.StateAbandoned},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			it, rec, d := f.disagreed(t)
			n := it.Number
			if tc.paused {
				f.sessions.pause(n)
			}

			answered := f.answer(t, d, tc.option)

			if tc.paused {
				if state, c := f.get(t, n).State, f.reviews(rec)[4]; state != item.StateReviewing || c.Status != "failed" {
					t.Errorf("the paused item is %s and its review %s after the answer, want it reviewing and the review failed", state, c.Status)
				}
				if err := f.sessions.resume(ctx, f.get(t, n)); err != nil {
					t.Fatalf("the resume: %v", err)
				}
			}
			reports := len(f.hub.Sent(http.MethodPut, "/checks/"+review.CheckName))
			// The inbox may call a handler twice for one answer.
			if err := review.CarryOut(ctx, f.svc, answered); err != nil {
				t.Errorf("the handler called a second time: %v, want nil", err)
			}

			if state := f.get(t, n).State; state != tc.state {
				t.Fatalf("the item is %s after %s, want %s", state, tc.option, tc.state)
			}
			if again := len(f.hub.Sent(http.MethodPut, "/checks/"+review.CheckName)); again != reports {
				t.Errorf("the second call of the handler reported %d results of the review, want none", again-reports)
			}
			waiting := f.waiting(t, n)
			switch tc.option {
			case "side_with_reviewer":
				want := []impl.Finding{{ID: fmt.Sprintf("review-%d-1", d.ID), Source: "review", Text: "still wrong", File: "a.go", Line: 1, Binding: true}}
				if !reflect.DeepEqual(waiting, want) {
					t.Fatalf("the findings waiting are %+v, want %+v", waiting, want)
				}
				// The rework is given the finding as binding and pushes
				// version 5, which passes its gate; a further objection goes
				// to the person at once.
				f.reworked(t, n, rec, "fixed", "now it is right")
				reworks := f.sessions.asked(session.RoleImplementer)
				if file := reworks[len(reworks)-1].Inputs["findings"]; !strings.Contains(file, `"binding":true`) {
					t.Errorf("the findings file of the rework is %s, want its finding binding", file)
				}
				f.verdict(session.VerdictObject, session.Finding{Text: "wrong again", File: "a.go", Line: 2})
				f.step(t, n)
				open := f.decisions(t, n)
				if len(open) != 1 || open[0].Kind != review.KindDisagreement || open[0].ID == d.ID ||
					open[0].Question != fmt.Sprintf("The reviewer objected to item %d 4 times. Whose side do you take?", n) {
					t.Errorf("the open decisions after a further objection are %+v, want a new one of the kind %s for 4 objections", open, review.KindDisagreement)
				}
				if state, waiting := f.get(t, n).State, f.waiting(t, n); state != item.StateReviewing || len(waiting) != 0 {
					t.Errorf("the item is %s with the findings %+v after a further objection, want it reviewing with none", state, waiting)
				}
				if again := f.sessions.asked(session.RoleImplementer); len(again) != len(reworks) {
					t.Errorf("%d implementer sessions were asked for after a further objection, want none", len(again)-len(reworks))
				}
			case "side_with_implementer":
				c := f.reviews(rec)[4]
				if c.Status != "passed" || c.Summary != "passed by the owner's decision: side_with_implementer" {
					t.Errorf("the hub holds %+v for version 4, want a review passed by the owner's decision: side_with_implementer", c)
				}
				if len(waiting) != 0 {
					t.Errorf("the findings %+v wait, want none", waiting)
				}
			case "abandon":
				if got := last(f.entries(t, n, "state")); !strings.Contains(got, "review disagreement: abandoned by the person") {
					t.Errorf("the item's last move is %q, want one for the reason review disagreement: abandoned by the person", got)
				}
				if len(waiting) != 0 {
					t.Errorf("the findings %+v wait for an abandoned item, want none", waiting)
				}
			}
			f.approvedNothing(t)
		})
	}
}
