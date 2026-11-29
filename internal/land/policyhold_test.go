package land_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/policy"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// lostChecks is a policy whose default and rule docs lack nightshift's
// checks; the rule secrets blocks, so its checks do not matter.
func lostChecks(revision int, docsChecks ...string) hubtest.Policy {
	return hubtest.Policy{Revision: revision, Rules: []hubtest.Rule{
		{Name: "docs", Paths: []string{"docs/**"}, Require: hubtest.Requirement{Checks: docsChecks}},
		{Name: "secrets", Paths: []string{"secrets/**"}, Require: hubtest.Requirement{Block: true}},
	}}
}

// complete is a policy whose default and rule docs require nightshift's
// checks on the version itself.
func complete() hubtest.Policy {
	full := hubtest.Requirement{Checks: policy.Checks, FreshChecks: true}
	return hubtest.Policy{Default: full, Rules: []hubtest.Rule{{Name: "docs", Paths: []string{"docs/**"}, Require: full}}}
}

func TestStep_HoldsAWorkspaceWhosePolicyLostTheChecksAndAsks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.landingItem(t, "demo").Number
	f.hub.ReplacePolicy("demo", lostChecks(0))

	f.step(t, n)

	if got := f.state(t, "demo"); got != workspace.Held {
		t.Errorf("the workspace is %s, want held", got)
	}
	open := f.openPolicy(t, "demo")
	if len(open) != 1 {
		t.Fatalf("open policy decisions = %+v, want one", open)
	}
	d := open[0]
	if keys := optionKeys(d); !slices.Equal(keys, []string{"adopt", "recheck"}) {
		t.Errorf("options = %v, want adopt and recheck", keys)
	}
	for _, o := range d.Options {
		if o.CommentRequired {
			t.Errorf("the option %s requires a comment, want none", o.Key)
		}
	}
	if d.Recommended != "adopt" {
		t.Errorf("recommended = %q, want adopt", d.Recommended)
	}
	if want := "The policy of demo does not require nightshift's checks in: default, docs. Adopt them?"; d.Question != want {
		t.Errorf("question = %q, want %q", d.Question, want)
	}
	if d.Blocks != "every landing in demo" {
		t.Errorf("blocks = %q, want every landing in demo", d.Blocks)
	}
	if labels := evidenceLabels(d); !slices.Equal(labels, []string{"default", "docs"}) {
		t.Errorf("evidence labels = %v, want default and docs", labels)
	}
	th := f.thread(t, "demo")
	if d.Thread != th.ID || d.Item != 0 {
		t.Errorf("the decision is on thread %d of item %d, want the workspace's thread %d and no item", d.Thread, d.Item, th.ID)
	}
	if got, want := f.entryTexts(t, "demo", "workspace_state"), []string{"green -> held: policy does not require nightshift's checks in: default, docs"}; !slices.Equal(got, want) {
		t.Errorf("workspace_state entries = %q, want %q", got, want)
	}
	if got := f.notified("workspace_held"); len(got) != 1 || got[0].Workspace != "demo" || got[0].Thread != threadPath(th.ID) {
		t.Errorf("workspace_held events = %+v, want one for demo on %s", got, threadPath(th.ID))
	}
	if got := f.get(t, n).State; got != item.StateLanding {
		t.Errorf("the item is %s, want landing", got)
	}
	if got := f.released(); len(got) != 0 {
		t.Errorf("the step reported %+v, want no check", got)
	}
	if got := f.lands(t, n); got != 0 {
		t.Errorf("the step sent %d land requests, want none", got)
	}
}

