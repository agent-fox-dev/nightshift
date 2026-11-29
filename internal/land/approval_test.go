package land_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/policy"
)

// approvalOf is the one open approval decision of the item n; the test
// fails unless there is exactly one.
func (f *fixture) approvalOf(t *testing.T, n int64) inbox.Decision {
	t.Helper()
	open, err := f.inbox.OpenDecisions(context.Background(), n)
	if err != nil {
		t.Fatalf("the open decisions of item %d: %v", n, err)
	}
	var out []inbox.Decision
	for _, d := range open {
		if d.Kind == land.KindApproval {
			out = append(out, d)
		}
	}
	if len(out) != 1 {
		t.Fatalf("item %d has %d open approval decisions (%+v), want 1", n, len(out), open)
	}
	return out[0]
}

// askApproval gives an item of demo in landing whose land the hub answers
// as pending on an approval under the rule nightshift-1, and returns it
// with the approval decision its step opened.
func (f *fixture) askApproval(t *testing.T) (int64, inbox.Decision) {
	t.Helper()
	n := f.landingItem(t, "demo").Number
	f.hub.ScriptLand("demo", f.change(t, n), pendingApproval())
	f.step(t, n)
	return n, f.approvalOf(t, n)
}

// carryOut calls the handler registered for the option of an approval
// decision with d answered so.
func (f *fixture) carryOut(t *testing.T, d inbox.Decision, option, comment string) error {
	t.Helper()
	d.State, d.Answer = inbox.StateAnswered, &inbox.Answer{Option: option, Comment: comment}
	return f.impl.handler(t, land.KindApproval, option)(context.Background(), d)
}

// verdicts is the requests among rs that record a verdict.
func verdicts(rs []hubtest.Request) []hubtest.Request {
	var out []hubtest.Request
	for _, r := range rs {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/approvals") {
			out = append(out, r)
		}
	}
	return out
}

// landsIn is the land requests among rs.
func landsIn(rs []hubtest.Request) []hubtest.Request {
	var out []hubtest.Request
	for _, r := range rs {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/land") {
			out = append(out, r)
		}
	}
	return out
}

// abandons counts the abandon hooks run for the item n, and keeps the
// reason of the last.
type abandons struct {
	calls  atomic.Int32
	mu     sync.Mutex
	reason string
}

func (f *fixture) countAbandons(n int64) *abandons {
	a := &abandons{}
	f.items.OnAbandon("test", func(ctx context.Context, it item.Item) error {
		if it.Number == n {
			a.calls.Add(1)
			a.mu.Lock()
			a.reason = item.AbandonReason(ctx)
			a.mu.Unlock()
		}
		return nil
	})
	return a
}

func TestStep_AsksThePersonForTheApprovalALandIsPendingOn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	n := f.landingItem(t, "demo").Number
	number := f.change(t, n)
	f.hub.ScriptLand("demo", number, hubtest.LandAnswer{
		Status: http.StatusConflict, Name: "policy_blocked", Message: "the landing policy is not satisfied: pending",
		Attempt: &hubtest.Attempt{Status: "blocked", Blocked: &hubtest.Blocked{Status: "pending", Requirements: []hubtest.Required{
			{Rule: "nightshift-1", Paths: []string{"deploy/config.yaml"}, Approvals: 1},
			{Rule: "default", Paths: []string{"api/greet.go"}, Satisfied: true},
		}}},
	})

	f.step(t, n)
	open, err := f.inbox.OpenDecisions(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Kind != land.KindApproval {
		t.Fatalf("the open decisions of the item are %+v, want one approval decision", open)
	}
	d := open[0]
	wantOptions := []inbox.Option{{Key: "approve"}, {Key: "reject", CommentRequired: true}, {Key: "abandon"}}
	var options []inbox.Option
	for _, o := range d.Options {
		options = append(options, inbox.Option{Key: o.Key, CommentRequired: o.CommentRequired})
	}
	if !reflect.DeepEqual(options, wantOptions) || d.Recommended != land.OptionApprove {
		t.Errorf("the options are %+v recommending %q, want %+v recommending approve", options, d.Recommended, wantOptions)
	}
	if want := fmt.Sprintf("Approve version 2 of change demo#%d, which touches paths of rule nightshift-1?", number); d.Question != want {
		t.Errorf("the question is %q, want %q", d.Question, want)
	}
	wantEvidence := []inbox.Evidence{
		{Label: fmt.Sprintf("change demo#%d", number), URL: fmt.Sprintf("%s/api/v1/workspaces/demo/changes/%d", f.client.Endpoint(), number)},
		{Label: "rule nightshift-1", Text: "deploy/config.yaml"},
	}
	if !reflect.DeepEqual(d.Evidence, wantEvidence) {
		t.Errorf("the evidence is %+v, want %+v", d.Evidence, wantEvidence)
	}
	if want := fmt.Sprintf("the landing of item %d", n); d.Blocks != want {
		t.Errorf("the decision blocks %q, want %q", d.Blocks, want)
	}
	it := f.get(t, n)
	if it.State != item.StateLanding {
		t.Errorf("the item is %s, want landing", it.State)
	}
	if it.WaitingOn == nil || it.WaitingOn.ID != d.ID {
		t.Errorf("the item waits on %+v, want the decision %d", it.WaitingOn, d.ID)
	}
	released := f.released()
	if len(released) == 0 || released[len(released)-1].Status != hub.CheckPassed {
		t.Errorf("the release reports are %+v, want the last passed", released)
	}
	for _, c := range f.impl.reports() {
		if c.Status == hub.CheckFailed {
			t.Errorf("a check was reported failed: %+v", c)
		}
	}
}

