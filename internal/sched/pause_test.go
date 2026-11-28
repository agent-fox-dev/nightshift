package sched_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

// seenItems records the items a pause or resume hook was called with.
type seenItems struct {
	mu sync.Mutex
	n  []int64
}

func (s *seenItems) hook(_ context.Context, it item.Item) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n = append(s.n, it.Number)
	return nil
}

func (s *seenItems) get() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.n)
}

// asker is a step that asks, at each call, for an implement session of
// its item, and counts its calls by item.
type asker struct {
	f     *fixture
	calls counter
}

func (a *asker) step(ctx context.Context, it item.Item) error {
	a.calls.add(it.Number)
	_, err := a.f.sched.RunSession(ctx, sched.Request{Spec: session.Spec{Item: it.Number, Role: session.RoleImplementer, Step: "implement"}})
	return err
}

// markers is the markers of an item object as the API answers it.
func markers(obj map[string]any) []string {
	var out []string
	list, _ := obj["markers"].([]any)
	for _, m := range list {
		if s, ok := m.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// running is how many of the runner's sessions of the item n run.
func (f *fixture) running(t *testing.T, n int64) int {
	t.Helper()
	count := 0
	for i, m := range f.runner.started() {
		if m == n && f.runner.outcome(t, i) == "running" {
			count++
		}
	}
	return count
}

func TestPauseItem_EndsItsSessionAndKeepsItsState(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 3)
	var paused seenItems
	f.sched.OnPause(paused.hook)
	newStepper(f, []action{{step: "implement", result: blocks}})
	n := f.in(t, item.StateImplementing).Number
	f.passUntil(t, "the item's session runs", func() bool { return f.running(t, n) == 1 })

	status, body := f.post(t, fmt.Sprintf("/api/v1/items/%d/pause", n))

	if status != 200 || !slices.Contains(markers(body), sched.MarkerPaused) {
		t.Fatalf("the pause answered %d %v, want 200 with the item marked paused", status, body)
	}
	if body["state"] != item.StateImplementing {
		t.Errorf("the item answered is %v, want implementing", body["state"])
	}
	if got := f.runner.outcome(t, 0); got != session.Interrupted {
		t.Errorf("the session's outcome = %s, want interrupted", got)
	}
	if got := f.get(t, n).State; got != item.StateImplementing {
		t.Errorf("the item is %s, want it still implementing", got)
	}
	evs := f.events(t)
	last := evs[len(evs)-1]
	var data struct {
		Item int64 `json:"item"`
	}
	json.Unmarshal(last.Data, &data)
	if last.Type != "item.updated" || data.Item != n {
		t.Errorf("the last event is %s %s, want item.updated of item %d", last.Type, last.Data, n)
	}
	if got := paused.get(); !slices.Equal(got, []int64{n}) {
		t.Errorf("the pause hooks saw the items %v, want [%d] once", got, n)
	}
	if f.sched.Stepping(n) {
		t.Error("the item's step still runs after the pause")
	}
}

func TestPass_HoldsAPausedItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := storetest.Path(t)
	f := newFixtureAt(t, path, &clock{now: t0}, 3)
	var calls counter
	count := func(_ context.Context, it item.Item) error {
		calls.add(it.Number)
		return nil
	}
	f.sched.RegisterStep(item.StateImplementing, count)
	f.sched.RegisterStep(item.StateNew, count)
	held := f.in(t, item.StateImplementing).Number
	if _, err := f.sched.PauseItem(ctx, held); err != nil {
		t.Fatalf("PauseItem: %v", err)
	}

	for range 3 {
		f.sched.Pass(ctx)
	}
	if calls.get(held) != 0 || f.sched.Stepping(held) {
		t.Errorf("the paused item's step was called %d times in three passes, want none", calls.get(held))
	}
	reqCtx, cancel := context.WithCancel(ctx)
	errc := f.ask(t, reqCtx, held, sched.ClassRepair)
	for range 3 {
		f.sched.Pass(ctx)
	}
	if got := f.runner.started(); len(got) != 0 {
		t.Errorf("sessions started for the items %v, want none for the paused item, also not a repair", got)
	}
	if got := f.sched.Waiting(held); got != sched.ReasonPaused {
		t.Errorf("Waiting(%d) = %q, want %q", held, got, sched.ReasonPaused)
	}
	cancel()
	<-errc
	if !f.sched.Paused(held) {
		t.Errorf("Paused(%d) = false, want true", held)
	}
	if got := f.get(t, held).State; got != item.StateImplementing {
		t.Errorf("the paused item is %s, want it still implementing", got)
	}

	if _, err := f.sched.PauseWorkspace(ctx, "demo"); err != nil {
		t.Fatalf("PauseWorkspace: %v", err)
	}
	created := f.in(t, item.StateNew).Number
	f.sched.Pass(ctx)
	if calls.get(created) != 0 || f.sched.Stepping(created) {
		t.Errorf("the step of item %d, created in the paused workspace, was called", created)
	}
	if got := f.get(t, created).Markers; !slices.Contains(got, sched.MarkerPaused) {
		t.Errorf("the markers of item %d are %v, want paused", created, got)
	}
	if !f.sched.Paused(created) {
		t.Errorf("Paused(%d) = false, want true", created)
	}

	g := f.reopen(t, path)
	if !g.sched.Paused(held) || !g.sched.Paused(created) || !g.sched.WorkspacePaused("demo") {
		t.Errorf("after a restart Paused(%d), Paused(%d), WorkspacePaused(demo) = %t, %t, %t; want all true",
			held, created, g.sched.Paused(held), g.sched.Paused(created), g.sched.WorkspacePaused("demo"))
	}
	if g.sched.WorkspacePaused("other") {
		t.Error("after a restart the workspace other is paused")
	}
}

