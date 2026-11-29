package publish_test

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/publish"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// held is what holds demo with an origin decision: it returns the item
// whose push was refused, the zero item for a sync's result, and the
// decision.
type held func(t *testing.T, f *fixture) (item.Item, inbox.Decision)

// The ways to an origin decision of the tests of the answer retry.
var (
	// pushRefused: origin refuses the push of an item in publishing, with
	// the decision on the item's thread.
	pushRefused held = func(t *testing.T, f *fixture) (item.Item, inbox.Decision) {
		it, _, _ := f.publishingItem(t)
		f.hub.ScriptPush("demo", hubtest.PushAnswer{Error: &hubtest.ErrorAnswer{
			Status: http.StatusUnprocessableEntity, Name: "origin_rejected", Message: "protected branch hook declined"}})
		f.step(t, it.Number)
		open, err := f.inbox.OpenDecisions(context.Background(), it.Number)
		if err != nil || len(open) != 1 || open[0].Kind != publish.KindOrigin {
			t.Fatalf("item %d has the open decisions %+v (%v), want one origin", it.Number, open, err)
		}
		return f.get(t, it.Number), open[0]
	}
	// originDiverged: a sync finds origin and the hub diverged, with the
	// decision on the workspace's thread.
	originDiverged held = func(t *testing.T, f *fixture) (item.Item, inbox.Decision) {
		r := land.SyncResult{Workspace: "demo", Branch: "main", Result: "diverged", LocalSHA: tipA, OriginSHA: tipB}
		if err := f.svc.HandleSync(context.Background(), r); err == nil {
			t.Fatal("HandleSync of a diverged origin = nil, want an error")
		}
		d := f.workspaceDecisions(t)
		if len(d) != 1 || d[0].Kind != publish.KindOrigin {
			t.Fatalf("the workspace's thread holds the decisions %+v, want one origin", d)
		}
		return item.Item{}, d[0]
	}
)

// answeredOrigin holds demo the way hold says and answers the origin
// decision retry; it returns the item and the answered decision.
func (f *fixture) answeredOrigin(t *testing.T, hold held) (item.Item, inbox.Decision) {
	t.Helper()
	it, d := hold(t, f)
	if st := f.ws.state("demo"); st != workspace.Held {
		t.Fatalf("demo is %s, want held", st)
	}
	d, err := f.inbox.Answer(context.Background(), d.ID, inbox.Answer{Option: publish.OptionRetry})
	if err != nil {
		t.Fatalf("answering the origin decision: %v", err)
	}
	return it, d
}

// syncReports makes every later sync of demo report its default branch
// with result.
func (f *fixture) syncReports(result string) {
	local, origin := tipA, tipA
	if result == "diverged" {
		origin = tipB
	}
	f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) {
		w.Branches = []hubtest.SyncBranch{{Name: "main", Result: result, LocalSHA: local, OriginSHA: origin}}
	})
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

