package land_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

func TestConditions_NameTheFirstThatDoesNotHold(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// set makes the condition not hold for the item n.
		set  func(t *testing.T, f *fixture, n int64)
		want land.Condition
		// quiet is whether the evaluation asks the hub nothing.
		quiet bool
	}{
		{name: "nothing wrong", set: func(*testing.T, *fixture, int64) {}},
		{name: "item paused", set: func(_ *testing.T, f *fixture, n int64) { f.sessions.Pause(n) }, want: land.CondPaused, quiet: true},
		{name: "workspace paused", set: func(t *testing.T, f *fixture, _ int64) {
			elsewhere := f.landingItem(t, "other").Number
			f.sessions.PauseWorkspace("demo", f.workspaceOf)
			if got := f.conditions(t, elsewhere); got != "" {
				t.Errorf("Conditions of an item of other = %q, want none", got)
			}
		}, want: land.CondPaused, quiet: true},
		{name: "paused and workspace red", set: func(t *testing.T, f *fixture, n int64) {
			f.sessions.Pause(n)
			f.setState(t, "demo", workspace.Red)
		}, want: land.CondPaused, quiet: true},
		{name: "workspace red", set: func(t *testing.T, f *fixture, _ int64) { f.setState(t, "demo", workspace.Red) },
			want: land.CondWorkspaceRed, quiet: true},
		{name: "workspace held", set: func(t *testing.T, f *fixture, _ int64) { f.setState(t, "demo", workspace.Held) },
			want: land.CondWorkspaceHeld, quiet: true},
		{name: "policy with an empty default", set: func(_ *testing.T, f *fixture, _ int64) { f.hub.SetPolicy("demo", hubtest.Policy{}) },
			want: land.CondWorkspaceHeld},
		{name: "sync answering diverged", set: func(_ *testing.T, f *fixture, _ int64) {
			f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) {
				w.Branches = []hubtest.SyncBranch{{Name: "main", Result: "diverged"}}
			})
		}, want: land.CondOriginSync},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			r.set(t, f, n)
			before := f.hub.APIRequests()

			if got := f.conditions(t, n); got != r.want {
				t.Errorf("Conditions = %q, want %q", got, r.want)
			}
			if asked := f.hub.APIRequests() - before; r.quiet && asked != 0 {
				t.Errorf("the evaluation sent %d requests to the hub, want none", asked)
			}
			if r.want == "" {
				return
			}
			f.step(t, n)
			if got := f.released(); len(got) != 0 {
				t.Errorf("the step reported %+v, want no check", got)
			}
			if got := f.lands(t, n); got != 0 {
				t.Errorf("the step sent %d land requests, want none", got)
			}
			if got := f.get(t, n).State; got != item.StateLanding {
				t.Errorf("the item is %s, want landing", got)
			}
		})
	}
	t.Run("an item that is not landing", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		it, err := f.items.Create(context.Background(), item.NewItem{Workspace: "demo", Text: "Greet"})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := f.svc.Conditions(context.Background(), it.Number); err == nil {
			t.Errorf("Conditions of a new item = %q, nil; want an error", got)
		}
	})
}

// threeMarkers is the markers of the landing conditions among markers.
func threeMarkers(markers []string) []string {
	out := []string{}
	for _, m := range markers {
		if m == string(land.CondWorkspaceRed) || m == string(land.CondWorkspaceHeld) || m == string(land.CondOriginSync) {
			out = append(out, m)
		}
	}
	return out
}

func TestMarkers_NameTheConditionAnItemWaitsFor(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// set makes the item n wait, and returns the item to read.
		set     func(t *testing.T, f *fixture, n int64) int64
		markers []string
		waiting string
	}{
		{name: "green", set: func(_ *testing.T, _ *fixture, n int64) int64 { return n }, markers: []string{}},
		{name: "red", set: func(t *testing.T, f *fixture, n int64) int64 {
			f.setState(t, "demo", workspace.Red)
			return n
		}, markers: []string{"workspace red"}, waiting: "workspace red"},
		{name: "held", set: func(t *testing.T, f *fixture, n int64) int64 {
			f.setState(t, "demo", workspace.Held)
			return n
		}, markers: []string{"workspace held"}, waiting: "workspace held"},
		{name: "a sync held 10 seconds ago", set: func(t *testing.T, f *fixture, n int64) int64 {
			f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) {
				w.Branches = []hubtest.SyncBranch{{Name: "main", Result: "diverged"}}
			})
			f.step(t, n)
			f.clock.advance(10 * time.Second)
			return n
		}, markers: []string{"origin sync"}, waiting: "origin sync"},
		{name: "red and the item marked as a repair", set: func(t *testing.T, f *fixture, n int64) int64 {
			f.setState(t, "demo", workspace.Red)
			if err := f.svc.SetRepair(context.Background(), n, true); err != nil {
				t.Fatalf("SetRepair: %v", err)
			}
			return n
		}, markers: []string{}},
		{name: "red and paused", set: func(t *testing.T, f *fixture, n int64) int64 {
			f.setState(t, "demo", workspace.Red)
			f.sessions.Pause(n)
			return n
		}, markers: []string{}, waiting: "paused"},
		{name: "an item reviewing in a red workspace", set: func(t *testing.T, f *fixture, _ int64) int64 {
			f.setState(t, "demo", workspace.Red)
			it, err := f.items.Create(context.Background(), item.NewItem{Workspace: "demo", Text: "Greet"})
			if err != nil {
				t.Fatal(err)
			}
			for _, to := range []string{item.StateReady, item.StateImplementing, item.StateReviewing} {
				if _, err := f.items.Transition(context.Background(), it.Number, to, ""); err != nil {
					t.Fatal(err)
				}
			}
			return it.Number
		}, markers: []string{}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := r.set(t, f, f.landingItem(t, "demo").Number)
			before := f.hub.APIRequests()

			if got := threeMarkers(f.markers(t, n)); !reflect.DeepEqual(got, r.markers) {
				t.Errorf("the item's markers of the landing conditions are %q, want %q", got, r.markers)
			}
			if got := f.svc.Waiting(n); got != r.waiting {
				t.Errorf("Waiting = %q, want %q", got, r.waiting)
			}
			if asked := f.hub.APIRequests() - before; asked != 0 {
				t.Errorf("reading the item sent %d requests to the hub, want none", asked)
			}
		})
	}
}