func TestApprove_RecordsTheApprovalWithTheApproverTokenAndLandsTheVersion(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// The hub works the land's answer out from the approvals it holds.
	require := hubtest.Requirement{Checks: policy.Checks, FreshChecks: true}
	f.hub.SetPolicy("demo", hubtest.Policy{Default: require, Rules: []hubtest.Rule{{
		Name: "nightshift-1", Paths: []string{"greet*.go"},
		Require: hubtest.Requirement{Approvals: 1, Checks: policy.Checks, FreshChecks: true},
	}}})
	n := f.landingItem(t, "demo").Number
	number := f.change(t, n)
	f.step(t, n)
	d := f.approvalOf(t, n)

	if err := f.carryOut(t, d, land.OptionApprove, ""); err != nil {
		t.Fatalf("the handler of approve: %v", err)
	}
	sent := verdicts(f.hub.Requests())
	if len(sent) != 1 || !strings.HasSuffix(sent[0].Path, fmt.Sprintf("/changes/%d/approvals", number)) {
		t.Fatalf("the hub saw the verdicts %+v, want one for the change %d", sent, number)
	}
	if sent[0].Bearer != f.approver {
		t.Errorf("the verdict was sent with %q, want the approver token", sent[0].Bearer)
	}
	if got, want := sent[0].JSON(t), map[string]any{"verdict": "approve", "version": float64(2)}; !reflect.DeepEqual(got, want) {
		t.Errorf("the verdict's body is %v, want %v", got, want)
	}
	if got := verdicts(f.hub.Bearing(f.worker)); len(got) != 0 {
		t.Errorf("the worker token recorded verdicts: %+v", got)
	}
	if err := f.carryOut(t, d, land.OptionApprove, ""); err != nil {
		t.Fatalf("the handler of approve called again: %v", err)
	}
	want := []hubtest.Approval{{Credential: f.approver, Verdict: "approve", Version: 2}}
	if got := f.hub.Approvals("demo", number); !reflect.DeepEqual(got, want) {
		t.Errorf("the hub holds the verdicts %+v, want %+v", got, want)
	}
	if got := f.landing(t, n).ApprovedVersion; got != 2 {
		t.Errorf("Landing.ApprovedVersion = %d, want 2", got)
	}

	f.step(t, n)
	lands := f.hub.LandRequests("demo", number)
	if len(lands) != 2 || lands[1].JSON(t)["expected_version"] != float64(2) {
		t.Errorf("the land requests are %+v, want a second one of version 2", lands)
	}
	if got := f.get(t, n).State; got != item.StateVerifying {
		t.Errorf("the item is %s, want verifying", got)
	}
}

