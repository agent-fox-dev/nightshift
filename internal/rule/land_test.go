package rule_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/rule"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// approvedChecks is the landing of an approved rule: the three checks,
// then the land.
var approvedChecks = []string{"check nightshift-gate", "check nightshift-review", "check nightshift-release", "land"}

func TestPass_ReportsTheThreeChecksAndLandsAnApprovedRule(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	d, rd, number := f.proposed(t)

	f.answerRule(t, rd.ID, rule.OptionApprove, "")
	f.svc.Pass(ctx)

	if got := f.landing(number); !slices.Equal(got, approvedChecks) {
		t.Errorf("the hub saw %q, want the three checks before one land", got)
	}
	checks := f.hub.Checks("demo", number)
	if len(checks) != 3 {
		t.Fatalf("the checks = %+v, want three", checks)
	}
	for _, c := range checks {
		if c.Status != "passed" || c.Version != 1 || c.Summary != "rule approved by the owner" {
			t.Errorf("the check %+v, want passed on version 1 with the summary rule approved by the owner", c)
		}
	}
	lands := f.hub.LandRequests("demo", number)
	if len(lands) != 1 {
		t.Fatalf("the hub saw %d land requests, want 1", len(lands))
	}
	body := lands[0].JSON(t)
	if body["expected_version"] != float64(1) || body["override"] != nil {
		t.Errorf("the land's body = %v, want expected_version 1 and no override", body)
	}
	if got := f.hub.Approvals("demo", number); len(got) != 0 {
		t.Errorf("the hub recorded the approvals %+v, want none", got)
	}
	if got := f.out.syncs; !slices.Equal(got, []string{"demo"}) {
		t.Errorf("the syncs = %q, want one of demo before the landing", got)
	}
	if got := f.rule(t, d.ID); got.State == rule.StateApproved || got.State == rule.StateProposed {
		t.Errorf("the rule = %+v, want it past approved once landed", got)
	}
}

func TestPass_HoldsAnApprovedRuleWhileItsWorkspaceMayNotLand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		hold func(t *testing.T, f *fixture)
		lift func(t *testing.T, f *fixture)
	}{
		{"a red workspace",
			func(t *testing.T, f *fixture) {
				f.out.set(func(o *outside) { o.states = map[string]workspace.State{"demo": workspace.Red} })
			},
			func(t *testing.T, f *fixture) { f.out.set(func(o *outside) { o.states = nil }) }},
		{"a held workspace",
			func(t *testing.T, f *fixture) {
				f.out.set(func(o *outside) { o.states = map[string]workspace.State{"demo": workspace.Held} })
			},
			func(t *testing.T, f *fixture) { f.out.set(func(o *outside) { o.states = nil }) }},
		{"a paused workspace",
			func(t *testing.T, f *fixture) {
				f.out.set(func(o *outside) { o.paused = map[string]bool{"demo": true} })
			},
			func(t *testing.T, f *fixture) { f.out.set(func(o *outside) { o.paused = nil }) }},
		{"a hub not available to the worker token",
			func(t *testing.T, f *fixture) { f.hub.Lose(t, f.client.Ready) },
			func(t *testing.T, f *fixture) {
				if err := f.client.Monitor().Probe(context.Background()); err != nil {
					t.Fatal(err)
				}
			}},
		{"a sync that failed",
			func(t *testing.T, f *fixture) {
				f.out.set(func(o *outside) { o.syncErr = errors.New("sync of demo from origin: diverged") })
			},
			func(t *testing.T, f *fixture) { f.out.set(func(o *outside) { o.syncErr = nil }) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			d, rd, number := f.proposed(t)
			tc.hold(t, f)

			f.answerRule(t, rd.ID, rule.OptionApprove, "")
			for range 3 {
				f.svc.Pass(ctx)
			}

			if got := f.landing(number); len(got) != 0 {
				t.Errorf("the hub saw %q, want no check and no land", got)
			}
			if got := f.rule(t, d.ID); got.State != rule.StateApproved {
				t.Errorf("the rule = %+v, want approved", got)
			}
			tc.lift(t, f)
			f.svc.Pass(ctx)
			if got := f.hub.LandRequests("demo", number); len(got) != 1 {
				t.Errorf("the hub saw %d land requests once the condition was lifted, want 1", len(got))
			}
		})
	}
}

