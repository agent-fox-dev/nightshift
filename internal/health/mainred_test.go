package health_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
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

// unhealthy is what brings demo to a main_red decision: it returns the
// item whose landing failed and its repair item, both 0 for a tip.
type unhealthy func(t *testing.T, f *fixture) (n, repair int64)

// The ways to a main_red decision of the tests of the answer resume.
var (
	// tipUnhealthy: a tip a sync brought in fails the health command.
	tipUnhealthy unhealthy = func(t *testing.T, f *fixture) (int64, int64) {
		f.ws.answer(command.Result{ExitCode: 1, Tail: []string{"broken"}}, nil)
		if err := f.svc.VerifyTip(context.Background(), "demo", "tip"); !errors.Is(err, health.ErrUnhealthy) {
			t.Fatalf("VerifyTip = %v, want ErrUnhealthy", err)
		}
		return 0, 0
	}
	// revertLanded: the item's change was reverted and the health command
	// fails on the commit the revert landed as.
	revertLanded unhealthy = func(t *testing.T, f *fixture) (int64, int64) {
		rv := f.endedRepair(t, "", []string{"broken"})
		f.others.answerLand(landed("reverted"))
		f.ws.answer(command.Result{ExitCode: 1, Tail: []string{"still broken"}}, nil)
		f.drive(t, rv.it.Number)
		return rv.it.Number, rv.repair
	}
	// revertRefused: the revert of the item's change conflicts.
	revertRefused unhealthy = func(t *testing.T, f *fixture) (int64, int64) {
		rv := f.endedRepair(t, "", []string{"broken"})
		f.hub.SetError(hubtest.RouteRevert, &hubtest.ErrorAnswer{Status: http.StatusConflict, Name: "revert_conflict", Message: "the revert does not apply"})
		f.drive(t, rv.it.Number)
		return rv.it.Number, rv.repair
	}
	// repairRevertRefused: the repair landed and failed the health
	// command, and the revert of its change conflicts.
	repairRevertRefused unhealthy = func(t *testing.T, f *fixture) (int64, int64) {
		rv := f.failedRepair(t, []string{"broken"})
		f.hub.SetError(hubtest.RouteRevert, &hubtest.ErrorAnswer{Status: http.StatusConflict, Name: "revert_conflict", Message: "the revert does not apply"})
		f.drive(t, rv.it.Number)
		return rv.it.Number, rv.repair
	}
)

// answeredMainRed brings demo to a main_red decision the way red says and
// answers it resume; it returns the answered decision, the item and the
// repair item, both 0 for a tip.
func (f *fixture) answeredMainRed(t *testing.T, red unhealthy) (inbox.Decision, int64, int64) {
	t.Helper()
	n, repair := red(t, f)
	inc, ok := f.incident(t)
	if !ok || inc.Phase != health.PhaseMainRed || inc.Decision == 0 {
		t.Fatalf("demo has the incident %+v (%v), want it main_red with its decision", inc, ok)
	}
	d, err := f.inbox.Answer(context.Background(), inc.Decision, inbox.Answer{Option: health.OptionResume})
	if err != nil {
		t.Fatalf("answering the main_red decision: %v", err)
	}
	return d, n, repair
}

// head is the head of demo's default branch the hub answers.
func (f *fixture) head(t *testing.T) string {
	t.Helper()
	w, err := f.client.Workspace(context.Background(), "demo")
	if err != nil || w.HeadSHA == "" {
		t.Fatalf("the hub's workspace demo is %+v (%v), want its head", w, err)
	}
	return w.HeadSHA
}

// threadTexts is "<kind> <text>" of every entry of the thread id, in
// order.
func (f *fixture) threadTexts(t *testing.T, id int64) []string {
	t.Helper()
	entries, err := f.inbox.Entries(context.Background(), id)
	if err != nil {
		t.Fatalf("the entries of thread %d: %v", id, err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Kind+" "+e.Text)
	}
	return out
}

// openMainRed is every open main_red decision of the thread id.
func (f *fixture) openMainRed(t *testing.T, id int64) []inbox.Decision {
	t.Helper()
	page, err := f.inbox.Decisions(context.Background(), inbox.DecisionQuery{})
	if err != nil {
		t.Fatalf("Decisions: %v", err)
	}
	var out []inbox.Decision
	for _, d := range page.Decisions {
		if d.Thread == id && d.Kind == health.KindMainRed && d.State == inbox.StateOpen {
			out = append(out, d)
		}
	}
	return out
}