func TestStep_KeepsOnePolicyDecisionWhileOneIsOpen(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	first := f.landingItem(t, "demo").Number
	second := f.landingItem(t, "demo").Number
	f.hub.ReplacePolicy("demo", lostChecks(0))
	f.hold(t, first)

	for range 3 {
		f.step(t, second)
	}
	f.setState(t, "demo", workspace.Green)
	f.step(t, first)

	if got := f.state(t, "demo"); got != workspace.Held {
		t.Errorf("the workspace is %s, want held again", got)
	}
	if got := f.openPolicy(t, "demo"); len(got) != 1 {
		t.Errorf("open policy decisions = %+v, want one", got)
	}
	if got := f.notified("workspace_held"); len(got) != 1 {
		t.Errorf("workspace_held events = %+v, want one", got)
	}
	if got := f.entryTexts(t, "demo", "workspace_state"); len(got) != 1 {
		t.Errorf("workspace_state entries = %q, want the first alone", got)
	}
	if got := f.released(); len(got) != 0 {
		t.Errorf("the steps reported %+v, want no check", got)
	}
	if got := f.lands(t, first) + f.lands(t, second); got != 0 {
		t.Errorf("the steps sent %d land requests, want none", got)
	}
}

func TestStep_FindsThePolicyDecisionAStopLeftUnkept(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.landingItem(t, "demo").Number
	f.hub.ReplacePolicy("demo", lostChecks(0))
	// The daemon stopped once the decision was opened: its id is not
	// kept, the workspace is not held and the person was not told.
	d, err := f.inbox.Open(context.Background(), inbox.OpenRequest{
		Kind: land.KindPolicy, Thread: f.thread(t, "demo").ID, Question: "Adopt them?", Recommended: land.OptionAdopt,
	})
	if err != nil {
		t.Fatal(err)
	}

	for range 2 {
		f.setState(t, "demo", workspace.Green)
		f.step(t, n)
	}
	if got := f.openPolicy(t, "demo"); len(got) != 1 || got[0].ID != d.ID {
		t.Errorf("open policy decisions = %+v, want the one opened before the stop", got)
	}
	if got := f.state(t, "demo"); got != workspace.Held {
		t.Errorf("the workspace is %s, want held", got)
	}
	if got := f.notified("workspace_held"); len(got) != 1 {
		t.Errorf("workspace_held events = %+v, want one", got)
	}
	if got := f.entryTexts(t, "demo", "workspace_state"); len(got) != 1 {
		t.Errorf("workspace_state entries = %q, want one", got)
	}
}

func TestStep_HoldsNothingForAPolicyAdoptedAfterItsRead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.landingItem(t, "demo").Number
	f.hub.ReplacePolicy("demo", lostChecks(0))
	d := f.answer(t, f.hold(t, n), "adopt")
	// Another package made the workspace green while the decision was open.
	f.setState(t, "demo", workspace.Green)
	var once atomic.Bool
	var adopted error
	// The answer adopt is carried out once the step read the policy as it
	// was, before the step holds the workspace for it.
	f.hub.OnPolicyGet("demo", func() {
		if once.CompareAndSwap(false, true) {
			adopted = f.handler(t, "adopt")(context.Background(), d)
		}
	})

	f.step(t, n)
	if adopted != nil {
		t.Fatalf("adopt: %v", adopted)
	}
	if got := f.openPolicy(t, "demo"); len(got) != 0 {
		t.Errorf("open policy decisions = %+v, want none", got)
	}
	if got := f.state(t, "demo"); got != workspace.Green {
		t.Errorf("the workspace is %s, want green", got)
	}
	if got := f.notified("workspace_held"); len(got) != 1 {
		t.Errorf("workspace_held events = %+v, want the first alone", got)
	}
	if got := f.get(t, n).State; got != item.StateVerifying {
		t.Errorf("the item is %s, want verifying", got)
	}
}

