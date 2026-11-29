package rule_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/rule"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

func TestHandleEvent_StoresOneRuleForEachRecordedAnswer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// answer answers a decision as the row says and has the service
		// learn of it; it returns the decision.
		answer func(t *testing.T, f *fixture) inbox.Decision
		stored bool
	}{
		{"an answer with record", func(t *testing.T, f *fixture) inbox.Decision {
			d := f.answered(t, f.thread(t).ID, "Should the cache be used?", "yes", "never cache the greeting", true)
			f.svc.HandleEvent(ctx, f.answeredEvent(t, d.ID))
			return d
		}, true},
		{"the same event handled twice", func(t *testing.T, f *fixture) inbox.Decision {
			d := f.answered(t, f.thread(t).ID, "Should the cache be used?", "yes", "never cache the greeting", true)
			f.svc.HandleEvent(ctx, f.answeredEvent(t, d.ID))
			f.svc.HandleEvent(ctx, f.answeredEvent(t, d.ID))
			return d
		}, true},
		{"an answer given before the service existed, found at its start", func(t *testing.T, f *fixture) inbox.Decision {
			d := f.answered(t, f.thread(t).ID, "Should the cache be used?", "yes", "never cache the greeting", true)
			f.restart(t)
			if err := f.svc.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if err := f.svc.Start(ctx); err != nil {
				t.Fatalf("Start again: %v", err)
			}
			return d
		}, true},
		{"an answer without record", func(t *testing.T, f *fixture) inbox.Decision {
			d := f.answered(t, f.thread(t).ID, "Should the cache be used?", "yes", "", false)
			f.svc.HandleEvent(ctx, f.answeredEvent(t, d.ID))
			return d
		}, false},
		{"a rule decision answered with record", func(t *testing.T, f *fixture) inbox.Decision {
			d, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: rule.KindRule, Thread: f.thread(t).ID, Question: "Add this rule to demo?", Recommended: "approve"})
			if err != nil {
				t.Fatal(err)
			}
			if d, err = f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: "approve", Record: true}); err != nil {
				t.Fatal(err)
			}
			f.svc.HandleEvent(ctx, f.answeredEvent(t, d.ID))
			return d
		}, false},
		{"an answer with record on the brief thread, which has no workspace", func(t *testing.T, f *fixture) inbox.Decision {
			brief, err := f.inbox.BriefThread(ctx)
			if err != nil {
				t.Fatal(err)
			}
			d := f.answered(t, brief.ID, "Should the cache be used?", "yes", "", true)
			f.svc.HandleEvent(ctx, f.answeredEvent(t, d.ID))
			return d
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)

			d := tc.answer(t, f)

			rules, err := f.svc.Rules(ctx)
			if err != nil {
				t.Fatalf("Rules: %v", err)
			}
			if !tc.stored {
				if len(rules) != 0 {
					t.Errorf("Rules = %+v, want none", rules)
				}
				f.svc.Pass(ctx)
				if got := f.hub.Sent(http.MethodPost, "/forks"); len(got) != 0 {
					t.Errorf("the hub saw %d fork requests, want none", len(got))
				}
				if got := f.sched.Asked(); len(got) != 0 {
					t.Errorf("sessions asked = %+v, want none", got)
				}
				return
			}
			want := rule.Rule{Decision: d.ID, Kind: "test", Workspace: "demo", Thread: f.thread(t).ID,
				Question: "Should the cache be used?", Option: "yes", Comment: "never cache the greeting", State: rule.StateWriting}
			if len(rules) != 1 {
				t.Fatalf("Rules = %+v, want one", rules)
			}
			got := rules[0]
			got.Failures = nil
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the rule = %+v, want %+v", got, want)
			}
		})
	}
}