func TestResume_MakesTheWorkspaceGreenWhenTheHeadIsHealthy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		red  unhealthy
		// reopened is whether the item's plan is opened again; state is
		// the state the item is in then, and repair its repair item's.
		reopened      bool
		state, repair string
	}{
		{name: "an incident of a tip, without an item", red: tipUnhealthy},
		{name: "an item whose change's revert landed", red: revertLanded, reopened: true,
			state: item.StateAwaitingApproval, repair: item.StateAbandoned},
		{name: "an item whose revert was refused", red: revertRefused, state: item.StatePublishing, repair: item.StateAbandoned},
		{name: "a repair that landed and whose revert was refused", red: repairRevertRefused,
			state: item.StatePublishing, repair: item.StatePublishing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			d, n, repair := f.answeredMainRed(t, tc.red)
			unmark := fmt.Sprintf("SetRepair %d false", repair)
			head, runs, unmarked, before := f.head(t), len(f.ws.health()), f.others.count(unmark), len(f.threadTexts(t, d.Thread))
			f.ws.answer(command.Result{ExitCode: 0}, nil)

			if err := f.svc.Resume(ctx, d); err != nil {
				t.Fatalf("Resume = %v, want nil", err)
			}

			if got, want := f.ws.health()[runs:], []healthCall{{"demo", head, 200}}; !reflect.DeepEqual(got, want) {
				t.Errorf("RunHealth was called with %+v, want %+v", got, want)
			}
			if st := f.ws.state("demo"); st != workspace.Green {
				t.Errorf("demo is %s, want green", st)
			}
			if inc, ok := f.incident(t); ok {
				t.Errorf("demo has the open incident %+v, want it closed", inc)
			}
			if !f.verified(t, head) {
				t.Errorf("the head %s is not named verified, want it named", head)
			}
			// The item's moves write their entries to its thread too.
			want := []string{"health health command passed on " + head, "workspace_green workspace demo is green again"}
			if added := f.threadTexts(t, d.Thread)[before:]; !slices.Equal(slices.DeleteFunc(slices.Clone(added), func(l string) bool {
				return !slices.Contains(want, l)
			}), want) {
				t.Errorf("the answer added the entries %q to the decision's thread, want %q among them, once each in order", added, want)
			}
			reopened := f.others.reopened()
			if tc.reopened != (len(reopened) == 1 && reopened[0].N == n) || len(reopened) > 1 {
				t.Errorf("Reopen was called with %+v, want it called for item %d: %v", reopened, n, tc.reopened)
			}
			if n == 0 {
				return
			}
			if st := f.get(t, n).State; st != tc.state {
				t.Errorf("the item is %s, want %s", st, tc.state)
			}
			if st := f.get(t, repair).State; st != tc.repair {
				t.Errorf("the repair item is %s, want %s", st, tc.repair)
			}
			if f.others.count(unmark) == unmarked {
				t.Errorf("the repair mark of item %d was not removed: %q", repair, f.others.called())
			}
		})
	}
}

func TestResume_AsksAgainWhenTheHeadIsStillUnhealthy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		red  unhealthy
	}{
		{"an incident of a tip, on the workspace's thread", tipUnhealthy},
		{"an item whose revert was refused, on its thread", revertRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			d, n, _ := f.answeredMainRed(t, tc.red)
			head := f.head(t)
			f.ws.answer(command.Result{ExitCode: 4, Tail: []string{"still broken"}}, nil)

			if err := f.svc.Resume(ctx, d); err != nil {
				t.Fatalf("Resume = %v, want nil", err)
			}

			if st := f.ws.state("demo"); st != workspace.Red {
				t.Errorf("demo is %s, want red", st)
			}
			open := f.openMainRed(t, d.Thread)
			if len(open) != 1 || open[0].ID <= d.ID {
				t.Fatalf("the thread holds the open main_red decisions %+v, want one opened after %d", open, d.ID)
			}
			evidence := map[string]string{}
			for _, e := range open[0].Evidence {
				evidence[e.Label] = e.Text
			}
			if got := evidence["health command output"]; got != "still broken" {
				t.Errorf("the new decision's health command output is %q, want %q", got, "still broken")
			}
			if tried := evidence["commits tried"]; !strings.HasSuffix(tried, "\n"+head+": exited 4") {
				t.Errorf("the new decision's commits tried is %q, want it to end with %s and its exit code", tried, head)
			}
			if inc, ok := f.incident(t); !ok || inc.Phase != health.PhaseMainRed || inc.Decision != open[0].ID {
				t.Errorf("demo has the incident %+v (%v), want it main_red with the decision %d", inc, ok, open[0].ID)
			}
			if n != 0 {
				if st := f.get(t, n).State; st != item.StateVerifying {
					t.Errorf("the item is %s, want verifying", st)
				}
			}
		})
	}
}