func TestRetry_PublishesOnceOriginIsInOrder(t *testing.T) {
	t.Parallel()
	for _, h := range []struct {
		name string
		hold held
	}{
		{"a refused push, on the item's thread", pushRefused},
		{"a diverged origin, on the workspace's thread", originDiverged},
	} {
		for _, result := range []string{"up_to_date", "ahead", "fast_forward"} {
			t.Run(h.name+"/"+result, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				f := newFixture(t)
				it, d := f.answeredOrigin(t, h.hold)
				f.syncReports(result)
				mark := len(f.origin())

				if err := f.svc.Retry(ctx, d); err != nil {
					t.Fatalf("Retry = %v, want nil", err)
				}

				if got := f.origin()[mark:]; !slices.Equal(got, []string{"sync", "push"}) {
					t.Errorf("the hub saw %v, want a sync and then a push", got)
				}
				if st := f.ws.state("demo"); st != workspace.Green {
					t.Errorf("demo is %s, want green", st)
				}
				if f.sched.Woken() == 0 {
					t.Error("the scheduler was not woken")
				}
				if v := f.health.verified(); (result == "fast_forward") != slices.Contains(v, "demo "+tipA) {
					t.Errorf("the tips verified are %v, want the tip %s verified only for a fast_forward", v, tipA)
				}
				lines := f.threadTexts(t, d.Thread)
				if n := len(lines); n < 2 || !strings.HasPrefix(lines[n-2], "push push of main to origin: ") ||
					lines[n-1] != "workspace_green workspace demo is green again" {
					t.Errorf("the decision's thread holds %q, want it to end with the push and workspace_green entries", lines)
				}
				if p, s := f.failedPushes(t), f.failedSyncs(t); p != 0 || s != 0 {
					t.Errorf("the store counts %d failed pushes and %d failed syncs, want none", p, s)
				}
				if d := f.decisions(t); len(d) != 0 {
					t.Errorf("the inbox holds the open origin decisions %+v, want none", d)
				}
				if it.Number == 0 {
					return
				}
				f.step(t, it.Number)
				if st := f.get(t, it.Number).State; st != item.StateDone {
					t.Errorf("after its next step the item is %s, want done", st)
				}
				if got := f.texts(t, it.Number, "push"); len(got) == 0 || got[len(got)-1] != "push push of main to origin: up_to_date" {
					t.Errorf("the item's push entries are %q, want the last up_to_date", got)
				}
			})
		}
	}
}

func TestRetry_LeavesThePushToTheStepWhileTheWorkspaceCannotPublish(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// hold makes the condition hold in the held workspace and returns
		// what ends it.
		hold func(t *testing.T, f *fixture) func()
		// state is the workspace's state after the answer.
		state workspace.State
	}{
		{"an item of the workspace is verifying", func(t *testing.T, f *fixture) func() {
			other := f.walkedItem(t, item.StateVerifying)
			return func() {
				if _, err := f.items.Transition(context.Background(), other.Number, item.StatePublishing, ""); err != nil {
					t.Fatal(err)
				}
			}
		}, workspace.Green},
		{"the workspace is red", func(t *testing.T, f *fixture) func() {
			f.ws.set("demo", workspace.Red)
			return func() { f.ws.set("demo", workspace.Green) }
		}, workspace.Red},
		{"an item of the workspace is landing and moved the head to a commit no health command passed on", func(t *testing.T, f *fixture) func() {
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
		}, workspace.Green},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			it, d := f.answeredOrigin(t, pushRefused)
			f.syncReports("ahead")
			end := tc.hold(t, f)
			mark, before := len(f.origin()), len(f.threadTexts(t, d.Thread))

			if err := f.svc.Retry(ctx, d); err != nil {
				t.Fatalf("Retry = %v, want nil", err)
			}

			if got := f.origin()[mark:]; !slices.Equal(got, []string{"sync"}) {
				t.Errorf("the hub saw %v, want a sync and no push", got)
			}
			if st := f.ws.state("demo"); st != tc.state {
				t.Errorf("demo is %s, want %s", st, tc.state)
			}
			var want []string
			if tc.state == workspace.Green {
				want = []string{"workspace_green workspace demo is green again"}
			}
			if added := f.threadTexts(t, d.Thread)[before:]; !slices.Equal(added, want) {
				t.Errorf("the answer added the entries %q to the decision's thread, want %q", added, want)
			}
			if open := f.decisions(t); len(open) != 0 {
				t.Errorf("the inbox holds the open origin decisions %+v, want none", open)
			}
			if f.sched.Woken() == 0 {
				t.Error("the scheduler was not woken")
			}
			if p, s := f.failedPushes(t), f.failedSyncs(t); p != 0 || s != 0 {
				t.Errorf("the store counts %d failed pushes and %d failed syncs, want none", p, s)
			}
			if err := f.svc.Retry(ctx, d); err != nil || len(f.origin()) != mark+1 {
				t.Errorf("Retry called again = %v after the hub saw %v, want nil and nothing more", err, f.origin()[mark:])
			}

			end()
			f.step(t, it.Number)
			if got := f.origin()[mark:]; !slices.Equal(got, []string{"sync", "push"}) {
				t.Errorf("once the condition ended the hub saw %v, want the step's push", got)
			}
			if st := f.get(t, it.Number).State; st != item.StateDone {
				t.Errorf("after its next step the item is %s, want done", st)
			}
		})
	}
}

