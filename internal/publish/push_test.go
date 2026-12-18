package publish_test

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

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/publish"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

func TestPublishStep_PushesTheDefaultBranchAndFinishesTheItem(t *testing.T) {
	t.Parallel()
	for _, result := range []string{"pushed", "up_to_date"} {
		t.Run(result, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, number, landed := f.publishingItem(t, 1200, 300)
			if result == "up_to_date" {
				f.hub.SetOriginHead("demo", landed)
			}

			if err := f.svc.PublishStep(context.Background(), it); err != nil {
				t.Fatalf("PublishStep: %v", err)
			}

			if p := f.pushes(); len(p) != 1 || p[0].Bearer != f.worker || p[0].Body != "" {
				t.Errorf("the hub saw the pushes %+v, want one with the worker token and no body", p)
			}
			if got := f.get(t, it.Number).State; got != item.StateDone {
				t.Errorf("item %d is %s, want %s", it.Number, got, item.StateDone)
			}
			want := []string{
				"push push of main to origin: " + result,
				fmt.Sprintf("published change %d is on origin as %s; 1500 tokens spent", number, landed),
			}
			if got := f.texts(t, it.Number, "push", "published"); !reflect.DeepEqual(got, want) {
				t.Errorf("the thread holds %q, want %q", got, want)
			}
			if th, err := f.inbox.Thread(context.Background(), it.Thread); err != nil || !th.Unread {
				t.Errorf("the thread is %+v, %v; want it unread", th, err)
			}
			if f.hub.OriginHead("demo") != landed {
				t.Errorf("origin is at %s, want the landed commit %s", f.hub.OriginHead("demo"), landed)
			}
			for _, r := range f.hub.Requests() {
				if strings.Contains(r.Path, fmt.Sprintf("demo--i%d", it.Number)) {
					t.Errorf("the hub saw %s %s about the item's fork, want none", r.Method, r.Path)
				}
			}
		})
	}
}

func TestPublishStep_SyncsOnceAndPushesAgainAfterANonFastForward(t *testing.T) {
	t.Parallel()
	nonFastForward := hubtest.PushAnswer{Error: &hubtest.ErrorAnswer{Status: http.StatusConflict, Name: "non_fast_forward", Message: "origin has commits the hub lacks"}}
	for _, tc := range []struct {
		name     string
		sync     string
		answers  []hubtest.PushAnswer
		state    string
		requests []string
	}{
		{"a sync up to date lets the second push through", "up_to_date", []hubtest.PushAnswer{nonFastForward},
			item.StateDone, []string{"push", "sync", "push"}},
		{"a second non_fast_forward leaves the item", "ahead", []hubtest.PushAnswer{nonFastForward, nonFastForward},
			item.StatePublishing, []string{"push", "sync", "push"}},
		{"a diverged origin asks no second push", "diverged", []hubtest.PushAnswer{nonFastForward},
			item.StatePublishing, []string{"push", "sync"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, _, _ := f.publishingItem(t)
			f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) {
				w.Branches = []hubtest.SyncBranch{{Name: "main", Result: tc.sync}}
			})
			f.hub.ScriptPush("demo", tc.answers...)

			f.step(t, it.Number)

			if got := f.origin(); !reflect.DeepEqual(got, tc.requests) {
				t.Errorf("the hub saw %v, want %v", got, tc.requests)
			}
			if got := f.get(t, it.Number).State; got != tc.state {
				t.Errorf("item %d is %s, want %s", it.Number, got, tc.state)
			}
			if tc.state != item.StatePublishing {
				return
			}
			if tc.sync == "diverged" {
				// The sync's result holds the workspace, with the decision
				// on the workspace's thread.
				if got := f.ws.state("demo"); got != workspace.Held {
					t.Errorf("demo is %s, want %s", got, workspace.Held)
				}
				if d := f.workspaceDecisions(t); len(d) != 1 || d[0].Kind != publish.KindOrigin || d[0].Item != 0 {
					t.Errorf("the workspace's thread holds the decisions %+v, want one origin decision", d)
				}
				return
			}
			if d := f.decisions(t); len(d) != 0 {
				t.Errorf("the inbox holds the origin decisions %+v, want none", d)
			}
			if sets := f.ws.setStates(); len(sets) != 0 {
				t.Errorf("the workspace's state was set to %v, want it left green", sets)
			}
			// Not counted as a failure: the next call pushes at once.
			f.step(t, it.Number)
			if got := f.origin(); len(got) != len(tc.requests)+1 || got[len(tc.requests)] != "push" {
				t.Errorf("after a second call the hub saw %v, want a push after %v", got, tc.requests)
			}
		})
	}
}