func TestStep_LandsNothingWhileTheAnswerToTheApprovalIsNotCarriedOut(t *testing.T) {
	t.Parallel()
	for _, r := range []struct{ option, comment string }{
		{option: land.OptionApprove},
		{option: land.OptionReject, comment: "Keep the old port"},
		{option: land.OptionAbandon},
	} {
		t.Run(r.option, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.hub.SetPolicy("demo", hubtest.Policy{Default: hubtest.Requirement{Checks: policy.Checks, FreshChecks: true}, Rules: []hubtest.Rule{{
				Name: "nightshift-1", Paths: []string{"greet*.go"},
				Require: hubtest.Requirement{Approvals: 1, Checks: policy.Checks, FreshChecks: true},
			}}})
			n := f.landingItem(t, "demo").Number
			number := f.change(t, n)
			f.step(t, n)
			d := f.approvalOf(t, n)
			if _, err := f.inbox.Answer(context.Background(), d.ID, inbox.Answer{Option: r.option, Comment: r.comment}); err != nil {
				t.Fatalf("answering the approval decision: %v", err)
			}

			// The scheduler calls the step as soon as the decision is
			// answered, which may be before the inbox carries the answer
			// out.
			f.step(t, n)
			if got := f.hub.LandRequests("demo", number); len(got) != 1 {
				t.Errorf("the hub saw %d land requests, want only the one the approval was asked for", len(got))
			}
			if it := f.get(t, n); it.State != item.StateLanding || it.WaitingOn != nil {
				t.Errorf("the item is %s waiting on %+v, want it landing and waiting on no decision", it.State, it.WaitingOn)
			}
			if r.option != land.OptionApprove {
				return
			}

			if err := f.carryOut(t, d, land.OptionApprove, ""); err != nil {
				t.Fatalf("the handler of approve: %v", err)
			}
			f.step(t, n)
			if got := f.hub.LandRequests("demo", number); len(got) != 2 {
				t.Errorf("the hub saw %d land requests, want a second one once the approval was recorded", len(got))
			}
			if got := f.get(t, n).State; got != item.StateVerifying {
				t.Errorf("the item is %s, want verifying", got)
			}
		})
	}
}

func TestApprovalAnswers_AreCarriedOutForADecisionOpenedJustBeforeAStop(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// carry carries out an answer to d, opened for the item n, and
		// checks what came of it.
		carry func(t *testing.T, f *fixture, n int64, d inbox.Decision)
	}{
		{name: "approve", carry: func(t *testing.T, f *fixture, n int64, d inbox.Decision) {
			if err := f.carryOut(t, d, land.OptionApprove, ""); err != nil {
				t.Fatalf("the handler of approve: %v", err)
			}
			if got := f.hub.Approvals("demo", f.change(t, n)); len(got) != 1 || got[0].Version != 2 {
				t.Errorf("the hub holds the verdicts %+v, want one on version 2", got)
			}
			if got := f.landing(t, n).ApprovedVersion; got != 2 {
				t.Errorf("Landing.ApprovedVersion = %d, want 2", got)
			}
		}},
		{name: "the request asked again", carry: func(t *testing.T, f *fixture, n int64, d inbox.Decision) {
			got, err := f.svc.OpenApproval(context.Background(), land.ApprovalRequest{
				Item: n, Workspace: "demo", Change: f.change(t, n), Version: 2, Requirements: []hub.Requirement{{Rule: "nightshift-1"}},
			})
			if err != nil {
				t.Fatalf("OpenApproval: %v", err)
			}
			if got.ID != d.ID {
				t.Errorf("OpenApproval opened %d, want the open decision %d", got.ID, d.ID)
			}
			f.approvalOf(t, n)
			if err := f.carryOut(t, d, land.OptionApprove, ""); err != nil {
				t.Fatalf("the handler of approve: %v", err)
			}
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n, d := f.askApproval(t)
			if err := f.svc.StopAfterOpeningApproval(context.Background(), d.ID); err != nil {
				t.Fatal(err)
			}
			r.carry(t, f, n, d)
		})
	}
}