func TestResume_CarriesOutTheAnswerOfAPausedItemAtItsResume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	d, n, _ := f.answeredMainRed(t, revertRefused)
	runs, requests := len(f.ws.health()), len(f.hub.Requests())
	f.ws.answer(command.Result{ExitCode: 0}, nil)
	f.sched.Pause(n)

	if err := f.svc.Resume(ctx, d); err != nil {
		t.Fatalf("Resume of a paused item = %v, want nil", err)
	}
	if got := f.ws.health()[runs:]; len(got) != 0 {
		t.Errorf("RunHealth was called with %+v while the item is paused, want no call", got)
	}
	if got := f.hub.Requests()[requests:]; len(got) != 0 {
		t.Errorf("the hub was sent %+v while the item is paused, want nothing", got)
	}
	if st := f.ws.state("demo"); st != workspace.Red {
		t.Errorf("demo is %s while the item is paused, want red", st)
	}

	for range 2 {
		if err := f.sched.Resume(ctx, f.get(t, n)); err != nil {
			t.Fatalf("the functions of the resume: %v", err)
		}
	}
	if got := f.ws.health()[runs:]; len(got) != 1 {
		t.Errorf("RunHealth was called %d times after two resumes, want once", len(got))
	}
	if st := f.ws.state("demo"); st != workspace.Green {
		t.Errorf("demo is %s after the resume, want green", st)
	}
	if st := f.get(t, n).State; st != item.StatePublishing {
		t.Errorf("the item is %s after the resume, want publishing", st)
	}
	if got := f.entries(t, n, "workspace_green"); len(got) != 1 {
		t.Errorf("the item's thread holds the workspace_green entries %q, want one", got)
	}
}

func TestResume_ChangesNothingWhenCalledAgainForAnAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		result command.Result
		// green is whether the answer makes demo green, or asks again.
		green bool
	}{
		{"a head that passes", command.Result{ExitCode: 0}, true},
		{"a head that fails", command.Result{ExitCode: 4, Tail: []string{"still broken"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			d, _, _ := f.answeredMainRed(t, revertRefused)
			f.ws.answer(tc.result, nil)

			if err := f.svc.Resume(ctx, d); err != nil {
				t.Fatalf("Resume = %v, want nil", err)
			}
			if green, asked := f.ws.state("demo") == workspace.Green, len(f.openMainRed(t, d.Thread)) == 1; green != tc.green || asked == tc.green {
				t.Fatalf("after the first call demo is %s with the open main_red decisions %+v, want green %v or one decision",
					f.ws.state("demo"), f.openMainRed(t, d.Thread), tc.green)
			}
			runs, requests, entries, open := f.ws.health(), len(f.hub.Requests()), f.threadTexts(t, d.Thread), f.openMainRed(t, d.Thread)

			if err := f.svc.Resume(ctx, d); err != nil {
				t.Fatalf("Resume called again = %v, want nil", err)
			}

			if got := f.ws.health(); !reflect.DeepEqual(got, runs) {
				t.Errorf("a second call ran the health command: %+v, want %+v", got, runs)
			}
			if got := f.hub.Requests()[requests:]; len(got) != 0 {
				t.Errorf("a second call sent the hub %+v, want nothing", got)
			}
			if got := f.threadTexts(t, d.Thread); !slices.Equal(got, entries) {
				t.Errorf("after a second call the thread holds %q, want %q", got, entries)
			}
			if got := f.openMainRed(t, d.Thread); !reflect.DeepEqual(got, open) {
				t.Errorf("after a second call the open main_red decisions are %+v, want %+v", got, open)
			}
		})
	}
}