func TestPass_CreatesTheRulesForkAndAsksForItsSessionWithTheTargetTheForkGives(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		files  map[string]string
		target string
		// names is what the prompt says of the target.
		names string
	}{
		{"a fork with ADRs", map[string]string{"docs/adr/01-x.md": "# 1. X\n"}, rule.TargetADR, "docs/adr/"},
		{"a fork with a steering file and no ADRs", map[string]string{".specs/steering.md": "# Steering\n"}, rule.TargetSteering, ".specs/steering.md"},
		{"a fork with neither", nil, rule.TargetDecisions, "docs/decisions/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.files != nil {
				f.repo.AddCommit(t, tc.files, "Set the repository up")
			}
			d := f.recorded(t)

			f.svc.Pass(ctx)

			forks := f.hub.Sent(http.MethodPost, "/api/v1/workspaces/demo/forks")
			if len(forks) != 1 {
				t.Fatalf("the hub saw %d fork requests, want 1", len(forks))
			}
			if body := forks[0].JSON(t); body["name"] != fmt.Sprintf("rule-%d", d.ID) || body["auto_change"] != false {
				t.Errorf("the fork was asked with %v, want the name rule-%d and auto_change false", body, d.ID)
			}
			if _, ok := f.hub.Fork(fork(d.ID)); !ok {
				t.Errorf("the hub holds no fork %s", fork(d.ID))
			}
			asked := f.sched.Asked()
			if len(asked) != 1 {
				t.Fatalf("sessions asked = %d, want 1", len(asked))
			}
			req := asked[0]
			wantScope := session.Scope{Workspace: "demo", Thread: f.thread(t).ID, Key: fmt.Sprintf("rule-%d", d.ID)}
			if req.Role != session.RolePlanner || req.Item != 0 || req.Scope != wantScope || req.Step != "rule" ||
				req.Fork != fork(d.ID) || req.Branch != branch(d.ID, 1) {
				t.Errorf("the session asked = role %s, item %d, scope %+v, step %s, fork %s, branch %s; want planner, 0, %+v, rule, %s, %s",
					req.Role, req.Item, req.Scope, req.Step, req.Fork, req.Branch, wantScope, fork(d.ID), branch(d.ID, 1))
			}
			var input map[string]any
			if err := json.Unmarshal([]byte(req.Inputs["rule"]), &input); err != nil {
				t.Fatalf("the input rule %q: %v", req.Inputs["rule"], err)
			}
			wantInput := map[string]any{"decision": float64(d.ID), "kind": "test", "question": "Should the cache be used?",
				"answer": "yes", "comment": "never cache the greeting", "target": tc.target}
			if !reflect.DeepEqual(input, wantInput) {
				t.Errorf("the input rule = %v, want %v", input, wantInput)
			}
			for _, part := range []string{"{input:rule}", "{result}", tc.names} {
				if !strings.Contains(req.Prompt, part) {
					t.Errorf("the prompt does not name %q:\n%s", part, req.Prompt)
				}
			}
			if strings.Contains(req.Prompt, "never cache") || strings.Contains(req.Prompt, "Should the cache") {
				t.Errorf("the prompt holds what the person wrote:\n%s", req.Prompt)
			}

			// A target once chosen stays the rule's, whatever the fork
			// holds later.
			f.hub.Repository("acme", fork(d.ID)).AddCommit(t, map[string]string{"docs/adr/09-later.md": "# 9.\n"}, "Later")
			f.svc.Pass(ctx)
			asked = f.sched.Asked()
			if len(asked) != 2 || !strings.Contains(asked[1].Inputs["rule"], `"target":"`+tc.target+`"`) {
				t.Errorf("the second session asked = %+v, want one with the target %s", asked[1:], tc.target)
			}
			if got := f.rule(t, d.ID); got.Target != tc.target || got.Fork != fork(d.ID) || got.State != rule.StateWriting {
				t.Errorf("the rule = %+v, want target %s, fork %s, writing", got, tc.target, fork(d.ID))
			}
		})
	}
}

func TestPass_TakesAForkTheHubHasAlready(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	d := f.recorded(t)
	if _, err := f.client.CreateFork(ctx, "demo", fmt.Sprintf("rule-%d", d.ID), "made before a stop"); err != nil {
		t.Fatal(err)
	}

	f.svc.Pass(ctx)

	if got := f.hub.LastSent(t, http.MethodPost, "/api/v1/workspaces/demo/forks"); got.Status != http.StatusConflict {
		t.Errorf("the fork request was answered %d, want 409 conflict", got.Status)
	}
	if asked := f.sched.Asked(); len(asked) != 1 || asked[0].Fork != fork(d.ID) || asked[0].Branch != branch(d.ID, 1) {
		t.Errorf("sessions asked = %+v, want one on %s of %s", asked, branch(d.ID, 1), fork(d.ID))
	}
	if got := f.rule(t, d.ID); got.Fork != fork(d.ID) || len(got.Failures) != 0 {
		t.Errorf("the rule = %+v, want the fork %s and no failure", got, fork(d.ID))
	}
	if got := f.logged.String(); got != "" {
		t.Errorf("the service logged %q, want nothing", got)
	}
}