func TestReject_RecordsTheRejectionAndSendsTheCommentBackAsABindingFinding(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n, d := f.askApproval(t)
	number := f.change(t, n)
	mark := len(f.hub.Requests())

	if err := f.carryOut(t, d, land.OptionReject, "Keep the old port"); err != nil {
		t.Fatalf("the handler of reject: %v", err)
	}
	sent := verdicts(f.requestsSince(mark))
	if len(sent) != 1 || sent[0].Bearer != f.approver {
		t.Fatalf("the hub saw the verdicts %+v, want one sent with the approver token", sent)
	}
	want := map[string]any{"verdict": "reject", "comment": "Keep the old port", "version": float64(2)}
	if got := sent[0].JSON(t); !reflect.DeepEqual(got, want) {
		t.Errorf("the verdict's body is %v, want %v", got, want)
	}
	wantApprovals := []hubtest.Approval{{Credential: f.approver, Verdict: "reject", Comment: "Keep the old port", Version: 2}}
	if got := f.hub.Approvals("demo", number); !reflect.DeepEqual(got, wantApprovals) {
		t.Errorf("the hub holds the verdicts %+v, want %+v", got, wantApprovals)
	}
	wantReworks := [][]impl.Finding{{{ID: fmt.Sprintf("approval-%d", d.ID), Source: impl.SourcePerson, Text: "Keep the old port", Binding: true}}}
	if got := f.impl.reworks(); !reflect.DeepEqual(got, wantReworks) {
		t.Errorf("the reworks are %+v, want %+v", got, wantReworks)
	}

	if err := f.carryOut(t, d, land.OptionReject, "Keep the old port"); err != nil {
		t.Fatalf("the handler of reject called again: %v", err)
	}
	if got := f.impl.reworks(); len(got) != 1 {
		t.Errorf("after a second call the reworks are %+v, want one", got)
	}
	if got := landsIn(f.requestsSince(mark)); len(got) != 0 {
		t.Errorf("the handler requested lands: %+v", got)
	}
}

func TestAbandon_EndsTheItemAtTheDecision(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		kind string
		ask  func(f *fixture, t *testing.T) (int64, inbox.Decision)
	}{
		{kind: land.KindApproval, ask: (*fixture).askApproval},
		{kind: land.KindConflict, ask: (*fixture).askConflict},
	} {
		kind := r.kind
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			n, d := r.ask(f, t)
			seen := f.countAbandons(n)
			handler := f.impl.handler(t, kind, land.OptionAbandon)
			d.State, d.Answer = inbox.StateAnswered, &inbox.Answer{Option: land.OptionAbandon}
			mark := len(f.hub.Requests())

			if err := handler(ctx, d); err != nil {
				t.Fatalf("the handler of abandon: %v", err)
			}
			if got := f.get(t, n).State; got != item.StateAbandoned {
				t.Errorf("the item is %s, want abandoned", got)
			}
			seen.mu.Lock()
			reason := seen.reason
			seen.mu.Unlock()
			if want := "abandoned at the " + kind + " decision"; seen.calls.Load() != 1 || reason != want {
				t.Errorf("the abandon hook ran %d times with the reason %q, want once with %q", seen.calls.Load(), reason, want)
			}
			if err := handler(ctx, d); err != nil {
				t.Errorf("the handler called again for an abandoned item: %v", err)
			}
			if got := seen.calls.Load(); got != 1 {
				t.Errorf("the abandon hook ran %d times in all, want once", got)
			}
			rs := f.requestsSince(mark)
			if got := append(verdicts(rs), landsIn(rs)...); len(got) != 0 {
				t.Errorf("the hub saw %+v from the abandon, want no verdict and no land", got)
			}
		})
	}
}