func TestPublishStep_HoldsTheWorkspaceWhenOriginRefusesThePush(t *testing.T) {
	t.Parallel()
	for _, refusal := range []hubtest.ErrorAnswer{
		{Status: http.StatusUnprocessableEntity, Name: "origin_rejected", Message: "protected branch hook declined"},
		{Status: http.StatusBadGateway, Name: "origin_unauthenticated", Message: "origin refused the credential"},
		{Status: http.StatusBadGateway, Name: "origin_forbidden", Message: "the credential may not push"},
		{Status: http.StatusBadGateway, Name: "origin_not_found", Message: "no such repository at origin"},
		{Status: http.StatusNotFound, Name: "branch_not_found", Message: "no branch main"},
	} {
		t.Run(refusal.Name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, _, _ := f.publishingItem(t)
			other, _, _ := f.publishingItem(t)
			f.hub.ScriptPush("demo", hubtest.PushAnswer{Error: &refusal})

			f.step(t, it.Number)

			if got := f.ws.state("demo"); got != workspace.Held {
				t.Errorf("demo is %s, want %s", got, workspace.Held)
			}
			open, err := f.inbox.OpenDecisions(context.Background(), it.Number)
			if err != nil || len(open) != 1 {
				t.Fatalf("the open decisions of item %d are %+v, %v; want one", it.Number, open, err)
			}
			d := open[0]
			want := inbox.Decision{Kind: publish.KindOrigin, Options: []inbox.Option{{Key: publish.OptionRetry, Does: "syncs from origin and pushes again"}},
				Recommended: publish.OptionRetry, Blocks: "workspace demo",
				Question: "Origin refused the push of main of demo: " + refusal.Message + "; retry?",
				Evidence: []inbox.Evidence{{Label: "reason", Text: refusal.Name + ": " + refusal.Message}}}
			if got := (inbox.Decision{Kind: d.Kind, Options: d.Options, Recommended: d.Recommended, Blocks: d.Blocks, Question: d.Question, Evidence: d.Evidence}); !reflect.DeepEqual(got, want) {
				t.Errorf("the decision is %+v,\nwant %+v", got, want)
			}
			told := []notify.Event{{Event: "workspace_held", Time: t0, Workspace: "demo", Item: it.Number, Thread: threadPath(it.Thread)}}
			if got := f.notifier.told(); !reflect.DeepEqual(got, told) {
				t.Errorf("the notifier was told %+v, want %+v", got, told)
			}
			if got := f.get(t, it.Number).State; got != item.StatePublishing {
				t.Errorf("item %d is %s, want %s", it.Number, got, item.StatePublishing)
			}

			f.step(t, other.Number)
			if got := len(f.pushes()); got != 1 {
				t.Errorf("the hub saw %d pushes after the step of another item of the held workspace, want 1", got)
			}
			// A workspace a stop left green with its decision open: a
			// second refusal opens no second decision and tells nobody.
			f.ws.set("demo", workspace.Green)
			f.hub.ScriptPush("demo", hubtest.PushAnswer{Error: &refusal})
			f.step(t, other.Number)
			if d := f.decisions(t); len(d) != 1 {
				t.Errorf("the inbox holds %d origin decisions, want 1", len(d))
			}
			if got := len(f.notifier.told()); got != 1 {
				t.Errorf("the notifier was told %d events, want 1", got)
			}
			if got := f.ws.state("demo"); got != workspace.Held {
				t.Errorf("demo is %s after the second refusal, want %s", got, workspace.Held)
			}
		})
	}
}

