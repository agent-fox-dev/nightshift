package publish_test

import (
	"context"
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
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/publish"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// The heads of the default branch the syncs of these tests report.
const (
	tipA = "1111111111111111111111111111111111111111"
	tipB = "2222222222222222222222222222222222222222"
)

func TestHandleSync_LetsTheCallerGoOnWhenOriginBroughtNothingIn(t *testing.T) {
	t.Parallel()
	for _, result := range []string{"up_to_date", "ahead", "created"} {
		t.Run(result, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)

			err := f.svc.HandleSync(context.Background(), land.SyncResult{Workspace: "demo", Branch: "main", Result: result,
				LocalSHA: tipA, OriginSHA: tipA})

			if err != nil {
				t.Errorf("HandleSync = %v, want nil", err)
			}
			if sets := f.ws.setStates(); len(sets) != 0 {
				t.Errorf("the workspace's state was set to %v, want it unchanged", sets)
			}
			if v := f.health.verified(); len(v) != 0 {
				t.Errorf("the health service was asked to verify %v, want nothing", v)
			}
			if e, err := f.inbox.Entries(context.Background(), f.workspaceThread(t).ID); err != nil || len(e) != 0 {
				t.Errorf("the workspace's thread holds %+v, %v; want no entry", e, err)
			}
			if d := f.workspaceDecisions(t); len(d) != 0 {
				t.Errorf("the workspace's thread holds the decisions %+v, want none", d)
			}
			var rows int
			if err := f.store.DB().QueryRow(`SELECT count(*) FROM publish_workspaces`).Scan(&rows); err != nil || rows != 0 {
				t.Errorf("the store keeps %d rows of publishing, %v; want none", rows, err)
			}
			if p := f.timers.pending(); len(p) != 0 {
				t.Errorf("tries of the sync are pending after %v, want none", p)
			}
		})
	}
}

func TestHandleSync_RunsTheHealthCommandOnAFastForwardedTipBeforeGoingOn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newHealthFixture(t)
	started, release := f.ws.hang()
	done := make(chan error, 1)
	go func() {
		done <- f.svc.HandleSync(ctx, land.SyncResult{Workspace: "demo", Branch: "main", Result: "fast_forward", LocalSHA: tipA, OriginSHA: tipA})
	}()

	select {
	case <-started:
	case err := <-done:
		t.Fatalf("HandleSync returned %v before the health command ran", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the health command did not start")
	}
	if pending, err := f.tips.TipPending(ctx, "demo"); err != nil || !pending {
		t.Errorf("TipPending while the command runs = %v, %v; want true", pending, err)
	}
	select {
	case err := <-done:
		t.Fatalf("HandleSync returned %v while the health command runs", err)
	default:
	}
	release <- command.Result{ExitCode: 0}
	if err := <-done; err != nil {
		t.Errorf("HandleSync = %v, want nil", err)
	}

	if got, want := f.ws.health(), []healthCall{{"demo", tipA, 200}}; !reflect.DeepEqual(got, want) {
		t.Errorf("RunHealth was called with %+v, want %+v", got, want)
	}
	if pending, err := f.tips.TipPending(ctx, "demo"); err != nil || pending {
		t.Errorf("TipPending after the pass = %v, %v; want false", pending, err)
	}
	if ok, err := f.tips.Verified(ctx, "demo", tipA); err != nil || !ok {
		t.Errorf("Verified(%s) after the pass = %v, %v; want true", tipA, ok, err)
	}
	entries, err := f.inbox.Entries(ctx, f.workspaceThread(t).ID)
	if err != nil || !slices.ContainsFunc(entries, func(e inbox.Entry) bool {
		return e.Kind == "health" && e.Text == "health command passed on "+tipA
	}) {
		t.Errorf("the workspace's thread holds %+v, %v; want the health entry of %s", entries, err, tipA)
	}
	if sets := f.ws.setStates(); len(sets) != 0 {
		t.Errorf("the workspace's state was set to %v, want it left green", sets)
	}
}