func TestStep_AsksTheHubNothingWhileItCannotBeUsed(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// set makes the hub unusable, and returns the route to answer
		// again, empty for none.
		set   func(t *testing.T, f *fixture) string
		error bool
	}{
		{name: "the hub unreachable", set: func(t *testing.T, f *fixture) string {
			f.hub.Lose(t, f.client.Ready)
			return ""
		}},
		{name: "the change read answering 500", set: func(_ *testing.T, f *fixture) string {
			f.hub.SetError(hubtest.RouteChange, &hubtest.ErrorAnswer{Status: http.StatusInternalServerError, Name: "internal", Message: "boom"})
			return hubtest.RouteChange
		}, error: true},
		{name: "the policy read answering 500", set: func(_ *testing.T, f *fixture) string {
			f.hub.SetError(hubtest.RoutePolicy, &hubtest.ErrorAnswer{Status: http.StatusInternalServerError, Name: "internal", Message: "boom"})
			return hubtest.RoutePolicy
		}, error: true},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			route := r.set(t, f)

			f.step(t, n)
			if got := f.get(t, n).State; got != item.StateLanding {
				t.Errorf("the item is %s, want landing", got)
			}
			if got := f.released(); len(got) != 0 {
				t.Errorf("the step reported %+v, want no check", got)
			}
			if got := f.lands(t, n); got != 0 {
				t.Errorf("the step sent %d land requests, want none", got)
			}
			if got := f.syncs("demo"); got != 0 {
				t.Errorf("the step sent %d syncs, want none", got)
			}
			if got := f.conditions(t, n); got != land.CondHub {
				t.Errorf("Conditions = %q, want %q", got, land.CondHub)
			}
			if !r.error {
				return
			}
			before := f.hub.APIRequests()
			f.clock.advance(59 * time.Second)
			f.step(t, n)
			if asked := f.hub.APIRequests() - before; asked != 0 {
				t.Errorf("a step 59s after the error sent %d requests, want none", asked)
			}
			f.hub.SetError(route, nil)
			f.clock.advance(2 * time.Second)
			f.step(t, n)
			if got := f.lands(t, n); got != 1 {
				t.Errorf("a step 61s after the error sent %d land requests, want 1", got)
			}
		})
	}
}

func TestStep_LogsARestoreThatFailsAndWaitsForTheHub(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.landingItem(t, "demo").Number
	f.impl.restore = func(context.Context, int64) error { return errors.New("the fork's store is locked") }
	restores := func() int {
		count := 0
		for _, c := range f.impl.called() {
			if c.Fn == "RestoreFork" {
				count++
			}
		}
		return count
	}

	f.step(t, n)
	if got := f.logs.String(); !strings.Contains(got, "the fork's store is locked") {
		t.Errorf("the log is %q, want the restore's error", got)
	}
	f.clock.advance(59 * time.Second)
	f.step(t, n)
	if got := restores(); got != 1 {
		t.Errorf("a step 59s after the failed restore restored %d times in all, want 1", got)
	}
	if got := f.lands(t, n); got != 0 {
		t.Errorf("the hub saw %d land requests, want none", got)
	}
}

func TestWaiting_LogsAStoreThatCannotBeReadAndNamesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.landingItem(t, "demo").Number
	if _, err := f.store.DB().Exec(`ALTER TABLE land_workspaces RENAME TO land_workspaces_gone`); err != nil {
		t.Fatal(err)
	}

	if got := f.svc.Waiting(n); got != "" {
		t.Errorf("Waiting = %q, want nothing", got)
	}
	if got := threeMarkers(f.markers(t, n)); len(got) != 0 {
		t.Errorf("the item's markers of the landing conditions are %q, want none", got)
	}
	if got := f.logs.String(); !strings.Contains(got, "land_workspaces") {
		t.Errorf("the log is %q, want the store's error", got)
	}
}

