package sched_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/stats/statstest"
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
	f := newFixtureAt(t, path, statstest.NewClock(t0), 3)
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
	events := len(f.events(t))

	status, body := f.post(t, fmt.Sprintf("/api/v1/items/%d/resume", n))

	if status != 200 || slices.Contains(markers(body), sched.MarkerPaused) {
		t.Fatalf("the resume answered %d %v, want 200 with the item not marked paused", status, body)
	}
	if got := f.events(t)[events:]; len(got) != 1 || got[0].Type != "item.updated" || !strings.Contains(string(got[0].Data), fmt.Sprintf(`"item":%d`, n)) {
		t.Errorf("the resume appended the events %+v, want one item.updated of item %d", got, n)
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
			events := len(f.events(t))

			status, body = f.post(t, "/api/v1/workspaces/demo/resume")

			if status != 200 || body["paused"] != false {
				t.Fatalf("the resume of demo answered %d %v, want 200 with paused false", status, body)
			}
			if got := f.events(t)[events:]; len(got) != 1 || got[0].Type != "workspace.updated" || !strings.Contains(string(got[0].Data), `"paused":false`) {
				t.Errorf("the resume of demo appended the events %+v, want one workspace.updated with paused false", got)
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

func TestResumeItem_LeavesAnItemItsWorkspaceHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, 3)
	var resumed seenItems
	f.sched.OnResume(resumed.hook)
	a := &asker{f: f}
	f.sched.RegisterStep(item.StateImplementing, a.step)
	n := f.in(t, item.StateImplementing).Number
	if _, err := f.sched.PauseItem(ctx, n); err != nil {
		t.Fatalf("PauseItem: %v", err)
	}
	if _, err := f.sched.PauseWorkspace(ctx, "demo"); err != nil {
		t.Fatalf("PauseWorkspace: %v", err)
	}

	status, body := f.post(t, fmt.Sprintf("/api/v1/items/%d/resume", n))

	if status != 200 || !slices.Contains(markers(body), sched.MarkerPaused) {
		t.Fatalf("the resume answered %d %v, want 200 with the item still marked paused, by its workspace", status, body)
	}
	for range 3 {
		f.sched.Pass(ctx)
	}
	if got := a.calls.get(n); got != 0 {
		t.Errorf("the step was called %d times after the item's resume in a paused workspace, want none", got)
	}
	if got := resumed.get(); len(got) != 0 {
		t.Errorf("the resume hooks saw the items %v, want none while the workspace holds the item", got)
	}
	if _, err := f.sched.ResumeWorkspace(ctx, "demo"); err != nil {
		t.Fatalf("ResumeWorkspace: %v", err)
	}
	f.passUntil(t, "the item's session runs", func() bool { return f.running(t, n) == 1 })
	if got := resumed.get(); !slices.Equal(got, []int64{n}) {
		t.Errorf("the resume hooks saw the items %v, want [%d] once, at the workspace's resume", got, n)
	}
}

func TestPause_CallsItsHooksThoughItsCallerWentAway(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		pause func(ctx context.Context, f *fixture, n int64) error
	}{
		{"an item", func(ctx context.Context, f *fixture, n int64) error {
			_, err := f.sched.PauseItem(ctx, n)
			return err
		}},
		{"a workspace", func(ctx context.Context, f *fixture, _ int64) error {
			_, err := f.sched.PauseWorkspace(ctx, "demo")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, 3)
			var paused seenItems
			f.sched.OnPause(paused.hook)
			// A step that takes its time to return once it is cancelled.
			moveOn := make(chan struct{})
			f.sched.RegisterStep(item.StateImplementing, func(context.Context, item.Item) error {
				<-moveOn
				return nil
			})
			n := f.in(t, item.StateImplementing).Number
			quick := f.in(t, item.StateReady).Number
			f.passUntil(t, "the step runs", func() bool { return f.sched.Stepping(n) })
			ctx, cancel := context.WithCancel(context.Background())
			errc := make(chan error, 1)
			go func() { errc <- tc.pause(ctx, f, n) }()
			waitFor(t, "the pause flag is set", func() bool { return f.sched.Paused(n) })

			cancel()

			if err := <-errc; !errors.Is(err, context.Canceled) {
				t.Errorf("the pause whose caller went away returned %v, want context.Canceled", err)
			}
			close(moveOn)
			want := []int64{n}
			if tc.name == "a workspace" {
				want = append(want, quick)
			}
			waitFor(t, "the pause hooks are called", func() bool { return len(paused.get()) == len(want) })
			if got := slices.Sorted(slices.Values(paused.get())); !slices.Equal(got, want) {
				t.Errorf("the pause hooks saw the items %v, want %v", got, want)
			}
		})
	}
}