func TestPass_ProposesTheChangeOfASessionThatWroteTheOneFileItsTargetAllows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup map[string]string
		write map[string]string
		path  string
		text  string
	}{
		{"an ADR", map[string]string{"docs/adr/01-x.md": "# 1. X\n"},
			map[string]string{"docs/adr/02-never-cache.md": "# 2. Never cache\n\nThe greeting is never cached.\n"},
			"docs/adr/02-never-cache.md", "# 2. Never cache\n\nThe greeting is never cached."},
		{"two lines appended to the steering file", map[string]string{".specs/steering.md": "# Steering\n\n- Be brief.\n"},
			map[string]string{".specs/steering.md": "# Steering\n\n- Be brief.\n- Never cache the greeting.\n- Say why.\n"},
			".specs/steering.md", "- Never cache the greeting.\n- Say why."},
		{"a file of decisions", nil,
			map[string]string{"docs/decisions/never-cache.md": "Never cache the greeting.\n"},
			"docs/decisions/never-cache.md", "Never cache the greeting."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tc.setup != nil {
				f.repo.AddCommit(t, tc.setup, "Set the repository up")
			}
			d := f.recorded(t)
			f.sched.Then(f.writes(t, tc.write))

			f.passUntil(t, "the rule is proposed", func() bool { return f.rule(t, d.ID).State == rule.StateProposed })
			f.svc.Pass(ctx)

			changes := f.hub.Changes("demo")
			if len(changes) != 1 {
				t.Fatalf("the hub holds %d changes of demo, want 1", len(changes))
			}
			ch := changes[0]
			if ch.Source != (hubtest.ChangeSource{WorkspaceSlug: fork(d.ID), Branch: branch(d.ID, 1)}) || ch.State != "open" ||
				ch.Title != "Rule: Should the cache be used?" ||
				ch.Intent != fmt.Sprintf("Recorded from decision %d: Should the cache be used?", d.ID) {
				t.Errorf("the change = %+v, want an open change of %s from %s titled after the question", ch, branch(d.ID, 1), fork(d.ID))
			}
			got := f.rule(t, d.ID)
			if got.Change != ch.Number || got.Version != 1 || len(got.Failures) != 0 {
				t.Errorf("the rule = %+v, want the change %d at version 1 and no failure", got, ch.Number)
			}
			open := f.ruleDecisions(t)
			if len(open) != 1 {
				t.Fatalf("rule decisions = %+v, want one", open)
			}
			rd := open[0]
			if rd.Question != "Add this rule to demo?" || rd.Blocks != "nothing" || rd.Thread != f.thread(t).ID ||
				rd.Recommended != "approve" || got.RuleDecision != rd.ID {
				t.Errorf("the rule decision = %+v, want the question for demo on its thread, approve recommended, nothing blocked", rd)
			}
			wantEvidence := []inbox.Evidence{{Label: "rule", Text: tc.text}, {Label: "file", Text: tc.path},
				{Label: "change", Text: fmt.Sprintf("demo#%d", ch.Number)}}
			if !reflect.DeepEqual(rd.Evidence, wantEvidence) {
				t.Errorf("the evidence = %+v, want %+v", rd.Evidence, wantEvidence)
			}
			wantOptions := []inbox.Option{{Key: "approve"}, {Key: "revise", CommentRequired: true}, {Key: "discard"}}
			if len(rd.Options) != 3 {
				t.Fatalf("the options = %+v, want approve, revise and discard", rd.Options)
			}
			for i, o := range rd.Options {
				if o.Key != wantOptions[i].Key || o.CommentRequired != wantOptions[i].CommentRequired || o.Does == "" {
					t.Errorf("option %d = %+v, want %+v with what it does", i, o, wantOptions[i])
				}
			}
		})
	}
}