func TestStep_HandsABlockingRuleToTheBlockedDecision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	// The blocked decision is the implementation's; its stand-in opens one
	// of a kind of the test's on the item's thread, as the implementation
	// does.
	if err := f.inbox.RegisterKind(inbox.Kind{Name: "test_blocked", Options: []inbox.Option{{Key: "revise"}}}); err != nil {
		t.Fatal(err)
	}
	f.impl.openBlocked = func(ctx context.Context, n int64, _ []impl.Requirement) (inbox.Decision, error) {
		it, err := f.items.Get(ctx, n)
		if err != nil {
			return inbox.Decision{}, err
		}
		return f.inbox.Open(ctx, inbox.OpenRequest{Kind: "test_blocked", Thread: it.Thread, Question: "Revise?", Recommended: "revise"})
	}
	n := f.landingItem(t, "demo").Number
	f.hub.ScriptLand("demo", f.change(t, n), hubtest.LandAnswer{
		Status: http.StatusConflict, Name: "policy_blocked", Message: "the landing policy is not satisfied: blocked",
		Attempt: &hubtest.Attempt{Status: "blocked", Blocked: &hubtest.Blocked{Status: "blocked", Requirements: []hubtest.Required{
			{Rule: "secrets", Paths: []string{"deploy/secrets/key.pem"}, Block: true},
			{Rule: "default", Paths: []string{"api/greet.go"}},
		}}},
	})

	f.step(t, n)
	want := [][]impl.Requirement{{{Rule: "secrets", Paths: []string{"deploy/secrets/key.pem"}, Block: true}}}
	if got := f.impl.blocked(); !reflect.DeepEqual(got, want) {
		t.Errorf("OpenBlocked was called with %+v, want %+v", got, want)
	}
	it := f.get(t, n)
	if it.State != item.StateLanding || it.WaitingOn == nil || it.WaitingOn.Kind != "test_blocked" {
		t.Errorf("the item is %s waiting on %+v, want landing on the blocked decision", it.State, it.WaitingOn)
	}
	if got := f.lands(t, n); got != 1 {
		t.Errorf("the hub saw %d land requests, want 1", got)
	}
	if got, want := lastEntry(f.entries(t, n, "land")), "land of version 2: blocked by rule secrets"; got != want {
		t.Errorf("the last land entry is %q, want %q", got, want)
	}
	if _, declared := f.inbox.Kind("blocked"); declared {
		t.Error("the service declared the kind blocked, which is the implementation's")
	}
	open, err := f.inbox.OpenDecisions(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(open, func(d inbox.Decision) bool { return d.Kind == land.KindApproval }) {
		t.Errorf("an approval decision was opened for a block: %+v", open)
	}
}

func TestVerdict_FailsTheAnswerWhileTheHubDoesNotTakeIt(t *testing.T) {
	t.Parallel()
	for _, refusal := range []struct {
		name string
		// errorType is the hub's name of the refusal, empty for none
		// sent.
		errorType string
		refuse    func(t *testing.T, f *fixture, number int64)
		accept    func(t *testing.T, f *fixture)
	}{
		{
			name: "the approver token revoked",
			refuse: func(t *testing.T, f *fixture, number int64) {
				f.hub.Revoke(f.approver)
				if err := f.client.Verdict(context.Background(), "demo", number, hub.VerdictApprove, 2, ""); err == nil {
					t.Fatal("a verdict with a revoked token returned nil")
				}
				if f.client.Available(hub.Approver) {
					t.Fatal("the approver token is available after the hub refused it")
				}
			},
			accept: func(t *testing.T, f *fixture) {
				f.approver = f.hub.AddToken(hubtest.Token{Name: "approver 2", Permissions: hubtest.ApproverScopes()})
				f.client.SetTokens(f.worker, f.approver)
			},
		},
		{
			name: "change_closed", errorType: "change_closed",
			refuse: func(t *testing.T, f *fixture, number int64) {
				f.hub.SetError(hubtest.RouteApprovals, &hubtest.ErrorAnswer{Status: http.StatusConflict, Name: "change_closed", Message: "the change is closed"})
			},
			accept: func(t *testing.T, f *fixture) { f.hub.SetError(hubtest.RouteApprovals, nil) },
		},
		{
			name: "an error of the hub", errorType: "internal",
			refuse: func(t *testing.T, f *fixture, number int64) {
				f.hub.SetError(hubtest.RouteApprovals, &hubtest.ErrorAnswer{Status: http.StatusInternalServerError, Name: "internal", Message: "it broke"})
			},
			accept: func(t *testing.T, f *fixture) { f.hub.SetError(hubtest.RouteApprovals, nil) },
		},
	} {
		for _, option := range []string{land.OptionApprove, land.OptionReject} {
			t.Run(refusal.name+", "+option, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				f := newFixture(t)
				n, d := f.askApproval(t)
				number := f.change(t, n)
				comment := ""
				if option == land.OptionReject {
					comment = "Keep the old port"
				}
				refusal.refuse(t, f, number)
				mark := len(f.hub.Requests())

				// The inbox carries the answer out and notes its failure.
				if _, err := f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: option, Comment: comment}); err != nil {
					t.Fatalf("answering %s: %v", option, err)
				}
				if err := f.inbox.Dispatch(ctx); err != nil {
					t.Fatalf("Dispatch: %v", err)
				}
				err := f.carryOut(t, d, option, comment)
				if err == nil {
					t.Fatal("the handler returned nil while the hub does not take the verdict")
				}
				if refusal.errorType != "" && !strings.Contains(err.Error(), refusal.errorType) {
					t.Errorf("the handler's error %q does not hold %s", err, refusal.errorType)
				}
				if refusal.errorType == "" {
					if got := verdicts(f.requestsSince(mark)); len(got) != 0 {
						t.Errorf("a verdict was sent with the approver token not available: %+v", got)
					}
				}
				failed := f.entries(t, n, "decision_effect_failed")
				if len(failed) != 1 || !strings.Contains(failed[0], refusal.errorType) {
					t.Errorf("the thread notes the failures %q, want one holding %q", failed, refusal.errorType)
				}
				if got, err := f.inbox.Decision(ctx, d.ID); err != nil || got.State != inbox.StateAnswered {
					t.Errorf("the decision is %+v, %v; want it answered", got, err)
				}
				if got := f.impl.reworks(); len(got) != 0 {
					t.Errorf("a rework was started: %+v", got)
				}
				if got := f.landing(t, n).ApprovedVersion; got != 0 {
					t.Errorf("Landing.ApprovedVersion = %d, want 0", got)
				}

				refusal.accept(t, f)
				if err := f.carryOut(t, d, option, comment); err != nil {
					t.Fatalf("the handler once the hub takes the verdict: %v", err)
				}
				if got := f.hub.Approvals("demo", number); len(got) != 1 || got[0].Verdict != option || got[0].Credential != f.approver {
					t.Errorf("the hub holds the verdicts %+v, want one %s of the approver", got, option)
				}
				reworks, approved := len(f.impl.reworks()), f.landing(t, n).ApprovedVersion
				if option == land.OptionReject && (reworks != 1 || approved != 0) {
					t.Errorf("after the rejection: %d reworks, approved version %d; want 1 and 0", reworks, approved)
				}
				if option == land.OptionApprove && (reworks != 0 || approved != 2) {
					t.Errorf("after the approval: %d reworks, approved version %d; want 0 and 2", reworks, approved)
				}
			})
		}
	}
}