func TestPass_VerifiesAndPublishesALandedRule(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	d, rd, number := f.proposed(t)
	th := f.thread(t)
	if _, err := f.inbox.MarkRead(ctx, th.ID); err != nil {
		t.Fatal(err)
	}

	f.answerRule(t, rd.ID, rule.OptionApprove, "")
	f.passUntil(t, "the rule is published", func() bool { return f.rule(t, d.ID).State == rule.StatePublished })

	ch, _ := f.hub.Change("demo", number)
	if ch.State != "landed" || ch.LandedSHA == "" {
		t.Fatalf("the change = %+v, want it landed", ch)
	}
	sha := ch.LandedSHA
	if got := f.out.calls(); !slices.Equal(got, []string{"verify demo " + sha, "push demo"}) {
		t.Errorf("the health command and the push were called %q, want the health command on %s, then the push", got, sha)
	}
	if got := f.rule(t, d.ID); got.LandedSHA != sha {
		t.Errorf("the rule = %+v, want landed as %s", got, sha)
	}
	entries, err := f.inbox.Entries(ctx, th.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []inbox.Entry{
		{Kind: "rule_landed", Text: fmt.Sprintf("rule for decision %d landed as %s", d.ID, sha)},
		{Kind: "rule_published", Text: fmt.Sprintf("rule for decision %d is on origin", d.ID)},
	}
	if len(entries) < 2 {
		t.Fatalf("the thread's entries = %+v, want them to end with %+v", entries, want)
	}
	for i, e := range entries[len(entries)-2:] {
		if e.Kind != want[i].Kind || e.Text != want[i].Text || e.Unread {
			t.Errorf("entry %+v, want %+v, not unread", e, want[i])
		}
	}
	if got := f.thread(t); got.Unread {
		t.Errorf("the thread is unread after the rule was published, want it as it was before")
	}
	if got := f.scopes.keys(); !slices.Equal(got, []string{fmt.Sprintf("rule-%d", d.ID)}) {
		t.Errorf("scopes removed = %q, want the rule's", got)
	}
}

func TestPass_FailsARuleWhoseLandIsRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		answer hubtest.LandAnswer
		text   string
		prefix bool
	}{
		{"a conflict", hubtest.LandAnswer{Status: http.StatusConflict, Name: "land_conflict", Attempt: &hubtest.Attempt{
			Status: "conflict", Conflict: &hubtest.ConflictReport{Files: []hubtest.ConflictFile{{Path: "docs/adr/02-never-cache.md", Kind: "content"}}},
		}}, "conflict", false},
		{"a requirement that lacks an approval", hubtest.LandAnswer{Status: http.StatusConflict, Name: "policy_blocked",
			Attempt: &hubtest.Attempt{Status: "blocked", Blocked: &hubtest.Blocked{Status: "pending", Requirements: []hubtest.Required{
				{Rule: "docs", Paths: []string{"docs/adr/02-never-cache.md"}, Approvals: 1},
			}}}}, "pending_approval: policy_blocked: 0 of 1 approvals count under rule docs", false},
		{"a requirement that blocks", hubtest.LandAnswer{Status: http.StatusConflict, Name: "policy_blocked",
			Attempt: &hubtest.Attempt{Status: "blocked", Blocked: &hubtest.Blocked{Status: "blocked", Requirements: []hubtest.Required{
				{Rule: "docs", Block: true},
			}}}}, "blocked: policy_blocked: ", true},
		{"another version", hubtest.LandAnswer{Status: http.StatusConflict, Name: "version_mismatch", Message: "the change is at version 2"},
			"version_mismatch", false},
		{"a land that failed", hubtest.LandAnswer{Status: http.StatusServiceUnavailable, Name: "land_failed", Message: "could not land",
			Attempt: &hubtest.Attempt{Status: "failed", Error: "timeout"}}, "failed: land_failed: timeout", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			d, rd, number := f.proposed(t)
			f.hub.ScriptLand("demo", number, tc.answer)

			f.answerRule(t, rd.ID, rule.OptionApprove, "")
			f.svc.Pass(ctx)

			if got := f.rule(t, d.ID); got.State != rule.StateFailed {
				t.Errorf("the rule = %+v, want failed", got)
			}
			th := f.thread(t)
			last := f.lastEntry(t, th.ID)
			want := fmt.Sprintf("rule for decision %d not landed: %s", d.ID, tc.text)
			if last.Kind != "rule_failed" || (tc.prefix && !strings.HasPrefix(last.Text, want)) || (!tc.prefix && last.Text != want) ||
				!last.Unread || !th.Unread {
				t.Errorf("the thread's last entry = %+v (thread unread %v), want the unread rule_failed %q", last, th.Unread, want)
			}
			if got := f.hub.LandRequests("demo", number); len(got) != 1 {
				t.Errorf("the hub saw %d land requests, want 1", len(got))
			}
			if ch, _ := f.hub.Change("demo", number); ch.State != "abandoned" {
				t.Errorf("the change is %s, want abandoned", ch.State)
			}
			if got := f.openDecisions(t); len(got) != 0 {
				t.Errorf("open decisions = %+v, want none", got)
			}
			if got := f.sched.Asked(); len(got) != 1 {
				t.Errorf("sessions asked = %d, want only the one that wrote the rule", len(got))
			}
			if got := f.out.calls(); len(got) != 0 {
				t.Errorf("the health command and the push were called %q, want neither", got)
			}
			if got := f.scopes.keys(); !slices.Equal(got, []string{fmt.Sprintf("rule-%d", d.ID)}) {
				t.Errorf("scopes removed = %q, want the rule's", got)
			}
		})
	}
}