func TestPublishStep_TriesAFailedPushAgainAMinuteApartAndThenHolds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		cfg      func(*publish.Config)
		interval time.Duration
		retries  int
		answer   hubtest.ErrorAnswer
	}{
		{"the defaults: five further tries a minute apart", func(*publish.Config) {}, time.Minute, 5,
			hubtest.ErrorAnswer{Status: http.StatusGatewayTimeout, Name: "origin_timeout", Message: "origin did not answer"}},
		{"an interval and a number of tries given", func(c *publish.Config) { c.RetryInterval, c.Retries = 10*time.Second, 1 },
			10 * time.Second, 1, hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "origin_unreachable", Message: "no route to origin"}},
		{"an upstream error", func(*publish.Config) {}, time.Minute, 5,
			hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "upstream_error", Message: "origin answered 500"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, tc.cfg)
			it, _, _ := f.publishingItem(t)
			f.hub.SetError(hubtest.RoutePush, &tc.answer)

			at := t0
			for try := 1; try <= tc.retries+1; try++ {
				f.clock.Set(at)
				f.step(t, it.Number)
				if got := len(f.pushes()); got != try {
					t.Fatalf("at %s the hub saw %d pushes, want %d", at.Sub(t0), got, try)
				}
				if try > tc.retries {
					break
				}
				if got := f.ws.state("demo"); got != workspace.Green || len(f.decisions(t)) != 0 || f.get(t, it.Number).State != item.StatePublishing {
					t.Fatalf("after %d failed pushes demo is %s with %d origin decisions, want it green with none and the item publishing",
						try, got, len(f.decisions(t)))
				}
				for _, early := range []time.Duration{time.Second, tc.interval - time.Second} {
					f.clock.Set(at.Add(early))
					f.step(t, it.Number)
				}
				if got := len(f.pushes()); got != try {
					t.Fatalf("before the interval was over the hub saw %d pushes, want %d", got, try)
				}
				at = at.Add(tc.interval)
			}

			if got := f.ws.state("demo"); got != workspace.Held {
				t.Errorf("after %d failed pushes in a row demo is %s, want %s", tc.retries+1, got, workspace.Held)
			}
			d := f.decisions(t)
			if len(d) != 1 || len(d[0].Evidence) != 1 || d[0].Evidence[0].Label != "reason" ||
				!strings.HasPrefix(d[0].Evidence[0].Text, tc.answer.Name+": ") {
				t.Errorf("the origin decisions are %+v, want one whose reason is %s", d, tc.answer.Name)
			}
			if got := f.failedPushes(t); got != 0 {
				t.Errorf("the store counts %d failed pushes after the hold, want 0", got)
			}
		})
	}
}

func TestPublishStep_KeepsTheCountOfFailedPushesAcrossARestart(t *testing.T) {
	t.Parallel()
	timeout := hubtest.PushAnswer{Error: &hubtest.ErrorAnswer{Status: http.StatusGatewayTimeout, Name: "origin_timeout", Message: "origin did not answer"}}
	for _, tc := range []struct {
		name  string
		after []hubtest.PushAnswer
		// state is the item's state after the pushes answered after the
		// restart, and held whether the workspace is held then.
		state string
		held  bool
	}{
		{"a push that succeeds starts the count again", nil, item.StateDone, false},
		{"the sixth failure in a row is the sixth since before the restart", []hubtest.PushAnswer{timeout, timeout, timeout},
			item.StatePublishing, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, _, _ := f.publishingItem(t)
			f.hub.ScriptPush("demo", timeout, timeout, timeout)
			for i := range 3 {
				f.clock.Set(t0.Add(time.Duration(i) * time.Minute))
				f.step(t, it.Number)
			}

			f.restart(t)
			f.clock.Set(t0.Add(2*time.Minute + 30*time.Second))
			f.step(t, it.Number)
			if got := len(f.pushes()); got != 3 {
				t.Fatalf("before the time of the next try the hub saw %d pushes after the restart, want 3", got)
			}
			f.hub.ScriptPush("demo", tc.after...)
			for i := range max(1, len(tc.after)) {
				f.clock.Set(t0.Add(time.Duration(3+i) * time.Minute))
				f.step(t, it.Number)
			}

			if got := f.get(t, it.Number).State; got != tc.state {
				t.Errorf("item %d is %s, want %s", it.Number, got, tc.state)
			}
			if held := f.ws.state("demo") == workspace.Held; held != tc.held || len(f.decisions(t)) != map[bool]int{true: 1}[tc.held] {
				t.Errorf("demo is %s with %d origin decisions, want held %v", f.ws.state("demo"), len(f.decisions(t)), tc.held)
			}
			if got := f.failedPushes(t); got != 0 {
				t.Errorf("the store counts %d failed pushes, want 0", got)
			}
		})
	}
}