func TestApprovalAnswers_WaitForTheResumeOfAPausedItem(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name            string
		ask             func(f *fixture, t *testing.T) (int64, inbox.Decision)
		option, comment string
		// want is what the resume carried out: [verdicts, reworks,
		// abandons].
		want [3]int
	}{
		{name: "approve", ask: (*fixture).askApproval, option: land.OptionApprove, want: [3]int{1, 0, 0}},
		{name: "reject", ask: (*fixture).askApproval, option: land.OptionReject, comment: "Keep the old port", want: [3]int{1, 1, 0}},
		{name: "abandon", ask: (*fixture).askApproval, option: land.OptionAbandon, want: [3]int{0, 0, 1}},
		{name: "conflict retry", ask: (*fixture).askConflict, option: land.OptionRetry, want: [3]int{0, 1, 0}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixtureKeepingAnswers(t)
			n, d := r.ask(f, t)
			number := f.change(t, n)
			seen := f.countAbandons(n)
			// carried is what came of the answer: the verdicts the hub
			// holds, the reworks and the abandons, since it was asked.
			asked := len(f.impl.reworks())
			carried := func() [3]int {
				return [3]int{len(f.hub.Approvals("demo", number)), len(f.impl.reworks()) - asked, int(seen.calls.Load())}
			}

			f.sessions.Pause(n)
			if _, err := f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: r.option, Comment: r.comment}); err != nil {
				t.Fatalf("answering %s: %v", r.option, err)
			}
			if err := f.inbox.Dispatch(ctx); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			if got := carried(); got != [3]int{} {
				t.Errorf("while the item is paused [verdicts, reworks, abandons] = %v, want none", got)
			}
			if got := verdicts(f.hub.Requests()); len(got) != 0 {
				t.Errorf("the hub saw verdicts while the item is paused: %+v", got)
			}
			if got := f.get(t, n).State; got != item.StateLanding {
				t.Errorf("the paused item is %s, want landing", got)
			}

			if err := f.sessions.Resume(ctx, f.get(t, n)); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			want := r.want
			if got := carried(); got != want {
				t.Errorf("after the resume [verdicts, reworks, abandons] = %v, want %v", got, want)
			}
			if r.option == land.OptionAbandon && f.get(t, n).State != item.StateAbandoned {
				t.Errorf("the item is %s after the resume, want abandoned", f.get(t, n).State)
			}
			sent := len(verdicts(f.hub.Requests()))
			if err := f.sessions.Resume(ctx, f.get(t, n)); err != nil {
				t.Fatalf("Resume again: %v", err)
			}
			if got := carried(); got != want || len(verdicts(f.hub.Requests())) != sent {
				t.Errorf("a second resume carried the answer out again: %v", got)
			}
		})
	}
	for _, order := range [][]string{{"first", "second"}, {"second", "first"}} {
		t.Run("two answers, "+strings.Join(order, " then "), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixtureKeepingAnswers(t)
			n := f.landingItem(t, "demo").Number
			var mu sync.Mutex
			var carried []string
			decisions := map[string]inbox.Decision{}
			for i, owner := range []string{"first", "second"} {
				f.svc.OnApprovalAnswered(owner, func(context.Context, land.Approval) error {
					mu.Lock()
					defer mu.Unlock()
					carried = append(carried, owner)
					return nil
				})
				d, err := f.svc.OpenApproval(ctx, land.ApprovalRequest{
					Item: n, Workspace: "demo", Change: f.change(t, n), Version: i + 1, Owner: owner,
					Requirements: []hub.Requirement{{Rule: "nightshift-1"}},
				})
				if err != nil {
					t.Fatalf("OpenApproval for %s: %v", owner, err)
				}
				decisions[owner] = d
			}

			f.sessions.Pause(n)
			for _, owner := range order {
				if _, err := f.inbox.Answer(ctx, decisions[owner].ID, inbox.Answer{Option: land.OptionAbandon}); err != nil {
					t.Fatalf("answering the decision of %s: %v", owner, err)
				}
			}
			if err := f.inbox.Dispatch(ctx); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			mu.Lock()
			if len(carried) != 0 {
				t.Errorf("while the item is paused the answers of %v were carried out, want none", carried)
			}
			mu.Unlock()
			if err := f.sessions.Resume(ctx, f.get(t, n)); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(carried, order) {
				t.Errorf("the resume carried out the answers of %v, want %v", carried, order)
			}
		})
	}
}