func TestPause_HoldsARequestItsChecksAlreadyAllowed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, 3)
	n := f.in(t, item.StateImplementing).Number
	// The pause lands while the pass asks the guards, after it saw the
	// item unpaused.
	var once sync.Once
	f.sched.RegisterGuard("pauses", func(_ context.Context, it item.Item) (bool, string, error) {
		once.Do(func() {
			if _, err := f.sched.PauseItem(ctx, it.Number); err != nil {
				t.Errorf("PauseItem: %v", err)
			}
		})
		return true, "", nil
	})
	f.ask(t, ctx, n, sched.ClassItem)

	f.sched.Pass(ctx)

	if got := f.runner.started(); len(got) != 0 {
		t.Errorf("a session started for the item paused during the pass")
	}
	if got := f.sched.Waiting(n); got != sched.ReasonPaused {
		t.Errorf("Waiting = %q, want %q", got, sched.ReasonPaused)
	}
}

func TestPauseItem_EndsASessionStartedJustBefore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, 3)
	// The session has taken its place and is not yet one the runner
	// could end when the pause comes.
	entered, enter := make(chan struct{}), make(chan struct{})
	f.runner.entering = func(session.Spec) {
		close(entered)
		<-enter
	}
	n := f.in(t, item.StateImplementing).Number
	errc := f.ask(t, ctx, n, sched.ClassItem)
	f.sched.Pass(ctx)
	<-entered

	paused := make(chan error, 1)
	go func() {
		_, err := f.sched.PauseItem(ctx, n)
		paused <- err
	}()
	waitFor(t, "the pause flag is set", func() bool { return f.sched.Paused(n) })
	// The pause has had the time to end the sessions the runner knows.
	returned := make(chan error, 1)
	select {
	case err := <-paused:
		returned <- err
	case <-time.After(50 * time.Millisecond):
		returned = paused
	}
	close(enter)

	select {
	case <-errc:
	case <-time.After(waitTimeout):
		t.Errorf("the request of item %d, started just before its pause, has not returned", n)
	}
	select {
	case err := <-returned:
		if err != nil {
			t.Errorf("PauseItem: %v", err)
		}
	case <-time.After(waitTimeout):
		t.Error("the pause has not returned")
	}
	if got := f.running(t, n); got != 0 {
		t.Errorf("%d sessions of item %d run after its pause", got, n)
	}
}

func TestPauseWorkspace_HoldsAnItemCreatedDuringIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var items *hookedItems
	f := newFixture(t, 3, withHooks(&items))
	moveOn := make(chan struct{})
	defer close(moveOn)
	f.sched.RegisterStep(item.StateReady, func(ctx context.Context, _ item.Item) error {
		select {
		case <-moveOn:
		case <-ctx.Done():
		}
		return nil
	})
	f.in(t, item.StateNew)
	// An item is created, and a pass runs, once the pause listed the
	// workspace's items.
	var created int64
	var once sync.Once
	items.hook(func(h *hookedItems) {
		h.listed = func(flt item.Filter) {
			if flt.Workspace != "demo" {
				return
			}
			once.Do(func() {
				created = f.in(t, item.StateReady).Number
				f.sched.Pass(ctx)
			})
		}
	})

	if _, err := f.sched.PauseWorkspace(ctx, "demo"); err != nil {
		t.Fatalf("PauseWorkspace: %v", err)
	}

	if created == 0 {
		t.Fatal("the pause did not list the workspace's items")
	}
	if f.sched.Stepping(created) {
		t.Errorf("the step of item %d, created during the workspace's pause, runs after it", created)
	}
}

func TestPause_FlagIsClearedWithWhatItHeld(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// gone pauses the item n or its workspace, ends what was paused
		// and reports whether a pause flag still holds a new item.
		gone func(t *testing.T, f *fixture, n int64) bool
	}{
		{"a workspace that is removed", func(t *testing.T, f *fixture, _ int64) bool {
			if _, err := f.sched.PauseWorkspace(ctx, "demo"); err != nil {
				t.Fatal(err)
			}
			f.sched.WorkspaceRemoved(ctx, "demo")
			return f.sched.WorkspacePaused("demo")
		}},
		{"an item that is abandoned", func(t *testing.T, f *fixture, n int64) bool {
			if _, err := f.sched.PauseItem(ctx, n); err != nil {
				t.Fatal(err)
			}
			if _, err := f.items.Abandon(ctx, n, "not wanted"); err != nil {
				t.Fatal(err)
			}
			return f.sched.Paused(n)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := storetest.Path(t)
			f := newFixtureAt(t, path, statstest.NewClock(t0), 3)
			n := f.in(t, item.StateImplementing).Number

			if tc.gone(t, f, n) {
				t.Error("the pause flag is still set")
			}
			g := f.reopen(t, path)
			if g.sched.Paused(n) || g.sched.WorkspacePaused("demo") {
				t.Errorf("after a restart Paused(%d), WorkspacePaused(demo) = %t, %t; want neither", n, g.sched.Paused(n), g.sched.WorkspacePaused("demo"))
			}
		})
	}
}