func TestPublishStep_SendsNoPushWhileTheWorkspaceCannotPublish(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// hold makes the condition hold and returns what ends it.
		hold func(t *testing.T, f *fixture) func()
	}{
		{"the workspace is red", func(t *testing.T, f *fixture) func() {
			f.ws.set("demo", workspace.Red)
			return func() { f.ws.set("demo", workspace.Green) }
		}},
		{"the workspace is held", func(t *testing.T, f *fixture) func() {
			f.ws.set("demo", workspace.Held)
			return func() { f.ws.set("demo", workspace.Green) }
		}},
		{"another item of the workspace is verifying", func(t *testing.T, f *fixture) func() {
			other := f.walkedItem(t, item.StateVerifying)
			return func() {
				if _, err := f.items.Transition(context.Background(), other.Number, item.StatePublishing, ""); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"another item of the workspace is landing and moved the head to a commit no health command passed on", func(t *testing.T, f *fixture) func() {
			// A landing moved main after the item was verified; its own
			// step of verifying runs the health command on it.
			other := f.walkedItem(t, item.StateLanding)
			head := f.repo.AddCommit(t, map[string]string{"later.go": "package main\n"}, "Later")
			return func() {
				for _, to := range []string{item.StateVerifying, item.StatePublishing} {
					if _, err := f.items.Transition(context.Background(), other.Number, to, ""); err != nil {
						t.Fatal(err)
					}
				}
				f.health.pass("demo", head)
			}
		}},
		{"a health run on a fast-forwarded tip is pending", func(t *testing.T, f *fixture) func() {
			f.health.set("demo", true)
			return func() { f.health.set("demo", false) }
		}},
		{"the hub is not available to the worker token", func(t *testing.T, f *fixture) func() {
			f.hub.Lose(t, f.client.Ready)
			return func() {
				if err := f.client.Monitor().Probe(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, _, _ := f.publishingItem(t)
			end := tc.hold(t, f)
			before := f.entries(t, it.Number)

			if err := f.svc.PublishStep(context.Background(), f.get(t, it.Number)); err != nil {
				t.Errorf("PublishStep = %v, want nil", err)
			}

			if got := f.pushes(); len(got) != 0 {
				t.Errorf("the hub saw %d pushes, want none", len(got))
			}
			if got := f.get(t, it.Number).State; got != item.StatePublishing {
				t.Errorf("item %d is %s, want %s", it.Number, got, item.StatePublishing)
			}
			if after := f.entries(t, it.Number); !slices.EqualFunc(after, before, func(a, b inbox.Entry) bool { return a.Seq == b.Seq }) {
				t.Errorf("the thread holds %+v, want it unchanged: %+v", after, before)
			}
			if sets := f.ws.setStates(); len(sets) != 0 {
				t.Errorf("the workspace's state was set to %v, want it unchanged", sets)
			}

			end()
			f.step(t, it.Number)
			if got := len(f.pushes()); got != 1 {
				t.Errorf("once the condition ended the hub saw %d pushes, want 1", got)
			}
		})
	}
}

func TestPublishStep_VerifiesAHeadALandOutsideNightshiftMovedBeforePushingIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		res  command.Result
		// pushed is whether the hub sees the push, and state the item's
		// state after the step.
		pushed bool
		state  string
	}{
		{"a head the health command passes on is pushed", command.Result{ExitCode: 0}, true, item.StateDone},
		{"a head the health command fails on makes the workspace red", command.Result{ExitCode: 1, Tail: []string{"FAIL TestGreet"}},
			false, item.StatePublishing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newHealthFixture(t)
			it, _, landed := f.publishingItem(t)
			// The step of verifying passed the item's landed commit.
			if err := f.tips.VerifyTip(ctx, "demo", landed); err != nil {
				t.Fatalf("VerifyTip(%s) = %v", landed, err)
			}
			// Someone lands on the hub directly: no item of nightshift is
			// verifying or landing that commit.
			head := f.repo.AddCommit(t, map[string]string{"outside.go": "package main\n"}, "Outside")
			f.ws.answer(tc.res)

			if err := f.svc.PublishStep(ctx, f.get(t, it.Number)); err != nil {
				t.Errorf("PublishStep = %v, want nil", err)
			}

			if got, want := f.ws.health(), []healthCall{{"demo", landed, 200}, {"demo", head, 200}}; !reflect.DeepEqual(got, want) {
				t.Errorf("RunHealth was called with %+v, want %+v", got, want)
			}
			if got := len(f.pushes()) == 1; got != tc.pushed {
				t.Errorf("the hub saw %d pushes, want pushed %v", len(f.pushes()), tc.pushed)
			}
			if got := f.get(t, it.Number).State; got != tc.state {
				t.Errorf("item %d is %s, want %s", it.Number, got, tc.state)
			}
			if tc.pushed {
				if got := f.hub.OriginHead("demo"); got != head {
					t.Errorf("origin's head is %s, want %s", got, head)
				}
				return
			}
			if got := f.ws.state("demo"); got != workspace.Red {
				t.Errorf("demo is %s, want %s", got, workspace.Red)
			}
			if d := f.workspaceDecisions(t); len(d) != 1 || d[0].Kind != health.KindMainRed || !strings.Contains(evidence(d[0], "commits tried"), head) {
				t.Errorf("the workspace's thread holds the decisions %+v, want one main_red naming %s", d, head)
			}
		})
	}
}