func TestApprovalAnswers_RecordNothingOnAChangeARestoreReplaced(t *testing.T) {
	t.Parallel()
	for _, r := range []struct{ option, comment string }{
		{option: land.OptionApprove},
		{option: land.OptionReject, comment: "Keep the old port"},
	} {
		t.Run(r.option, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n, d := f.askApproval(t)
			number := f.change(t, n)
			// The fork expired while the decision waited: its restore gives
			// the item another change and sends it back to implementing.
			f.impl.restore = func(ctx context.Context, n int64) error {
				rec, err := f.changes.Get(ctx, n)
				if err != nil {
					return err
				}
				rec.Change = number + 100
				f.changes.set(rec)
				_, err = f.items.Transition(ctx, n, item.StateImplementing, "the fork expired")
				return err
			}
			calls, mark := len(f.impl.called()), len(f.hub.Requests())

			if err := f.carryOut(t, d, r.option, r.comment); err != nil {
				t.Fatalf("the handler of %s: %v", r.option, err)
			}
			if got := f.impl.called()[calls:]; len(got) == 0 || got[0].Fn != "RestoreFork" {
				t.Errorf("the handler called %+v, want RestoreFork first", got)
			}
			rs := f.requestsSince(mark)
			if got := append(verdicts(rs), landsIn(rs)...); len(got) != 0 {
				t.Errorf("the hub saw %+v, want no verdict and no land", got)
			}
			var want [][]impl.Finding
			if r.option == land.OptionReject {
				want = [][]impl.Finding{{{ID: fmt.Sprintf("approval-%d", d.ID), Source: impl.SourcePerson, Text: r.comment, Binding: true}}}
			}
			if got := f.impl.reworks(); !reflect.DeepEqual(got, want) {
				t.Errorf("the reworks are %+v, want %+v", got, want)
			}
			if got := f.landing(t, n).ApprovedVersion; got != 0 {
				t.Errorf("Landing.ApprovedVersion = %d, want 0", got)
			}
		})
	}
}

