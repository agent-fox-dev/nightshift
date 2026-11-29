package takeover_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/takeover"
)

func TestTakeOver_HoldsTheItemUntilItIsGivenBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, true)
	n := f.in(t, item.StateImplementing).Number
	other := f.in(t, item.StateImplementing).Number
	waitFor(t, "the items' steps are called", func() bool { return f.steps.get(n) > 0 && f.steps.get(other) > 0 })

	if _, err := f.svc.TakeOver(ctx, n, takeover.ViaCommand); err != nil {
		t.Fatalf("TakeOver(%d): %v", n, err)
	}

	// passes waits until the other item's step was called three more
	// times, each at a pass of its own, and checks that nothing ran for
	// the item taken over meanwhile.
	steps, sessions := f.steps.get(n), f.runner.started(n)
	passes := func(what string) {
		t.Helper()
		from := f.steps.get(other)
		waitFor(t, "three passes "+what, func() bool { return f.steps.get(other) >= from+3 })
		if got := f.steps.get(n); got != steps {
			t.Errorf("%s the step of the item taken over was called %d times, want none", what, got-steps)
		}
		if got := f.runner.started(n); got != sessions {
			t.Errorf("%s %d sessions of the item taken over started, want none", what, got-sessions)
		}
	}
	passes("after the take-over")
	if !f.sched.Paused(n) {
		t.Errorf("Paused(%d) = false, want true", n)
	}
	condition := f.lander.condition(t, takeover.Marker)
	if condition(ctx, n) || !condition(ctx, other) {
		t.Errorf("the landing condition answers %t for the item taken over and %t for the other, want false and true",
			condition(ctx, n), condition(ctx, other))
	}

	f.versions.set(4, nil)
	passes("after a new version")

	for _, action := range []string{"pause", "resume"} {
		if r := f.send(t, "POST", "/api/v1/workspaces/demo/"+action); r.status != 200 {
			t.Fatalf("the workspace's %s answered %d %s", action, r.status, r.raw)
		}
	}
	passes("after the workspace's pause and resume")
	r := f.send(t, "GET", fmt.Sprintf("/api/v1/items/%d", n))
	if got := markers(r.body); !slices.Contains(got, takeover.Marker) || !slices.Contains(got, sched.MarkerPaused) {
		t.Errorf("GET of the item answered the markers %v, want taken over and paused", got)
	}
	r = f.send(t, "GET", "/api/v1/items")
	listed, _ := r.body["items"].([]any)
	for _, obj := range listed {
		m, _ := obj.(map[string]any)
		number, _ := m["number"].(float64)
		if got := markers(m); slices.Contains(got, takeover.Marker) != (int64(number) == n) {
			t.Errorf("the list answers item %v with the markers %v, want taken over for item %d alone", number, got, n)
		}
	}

	f.reopen(t)

	if got := f.get(t, n).Markers; !slices.Contains(got, takeover.Marker) {
		t.Errorf("after a restart the item's markers are %v, want taken over", got)
	}
	if !f.sched.Paused(n) {
		t.Errorf("after a restart Paused(%d) = false, want true", n)
	}
	if f.lander.condition(t, takeover.Marker)(ctx, n) {
		t.Error("after a restart the landing condition holds for the item taken over")
	}
	if _, err := f.items.Abandon(ctx, n, "not wanted"); err != nil {
		t.Fatalf("Abandon(%d): %v", n, err)
	}
	if got := f.get(t, n).Markers; slices.Contains(got, takeover.Marker) {
		t.Errorf("the abandoned item's markers are %v, want no taken over", got)
	}
}