func TestPublishStep_CountsTheTokensOfTheItemsRepairs(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it, number, landed := f.publishingItem(t, 1000)
	repair := f.walkedItem(t, item.StatePublishing)
	f.spent(t, repair.Number, 200, 50)
	f.health.repaired(it.Number, repair.Number)

	f.step(t, it.Number)

	want := []string{fmt.Sprintf("published change %d is on origin as %s; 1250 tokens spent", number, landed)}
	if got := f.texts(t, it.Number, "published"); !reflect.DeepEqual(got, want) {
		t.Errorf("the thread holds %q, want %q", got, want)
	}
}

func TestPublishStep_FinishesAnItemOnceAfterAStop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// on and when are where the store stops, as a stop of the daemon
		// there leaves it.
		on, when string
		// pushes is how many pushes the hub sees in all, and result what
		// the push entry says.
		pushes int
		result string
	}{
		{"a stop before the move to done", "UPDATE OF state ON items", "NEW.state = 'done'", 1, "pushed"},
		// Nothing was written: the step pushes again, and origin has the
		// head.
		{"a stop at the entries", "INSERT ON entries", "NEW.kind = 'published'", 2, "up_to_date"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, number, landed := f.publishingItem(t, 700)
			resume := storetest.StopAt(t, f.store, tc.on, tc.when)
			if err := f.svc.PublishStep(context.Background(), it); err == nil {
				t.Fatal("PublishStep = nil with a write the store refused, want its error")
			}
			resume()
			if got := f.get(t, it.Number).State; got != item.StatePublishing {
				t.Fatalf("after the stop item %d is %s, want publishing, for its step to be called again", it.Number, got)
			}

			f.step(t, it.Number)

			if got := f.get(t, it.Number).State; got != item.StateDone {
				t.Errorf("item %d is %s, want done", it.Number, got)
			}
			want := []string{
				"push push of main to origin: " + tc.result,
				fmt.Sprintf("published change %d is on origin as %s; 700 tokens spent", number, landed),
			}
			if got := f.texts(t, it.Number, "push", "published"); !reflect.DeepEqual(got, want) {
				t.Errorf("the thread holds %q, want %q", got, want)
			}
			if got := len(f.pushes()); got != tc.pushes {
				t.Errorf("the hub saw %d pushes, want %d", got, tc.pushes)
			}
		})
	}
}

