package health_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

func TestVerifyStep_AsksThePersonWhenTheRevertsDoNotHealMain(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// script makes the revert, its land or the health command after it
		// fail.
		script func(f *fixture)
		// answer is the option the approval of the land is answered with,
		// empty for no approval.
		answer string
		// tried is a line the evidence commits tried holds beside the
		// commit of the item, and output the output it shows.
		tried  string
		output string
	}{
		{
			name: "a health command that fails on the commit the revert landed as",
			script: func(f *fixture) {
				f.others.answerLand(landed("reverted"))
				f.ws.answer(command.Result{ExitCode: 1, Tail: []string{"still broken"}}, nil)
			},
			tried: "reverted: exited 1", output: "still broken",
		},
		{
			name: "a revert that conflicts",
			script: func(f *fixture) {
				f.hub.SetError(hubtest.RouteRevert, &hubtest.ErrorAnswer{Status: http.StatusConflict, Name: "revert_conflict", Message: "the revert does not apply"})
			},
			tried: "409 revert_conflict: the revert does not apply", output: "broken",
		},
		{
			name: "a revert with nothing to land",
			script: func(f *fixture) {
				f.hub.SetError(hubtest.RouteRevert, &hubtest.ErrorAnswer{Status: http.StatusBadRequest, Name: "nothing_to_land", Message: "nothing to revert"})
			},
			tried: "400 nothing_to_land", output: "broken",
		},
		{
			name: "a land the policy blocks",
			script: func(f *fixture) {
				f.others.answerLand(landAnswer{out: land.Outcome{Kind: land.KindBlocked, Reason: "policy_blocked: blocked under rule secrets"}})
			},
			tried: "answered blocked: policy_blocked: blocked under rule secrets", output: "broken",
		},
		{
			name: "a land that failed",
			script: func(f *fixture) {
				f.others.answerLand(landAnswer{out: land.Outcome{Kind: land.KindFailed, Reason: "land_failed: contention"}})
			},
			tried: "land_failed: contention", output: "broken",
		},
		{
			name:   "an approval answered reject",
			script: func(f *fixture) { f.others.answerLand(landAnswer{out: land.Outcome{Kind: land.KindPendingApproval}}) },
			answer: land.OptionReject, tried: "approval answered reject", output: "broken",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			rv := f.endedRepair(t, "", []string{"broken"})
			tc.script(f)
			n := rv.it.Number

			if err := f.svc.VerifyStep(ctx, f.get(t, n)); err != nil {
				t.Fatalf("VerifyStep: %v", err)
			}
			if tc.answer != "" {
				inc, _ := f.incident(t)
				open, err := f.inbox.OpenDecisions(ctx, n)
				if err != nil || len(open) != 1 || len(inc.Reverts) != 1 {
					t.Fatalf("the item has the open decisions %+v (%v) and the incident the reverts %+v, want one approval of one", open, err, inc.Reverts)
				}
				if _, err := f.inbox.Answer(ctx, open[0].ID, inbox.Answer{Option: tc.answer, Comment: "not now"}); err != nil {
					t.Fatalf("Answer: %v", err)
				}
				f.others.answer(t, n, inc.Reverts[0].Change, inc.Reverts[0].Version, tc.answer)
				if err := f.svc.VerifyStep(ctx, f.get(t, n)); err != nil {
					t.Fatalf("VerifyStep after the answer: %v", err)
				}
			}

			open, err := f.inbox.OpenDecisions(ctx, n)
			if err != nil || len(open) != 1 || open[0].Kind != health.KindMainRed {
				t.Fatalf("the item has the open decisions %+v (%v), want one main_red", open, err)
			}
			d := open[0]
			if len(d.Options) != 1 || d.Options[0].Key != "resume" || d.Recommended != "resume" || d.Blocks != "workspace demo" ||
				d.Question != "Main branch of demo is unhealthy; resume when it is repaired?" {
				t.Errorf("the main_red decision is %+v, want the one option resume, recommended, blocking workspace demo", d)
			}
			evidence := map[string]string{}
			var labels []string
			for _, e := range d.Evidence {
				evidence[e.Label] = e.Text
				labels = append(labels, e.Label)
			}
			if len(labels) != 2 || labels[0] != "health command output" || labels[1] != "commits tried" {
				t.Errorf("the decision's evidence is %+v, want the health command output and the commits tried", d.Evidence)
			}
			if got := evidence["health command output"]; got != tc.output {
				t.Errorf("the evidence health command output is %q, want %q", got, tc.output)
			}
			tried := evidence["commits tried"]
			if !strings.Contains(tried, rv.commit+": exited 1") || !strings.Contains(tried, tc.tried) {
				t.Errorf("the evidence commits tried is %q, want it to name %s with its exit code and %q", tried, rv.commit, tc.tried)
			}
			if st := f.ws.state("demo"); st != workspace.Red {
				t.Errorf("demo is %s, want red", st)
			}
			if st := f.get(t, n).State; st != item.StateVerifying {
				t.Errorf("the item is %s, want verifying", st)
			}
			if inc, ok := f.incident(t); !ok || inc.Phase != health.PhaseMainRed || inc.Decision != d.ID {
				t.Errorf("demo has the incident %+v (%v), want it main_red with the decision %d", inc, ok, d.ID)
			}

			requests, asked := len(f.hub.Requests()), len(f.others.called())
			if err := f.svc.VerifyStep(ctx, f.get(t, n)); err != nil {
				t.Fatalf("VerifyStep called again: %v", err)
			}
			if open, _ := f.inbox.OpenDecisions(ctx, n); len(open) != 1 {
				t.Errorf("after a second call the item has the open decisions %+v, want the one", open)
			}
			if got := f.hub.Requests()[requests:]; len(got) != 0 {
				t.Errorf("a second call sent the hub %+v, want nothing", got)
			}
			if got := f.others.called()[asked:]; len(got) != 0 {
				t.Errorf("a second call asked %q, want nothing", got)
			}
		})
	}
}