func TestAdopt_WritesTheChecksIntoThePolicyAndReleasesTheWorkspace(t *testing.T) {
	t.Parallel()
	t.Run("a held workspace", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := f.landingItem(t, "demo").Number
		f.hub.SetPolicy("demo", lostChecks(4, "spell"))
		d := f.answer(t, f.hold(t, n), "adopt")

		if err := f.handler(t, "adopt")(context.Background(), d); err != nil {
			t.Fatalf("adopt: %v", err)
		}

		p := f.hub.Policy("demo")
		if missing := policy.Missing(f.read(t, "demo")); len(missing) != 0 {
			t.Errorf("the policy still lacks the checks in %v", missing)
		}
		if got := ruleOf(p, "docs").Require.Checks; !slices.Equal(got, append([]string{"spell"}, policy.Checks...)) {
			t.Errorf("the checks of docs = %v, want spell and the three", got)
		}
		if !ruleOf(p, "secrets").Require.Block || len(ruleOf(p, "secrets").Require.Checks) != 0 {
			t.Errorf("the rule secrets = %+v, want it blocking with no checks", ruleOf(p, "secrets"))
		}
		puts := f.hub.PolicyPuts("demo")
		if len(puts) != 1 || strings.Trim(puts[0].IfMatch, `"`) != "4" {
			t.Errorf("policy writes = %+v, want one with If-Match 4", puts)
		}
		if got := f.state(t, "demo"); got != workspace.Green {
			t.Errorf("the workspace is %s, want green", got)
		}
		if got := f.entryTexts(t, "demo", "workspace_state"); len(got) == 0 || got[len(got)-1] != "held -> green: policy adopted at revision 5" {
			t.Errorf("workspace_state entries = %q, want the last to name revision 5", got)
		}

		if err := f.handler(t, "adopt")(context.Background(), d); err != nil {
			t.Fatalf("adopt again: %v", err)
		}
		if got := f.hub.PolicyPuts("demo"); len(got) != 1 {
			t.Errorf("policy writes after a second call = %d, want 1", len(got))
		}
		if got := f.entryTexts(t, "demo", "workspace_state"); len(got) != 2 {
			t.Errorf("workspace_state entries after a second call = %q, want two", got)
		}
		f.step(t, n)
		if got := f.lands(t, n); got != 1 {
			t.Errorf("the next step sent %d land requests, want 1", got)
		}
	})
	t.Run("a red workspace", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := f.landingItem(t, "demo").Number
		f.hub.SetPolicy("demo", lostChecks(4, "spell"))
		d := f.answer(t, f.hold(t, n), "adopt")
		f.setState(t, "demo", workspace.Red)

		if err := f.handler(t, "adopt")(context.Background(), d); err != nil {
			t.Fatalf("adopt: %v", err)
		}

		if missing := policy.Missing(f.read(t, "demo")); len(missing) != 0 {
			t.Errorf("the policy still lacks the checks in %v", missing)
		}
		if got := f.state(t, "demo"); got != workspace.Red {
			t.Errorf("the workspace is %s, want red", got)
		}
	})
}

func TestRecheck_ReleasesTheWorkspaceOfAPolicyThatRequiresTheChecks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.landingItem(t, "demo").Number
	f.hub.ReplacePolicy("demo", lostChecks(0))
	d := f.hold(t, n)
	f.hub.ReplacePolicy("demo", complete())
	// The answer is no item's: it is carried out also while the
	// workspace's items are paused.
	f.sessions.Pause(n)
	reads := len(f.hub.Sent(http.MethodGet, "/workspaces/demo/policy"))
	ctx := context.Background()

	if _, err := f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: "recheck"}); err != nil {
		t.Fatalf("answering recheck: %v", err)
	}
	if err := f.inbox.Dispatch(ctx); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}

	if pending, err := f.inbox.Pending(ctx); err != nil || pending != 0 {
		t.Errorf("answers not carried out = %d (%v), want none", pending, err)
	}
	if got := f.state(t, "demo"); got != workspace.Green {
		t.Errorf("the workspace is %s, want green", got)
	}
	if got := f.entryTexts(t, "demo", "workspace_state"); len(got) == 0 || got[len(got)-1] != "held -> green: policy requires nightshift's checks" {
		t.Errorf("workspace_state entries = %q, want the last to say the policy requires the checks", got)
	}
	if got := len(f.hub.Sent(http.MethodGet, "/workspaces/demo/policy")) - reads; got != 1 {
		t.Errorf("policy reads = %d, want 1", got)
	}
	if got := f.hub.PolicyPuts("demo"); len(got) != 0 {
		t.Errorf("policy writes = %+v, want none", got)
	}
	if got := f.openPolicy(t, "demo"); len(got) != 0 {
		t.Errorf("open policy decisions = %+v, want none", got)
	}
}