func TestPass_LeavesALandedRuleWhoseHealthCommandOrPushFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		set   func(o *outside)
		calls int
	}{
		{"a failed health command", func(o *outside) { o.verifyErr = errors.New("health command failed on the tip") }, 1},
		{"a push that did not reach origin", func(o *outside) { o.pushErr = errors.New("item verifying") }, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			d, rd, _ := f.proposed(t)
			f.out.set(tc.set)

			f.answerRule(t, rd.ID, rule.OptionApprove, "")
			for range 3 {
				f.svc.Pass(ctx)
			}

			if got := f.rule(t, d.ID); got.State != rule.StateLanded || !got.HandedOver {
				t.Errorf("the rule = %+v, want landed and handed over", got)
			}
			th := f.thread(t)
			if got := f.entriesOf(t, th.ID, "rule_landed"); len(got) != 1 {
				t.Errorf("rule_landed entries = %+v, want one", got)
			}
			if got := f.entriesOf(t, th.ID, "rule_published"); len(got) != 0 {
				t.Errorf("rule_published entries = %+v, want none", got)
			}
			calls := f.out.calls()
			if len(calls) != tc.calls || !strings.HasPrefix(calls[0], "verify demo ") {
				t.Errorf("the health command and the push were called %q, want the health command once, then the push %d times",
					calls, tc.calls-1)
			}
			if got := f.openDecisions(t); len(got) != 0 {
				t.Errorf("open decisions = %+v, want none", got)
			}
			if got := f.sched.Asked(); len(got) != 1 {
				t.Errorf("sessions asked = %d, want only the one that wrote the rule", len(got))
			}
			if got := f.scopes.keys(); !slices.Equal(got, []string{fmt.Sprintf("rule-%d", d.ID)}) {
				t.Errorf("scopes removed = %q, want the rule's once, which no session follows", got)
			}
		})
	}
}