func TestRetry_AsksAgainWhenOriginIsStillNotInOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// script makes the sync or the push that follows fail.
		script   func(f *fixture)
		requests []string
		question string
		evidence []inbox.Evidence
	}{
		{
			name: "a sync that fails",
			script: func(f *fixture) {
				f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) {
					w.SyncError = &hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "upstream_error", Message: "origin answered 500"}
				})
			},
			requests: []string{"sync"},
			question: "The sync of demo from origin failed: upstream_error: origin answered 500; retry?",
			evidence: []inbox.Evidence{{Label: "reason", Text: "upstream_error: origin answered 500"}},
		},
		{
			name:     "a diverged origin",
			script:   func(f *fixture) { f.syncReports("diverged") },
			requests: []string{"sync"},
			question: "Origin and the hub have diverged on main of demo; retry when they are reconciled?",
			evidence: []inbox.Evidence{{Label: "hub head", Text: tipA}, {Label: "origin head", Text: tipB}},
		},
		{
			name: "a push origin refuses",
			script: func(f *fixture) {
				f.syncReports("up_to_date")
				f.hub.ScriptPush("demo", hubtest.PushAnswer{Error: &hubtest.ErrorAnswer{
					Status: http.StatusUnprocessableEntity, Name: "origin_rejected", Message: "still protected"}})
			},
			requests: []string{"sync", "push"},
			question: "Origin refused the push of main of demo: still protected; retry?",
			evidence: []inbox.Evidence{{Label: "reason", Text: "origin_rejected: still protected"}},
		},
		{
			name: "a push origin does not answer in time",
			script: func(f *fixture) {
				f.syncReports("ahead")
				f.hub.ScriptPush("demo", hubtest.PushAnswer{Error: &hubtest.ErrorAnswer{
					Status: http.StatusGatewayTimeout, Name: "origin_timeout", Message: "origin did not answer"}})
			},
			requests: []string{"sync", "push"},
			question: "Origin refused the push of main of demo: origin did not answer; retry?",
			evidence: []inbox.Evidence{{Label: "reason", Text: "origin_timeout: origin did not answer"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			it, d := f.answeredOrigin(t, pushRefused)
			tc.script(f)
			mark, told := len(f.origin()), len(f.notifier.told())

			if err := f.svc.Retry(ctx, d); err != nil {
				t.Fatalf("Retry = %v, want nil", err)
			}

			if got := f.origin()[mark:]; !slices.Equal(got, tc.requests) {
				t.Errorf("the hub saw %v, want %v", got, tc.requests)
			}
			if st := f.ws.state("demo"); st != workspace.Held {
				t.Errorf("demo is %s, want held", st)
			}
			open := f.decisions(t)
			if len(open) != 1 || open[0].ID <= d.ID || open[0].Thread != d.Thread {
				t.Fatalf("the inbox holds the open origin decisions %+v, want one opened after %d on its thread", open, d.ID)
			}
			if open[0].Question != tc.question || !reflect.DeepEqual(open[0].Evidence, tc.evidence) {
				t.Errorf("the new decision asks %q with %+v, want %q with %+v", open[0].Question, open[0].Evidence, tc.question, tc.evidence)
			}
			if got := f.notifier.told()[told:]; len(got) != 0 {
				t.Errorf("the notifier was told %+v, want nothing", got)
			}
			if p := f.timers.pending(); len(p) != 0 {
				t.Errorf("tries are pending after %v, want none", p)
			}
			if p, s := f.failedPushes(t), f.failedSyncs(t); p != 0 || s != 0 {
				t.Errorf("the store counts %d failed pushes and %d failed syncs, want none", p, s)
			}
			if st := f.get(t, it.Number).State; st != item.StatePublishing {
				t.Errorf("the item is %s, want publishing", st)
			}
		})
	}
}