func TestRecheck_AsksAgainForAPolicyThatStillLacksTheChecks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.landingItem(t, "demo").Number
	f.hub.ReplacePolicy("demo", lostChecks(0))
	first := f.answer(t, f.hold(t, n), "recheck")
	p := complete()
	p.Rules[0].Require = hubtest.Requirement{}
	f.hub.ReplacePolicy("demo", p)

	for range 2 {
		if err := f.handler(t, "recheck")(context.Background(), first); err != nil {
			t.Fatalf("recheck: %v", err)
		}
	}

	if got := f.state(t, "demo"); got != workspace.Held {
		t.Errorf("the workspace is %s, want held", got)
	}
	open := f.openPolicy(t, "demo")
	if len(open) != 1 {
		t.Fatalf("open policy decisions = %+v, want one", open)
	}
	if open[0].ID == first.ID || !strings.Contains(open[0].Question, "docs") || strings.Contains(open[0].Question, "default") {
		t.Errorf("the open decision is %d asking %q, want a new one naming docs and not default", open[0].ID, open[0].Question)
	}
	if got := f.notified("workspace_held"); len(got) != 1 {
		t.Errorf("workspace_held events = %+v, want the first alone", got)
	}
}

func TestAdopt_FailsWithoutChangingAnythingWhenThePolicyCannotBeWritten(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// fail makes the hub refuse the adopting answer once, and gives
		// back what makes it steady again.
		fail func(t *testing.T, f *fixture) func()
		want error
	}{
		{name: "the policy replaced between the read and the write", fail: func(_ *testing.T, f *fixture) func() {
			var once sync.Once
			f.hub.OnPolicyGet("demo", func() {
				once.Do(func() { f.hub.ReplacePolicy("demo", lostChecks(0, "spell")) })
			})
			return func() { f.hub.OnPolicyGet("demo", nil) }
		}, want: policy.ErrRevisionMismatch},
		{name: "the hub stopped", fail: func(t *testing.T, f *fixture) func() {
			f.hub.Stop()
			// The client's monitor takes the hub back at its next probe.
			return func() {
				f.hub.Start(t)
				if err := f.client.Monitor().Probe(context.Background()); err != nil {
					t.Fatalf("Probe: %v", err)
				}
			}
		}},
		{name: "the read answered with an error", fail: func(_ *testing.T, f *fixture) func() {
			f.hub.SetError(hubtest.RoutePolicy, &hubtest.ErrorAnswer{Status: http.StatusInternalServerError, Name: "internal", Message: "boom"})
			return func() { f.hub.SetError(hubtest.RoutePolicy, nil) }
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			f.hub.ReplacePolicy("demo", lostChecks(0))
			d := f.answer(t, f.hold(t, n), "adopt")
			steady := r.fail(t, f)

			err := f.handler(t, "adopt")(context.Background(), d)
			if err == nil || (r.want != nil && !errors.Is(err, r.want)) {
				t.Errorf("adopt = %v, want an error (%v)", err, r.want)
			}
			if got := f.state(t, "demo"); got != workspace.Held {
				t.Errorf("the workspace is %s, want held", got)
			}
			if got := f.hub.PolicyPuts("demo"); len(got) > 1 {
				t.Errorf("policy writes = %d, want at most one", len(got))
			}
			if got := f.openPolicy(t, "demo"); len(got) != 0 {
				t.Errorf("open policy decisions = %+v, want none opened", got)
			}

			steady()
			if err := f.handler(t, "adopt")(context.Background(), d); err != nil {
				t.Fatalf("adopt with the hub steady: %v", err)
			}
			if got := f.state(t, "demo"); got != workspace.Green {
				t.Errorf("the workspace is %s after the second call, want green", got)
			}
		})
	}
}