func TestResumeItem_CallsItsStepAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 3)
	var resumed seenItems
	f.sched.OnResume(resumed.hook)
	s := newStepper(f, []action{{step: "implement", result: blocks}, {step: "implement", result: blocks}})
	n := f.in(t, item.StateImplementing).Number
	f.passUntil(t, "the item's session runs", func() bool { return f.running(t, n) == 1 })
	if status, body := f.post(t, fmt.Sprintf("/api/v1/items/%d/pause", n)); status != 200 {
		t.Fatalf("the pause answered %d %v, want 200", status, body)
	}
	calls := s.count()

	status, body := f.post(t, fmt.Sprintf("/api/v1/items/%d/resume", n))

	if status != 200 || slices.Contains(markers(body), sched.MarkerPaused) {
		t.Fatalf("the resume answered %d %v, want 200 with the item not marked paused", status, body)
	}
	f.passUntil(t, "a new session of the item runs", func() bool { return f.running(t, n) == 1 })
	if s.count() <= calls {
		t.Errorf("the step was not called again after the resume")
	}
	if got := f.runner.session(t, 1).spec.Step; got != "implement" {
		t.Errorf("the new session is for the step %q, want implement", got)
	}
	if open := f.openDecisions(t, n); len(open) != 0 {
		t.Errorf("decisions open after the interruption: %+v, want none", open)
	}
	if got := resumed.get(); !slices.Equal(got, []int64{n}) {
		t.Errorf("the resume hooks saw the items %v, want [%d] once", got, n)
	}
}

func TestPauseWorkspace_HoldsEveryItemOfItUntilItsResume(t *testing.T) {
	t.Parallel()
	for _, itemFirst := range []bool{false, true} {
		name := "every item of the workspace"
		if itemFirst {
			name = "an item paused by itself stays paused"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, 3)
			a := &asker{f: f}
			f.sched.RegisterStep(item.StateImplementing, a.step)
			one := f.in(t, item.StateImplementing).Number
			two := f.in(t, item.StateImplementing).Number
			three := f.inWorkspace(t, "other", item.StateImplementing).Number
			f.passUntil(t, "the three sessions run", func() bool {
				return f.running(t, one) == 1 && f.running(t, two) == 1 && f.running(t, three) == 1
			})
			if itemFirst {
				if status, body := f.post(t, fmt.Sprintf("/api/v1/items/%d/pause", two)); status != 200 {
					t.Fatalf("the pause of item %d answered %d %v", two, status, body)
				}
			}

			status, body := f.post(t, "/api/v1/workspaces/demo/pause")

			if status != 200 || body["paused"] != true || body["slug"] != "demo" {
				t.Fatalf("the pause of demo answered %d %v, want 200 with paused true", status, body)
			}
			if f.running(t, one) != 0 || f.running(t, two) != 0 {
				t.Errorf("sessions of demo still run after its pause")
			}
			if f.running(t, three) != 1 {
				t.Errorf("the session of other's item %d does not run after demo's pause", three)
			}
			if last := f.events(t)[len(f.events(t))-1]; last.Type != "workspace.updated" {
				t.Errorf("the last event is %s %s, want workspace.updated", last.Type, last.Data)
			}
			before := map[int64]int{one: a.calls.get(one), two: a.calls.get(two)}

			status, body = f.post(t, "/api/v1/workspaces/demo/resume")

			if status != 200 || body["paused"] != false {
				t.Fatalf("the resume of demo answered %d %v, want 200 with paused false", status, body)
			}
			f.passUntil(t, "item 1's session runs again", func() bool { return f.running(t, one) == 1 })
			if !itemFirst {
				f.passUntil(t, "item 2's session runs again", func() bool { return f.running(t, two) == 1 })
				return
			}
			for range 3 {
				f.sched.Pass(context.Background())
			}
			if got := a.calls.get(two); got != before[two] {
				t.Errorf("the step of item %d, paused by itself, was called %d times after demo's resume", two, got-before[two])
			}
			if got := f.get(t, two).Markers; !slices.Contains(got, sched.MarkerPaused) {
				t.Errorf("item %d's markers are %v after demo's resume, want paused", two, got)
			}
		})
	}
}