func TestPass_WritesARevisedRuleAgainOnTheBranchOfItsChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	d, rd, number := f.proposed(t)
	if _, err := f.inbox.Answer(ctx, rd.ID, inbox.Answer{Option: rule.OptionRevise}); !errors.Is(err, inbox.ErrCommentRequired) {
		t.Errorf("revise without a comment: %v, want the comment required", err)
	}

	f.answerRule(t, rd.ID, rule.OptionRevise, "shorter")
	f.sched.Then(f.writes(t, map[string]string{"docs/adr/02-never-cache.md": "# 2. Never cache\n\nShorter.\n"}))
	f.passUntil(t, "the revised rule is proposed", func() bool {
		r := f.rule(t, d.ID)
		return r.State == rule.StateProposed && r.RuleDecision != rd.ID
	})

	asked := f.sched.Asked()
	if len(asked) != 2 {
		t.Fatalf("sessions asked = %+v, want two", asked)
	}
	req := asked[1]
	if req.Branch != branch(d.ID, 1) || req.Fork != fork(d.ID) || req.Inputs["comment"] != "shorter" || req.Inputs["rule"] == "" ||
		!strings.Contains(req.Prompt, "{input:comment}") {
		t.Errorf("the second session = %+v, want it on %s with the inputs rule and comment, its prompt naming the comment",
			req.Spec, branch(d.ID, 1))
	}
	changes := f.hub.Changes("demo")
	if len(changes) != 1 || changes[0].Number != number || changes[0].Version != 2 {
		t.Fatalf("the hub's changes = %+v, want the change %d at version 2", changes, number)
	}
	if old, err := f.inbox.Decision(ctx, rd.ID); err != nil || old.State != inbox.StateAnswered {
		t.Errorf("the first rule decision = %+v (%v), want it answered", old, err)
	}
	open := f.ruleDecisions(t)
	if len(open) != 1 || open[0].ID == rd.ID || len(open[0].Evidence) == 0 || open[0].Evidence[0].Text != "# 2. Never cache\n\nShorter." {
		t.Fatalf("rule decisions = %+v, want a new one showing the new text", open)
	}
	if got := f.rule(t, d.ID); got.Version != 2 {
		t.Errorf("the rule = %+v, want it proposed at version 2", got)
	}

	f.answerRule(t, open[0].ID, rule.OptionApprove, "")
	f.svc.Pass(ctx)

	checks := f.hub.Checks("demo", number)
	if len(checks) != 3 {
		t.Fatalf("the checks = %+v, want three", checks)
	}
	for _, c := range checks {
		if c.Version != 2 {
			t.Errorf("the check %+v, want it reported on version 2", c)
		}
	}
}

func TestPass_DiscardsARuleAndAbandonsItsChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		answer func(t *testing.T, f *fixture, id int64)
	}{
		{"answered discard", func(t *testing.T, f *fixture, id int64) { f.answerRule(t, id, rule.OptionDiscard, "") }},
		{"closed unanswered", func(t *testing.T, f *fixture, id int64) {
			if _, err := f.inbox.Close(context.Background(), id, "superseded"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			d, rd, number := f.proposed(t)

			tc.answer(t, f, rd.ID)
			f.svc.Pass(ctx)

			if ch, _ := f.hub.Change("demo", number); ch.State != "abandoned" {
				t.Errorf("the change is %s, want abandoned", ch.State)
			}
			if got := f.rule(t, d.ID); got.State != rule.StateDiscarded {
				t.Errorf("the rule = %+v, want discarded", got)
			}
			last := f.lastEntry(t, f.thread(t).ID)
			if want := fmt.Sprintf("rule for decision %d discarded", d.ID); last.Kind != "rule_discarded" || last.Text != want {
				t.Errorf("the thread's last entry = %+v, want rule_discarded %q", last, want)
			}
			if got := f.landing(number); len(got) != 0 {
				t.Errorf("the hub saw %q, want no check and no land", got)
			}
			if got := f.scopes.keys(); !slices.Equal(got, []string{fmt.Sprintf("rule-%d", d.ID)}) {
				t.Errorf("scopes removed = %q, want the rule's", got)
			}
			before := f.hub.APIRequests()
			f.svc.Pass(ctx)
			if got := f.hub.APIRequests(); got != before {
				t.Errorf("a later pass sent %d requests to the hub, want none", got-before)
			}
		})
	}
}