// hold has the step of the item n hold its workspace, whose policy lacks
// the checks, and returns the one policy decision then open.
func (f *fixture) hold(t *testing.T, n int64) inbox.Decision {
	t.Helper()
	f.step(t, n)
	open := f.openPolicy(t, f.get(t, n).Workspace)
	if len(open) != 1 {
		t.Fatalf("after the hold the open policy decisions are %+v, want one", open)
	}
	return open[0]
}

// answer answers the decision d with option, and returns it answered.
func (f *fixture) answer(t *testing.T, d inbox.Decision, option string) inbox.Decision {
	t.Helper()
	answered, err := f.inbox.Answer(context.Background(), d.ID, inbox.Answer{Option: option})
	if err != nil {
		t.Fatalf("answering %d with %s: %v", d.ID, option, err)
	}
	return answered
}

// handler is the service's handler of the answer option of a policy
// decision.
func (f *fixture) handler(t *testing.T, option string) inbox.Handler {
	t.Helper()
	h := f.svc.PolicyHandler(option)
	if h == nil {
		t.Fatalf("no handler of %s", option)
	}
	return h
}

// openPolicy is the open policy decisions of the workspace slug.
func (f *fixture) openPolicy(t *testing.T, slug string) []inbox.Decision {
	t.Helper()
	var out []inbox.Decision
	q := inbox.DecisionQuery{}
	for {
		page, err := f.inbox.Decisions(context.Background(), q)
		if err != nil {
			t.Fatalf("Decisions: %v", err)
		}
		for _, d := range page.Decisions {
			if d.Kind == land.KindPolicy && d.Workspace == slug {
				out = append(out, d)
			}
		}
		if page.Next == "" {
			return out
		}
		q.Cursor = page.Next
	}
}

// thread is the thread of the workspace slug.
func (f *fixture) thread(t *testing.T, slug string) inbox.Thread {
	t.Helper()
	th, err := f.inbox.WorkspaceThread(context.Background(), slug)
	if err != nil {
		t.Fatalf("WorkspaceThread(%s): %v", slug, err)
	}
	return th
}

// entryTexts is the texts of the entries of kind in the thread of the
// workspace slug, in order.
func (f *fixture) entryTexts(t *testing.T, slug, kind string) []string {
	t.Helper()
	entries, err := f.inbox.Entries(context.Background(), f.thread(t, slug).ID)
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	var out []string
	for _, e := range entries {
		if e.Kind == kind {
			out = append(out, e.Text)
		}
	}
	return out
}

// state is the state of the workspace slug.
func (f *fixture) state(t *testing.T, slug string) workspace.State {
	t.Helper()
	ws, err := f.workspaces.Get(context.Background(), slug)
	if err != nil {
		t.Fatalf("Get(%s): %v", slug, err)
	}
	return ws.State
}

// read is the policy of the workspace slug as the hub answers it.
func (f *fixture) read(t *testing.T, slug string) policy.Document {
	t.Helper()
	doc, err := policy.Read(context.Background(), f.client, slug)
	if err != nil {
		t.Fatalf("policy.Read(%s): %v", slug, err)
	}
	return doc
}

func optionKeys(d inbox.Decision) []string {
	var keys []string
	for _, o := range d.Options {
		keys = append(keys, o.Key)
	}
	return keys
}

func evidenceLabels(d inbox.Decision) []string {
	var labels []string
	for _, e := range d.Evidence {
		labels = append(labels, e.Label)
	}
	return labels
}

func ruleOf(p hubtest.Policy, name string) hubtest.Rule {
	for _, r := range p.Rules {
		if r.Name == name {
			return r
		}
	}
	return hubtest.Rule{}
}

func threadPath(id int64) string { return "/api/v1/threads/" + strconv.FormatInt(id, 10) }