func TestPass_CountsAFailedOrRefusedSessionAndAsksAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	adr := map[string]string{"docs/adr/01-x.md": "# 1. X\n"}
	steering := map[string]string{".specs/steering.md": "# Steering\n\n- Be brief.\n- Be kind.\n"}
	for _, tc := range []struct {
		name   string
		setup  map[string]string
		write  map[string]string
		ends   string
		reason string
	}{
		{"a failed session", adr, nil, "stalled", "stalled"},
		{"a session that wrote nothing", adr, nil, "", "no rule written"},
		{"a session that wrote the ADR and another file", adr,
			map[string]string{"docs/adr/02-x.md": "# 2. X\n", "README.md": "# demo, changed\n"}, "", "rule change touches README.md"},
		{"a session that changed an ADR", adr, map[string]string{"docs/adr/01-x.md": "# 1. X, changed\n"}, "",
			"rule change alters docs/adr/01-x.md"},
		{"a session that removed a line of the steering file", steering,
			map[string]string{".specs/steering.md": "# Steering\n\n- Be brief.\n"}, "", "rule change alters .specs/steering.md"},
		{"a session that put a line in the middle of the steering file", steering,
			map[string]string{".specs/steering.md": "# Steering\n\n- Be brief.\n- Never cache.\n- Be kind.\n"}, "",
			"rule change alters .specs/steering.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.repo.AddCommit(t, tc.setup, "Set the repository up")
			d := f.recorded(t)
			if tc.ends != "" {
				f.sched.Then(ends(session.Failed, tc.ends))
			} else {
				f.sched.Then(f.writes(t, tc.write))
			}
			var removed []string
			f.sched.Then(func(sched.Request) (session.RunResult, error) {
				removed = f.scopes.keys()
				return session.RunResult{Outcome: session.Interrupted, Reason: "interrupted"}, nil
			})

			f.svc.Pass(ctx)

			got := f.rule(t, d.ID)
			if !slices.Equal(got.Failures, []string{tc.reason}) || got.State != rule.StateWriting {
				t.Errorf("the rule = %+v, want writing with the failure %q", got, tc.reason)
			}
			if changes := f.hub.Changes("demo"); len(changes) != 0 {
				t.Errorf("the hub holds the changes %+v, want none", changes)
			}
			if got := f.branches(); !slices.Equal(got, []string{branch(d.ID, 1), branch(d.ID, 2)}) {
				t.Errorf("sessions were asked on %q, want the second on the next branch", got)
			}
			if !slices.Equal(removed, []string{fmt.Sprintf("rule-%d", d.ID)}) {
				t.Errorf("scopes removed before the session on the next branch = %q, want the rule's, so that it clones afresh", removed)
			}
			if got := f.ruleDecisions(t); len(got) != 0 {
				t.Errorf("rule decisions = %+v, want none", got)
			}
		})
	}
}

func TestPass_AsksAgainOnTheSameBranchAfterAnInterruptionOrARestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, restart := range []bool{false, true} {
		name := "an interrupted session"
		if restart {
			name = "a restart with the rule writing"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			d := f.recorded(t)
			f.sched.Then(ends(session.Interrupted, "interrupted"))

			f.svc.Pass(ctx)
			if restart {
				f.restart(t)
				if err := f.svc.Start(ctx); err != nil {
					t.Fatalf("Start: %v", err)
				}
			}
			f.svc.Pass(ctx)

			if got := f.branches(); !slices.Equal(got, []string{branch(d.ID, 1), branch(d.ID, 1)}) {
				t.Errorf("sessions were asked on %q, want both on %s", got, branch(d.ID, 1))
			}
			if got := f.rule(t, d.ID); len(got.Failures) != 0 || got.State != rule.StateWriting {
				t.Errorf("the rule = %+v, want writing with no failure", got)
			}
		})
	}
}

