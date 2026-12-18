package health_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// lines is n lines of output, "line 1" to "line <n>".
func lines(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("line %d", i+1)
	}
	return out
}

func TestVerifyStep_MovesAHealthyLandingToPublishing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it, landed := f.verifyingItem(t)

	if err := f.svc.VerifyStep(context.Background(), it); err != nil {
		t.Fatalf("VerifyStep: %v", err)
	}
	if got, want := f.ws.health(), []healthCall{{"demo", landed, health.TailLines}}; !reflect.DeepEqual(got, want) {
		t.Errorf("RunHealth was called %+v, want once with demo, the landed commit and 200", got)
	}
	if got := f.get(t, it.Number).State; got != item.StatePublishing {
		t.Errorf("the item is %s, want publishing", got)
	}
	if got, want := f.entries(t, it.Number, "health"), []string{"health command passed on " + landed}; !reflect.DeepEqual(got, want) {
		t.Errorf("the thread holds the health entries %q, want %q", got, want)
	}
	if got := f.ws.state("demo"); got != workspace.Green || len(f.ws.setStates()) != 0 {
		t.Errorf("demo is %s after the states %v were set, want it green with none set", got, f.ws.setStates())
	}
	if inc, ok := f.incident(t); ok {
		t.Errorf("demo has the incident %+v, want none", inc)
	}
	if got := f.notifier.told(); len(got) != 0 {
		t.Errorf("the notifier was told %+v, want nothing", got)
	}
	if got := f.others.called(); len(got) != 0 {
		t.Errorf("the plan, implementation and landing services were asked %v, want nothing", got)
	}
	if !f.verified(t, landed) {
		t.Errorf("the landed commit %s is not named verified, want it named", landed)
	}
}

func TestVerifyStep_PassesOnceWhenTheMoveToPublishingIsAskedAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	it, landed := f.verifyingItem(t)
	resume := storetest.StopAt(t, f.store, "UPDATE OF state ON items", "NEW.state = 'publishing'")
	if err := f.svc.VerifyStep(ctx, it); err == nil {
		t.Fatal("VerifyStep = nil with a move to publishing the store refused, want its error")
	}
	resume()

	if err := f.svc.VerifyStep(ctx, f.get(t, it.Number)); err != nil {
		t.Fatalf("VerifyStep called again: %v", err)
	}

	if got := f.get(t, it.Number).State; got != item.StatePublishing {
		t.Errorf("the item is %s, want publishing", got)
	}
	if got, want := f.entries(t, it.Number, "health"), []string{"health command passed on " + landed}; !reflect.DeepEqual(got, want) {
		t.Errorf("the thread holds the health entries %q, want %q", got, want)
	}
	if got, want := f.ws.health(), []healthCall{{"demo", landed, health.TailLines}}; !reflect.DeepEqual(got, want) {
		t.Errorf("RunHealth was called %+v, want once on the landed commit", got)
	}
}

func TestVerifyStep_TurnsTheWorkspaceRedWhenTheHealthCommandFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		result command.Result
		// want is the entry's text with %s for the commit.
		want string
	}{
		{name: "an exit code other than 0", result: command.Result{ExitCode: 3, Tail: lines(250)}, want: "health command exited 3 on %s"},
		{name: "the timeout", result: command.Result{ExitCode: 137, TimedOut: true, Tail: lines(4)}, want: "health command timed out on %s"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, landed := f.verifyingItem(t)
			f.ws.answer(tc.result, nil)

			for range 2 {
				if err := f.svc.VerifyStep(context.Background(), it); err != nil {
					t.Fatalf("VerifyStep: %v", err)
				}
			}
			if got := f.ws.state("demo"); got != workspace.Red {
				t.Errorf("demo is %s, want red", got)
			}
			if got := f.get(t, it.Number).State; got != item.StateVerifying {
				t.Errorf("the item is %s, want it to stay verifying", got)
			}
			inc, ok := f.incident(t)
			kept := tc.result.Tail[max(0, len(tc.result.Tail)-health.TailLines):]
			if !ok || inc.Phase != health.PhaseRepairing || inc.Item != it.Number || inc.Commit != landed || !reflect.DeepEqual(inc.Output, kept) {
				t.Errorf("demo has the incident %+v (%v), want one in repairing of item %d on %s with the last %d lines", inc, ok, it.Number, landed, len(kept))
			}
			want := fmt.Sprintf(tc.want, landed)
			if got := f.entries(t, it.Number, "health_failed"); !reflect.DeepEqual(got, []string{want}) {
				t.Errorf("the thread holds the health_failed entries %q, want the one %q", got, want)
			}
			wantEvent := notify.Event{Event: health.EventWorkspaceRed, Time: now, Workspace: "demo", Item: it.Number, Thread: threadPath(it.Thread)}
			if got := f.notifier.told(); !reflect.DeepEqual(got, []notify.Event{wantEvent}) {
				t.Errorf("the notifier was told %+v, want the one %+v", got, wantEvent)
			}
			if f.verified(t, landed) {
				t.Errorf("the landed commit %s is named verified, want it not named", landed)
			}
		})
	}
}