func TestPublishStep_ReturnsTheErrorOfASyncThatSaysNothingOfOrigin(t *testing.T) {
	t.Parallel()
	nonFastForward := hubtest.PushAnswer{Error: &hubtest.ErrorAnswer{Status: http.StatusConflict, Name: "non_fast_forward", Message: "origin has commits the hub lacks"}}
	for _, tc := range []struct {
		name string
		// fail makes the sync after the non_fast_forward fail.
		fail func(t *testing.T, f *fixture)
	}{
		{"the hub does not take the worker token", func(t *testing.T, f *fixture) {
			f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) {
				w.SyncError = &hubtest.ErrorAnswer{Status: http.StatusUnauthorized, Name: "unauthorized", Message: "bad token"}
			})
		}},
		{"the store does not keep the count of the failed sync", func(t *testing.T, f *fixture) {
			f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) { w.Branches = []hubtest.SyncBranch{{Name: "main", Result: "reset"}} })
			storetest.StopAt(t, f.store, "UPDATE ON publish_workspaces", "NEW.sync_failures > 0")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, _, _ := f.publishingItem(t)
			f.hub.ScriptPush("demo", nonFastForward)
			tc.fail(t, f)

			if err := f.svc.PublishStep(context.Background(), f.get(t, it.Number)); err == nil {
				t.Error("PublishStep = nil, want the error of the sync")
			}

			if got := f.origin(); !reflect.DeepEqual(got, []string{"push", "sync"}) {
				t.Errorf("the hub saw %v, want a push and a sync", got)
			}
			if got := f.get(t, it.Number).State; got != item.StatePublishing {
				t.Errorf("item %d is %s, want publishing", it.Number, got)
			}
			if d := f.decisions(t); len(d) != 0 {
				t.Errorf("the inbox holds the origin decisions %+v, want none", d)
			}
		})
	}
}