func TestTakeOver_OfAPausedItemIsHeldThoughItsResumeComesAsItIsHeld(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, true)
	it := f.in(t, item.StateImplementing)
	n := it.Number
	if _, err := f.sched.PauseItem(ctx, n); err != nil {
		t.Fatalf("PauseItem(%d): %v", n, err)
	}
	// The person's resume of the paused item comes as the take-over holds
	// it.
	f.holder.before = func() {
		if _, err := f.sched.ResumeItem(ctx, n); err != nil {
			t.Errorf("ResumeItem(%d): %v", n, err)
		}
	}

	if _, err := f.svc.TakeOver(ctx, n, takeover.ViaCommand); err != nil {
		t.Fatalf("TakeOver(%d): %v", n, err)
	}

	_, lasting, err := f.svc.Lasting(ctx, n)
	if err != nil || !lasting || !f.sched.Paused(n) {
		t.Errorf("after the take-over the item is taken over %t (%v) and paused %t, want both", lasting, err, f.sched.Paused(n))
	}
	if got := f.get(t, n).Markers; !slices.Contains(got, takeover.Marker) {
		t.Errorf("the item's markers are %v, want taken over", got)
	}
	var kinds []string
	for _, e := range f.entries(t, it.Thread) {
		if e.Kind == takeover.EntryTakenOver || e.Kind == takeover.EntryGivenBack {
			kinds = append(kinds, e.Kind)
		}
	}
	if !slices.Equal(kinds, []string{takeover.EntryTakenOver}) {
		t.Errorf("the thread holds the entries %v, want [taken_over] alone", kinds)
	}
}

func TestRecover_HoldsTheItemsOfTheTakeOversADaemonStoppedBeforeTheirHold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, true)
	n := f.in(t, item.StateImplementing).Number
	held := f.in(t, item.StateImplementing).Number
	if _, err := f.svc.TakeOver(ctx, held, takeover.ViaCommand); err != nil {
		t.Fatalf("TakeOver(%d): %v", held, err)
	}
	// The daemon stopped once the take-over of n was stored, before its
	// hold.
	if _, err := f.store.DB().Exec(`INSERT INTO takeovers (item, version, via, started) VALUES (?, 3, 'command', 0)`, n); err != nil {
		t.Fatal(err)
	}
	f.reopen(t)
	holds := len(f.holder.calls())

	if err := f.svc.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if !f.sched.Paused(n) || !f.sched.Paused(held) {
		t.Errorf("Paused(%d), Paused(%d) = %t, %t after Recover; want both true", n, held, f.sched.Paused(n), f.sched.Paused(held))
	}
	if got := f.holder.calls()[holds:]; !slices.Contains(got, n) {
		t.Errorf("Recover held the items %v, want %d among them", got, n)
	}
}

func TestTakeOver_GoesOnWhenItsDecisionsCannotBeClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, false)
	it := f.in(t, item.StateImplementing)
	failed := f.openKind(t, it.Thread, sched.KindSessionFailed)
	if _, err := f.store.DB().Exec(`CREATE TRIGGER refuse_close BEFORE UPDATE OF state ON decisions
		WHEN NEW.closed_reason = 'taken over' BEGIN SELECT RAISE(ABORT, 'closing refused'); END`); err != nil {
		t.Fatal(err)
	}

	res, err := f.svc.TakeOver(ctx, it.Number, takeover.ViaCommand)

	if err != nil || res.Version != 3 {
		t.Fatalf("TakeOver = %+v, %v; want the take-over at version 3", res, err)
	}
	if d := f.decision(t, failed.ID); d.State != inbox.StateOpen {
		t.Errorf("the session_failed decision is %s, want it left open", d.State)
	}
	entries := f.entries(t, it.Thread)
	if last := entries[len(entries)-1]; last.Kind != "taken_over" {
		t.Errorf("the thread's last entry is %s %q, want taken_over", last.Kind, last.Text)
	}
	evs := f.events(t)
	if ev := evs[len(evs)-1]; ev.Type != "item.updated" {
		t.Errorf("the last event is %s, want item.updated", ev.Type)
	}
	if got := f.logs.String(); !strings.Contains(got, "closing refused") {
		t.Errorf("the log holds %q, want the error of the close", got)
	}
}