func TestVerifyStep_DecidesNothingWhenTheHealthCommandCannotRun(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// setup gives the fixture an item in verifying whose health
		// command cannot be run, and returns it with what removes the
		// cause.
		setup func(t *testing.T, f *fixture) (item.Item, func())
		// cause is what the step's error names.
		cause string
	}{
		{name: "the change service holds no record of the change", cause: "the item has no fork",
			setup: func(t *testing.T, f *fixture) (item.Item, func()) {
				it, _ := f.verifyingItem(t)
				rec := f.changes.drop(it.Number)
				return it, func() { f.changes.set(rec) }
			}},
		{name: "the hub does not answer the change's read", cause: "upstream_error",
			setup: func(t *testing.T, f *fixture) (item.Item, func()) {
				it, _ := f.verifyingItem(t)
				f.hub.SetError(hubtest.RouteChange, &hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "upstream_error", Message: "no answer"})
				return it, func() { f.hub.SetError(hubtest.RouteChange, nil) }
			}},
		{name: "the change is not landed", cause: "not landed",
			setup: func(t *testing.T, f *fixture) (item.Item, func()) {
				it, number := f.openItem(t)
				return it, func() { f.hub.LandOnDefault(t, "demo", number) }
			}},
		{name: "the clone fails", cause: "cannot clone demo",
			setup: func(t *testing.T, f *fixture) (item.Item, func()) {
				it, _ := f.verifyingItem(t)
				f.ws.answer(command.Result{}, errors.New("cannot clone demo: git fetch exited 128"))
				return it, func() { f.ws.answer(command.Result{}, nil) }
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, remove := tc.setup(t, f)

			err := f.svc.VerifyStep(context.Background(), it)
			if err == nil || !strings.Contains(err.Error(), tc.cause) {
				t.Errorf("VerifyStep = %v, want an error that names %q", err, tc.cause)
			}
			if got := f.ws.setStates(); len(got) != 0 {
				t.Errorf("the states %v were set, want none", got)
			}
			if got := f.get(t, it.Number).State; got != item.StateVerifying {
				t.Errorf("the item is %s, want it to stay verifying", got)
			}
			for _, kind := range []string{"health", "health_failed"} {
				if got := f.entries(t, it.Number, kind); len(got) != 0 {
					t.Errorf("the thread holds the %s entries %q, want none", kind, got)
				}
			}
			if inc, ok := f.incident(t); ok {
				t.Errorf("demo has the incident %+v, want none", inc)
			}
			if got := f.notifier.told(); len(got) != 0 {
				t.Errorf("the notifier was told %+v, want nothing", got)
			}

			remove()
			if err := f.svc.VerifyStep(context.Background(), it); err != nil {
				t.Fatalf("VerifyStep once the cause is removed: %v", err)
			}
			if got := f.get(t, it.Number).State; got != item.StatePublishing {
				t.Errorf("the item is %s once the cause is removed, want publishing", got)
			}
		})
	}
}

func TestVerifyStep_WaitsWhileTheWorkspaceIsRedAndThenRunsOnTheHead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	first, _ := f.verifyingItem(t)
	second, landed := f.verifyingItem(t)
	head := f.repo.AddCommit(t, map[string]string{"later.txt": "later\n"}, "Later")
	f.ws.answer(command.Result{ExitCode: 1, Tail: []string{"broken"}}, nil)
	if err := f.svc.VerifyStep(ctx, first); err != nil {
		t.Fatalf("VerifyStep of the item that breaks demo: %v", err)
	}
	if inc, ok := f.incident(t); !ok || inc.Item != first.Number {
		t.Fatalf("demo has the incident %+v (%v), want one of item %d", inc, ok, first.Number)
	}
	ran := len(f.ws.health())

	f.ws.answer(command.Result{ExitCode: 0}, nil)
	for range 3 {
		if err := f.svc.VerifyStep(ctx, second); err != nil {
			t.Fatalf("VerifyStep while demo is red: %v", err)
		}
	}
	if got := f.ws.health()[ran:]; len(got) != 0 {
		t.Errorf("RunHealth was called %+v while demo is red, want no call", got)
	}
	if got := f.get(t, second.Number).State; got != item.StateVerifying {
		t.Errorf("the item is %s while demo is red, want verifying", got)
	}

	if err := f.svc.CloseIncident(ctx, "demo"); err != nil {
		t.Fatalf("CloseIncident: %v", err)
	}
	f.ws.set("demo", workspace.Green)
	if err := f.svc.VerifyStep(ctx, second); err != nil {
		t.Fatalf("VerifyStep once demo is green: %v", err)
	}
	got := f.ws.health()[ran:]
	if want := []healthCall{{"demo", head, health.TailLines}}; !reflect.DeepEqual(got, want) {
		t.Errorf("RunHealth was called %+v once demo is green, want once on the head %s, not on the landed commit %s", got, head, landed)
	}
	if got := f.get(t, second.Number).State; got != item.StatePublishing {
		t.Errorf("the item is %s, want publishing", got)
	}
	if want := []string{"health command passed on " + head}; !reflect.DeepEqual(f.entries(t, second.Number, "health"), want) {
		t.Errorf("the thread holds the health entries %q, want %q", f.entries(t, second.Number, "health"), want)
	}
	if !f.verified(t, head) || f.verified(t, landed) {
		t.Errorf("the head %s is named verified %v and the landed commit %s %v, want only the head named",
			head, f.verified(t, head), landed, f.verified(t, landed))
	}
}