func TestRetry_CarriesOutTheAnswerOfAPausedItemAtItsResume(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		hold held
		// pause pauses the item it, or every item of demo.
		pause func(f *fixture, it item.Item)
		// later is whether the answer waits for the item's resume.
		later bool
	}{
		{"a decision of a paused item", pushRefused, func(f *fixture, it item.Item) { f.sched.Pause(it.Number) }, true},
		{"a decision on the workspace's thread, while its items are paused", originDiverged,
			func(f *fixture, _ item.Item) { f.sched.PauseWorkspace("demo", func(int64) string { return "demo" }) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			it, d := f.answeredOrigin(t, tc.hold)
			f.syncReports("ahead")
			tc.pause(f, it)
			mark := len(f.origin())

			if err := f.svc.Retry(ctx, d); err != nil {
				t.Fatalf("Retry = %v, want nil", err)
			}
			want := []string{"sync", "push"}
			if tc.later {
				want = nil
			}
			if got := f.origin()[mark:]; !slices.Equal(got, want) {
				t.Errorf("while the items are paused the hub saw %v, want %v", got, want)
			}
			if !tc.later {
				return
			}

			for range 2 {
				if err := f.sched.Resume(ctx, f.get(t, it.Number)); err != nil {
					t.Fatalf("the functions of the resume: %v", err)
				}
			}
			if got := f.origin()[mark:]; !slices.Equal(got, []string{"sync", "push"}) {
				t.Errorf("after two resumes the hub saw %v, want one sync and one push", got)
			}
			if st := f.ws.state("demo"); st != workspace.Green {
				t.Errorf("demo is %s after the resume, want green", st)
			}
		})
	}
}

func TestRetry_ChangesNothingWhenCalledAgainForAnAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		script func(f *fixture)
		state  workspace.State
	}{
		{"an origin in order", func(f *fixture) { f.syncReports("ahead") }, workspace.Green},
		{"a push origin refuses again", func(f *fixture) {
			f.hub.ScriptPush("demo", hubtest.PushAnswer{Error: &hubtest.ErrorAnswer{
				Status: http.StatusUnprocessableEntity, Name: "origin_rejected", Message: "still protected"}})
		}, workspace.Held},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			_, d := f.answeredOrigin(t, pushRefused)
			tc.script(f)

			if err := f.svc.Retry(ctx, d); err != nil {
				t.Fatalf("Retry = %v, want nil", err)
			}
			if st, open := f.ws.state("demo"), f.decisions(t); st != tc.state || (st == workspace.Held) != (len(open) == 1) {
				t.Fatalf("after the first call demo is %s with the open origin decisions %+v, want %s", st, open, tc.state)
			}
			requests, entries, open, told := len(f.hub.Requests()), f.threadTexts(t, d.Thread), f.decisions(t), f.notifier.told()

			if err := f.svc.Retry(ctx, d); err != nil {
				t.Fatalf("Retry called again = %v, want nil", err)
			}

			if got := f.hub.Requests()[requests:]; len(got) != 0 {
				t.Errorf("a second call sent the hub %+v, want nothing", got)
			}
			if got := f.threadTexts(t, d.Thread); !slices.Equal(got, entries) {
				t.Errorf("after a second call the thread holds %q, want %q", got, entries)
			}
			if got := f.decisions(t); !reflect.DeepEqual(got, open) {
				t.Errorf("after a second call the open origin decisions are %+v, want %+v", got, open)
			}
			if got := f.notifier.told(); !reflect.DeepEqual(got, told) {
				t.Errorf("after a second call the notifier was told %+v, want %+v", got, told)
			}
		})
	}
}