func TestHandleSync_RunsAPendingTipAgainAfterARestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// again runs the pending tip's health command again.
		again func(t *testing.T, f *fixture) error
	}{
		{"at the start", func(t *testing.T, f *fixture) error { return f.tips.Recover(context.Background()) }},
		{"at the next sync before a landing", func(t *testing.T, f *fixture) error {
			return f.svc.HandleSync(context.Background(), land.SyncResult{Workspace: "demo", Branch: "main", Result: "up_to_date",
				LocalSHA: tipA, OriginSHA: tipA})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newHealthFixture(t)
			started, _ := f.ws.hang()
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- f.svc.HandleSync(ctx, land.SyncResult{Workspace: "demo", Branch: "main", Result: "fast_forward", LocalSHA: tipA, OriginSHA: tipA})
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("HandleSync returned %v before the health command ran", err)
			case <-time.After(10 * time.Second):
				t.Fatal("the health command did not start")
			}
			cancel()
			if err := <-done; err == nil {
				t.Error("HandleSync = nil for a stop while the health command runs, want an error")
			}

			f.restart(t)
			if pending, err := f.tips.TipPending(context.Background(), "demo"); err != nil || !pending {
				t.Fatalf("TipPending after the restart = %v, %v; want true", pending, err)
			}
			f.ws.answer(command.Result{ExitCode: 0})
			if err := tc.again(t, f); err != nil {
				t.Fatalf("running the tip again: %v", err)
			}

			if got, want := f.ws.health(), []healthCall{{"demo", tipA, 200}, {"demo", tipA, 200}}; !reflect.DeepEqual(got, want) {
				t.Errorf("RunHealth was called with %+v, want %+v", got, want)
			}
			if pending, err := f.tips.TipPending(context.Background(), "demo"); err != nil || pending {
				t.Errorf("TipPending after the run = %v, %v; want false", pending, err)
			}
		})
	}
}

func TestHandleSync_TurnsTheWorkspaceRedWhenAFastForwardedTipIsUnhealthy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		res  command.Result
	}{
		{"an exit code other than 0", command.Result{ExitCode: 1, Tail: []string{"FAIL TestGreet"}}},
		{"the timeout", command.Result{TimedOut: true, Tail: []string{"still running"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newHealthFixture(t)
			f.walkedItem(t, item.StateLanding)
			before, err := f.items.List(ctx, item.Filter{Workspace: "demo"})
			if err != nil {
				t.Fatal(err)
			}
			f.ws.answer(tc.res)

			err = f.svc.HandleSync(ctx, land.SyncResult{Workspace: "demo", Branch: "main", Result: "fast_forward", LocalSHA: tipB, OriginSHA: tipB})

			if err == nil {
				t.Error("HandleSync = nil, want an error")
			}
			if got := f.ws.state("demo"); got != workspace.Red {
				t.Errorf("demo is %s, want %s", got, workspace.Red)
			}
			d := f.workspaceDecisions(t)
			if len(d) != 1 || d[0].Kind != health.KindMainRed || d[0].Item != 0 ||
				!reflect.DeepEqual(optionKeys(d[0].Options), []string{health.OptionResume}) {
				t.Fatalf("the workspace's thread holds the decisions %+v, want one main_red without an item with the option resume", d)
			}
			if ev := evidence(d[0], "commits tried"); !strings.Contains(ev, tipB) {
				t.Errorf("the evidence commits tried is %q, want it to name %s", ev, tipB)
			}
			if ev := evidence(d[0], "health command output"); ev != tc.res.Tail[0] {
				t.Errorf("the evidence health command output is %q, want %q", ev, tc.res.Tail[0])
			}
			told := []notify.Event{{Event: "workspace_red", Time: t0, Workspace: "demo", Thread: threadPath(f.workspaceThread(t).ID)}}
			if got := f.notifier.told(); !reflect.DeepEqual(got, told) {
				t.Errorf("the notifier was told %+v, want %+v", got, told)
			}
			inc, open, err := f.tips.Incident(ctx, "demo")
			if err != nil || !open || inc.Item != 0 || inc.Phase != health.PhaseMainRed || inc.Commit != tipB {
				t.Errorf("the incident of demo is %+v, %v, %v; want one in main_red without an item on %s", inc, open, err, tipB)
			}
			after, err := f.items.List(ctx, item.Filter{Workspace: "demo"})
			if err != nil || len(after) != len(before) {
				t.Errorf("demo holds the items %+v, %v; want the %d it held", after, err, len(before))
			}
			if r := f.hub.Sent("POST", "/revert"); len(r) != 0 {
				t.Errorf("the hub saw the revert requests %+v, want none", r)
			}
			if pending, err := f.tips.TipPending(ctx, "demo"); err != nil || pending {
				t.Errorf("TipPending = %v, %v; want false", pending, err)
			}
		})
	}
}