func TestPass_FailsTheRuleAtTheSecondFailedSessionInARow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// second is the session after one that failed; then checks the
		// rule after two passes.
		second func(t *testing.T, f *fixture) func(sched.Request) (session.RunResult, error)
		then   func(t *testing.T, f *fixture, d inbox.Decision)
	}{
		{"a second failure fails the rule",
			func(t *testing.T, f *fixture) func(sched.Request) (session.RunResult, error) {
				return f.writes(t, map[string]string{"README.md": "# demo, changed\n"})
			},
			func(t *testing.T, f *fixture, d inbox.Decision) {
				if got := f.rule(t, d.ID); got.State != rule.StateFailed {
					t.Errorf("the rule = %+v, want failed", got)
				}
				th := f.thread(t)
				last := f.lastEntry(t, th.ID)
				want := fmt.Sprintf("rule for decision %d not written: stalled; rule change touches README.md", d.ID)
				if last.Kind != "rule_failed" || last.Text != want || !last.Unread || !th.Unread {
					t.Errorf("the thread's last entry = %+v (thread unread %v), want the unread rule_failed %q", last, th.Unread, want)
				}
				if got := f.ruleDecisions(t); len(got) != 0 {
					t.Errorf("rule decisions = %+v, want none", got)
				}
				// Once with the first branch, once at the rule's end.
				key := fmt.Sprintf("rule-%d", d.ID)
				if got := f.scopes.keys(); !slices.Equal(got, []string{key, key}) {
					t.Errorf("scopes removed = %q, want the rule's twice", got)
				}
				f.svc.Pass(ctx)
				if got := f.branches(); !slices.Equal(got, []string{branch(d.ID, 1), branch(d.ID, 2)}) {
					t.Errorf("sessions were asked on %q, want no session after the rule failed", got)
				}
			}},
		{"an allowed change after a failure sets the failures in a row back to none",
			func(t *testing.T, f *fixture) func(sched.Request) (session.RunResult, error) {
				return f.writes(t, map[string]string{"docs/decisions/never-cache.md": "Never cache.\n"})
			},
			func(t *testing.T, f *fixture, d inbox.Decision) {
				got := f.rule(t, d.ID)
				if got.State != rule.StateProposed || len(got.Failures) != 0 || got.Change == 0 {
					t.Errorf("the rule = %+v, want proposed with a change and no failure", got)
				}
				if open := f.ruleDecisions(t); len(open) != 1 || got.RuleDecision != open[0].ID {
					t.Errorf("rule decisions = %+v, want the one the rule is proposed with", open)
				}
				if ch, ok := f.hub.Change("demo", got.Change); !ok || ch.Source.Branch != branch(d.ID, 2) {
					t.Errorf("the change = %+v, want the one of the second branch %s", ch, branch(d.ID, 2))
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			d := f.recorded(t)
			f.sched.Then(ends(session.Failed, "stalled"))
			f.sched.Then(tc.second(t, f))

			f.svc.Pass(ctx)
			f.svc.Pass(ctx)

			tc.then(t, f, d)
		})
	}
}

func TestPass_AbandonsTheChangeOfARuleThatFailsTwiceAfterARevise(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	d := f.recorded(t)
	f.sched.Then(f.writes(t, map[string]string{"docs/decisions/never-cache.md": "Never cache.\n"}))
	f.passUntil(t, "the rule is proposed", func() bool { return f.rule(t, d.ID).State == rule.StateProposed })
	number := f.rule(t, d.ID).Change
	f.answerRule(t, f.rule(t, d.ID).RuleDecision, rule.OptionRevise, "shorter")
	f.sched.Then(ends(session.Failed, "stalled"))
	f.sched.Then(ends(session.Failed, "no result"))

	f.svc.Pass(ctx)

	if got := f.rule(t, d.ID); got.State != rule.StateFailed {
		t.Errorf("the rule = %+v, want failed", got)
	}
	if got := f.branches(); !slices.Equal(got, []string{branch(d.ID, 1), branch(d.ID, 1), branch(d.ID, 1)}) {
		t.Errorf("sessions were asked on %q, want each on the change's branch %s", got, branch(d.ID, 1))
	}
	if got := f.hub.Sent(http.MethodPost, fmt.Sprintf("/api/v1/workspaces/demo/changes/%d/abandon", number)); len(got) != 1 {
		t.Errorf("the hub saw %d abandons of the change %d, want 1", len(got), number)
	}
	if ch, _ := f.hub.Change("demo", number); ch.State != "abandoned" {
		t.Errorf("the change is %s, want abandoned", ch.State)
	}
}

func TestPass_AsksNothingWhileTheHubIsNotAvailable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	d := f.recorded(t)
	f.hub.Lose(t, f.client.Ready)

	f.svc.Pass(ctx)

	if got := f.hub.Sent(http.MethodPost, "/forks"); len(got) != 0 {
		t.Errorf("the hub saw %d fork requests, want none", len(got))
	}
	if got := f.sched.Asked(); len(got) != 0 {
		t.Errorf("sessions asked = %+v, want none", got)
	}
	if err := f.client.Monitor().Probe(ctx); err != nil {
		t.Fatal(err)
	}
	f.svc.Pass(ctx)
	if got := f.branches(); !slices.Equal(got, []string{branch(d.ID, 1)}) {
		t.Errorf("sessions asked once the hub is back = %q, want one on %s", got, branch(d.ID, 1))
	}
}