func TestPushTip_PushesTheDefaultBranchOnceAndOnlyAVerifiedHeadOfAWorkspaceThatMayPublish(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// given sets the workspace up.
		given func(t *testing.T, f *fixture)
		// ok and err are what PushTip returns, err "" for nil; refused
		// names the hub's error a refused push returns, and pushes how
		// many pushes the hub saw; quiet is a refusal made without a
		// request to the hub.
		ok      bool
		err     string
		refused string
		pushes  int
		quiet   bool
	}{
		{name: "a head origin lacks is pushed", given: func(t *testing.T, f *fixture) {
			f.health.pass("demo", f.repo.AddCommit(t, map[string]string{"rule.md": "Never cache.\n"}, "Add the rule"))
		}, ok: true, pushes: 1},
		{name: "a head origin has is up to date", given: func(*testing.T, *fixture) {}, ok: true, pushes: 1},
		{name: "a red workspace", given: func(t *testing.T, f *fixture) { f.ws.set("demo", workspace.Red) }, err: "workspace red", quiet: true},
		{name: "a held workspace", given: func(t *testing.T, f *fixture) { f.ws.set("demo", workspace.Held) }, err: "workspace held", quiet: true},
		{name: "a tip awaiting its health command", given: func(t *testing.T, f *fixture) { f.health.set("demo", true) }, err: "tip pending", quiet: true},
		{name: "a hub not available to the worker token", given: func(t *testing.T, f *fixture) { f.hub.Lose(t, f.client.Ready) },
			err: "hub unavailable", quiet: true},
		{name: "an item of the workspace verifying", given: func(t *testing.T, f *fixture) { f.walkedItem(t, item.StateVerifying) },
			err: "item verifying"},
		{name: "a head no health command passed on", given: func(t *testing.T, f *fixture) {
			f.repo.AddCommit(t, map[string]string{"later.go": "package main\n"}, "Later")
		}, err: "not verified"},
		{name: "a push origin refuses", given: func(t *testing.T, f *fixture) {
			f.health.pass("demo", f.repo.AddCommit(t, map[string]string{"rule.md": "Never cache.\n"}, "Add the rule"))
			f.hub.ScriptPush("demo", hubtest.PushAnswer{Error: &hubtest.ErrorAnswer{Status: http.StatusUnprocessableEntity,
				Name: "origin_rejected", Message: "protected branch"}})
		}, refused: "origin_rejected", pushes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.given(t, f)
			before := f.workspaceEntries(t)
			head := f.repo.Head(t)
			requests := len(f.hub.Requests())

			ok, err := f.svc.PushTip(context.Background(), "demo")

			if sent := f.hub.Requests()[requests:]; tc.quiet && len(sent) != 0 {
				t.Errorf("the hub saw %d requests, the first %s %s, want none", len(sent), sent[0].Method, sent[0].Path)
			}

			var he *hub.Error
			switch {
			case tc.refused != "":
				if ok || !errors.As(err, &he) || !he.Named(tc.refused) {
					t.Errorf("PushTip = %v, %v; want false and the hub's %s", ok, err, tc.refused)
				}
			case tc.err == "":
				if !ok || err != nil {
					t.Errorf("PushTip = %v, %v; want true, nil", ok, err)
				}
			case ok || err == nil || !strings.Contains(err.Error(), tc.err) || errors.As(err, &he):
				t.Errorf("PushTip = %v, %v; want false and an error naming %q", ok, err, tc.err)
			}
			if tc.name == "a head no health command passed on" && err != nil && err.Error() != "head "+head+" not verified" {
				t.Errorf("PushTip's error = %q, want %q", err, "head "+head+" not verified")
			}
			pushes := f.pushes()
			if len(pushes) != tc.pushes {
				t.Errorf("the hub saw %d pushes, want %d", len(pushes), tc.pushes)
			}
			if len(pushes) == 1 && pushes[0].Body != "" {
				t.Errorf("the push was sent with the body %q, want none, so never with force", pushes[0].Body)
			}
			if tc.ok && f.hub.OriginHead("demo") != head {
				t.Errorf("origin holds %s, want the pushed head %s", f.hub.OriginHead("demo"), head)
			}
			if sets := f.ws.setStates(); len(sets) != 0 {
				t.Errorf("the workspace's state was set to %v, want it unchanged", sets)
			}
			if after := f.workspaceEntries(t); after != before {
				t.Errorf("the workspace's thread holds %d entries, want its %d", after, before)
			}
			if got := f.decisions(t); len(got) != 0 {
				t.Errorf("origin decisions = %+v, want none", got)
			}
			if got := f.timers.pending(); len(got) != 0 {
				t.Errorf("timers pending = %v, want no try again", got)
			}
			if got := f.failedPushes(t); got != 0 {
				t.Errorf("the store counts %d failed pushes, want 0", got)
			}
			if got := f.health.verified(); len(got) != 0 {
				t.Errorf("the health command was run on %q, want it run by no push", got)
			}
		})
	}
}

// workspaceEntries is how many entries the thread of demo holds.
func (f *fixture) workspaceEntries(t *testing.T) int {
	t.Helper()
	all, err := f.inbox.Entries(context.Background(), f.workspaceThread(t).ID)
	if err != nil {
		t.Fatal(err)
	}
	return len(all)
}