func TestHandleAnswer_CarriesOutTheAnswerOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, ctx context.Context)
	}{
		{"the approve handler called twice", approveHandledTwice},
		{"a land the hub could not be asked for, asked again", landAskedAgain},
		{"a stop after the land answered and before the rule was stored as landed", stopBetweenLandAndLanded},
		{"the discard handler called twice, the change abandoned already", discardHandledTwice},
		{"a handler for a rule no longer proposed", handledTooLate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.run(t, context.Background())
		})
	}
}

// approveHandledTwice checks that the approve handler called twice has
// the rule's checks reported, its land asked and its commit handed over once.
func approveHandledTwice(t *testing.T, ctx context.Context) {
	f := newFixture(t)
	d, rd, number := f.proposed(t)
	answered := f.answerRule(t, rd.ID, rule.OptionApprove, "")

	for range 2 {
		if err := f.svc.HandleAnswer(ctx, answered); err != nil {
			t.Fatalf("HandleAnswer: %v", err)
		}
	}
	f.passUntil(t, "the rule is published", func() bool { return f.rule(t, d.ID).State == rule.StatePublished })
	f.svc.Pass(ctx)

	if got := f.landing(number); !slices.Equal(got, approvedChecks) {
		t.Errorf("the hub saw %q, want each check once and one land", got)
	}
	if got := f.out.calls(); len(got) != 2 {
		t.Errorf("the health command and the push were called %q, want each once", got)
	}
}

// landAskedAgain checks that a land the hub could not be asked for is
// asked again after the retry interval, with the checks reported once.
func landAskedAgain(t *testing.T, ctx context.Context) {
	f := newFixture(t)
	d, rd, number := f.proposed(t)
	f.out.set(func(o *outside) {
		o.land = func(context.Context, land.Request) (land.Outcome, error) {
			o.set(func(o *outside) { o.land = nil })
			return land.Outcome{}, errors.New("the hub did not answer")
		}
	})

	f.answerRule(t, rd.ID, rule.OptionApprove, "")
	f.svc.Pass(ctx)
	f.svc.Pass(ctx)
	if got := f.hub.LandRequests("demo", number); len(got) != 0 || f.rule(t, d.ID).State != rule.StateApproved {
		t.Errorf("a pass before the retry interval sent %d land requests, want none and the rule approved", len(got))
	}
	f.clock.Add(rule.DefaultRetry)
	f.passUntil(t, "the rule is published", func() bool { return f.rule(t, d.ID).State == rule.StatePublished })

	if got := f.landing(number); !slices.Equal(got, approvedChecks) {
		t.Errorf("the hub saw %q, want each check once and one land", got)
	}
}

// stopBetweenLandAndLanded checks that a stop after the land answered and
// before the rule was stored as landed asks for no second land.
func stopBetweenLandAndLanded(t *testing.T, ctx context.Context) {
	f := newFixture(t)
	d, rd, number := f.proposed(t)
	f.out.set(func(o *outside) {
		o.land = func(ctx context.Context, req land.Request) (land.Outcome, error) {
			if _, err := o.real(ctx, req); err != nil {
				return land.Outcome{}, err
			}
			return land.Outcome{}, errors.New("stopped")
		}
	})
	f.answerRule(t, rd.ID, rule.OptionApprove, "")
	f.svc.Pass(ctx)
	if got := f.rule(t, d.ID); got.State != rule.StateApproved {
		t.Fatalf("the rule = %+v, want approved after the stop", got)
	}

	f.out.set(func(o *outside) { o.land = nil })
	f.restart(t)
	if err := f.svc.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	reads := len(f.hub.Sent(http.MethodGet, fmt.Sprintf("/api/v1/workspaces/demo/changes/%d", number)))
	f.passUntil(t, "the rule is published", func() bool { return f.rule(t, d.ID).State == rule.StatePublished })

	if got := f.hub.LandRequests("demo", number); len(got) != 1 {
		t.Errorf("the hub saw %d land requests, want 1", len(got))
	}
	if got := len(f.hub.Sent(http.MethodGet, fmt.Sprintf("/api/v1/workspaces/demo/changes/%d", number))); got <= reads {
		t.Errorf("the change was not read after the start")
	}
	if got := f.out.calls(); len(got) != 2 || !strings.HasPrefix(got[0], "verify demo ") {
		t.Errorf("the health command and the push were called %q, want each once", got)
	}
}