func TestOpenApproval_HandsTheAnswerToItsOwner(t *testing.T) {
	t.Parallel()
	request := func(n, change int64, owner string) land.ApprovalRequest {
		return land.ApprovalRequest{
			Item: n, Workspace: "demo", Change: change, Version: 1, Owner: owner,
			Requirements: []hub.Requirement{{Rule: "nightshift-1", Paths: []string{"deploy/config.yaml"}}},
		}
	}
	for _, r := range []struct {
		option, comment string
		verdicts        []hubtest.Approval
	}{
		{option: land.OptionApprove, verdicts: []hubtest.Approval{{Verdict: "approve", Version: 1}}},
		{option: land.OptionReject, comment: "Not this revert", verdicts: []hubtest.Approval{{Verdict: "reject", Comment: "Not this revert", Version: 1}}},
		{option: land.OptionAbandon},
	} {
		t.Run(r.option, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			// The change the owner asks about is another change of demo.
			reverting := f.change(t, f.landingItem(t, "demo").Number)
			var mu sync.Mutex
			var got []land.Approval
			var heldThen []int
			f.svc.OnApprovalAnswered("revert", func(_ context.Context, a land.Approval) error {
				mu.Lock()
				defer mu.Unlock()
				got = append(got, a)
				heldThen = append(heldThen, len(f.hub.Approvals("demo", reverting)))
				return nil
			})

			d, err := f.svc.OpenApproval(ctx, request(n, reverting, "revert"))
			if err != nil {
				t.Fatalf("OpenApproval: %v", err)
			}
			if d.Kind != land.KindApproval || d.Thread != f.get(t, n).Thread {
				t.Errorf("OpenApproval opened %+v, want an approval decision on the item's thread", d)
			}
			if want := fmt.Sprintf("Approve version 1 of change demo#%d, which touches paths of rule nightshift-1?", reverting); d.Question != want {
				t.Errorf("the question is %q, want %q", d.Question, want)
			}
			if !slices.Contains(d.Evidence, inbox.Evidence{Label: "rule nightshift-1", Text: "deploy/config.yaml"}) {
				t.Errorf("the evidence is %+v, want the rule nightshift-1 with its file", d.Evidence)
			}
			mark := len(f.hub.Requests())

			if err := f.carryOut(t, d, r.option, r.comment); err != nil {
				t.Fatalf("the handler of %s: %v", r.option, err)
			}
			mu.Lock()
			want := []land.Approval{{Item: n, Workspace: "demo", Change: reverting, Version: 1, Option: r.option, Comment: r.comment}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the owner's function saw %+v, want %+v", got, want)
			}
			if len(heldThen) != 1 || heldThen[0] != len(r.verdicts) {
				t.Errorf("the owner's function was called with %v verdicts held, want %d", heldThen, len(r.verdicts))
			}
			mu.Unlock()
			wantVerdicts := slices.Clone(r.verdicts)
			for i := range wantVerdicts {
				wantVerdicts[i].Credential = f.approver
			}
			if held := f.hub.Approvals("demo", reverting); !reflect.DeepEqual(held, wantVerdicts) {
				t.Errorf("the hub holds the verdicts %+v, want %+v", held, wantVerdicts)
			}
			if got := f.impl.reworks(); len(got) != 0 {
				t.Errorf("a rework was started: %+v", got)
			}
			if got := f.get(t, n).State; got != item.StateLanding {
				t.Errorf("the item is %s, want landing", got)
			}
			if got := landsIn(f.requestsSince(mark)); len(got) != 0 {
				t.Errorf("the handler requested lands: %+v", got)
			}
		})
	}

	t.Run("an owner whose function fails", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := f.landingItem(t, "demo").Number
		gone := errors.New("the revert is gone")
		f.svc.OnApprovalAnswered("revert", func(context.Context, land.Approval) error { return gone })
		d, err := f.svc.OpenApproval(context.Background(), request(n, f.change(t, n), "revert"))
		if err != nil {
			t.Fatalf("OpenApproval: %v", err)
		}
		if err := f.carryOut(t, d, land.OptionApprove, ""); !errors.Is(err, gone) {
			t.Errorf("the handler returned %v, want the owner's error", err)
		}
	})

	t.Run("an owner with no function", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		f := newFixture(t)
		n := f.landingItem(t, "demo").Number
		if _, err := f.svc.OpenApproval(ctx, request(n, f.change(t, n), "nobody")); err == nil {
			t.Error("OpenApproval for an owner with no function returned nil")
		}
		if open, err := f.inbox.OpenDecisions(ctx, n); err != nil || len(open) != 0 {
			t.Errorf("the item has the open decisions %+v, %v; want none", open, err)
		}
	})
}