func TestClose_EndsTheSubscriptionOfAServiceThatIsNotRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if n := f.log.Subscribers(); n != 1 {
		t.Fatalf("the service holds %d subscriptions of the log, want its one", n)
	}

	f.svc.Close()

	if n := f.log.Subscribers(); n != 0 {
		t.Errorf("a service closed without running holds %d subscriptions of the log, want none", n)
	}
}

func TestRun_EndsItsSubscriptionWhenItReturns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// The passes ask nothing of a hub that is not available, so that none
	// is left for the hub to finish once Run returns.
	f.hub.Lose(t, f.client.Ready)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.svc.Run(ctx)
	}()
	d := f.answered(t, f.thread(t).ID, "Should the cache be used?", "yes", "never cache the greeting", true)
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		rules, err := f.svc.Rules(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(rules) == 1 && rules[0].Decision == d.ID {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("the running service stored the rules %+v, want the rule of decision %d", rules, d.ID)
		}
	}
	cancel()
	<-done
	if n := f.log.Subscribers(); n != 0 {
		t.Errorf("a service whose Run returned holds %d subscriptions of the log, want none", n)
	}
}

func TestRemoveWorkspace_DropsTheRulesOfTheWorkspace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	d := f.recorded(t)

	f.svc.RemoveWorkspace(ctx, "demo")
	f.svc.Pass(ctx)

	if rules, err := f.svc.Rules(ctx); err != nil || len(rules) != 0 {
		t.Errorf("Rules = %+v, %v; want none once demo was removed", rules, err)
	}
	if got := f.hub.Sent(http.MethodPost, "/forks"); len(got) != 0 {
		t.Errorf("the hub saw %d fork requests, want none", len(got))
	}
	if got := f.sched.Asked(); len(got) != 0 {
		t.Errorf("sessions asked = %+v, want none", got)
	}
	if got := f.scopes.keys(); !slices.Equal(got, []string{fmt.Sprintf("rule-%d", d.ID)}) {
		t.Errorf("scopes removed = %q, want the rule's", got)
	}
}

func TestPass_TriesARuleWhoseHandlingFailedAgainOnlyAfterTheRetryInterval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// given makes a rule whose next handling asks the route of the
		// hub, which refuses it; suffix ends the path of its requests.
		given  func(t *testing.T, f *fixture)
		route  string
		suffix string
	}{
		{"a fork the hub refuses", func(t *testing.T, f *fixture) { f.recorded(t) }, hubtest.RouteCreateFork, "/forks"},
		{"a discarded change the hub does not abandon", func(t *testing.T, f *fixture) {
			_, rd, _ := f.proposed(t)
			f.answerRule(t, rd.ID, rule.OptionDiscard, "")
		}, hubtest.RouteAbandonChange, "/abandon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.given(t, f)
			f.hub.SetError(tc.route, &hubtest.ErrorAnswer{Status: http.StatusTooManyRequests, Name: "rate_limited", Message: "refused"})
			sent := func() int { return len(f.hub.Sent(http.MethodPost, tc.suffix)) }

			f.svc.Pass(ctx)
			f.svc.Pass(ctx)
			if n := sent(); n != 1 {
				t.Fatalf("two passes sent %d requests, want 1", n)
			}
			f.clock.Add(29 * time.Second)
			f.svc.Pass(ctx)
			if n := sent(); n != 1 {
				t.Errorf("a pass 29 seconds after the failure sent %d requests in all, want still 1", n)
			}
			f.clock.Add(time.Second)
			f.svc.Pass(ctx)
			if n := sent(); n != 2 {
				t.Errorf("a pass 30 seconds after the failure sent %d requests in all, want 2", n)
			}
			if n := strings.Count(f.logged.String(), "rate_limited"); n != 2 {
				t.Errorf("the service logged the refusal %d times, want once per try: %q", n, f.logged.String())
			}

			f.hub.SetError(tc.route, nil)
			f.clock.Add(30 * time.Second)
			f.svc.Pass(ctx)
			if n := sent(); n != 3 {
				t.Errorf("a pass once the hub takes it sent %d requests in all, want 3", n)
			}
		})
	}
}