func TestHoldItem_HoldsTheItemAsAPauseDoes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// before brings the item n to where it is held from.
		before func(t *testing.T, f *fixture, n int64)
		// after checks what the hold did, given the events and the pause
		// hooks' calls before it.
		after func(t *testing.T, f *fixture, n int64, events int, paused *seenItems, a *asker)
	}{
		{"an item whose session runs", func(t *testing.T, f *fixture, n int64) {
			f.passUntil(t, "the item's session runs", func() bool { return f.running(t, n) == 1 })
		}, func(t *testing.T, f *fixture, n int64, _ int, paused *seenItems, _ *asker) {
			if got := f.runner.outcome(t, 0); got != session.Interrupted {
				t.Errorf("the session's outcome = %s, want interrupted", got)
			}
			if got := paused.get(); !slices.Equal(got, []int64{n}) {
				t.Errorf("the pause hooks saw the items %v, want [%d] once", got, n)
			}
			evs := f.events(t)
			if last := evs[len(evs)-1]; last.Type != "item.updated" || !strings.Contains(string(last.Data), fmt.Sprintf(`"item":%d`, n)) {
				t.Errorf("the last event is %s %s, want item.updated of item %d", last.Type, last.Data, n)
			}
			if f.sched.Stepping(n) {
				t.Error("the item's step still runs after the hold")
			}
		}},
		{"an item of a paused workspace", func(t *testing.T, f *fixture, _ int64) {
			if _, err := f.sched.PauseWorkspace(ctx, "demo"); err != nil {
				t.Fatalf("PauseWorkspace: %v", err)
			}
		}, func(t *testing.T, f *fixture, n int64, _ int, _ *seenItems, a *asker) {
			if _, err := f.sched.ResumeWorkspace(ctx, "demo"); err != nil {
				t.Fatalf("ResumeWorkspace: %v", err)
			}
			for range 3 {
				f.sched.Pass(ctx)
			}
			if got := a.calls.get(n); got != 0 {
				t.Errorf("the step was called %d times after the workspace's resume, want none", got)
			}
			if !f.sched.Paused(n) {
				t.Errorf("Paused(%d) = false after the workspace's resume, want true", n)
			}
			if status, body := f.post(t, fmt.Sprintf("/api/v1/items/%d/resume", n)); status != 200 {
				t.Errorf("the item's resume answered %d %v, want 200", status, body)
			}
			if f.sched.Paused(n) {
				t.Errorf("Paused(%d) = true after the item's resume, want false", n)
			}
		}},
		{"an item paused before", func(t *testing.T, f *fixture, n int64) {
			if _, err := f.sched.PauseItem(ctx, n); err != nil {
				t.Fatalf("PauseItem: %v", err)
			}
		}, func(t *testing.T, f *fixture, n int64, events int, paused *seenItems, _ *asker) {
			if got := len(f.events(t)); got != events {
				t.Errorf("the hold appended %d events, want none", got-events)
			}
			if got := paused.get(); !slices.Equal(got, []int64{n}) {
				t.Errorf("the pause hooks saw the items %v, want [%d] once, at the pause before", got, n)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, 3)
			var paused seenItems
			f.sched.OnPause(paused.hook)
			a := &asker{f: f}
			f.sched.RegisterStep(item.StateImplementing, a.step)
			n := f.in(t, item.StateImplementing).Number
			tc.before(t, f, n)
			events := len(f.events(t))

			if err := f.sched.HoldItem(ctx, n, nil); err != nil {
				t.Fatalf("HoldItem(%d): %v", n, err)
			}

			if !f.sched.Paused(n) {
				t.Fatalf("Paused(%d) = false after HoldItem, want true", n)
			}
			if got := f.get(t, n).State; got != item.StateImplementing {
				t.Errorf("the item is %s, want it still implementing", got)
			}
			tc.after(t, f, n, events, &paused, a)
		})
	}
}

func TestHoldItem_RefusesAnUnknownOrEndedItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// item gives the number held, an item made done or abandoned or
		// one that does not exist.
		item     func(t *testing.T, f *fixture) int64
		notFound bool
	}{
		{"an unknown item", func(*testing.T, *fixture) int64 { return 999 }, true},
		{"a done item", func(t *testing.T, f *fixture) int64 {
			n := f.in(t, item.StateLanding).Number
			for _, to := range []string{item.StateVerifying, item.StatePublishing, item.StateDone} {
				if _, err := f.items.Transition(ctx, n, to, ""); err != nil {
					t.Fatal(err)
				}
			}
			return n
		}, false},
		{"an abandoned item", func(t *testing.T, f *fixture) int64 {
			n := f.in(t, item.StateImplementing).Number
			if _, err := f.items.Abandon(ctx, n, "not wanted"); err != nil {
				t.Fatal(err)
			}
			return n
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, 3)
			n := tc.item(t, f)
			events := len(f.events(t))

			err := f.sched.HoldItem(ctx, n, nil)

			if err == nil || errors.Is(err, item.ErrNotFound) != tc.notFound {
				t.Errorf("HoldItem(%d) = %v, want an error (item.ErrNotFound: %t)", n, err, tc.notFound)
			}
			if f.sched.Paused(n) {
				t.Errorf("Paused(%d) = true after the refusal", n)
			}
			if got := len(f.events(t)); got != events {
				t.Errorf("the refusal appended %d events, want none", got-events)
			}
		})
	}
}