func TestPause_RefusesAndChangesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// setup makes the state of the item n refused, and returns the
		// route; "%d" in it is n.
		setup   func(t *testing.T, f *fixture, n int64) string
		status  int
		message string
	}{
		{"the pause of a done item", func(t *testing.T, f *fixture, n int64) string {
			for _, to := range []string{item.StateReviewing, item.StateLanding, item.StateVerifying, item.StatePublishing, item.StateDone} {
				if _, err := f.items.Transition(ctx, n, to, ""); err != nil {
					t.Fatal(err)
				}
			}
			return "/api/v1/items/%d/pause"
		}, 409, "item %d is done"},
		{"the pause of an abandoned item", func(t *testing.T, f *fixture, n int64) string {
			if _, err := f.items.Abandon(ctx, n, "not wanted"); err != nil {
				t.Fatal(err)
			}
			return "/api/v1/items/%d/pause"
		}, 409, "item %d is abandoned"},
		{"the pause of a paused item", func(t *testing.T, f *fixture, n int64) string {
			if _, err := f.sched.PauseItem(ctx, n); err != nil {
				t.Fatal(err)
			}
			return "/api/v1/items/%d/pause"
		}, 409, "item %d is already paused"},
		{"the pause of an item whose workspace is paused", func(t *testing.T, f *fixture, n int64) string {
			if _, err := f.sched.PauseWorkspace(ctx, "demo"); err != nil {
				t.Fatal(err)
			}
			return "/api/v1/items/%d/pause"
		}, 409, "item %d is already paused"},
		{"the resume of an item that is not paused", func(*testing.T, *fixture, int64) string {
			return "/api/v1/items/%d/resume"
		}, 409, "item %d is not paused"},
		{"the resume of an item held only by its workspace", func(t *testing.T, f *fixture, n int64) string {
			if _, err := f.sched.PauseWorkspace(ctx, "demo"); err != nil {
				t.Fatal(err)
			}
			return "/api/v1/items/%d/resume"
		}, 409, "item %d is paused with its workspace demo"},
		{"the pause of a paused workspace", func(t *testing.T, f *fixture, n int64) string {
			if _, err := f.sched.PauseWorkspace(ctx, "demo"); err != nil {
				t.Fatal(err)
			}
			return "/api/v1/workspaces/demo/pause"
		}, 409, "workspace demo is already paused"},
		{"the resume of a workspace that is not paused", func(*testing.T, *fixture, int64) string {
			return "/api/v1/workspaces/demo/resume"
		}, 409, "workspace demo is not paused"},
		{"the pause of an unknown item", func(*testing.T, *fixture, int64) string {
			return "/api/v1/items/999/pause"
		}, 404, "item 999 does not exist"},
		{"the resume of an unknown item", func(*testing.T, *fixture, int64) string {
			return "/api/v1/items/999/resume"
		}, 404, "item 999 does not exist"},
		{"the pause of an unknown workspace", func(*testing.T, *fixture, int64) string {
			return "/api/v1/workspaces/nope/pause"
		}, 404, "workspace nope is not registered"},
		{"the resume of an unknown workspace", func(*testing.T, *fixture, int64) string {
			return "/api/v1/workspaces/nope/resume"
		}, 404, "workspace nope is not registered"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, 3)
			n := f.in(t, item.StateImplementing).Number
			route := tc.setup(t, f, n)
			if strings.Contains(route, "%") {
				route = fmt.Sprintf(route, n)
			}
			message := tc.message
			if strings.Contains(message, "%") {
				message = fmt.Sprintf(message, n)
			}
			paused, workspacePaused := f.sched.Paused(n), f.sched.WorkspacePaused("demo")
			events := len(f.events(t))

			status, body := f.post(t, route)

			errorType := "conflict"
			if tc.status == 404 {
				errorType = "not_found"
			}
			if status != tc.status || body["error_type"] != errorType || body["message"] != message {
				t.Errorf("POST %s answered %d %v, want %d %s %q", route, status, body, tc.status, errorType, message)
			}
			if got := len(f.events(t)); got != events {
				t.Errorf("the refusal appended %d events, want none", got-events)
			}
			if f.sched.Paused(n) != paused || f.sched.WorkspacePaused("demo") != workspacePaused {
				t.Errorf("the refusal changed a pause flag")
			}
		})
	}
}