func TestHandleSync_HoldsTheWorkspaceWhenOriginHasDiverged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	diverged := land.SyncResult{Workspace: "demo", Branch: "main", Result: "diverged", LocalSHA: tipA, OriginSHA: tipB}

	err := f.svc.HandleSync(ctx, diverged)

	if err == nil {
		t.Error("HandleSync = nil, want an error")
	}
	if got := f.ws.state("demo"); got != workspace.Held {
		t.Errorf("demo is %s, want %s", got, workspace.Held)
	}
	d := f.workspaceDecisions(t)
	if len(d) != 1 {
		t.Fatalf("the workspace's thread holds the decisions %+v, want one", d)
	}
	want := inbox.Decision{Kind: publish.KindOrigin, Options: []inbox.Option{{Key: publish.OptionRetry, Does: "syncs from origin and pushes again"}},
		Recommended: publish.OptionRetry, Blocks: "workspace demo",
		Question: "Origin and the hub have diverged on main of demo; retry when they are reconciled?",
		Evidence: []inbox.Evidence{{Label: "hub head", Text: tipA}, {Label: "origin head", Text: tipB}}}
	if got := (inbox.Decision{Kind: d[0].Kind, Options: d[0].Options, Recommended: d[0].Recommended, Blocks: d[0].Blocks,
		Question: d[0].Question, Evidence: d[0].Evidence}); !reflect.DeepEqual(got, want) {
		t.Errorf("the decision is %+v,\nwant %+v", got, want)
	}
	if d[0].Item != 0 {
		t.Errorf("the decision is of item %d, want none", d[0].Item)
	}
	told := []notify.Event{{Event: "workspace_held", Time: t0, Workspace: "demo", Thread: threadPath(f.workspaceThread(t).ID)}}
	if got := f.notifier.told(); !reflect.DeepEqual(got, told) {
		t.Errorf("the notifier was told %+v, want %+v", got, told)
	}

	if err := f.svc.HandleSync(ctx, diverged); err == nil {
		t.Error("HandleSync = nil the second time, want an error")
	}
	if d := f.workspaceDecisions(t); len(d) != 1 {
		t.Errorf("after a second diverged sync the workspace's thread holds %d decisions, want 1", len(d))
	}
	if got := len(f.notifier.told()); got != 1 {
		t.Errorf("after a second diverged sync the notifier was told %d events, want 1", got)
	}
}