// discardHandledTwice checks that the discard handler called twice, with
// the change abandoned already, discards the rule once.
func discardHandledTwice(t *testing.T, ctx context.Context) {
	f := newFixture(t)
	d, rd, number := f.proposed(t)
	if _, err := f.client.AbandonChange(ctx, "demo", number, "abandoned before a stop"); err != nil {
		t.Fatal(err)
	}
	answered := f.answerRule(t, rd.ID, rule.OptionDiscard, "")

	for range 2 {
		if err := f.svc.HandleAnswer(ctx, answered); err != nil {
			t.Fatalf("HandleAnswer: %v", err)
		}
	}
	f.svc.Pass(ctx)

	if got := f.rule(t, d.ID); got.State != rule.StateDiscarded {
		t.Errorf("the rule = %+v, want discarded", got)
	}
	if got := f.entriesOf(t, f.thread(t).ID, "rule_discarded"); len(got) != 1 {
		t.Errorf("rule_discarded entries = %+v, want one", got)
	}
}

// handledTooLate checks that a handler called for a rule no longer
// proposed leaves it and the hub alone.
func handledTooLate(t *testing.T, ctx context.Context) {
	f := newFixture(t)
	d, rd, _ := f.proposed(t)
	answered := f.answerRule(t, rd.ID, rule.OptionApprove, "")
	f.passUntil(t, "the rule is published", func() bool { return f.rule(t, d.ID).State == rule.StatePublished })
	before, requests := f.rule(t, d.ID), f.hub.APIRequests()

	for _, option := range []string{rule.OptionApprove, rule.OptionRevise, rule.OptionDiscard} {
		late := answered
		late.Answer = &inbox.Answer{Option: option, Comment: "late"}
		if err := f.svc.HandleAnswer(ctx, late); err != nil {
			t.Errorf("HandleAnswer %s: %v", option, err)
		}
	}
	f.svc.Pass(ctx)

	if got := f.rule(t, d.ID); got.State != before.State || got.Comment != before.Comment {
		t.Errorf("the rule = %+v, want it as it was: %+v", got, before)
	}
	if got := f.hub.APIRequests(); got != requests {
		t.Errorf("the hub saw %d more requests, want none", got-requests)
	}
	if got := f.sched.Asked(); len(got) != 1 {
		t.Errorf("sessions asked = %d, want only the one that wrote the rule", len(got))
	}
}

func TestPass_CountsARevisedRuleWhoseSessionLeftItsChangeAsItWasAsAFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	d, rd, _ := f.proposed(t)

	f.answerRule(t, rd.ID, rule.OptionRevise, "shorter")
	f.sched.Then(f.writes(t, nil))
	f.svc.Pass(ctx)

	if got := f.rule(t, d.ID); got.State != rule.StateWriting || !slices.Equal(got.Failures, []string{"no rule written"}) || got.Version != 1 {
		t.Errorf("the rule = %+v, want writing at version 1 with the failure no rule written", got)
	}
	if got := f.ruleDecisions(t); len(got) != 0 {
		t.Errorf("rule decisions = %+v, want none for the version proposed already", got)
	}
	if got := f.branches(); !slices.Equal(got, []string{branch(d.ID, 1), branch(d.ID, 1), branch(d.ID, 1)}) {
		t.Errorf("sessions were asked on %q, want each on the change's branch %s", got, branch(d.ID, 1))
	}
}