func TestConditions_LetARepairLandInARedWorkspace(t *testing.T) {
	t.Parallel()
	t.Run("in a red workspace", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		a, b := f.landingItem(t, "demo").Number, f.landingItem(t, "demo").Number
		f.setState(t, "demo", workspace.Red)
		if err := f.svc.SetRepair(context.Background(), a, true); err != nil {
			t.Fatalf("SetRepair: %v", err)
		}
		f.step(t, a)
		f.step(t, b)
		if got := f.get(t, a).State; got != item.StateVerifying {
			t.Errorf("the repair is %s, want verifying", got)
		}
		if got := f.get(t, b).State; got != item.StateLanding {
			t.Errorf("the other item is %s, want landing", got)
		}
		if got := f.conditions(t, b); got != land.CondWorkspaceRed {
			t.Errorf("Conditions of the other item = %q, want %q", got, land.CondWorkspaceRed)
		}
		if got := f.lands(t, b); got != 0 {
			t.Errorf("the other item's change got %d land requests, want none", got)
		}
	})
	for _, r := range []struct {
		name string
		set  func(t *testing.T, f *fixture, n int64)
		want land.Condition
	}{
		{name: "held", set: func(t *testing.T, f *fixture, _ int64) { f.setState(t, "demo", workspace.Held) }, want: land.CondWorkspaceHeld},
		{name: "paused", set: func(t *testing.T, f *fixture, n int64) {
			f.setState(t, "demo", workspace.Red)
			f.sessions.Pause(n)
		}, want: land.CondPaused},
	} {
		t.Run("a repair "+r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			if err := f.svc.SetRepair(context.Background(), n, true); err != nil {
				t.Fatalf("SetRepair: %v", err)
			}
			r.set(t, f, n)
			if got := f.conditions(t, n); got != r.want {
				t.Errorf("Conditions = %q, want %q", got, r.want)
			}
			f.step(t, n)
			if got := f.lands(t, n); got != 0 {
				t.Errorf("the step sent %d land requests, want none", got)
			}
		})
	}
	t.Run("a mark removed", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := f.landingItem(t, "demo").Number
		f.setState(t, "demo", workspace.Red)
		ctx := context.Background()
		if err := f.svc.SetRepair(ctx, n, true); err != nil {
			t.Fatalf("SetRepair: %v", err)
		}
		if err := f.svc.SetRepair(ctx, n, false); err != nil {
			t.Fatalf("SetRepair off: %v", err)
		}
		if got := f.conditions(t, n); got != land.CondWorkspaceRed {
			t.Errorf("Conditions = %q, want %q", got, land.CondWorkspaceRed)
		}
		if err := f.svc.SetRepair(ctx, 999, true); !errors.Is(err, item.ErrNotFound) {
			t.Errorf("SetRepair of an unknown item = %v, want item.ErrNotFound", err)
		}
	})
}

func TestAddCondition_HoldsAnItemBackUnderItsName(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	n := f.landingItem(t, "demo").Number
	var first, second atomic.Bool
	if err := f.svc.AddCondition("taken over", func(context.Context, int64) bool { return first.Load() }); err != nil {
		t.Fatalf("AddCondition: %v", err)
	}
	if err := f.svc.AddCondition("second", func(context.Context, int64) bool { return second.Load() }); err != nil {
		t.Fatalf("AddCondition: %v", err)
	}
	before := f.hub.APIRequests()

	if got := f.conditions(t, n); got != "taken over" {
		t.Errorf("Conditions with both false = %q, want taken over", got)
	}
	f.sessions.Pause(n)
	if got := f.conditions(t, n); got != land.CondPaused {
		t.Errorf("Conditions of a paused item = %q, want paused", got)
	}
	f.sessions.Let(n)
	first.Store(true)
	if got := f.conditions(t, n); got != "second" {
		t.Errorf("Conditions with the second false = %q, want second", got)
	}
	if asked := f.hub.APIRequests() - before; asked != 0 {
		t.Errorf("the refusing evaluations sent %d requests to the hub, want none", asked)
	}
	f.step(t, n)
	if got := f.released(); len(got) != 0 {
		t.Errorf("the step reported %+v, want no check", got)
	}
	if got := f.syncs("demo"); got != 0 {
		t.Errorf("the step sent %d syncs, want none", got)
	}
	if got := f.lands(t, n); got != 0 {
		t.Errorf("the step sent %d land requests, want none", got)
	}

	second.Store(true)
	f.step(t, n)
	if got := f.get(t, n).State; got != item.StateVerifying {
		t.Errorf("with both true the item is %s, want verifying", got)
	}
	for _, name := range []string{"taken over", ""} {
		if err := f.svc.AddCondition(name, func(context.Context, int64) bool { return true }); err == nil {
			t.Errorf("AddCondition(%q) = nil, want an error", name)
		}
	}
}