func TestHandleSync_TriesAFailedSyncAgainAMinuteApartAndThenHolds(t *testing.T) {
	t.Parallel()
	gone := &hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "upstream_error", Message: "origin gone"}
	failure := land.SyncResult{Workspace: "demo",
		Err: &hub.Error{Status: http.StatusBadGateway, ErrorType: "upstream_error", Message: "origin gone"}}

	t.Run("the sixth failure in a row holds the workspace", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		f := newFixture(t)
		f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) { w.SyncError = gone })

		if err := f.svc.HandleSync(ctx, failure); err == nil {
			t.Error("HandleSync = nil for a failed sync, want an error")
		}
		for range 3 {
			if err := f.svc.HandleSync(ctx, failure); err == nil {
				t.Error("HandleSync = nil for a failure handed over while a try is pending, want an error")
			}
		}
		if got := f.timers.pending(); !reflect.DeepEqual(got, []time.Duration{time.Minute}) {
			t.Fatalf("the tries pending are %v, want one in a minute", got)
		}
		if got := f.failedSyncs(t); got != 1 {
			t.Errorf("the store counts %d failed syncs, want 1", got)
		}
		for try := 1; try <= 5; try++ {
			f.clock.Set(t0.Add(time.Duration(try) * time.Minute))
			f.timers.fire(t)
			if got := len(f.syncs()); got != try {
				t.Fatalf("after try %d the hub saw %d syncs, want %d", try, got, try)
			}
			if try < 5 && f.ws.state("demo") != workspace.Green {
				t.Fatalf("after try %d demo is %s, want it green", try, f.ws.state("demo"))
			}
		}

		if p := f.timers.pending(); len(p) != 0 {
			t.Errorf("after the sixth failure tries are pending in %v, want none", p)
		}
		if got := f.ws.state("demo"); got != workspace.Held {
			t.Errorf("demo is %s, want %s", got, workspace.Held)
		}
		d := f.workspaceDecisions(t)
		if len(d) != 1 || d[0].Kind != publish.KindOrigin || !reflect.DeepEqual(optionKeys(d[0].Options), []string{publish.OptionRetry}) ||
			evidence(d[0], "reason") != "upstream_error: origin gone" {
			t.Errorf("the workspace's thread holds the decisions %+v, want one origin decision with the reason upstream_error: origin gone", d)
		}
		told := []notify.Event{{Event: "workspace_held", Time: t0.Add(5 * time.Minute), Workspace: "demo", Thread: threadPath(f.workspaceThread(t).ID)}}
		if got := f.notifier.told(); !reflect.DeepEqual(got, told) {
			t.Errorf("the notifier was told %+v, want %+v", got, told)
		}
		if got := f.failedSyncs(t); got != 0 {
			t.Errorf("the store counts %d failed syncs after the hold, want 0", got)
		}
	})

	t.Run("a try that succeeds ends the tries", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		f := newFixture(t)
		f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) { w.SyncError = gone })
		if err := f.svc.HandleSync(ctx, failure); err == nil {
			t.Error("HandleSync = nil for a failed sync, want an error")
		}
		f.clock.Set(t0.Add(time.Minute))
		f.timers.fire(t)
		f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) { w.SyncError = nil })
		f.clock.Set(t0.Add(2 * time.Minute))
		f.timers.fire(t)

		if got := len(f.syncs()); got != 2 {
			t.Errorf("the hub saw %d syncs, want 2", got)
		}
		if p := f.timers.pending(); len(p) != 0 {
			t.Errorf("after a sync that succeeded tries are pending in %v, want none", p)
		}
		if d := f.workspaceDecisions(t); len(d) != 0 {
			t.Errorf("the workspace's thread holds the decisions %+v, want none", d)
		}
		if got := f.ws.state("demo"); got != workspace.Green {
			t.Errorf("demo is %s, want %s", got, workspace.Green)
		}
		if got := f.failedSyncs(t); got != 0 {
			t.Errorf("the store counts %d failed syncs, want 0", got)
		}
	})

	t.Run("a try the store fails to count is written down and tried again", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		var logged strings.Builder
		f := newFixture(t, func(c *publish.Config) { c.Logger = &logged })
		f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) { w.SyncError = gone })
		if err := f.svc.HandleSync(ctx, failure); err == nil {
			t.Error("HandleSync = nil for a failed sync, want an error")
		}
		resume := storetest.StopAt(t, f.store, "UPDATE ON publish_workspaces", "NEW.sync_failures = 2")
		f.clock.Set(t0.Add(time.Minute))
		f.timers.fire(t)
		resume()

		if got := f.timers.pending(); !reflect.DeepEqual(got, []time.Duration{time.Minute}) {
			t.Fatalf("after a try whose count the store refused the tries pending are %v, want one in a minute", got)
		}
		if got := logged.String(); !strings.Contains(got, "demo") || !strings.Contains(got, "the daemon stopped here") {
			t.Errorf("the logger holds %q, want the try's error", got)
		}
		f.clock.Set(t0.Add(2 * time.Minute))
		f.timers.fire(t)
		if got := f.failedSyncs(t); got != 2 {
			t.Errorf("after the next try the store counts %d failed syncs, want 2", got)
		}
	})

	t.Run("a stop ends the tries and the next start resumes them", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		f := newFixture(t)
		f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) { w.SyncError = gone })
		if err := f.svc.HandleSync(ctx, failure); err == nil {
			t.Error("HandleSync = nil for a failed sync, want an error")
		}
		f.clock.Set(t0.Add(time.Minute))
		f.timers.fire(t)

		if err := f.svc.StopSyncs(ctx); err != nil {
			t.Fatalf("StopSyncs: %v", err)
		}
		if p := f.timers.pending(); len(p) != 0 {
			t.Errorf("after the stop tries are pending in %v, want none", p)
		}
		f.restart(t)
		f.clock.Set(t0.Add(time.Minute + 20*time.Second))
		if err := f.svc.ResumeSyncs(ctx); err != nil {
			t.Fatalf("ResumeSyncs: %v", err)
		}
		if got := f.timers.pending(); !reflect.DeepEqual(got, []time.Duration{40 * time.Second}) {
			t.Fatalf("after the start the tries pending are %v, want one at the stored time, in 40s", got)
		}
		if got := f.failedSyncs(t); got != 2 {
			t.Errorf("the store counts %d failed syncs, want 2", got)
		}
		f.clock.Set(t0.Add(2 * time.Minute))
		f.timers.fire(t)
		if got := len(f.syncs()); got != 2 {
			t.Errorf("the hub saw %d syncs, want 2", got)
		}
		if got := f.failedSyncs(t); got != 3 {
			t.Errorf("the store counts %d failed syncs, want 3", got)
		}
	})

	for _, tc := range []struct {
		name string
		res  land.SyncResult
		want string
	}{
		{"reset", land.SyncResult{Workspace: "demo", Branch: "main", Result: "reset", LocalSHA: tipA, OriginSHA: tipB}, "sync reported reset"},
		{"name_conflict", land.SyncResult{Workspace: "demo", Branch: "main", Result: "name_conflict"}, "sync reported name_conflict"},
		{"the default branch missing", land.SyncResult{Workspace: "demo", Branch: "main"}, "sync did not report main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)

			err := f.svc.HandleSync(context.Background(), tc.res)

			if err == nil || err.Error() != tc.want {
				t.Errorf("HandleSync = %v, want %q", err, tc.want)
			}
			if got := f.timers.pending(); !reflect.DeepEqual(got, []time.Duration{time.Minute}) {
				t.Errorf("the tries pending are %v, want one in a minute", got)
			}
			if got := f.failedSyncs(t); got != 1 {
				t.Errorf("the store counts %d failed syncs, want 1", got)
			}
		})
	}
}

// optionKeys is the key of each of the options, in order.
func optionKeys(options []inbox.Option) []string {
	var out []string
	for _, o := range options {
		out = append(out, o.Key)
	}
	return out
}

// evidence is the text of the decision's evidence labelled label.
func evidence(d inbox.Decision, label string) string {
	for _, e := range d.Evidence {
		if e.Label == label {
			return e.Text
		}
	}
	return ""
}
