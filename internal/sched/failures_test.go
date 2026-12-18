package sched_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/stats/statstest"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

// action is what one call of a test's step does: ask for a session of
// step that ends with result, or record a failure of step that was not a
// session's.
type action struct {
	step   string
	result session.RunResult
	record string
}

func failed(reason, stream string) session.RunResult {
	return session.RunResult{Outcome: session.Failed, Reason: reason, StreamPath: stream}
}

// stepper is a step for the item's implementing state that carries out
// one action per call, and nothing once they are used up, recording how
// many decisions were open before each.
type stepper struct {
	f       *fixture
	actions []action
	mu      sync.Mutex
	calls   int
	before  []int
}

func (s *stepper) step(ctx context.Context, it item.Item) error {
	s.mu.Lock()
	k := s.calls
	s.calls++
	s.mu.Unlock()
	if k >= len(s.actions) {
		return nil
	}
	open, err := s.f.inbox.OpenDecisions(ctx, it.Number)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.before = append(s.before, len(open))
	s.mu.Unlock()
	a := s.actions[k]
	if a.record != "" {
		return s.f.sched.RecordFailure(ctx, it.Number, a.step, a.record, "")
	}
	_, err = s.f.sched.RunSession(ctx, sched.Request{Spec: session.Spec{Item: it.Number, Role: session.RoleImplementer, Step: a.step}})
	return err
}

func (s *stepper) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// newStepper registers a stepper of actions for the implementing state
// and scripts the runner with the results of its sessions.
func newStepper(f *fixture, actions []action) *stepper {
	s := &stepper{f: f, actions: actions}
	for _, a := range actions {
		if a.record == "" {
			f.runner.script = append(f.runner.script, a.result)
		}
	}
	f.sched.RegisterStep(item.StateImplementing, s.step)
	return s
}

func TestRunSession_CountsTheFailuresOfAStepInARow(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		actions []action
		// decision is whether a session_failed decision is open once every
		// action was carried out, whose evidence then holds want and none
		// of notWant.
		decision bool
		want     []string
		notWant  []string
	}{
		{
			name: "a completed session starts the count again",
			actions: []action{
				{step: "implement", result: failed("a", "/streams/1.jsonl")},
				{step: "implement", result: session.RunResult{Outcome: session.Completed}},
				{step: "implement", result: failed("b", "/streams/3.jsonl")},
				{step: "implement", result: failed("c", "/streams/4.jsonl")},
			},
			decision: true, want: []string{": b\n", ": c\n", "/streams/3.jsonl", "/streams/4.jsonl"}, notWant: []string{": a\n", "/streams/1.jsonl"},
		},
		{
			name: "a failure of another step does not add to the count",
			actions: []action{
				{step: "implement", result: failed("x", "/streams/1.jsonl")},
				{step: "review", result: failed("y", "/streams/2.jsonl")},
			},
		},
		{
			name: "an interrupted session changes nothing",
			actions: []action{
				{step: "implement", result: failed("x", "/streams/1.jsonl")},
				{step: "implement", result: session.RunResult{Outcome: session.Interrupted, Reason: "interrupted"}},
			},
		},
		{
			name: "a failure a package records counts",
			actions: []action{
				{step: "implement", result: failed("a", "/streams/1.jsonl")},
				{step: "implement", record: "gate failed"},
			},
			decision: true, want: []string{": a\n", "gate failed", "/streams/1.jsonl"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, 3)
			s := newStepper(f, tc.actions)
			it := f.in(t, "implementing")

			for range 4 * len(tc.actions) {
				f.drive(t, it.Number, 1)
				if s.count() > len(tc.actions) || len(f.openDecisions(t, it.Number)) > 0 {
					break
				}
			}

			if want := make([]int, len(tc.actions)); !slices.Equal(s.before, want) {
				t.Errorf("decisions open before each step call = %v, want none before any", s.before)
			}
			open := f.openDecisions(t, it.Number)
			if !tc.decision {
				if len(open) != 0 {
					t.Fatalf("%d decisions are open, want none: %+v", len(open), open)
				}
				if s.count() <= len(tc.actions) {
					t.Errorf("the step was called %d times, want it called again after the %d failures", s.count(), len(tc.actions))
				}
				return
			}
			if len(open) != 1 || open[0].Kind != "session_failed" {
				t.Fatalf("open decisions = %+v, want one session_failed", open)
			}
			text := evidenceText(open[0])
			for _, w := range tc.want {
				if !strings.Contains(text, w) {
					t.Errorf("the evidence %q does not hold %q", text, w)
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(text, w) {
					t.Errorf("the evidence %q holds %q", text, w)
				}
			}
		})
	}
}

func TestRunSession_AsksThePersonAfterTheSecondFailureInARow(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 3)
	s := newStepper(f, []action{
		{step: "implement", result: failed("boom", "/streams/first.jsonl")},
		{step: "implement", result: failed("stalled", "/streams/second.jsonl")},
	})
	it := f.in(t, "implementing")

	f.drive(t, it.Number, 4)

	listed := f.decisionsAnswer(t)
	if len(listed) != 1 || listed[0]["kind"] != "session_failed" {
		t.Fatalf("GET /api/v1/decisions lists %v, want one session_failed decision", listed)
	}
	var keys []string
	recommended := ""
	for _, o := range listed[0]["options"].([]any) {
		o := o.(map[string]any)
		keys = append(keys, o["key"].(string))
		if o["recommended"] == true {
			recommended = o["key"].(string)
		}
	}
	if !slices.Equal(keys, []string{"retry", "abandon"}) || recommended != "retry" {
		t.Errorf("the decision's options = %v recommending %q, want [retry abandon] recommending retry", keys, recommended)
	}
	open := f.openDecisions(t, it.Number)
	text := evidenceText(open[0])
	for _, w := range []string{"boom", "stalled", "/streams/first.jsonl", "/streams/second.jsonl"} {
		if !strings.Contains(text, w) {
			t.Errorf("the evidence %q does not hold %q", text, w)
		}
	}
	got := f.get(t, it.Number)
	if got.WaitingOn == nil || got.WaitingOn.ID != open[0].ID {
		t.Errorf("the item waits on %+v, want the decision %d", got.WaitingOn, open[0].ID)
	}
	if got.State != item.StateImplementing {
		t.Errorf("the item is %s, want it still implementing", got.State)
	}

	calls := s.count()
	f.drive(t, it.Number, 3)
	if s.count() != calls {
		t.Errorf("the step was called %d times in three passes with the decision open, want none", s.count()-calls)
	}
}

func TestRunSession_LeavesTheFailuresAsTheyWereAtAnInterruption(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// interrupt ends f's running session of the item n, and returns
		// the fixture the item goes on in, nil when it is no longer.
		interrupt func(t *testing.T, f *fixture, n int64, path string) *fixture
	}{
		{"a pause", func(t *testing.T, f *fixture, n int64, _ string) *fixture {
			if _, err := f.sched.PauseItem(ctx, n); err != nil {
				t.Fatalf("PauseItem: %v", err)
			}
			if _, err := f.sched.ResumeItem(ctx, n); err != nil {
				t.Fatalf("ResumeItem: %v", err)
			}
			return f
		}},
		{"an abandon hook", func(t *testing.T, f *fixture, n int64, _ string) *fixture {
			if _, err := f.items.Abandon(ctx, n, "not wanted"); err != nil {
				t.Fatalf("Abandon: %v", err)
			}
			return nil
		}},
		{"the shutdown step", func(t *testing.T, f *fixture, n int64, path string) *fixture {
			f.sched.Stop()
			if err := f.runner.Interrupt(ctx, n); err != nil {
				t.Fatal(err)
			}
			if err := f.sched.Wait(ctx); err != nil {
				t.Fatalf("Wait: %v", err)
			}
			return f.reopen(t, path)
		}},
		{"the recovery at a start", func(t *testing.T, f *fixture, n int64, path string) *fixture {
			// The daemon died: its session never returned, and the next
			// daemon starts on the store it left.
			return f.reopen(t, path)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := storetest.Path(t)
			f := newFixtureAt(t, path, statstest.NewClock(t0), 3)
			f.items.OnAbandon("sessions", func(ctx context.Context, it item.Item) error { return f.runner.Interrupt(ctx, it.Number) })
			newStepper(f, []action{{step: "implement", result: failed("a", "/streams/a.jsonl")}, {step: "implement", result: blocks}})
			n := f.in(t, item.StateImplementing).Number
			f.passUntil(t, "the second session runs", func() bool { return len(f.runner.started()) == 2 && f.running(t, n) == 1 })

			g := tc.interrupt(t, f, n, path)

			if g == nil {
				g = f
			}
			if got := g.sched.Failures(n, "implement"); got != 1 {
				t.Errorf("the step has %d failures in a row after the interruption, want 1", got)
			}
			if open := g.openDecisions(t, n); len(open) != 0 {
				t.Fatalf("decisions open at the interruption: %+v, want none", open)
			}
			if g.get(t, n).State == item.StateAbandoned {
				return
			}
			g.runner.mu.Lock()
			g.runner.script = nil
			g.runner.mu.Unlock()
			newStepper(g, []action{{step: "implement", result: failed("c", "/streams/c.jsonl")}})
			for range 10 {
				if len(g.openDecisions(t, n)) > 0 {
					break
				}
				g.drive(t, n, 1)
			}
			open := g.openDecisions(t, n)
			if len(open) != 1 || open[0].Kind != sched.KindSessionFailed {
				t.Fatalf("open decisions = %+v, want one session_failed at the second failed session", open)
			}
			text := evidenceText(open[0])
			for _, w := range []string{"failure 1: a\n", "failure 2: c\n", "/streams/a.jsonl", "/streams/c.jsonl"} {
				if !strings.Contains(text, w) {
					t.Errorf("the evidence %q does not hold %q", text, w)
				}
			}
			if strings.Contains(text, "interrupted") || strings.Contains(text, "failure 3") {
				t.Errorf("the evidence %q names more than the two failed sessions", text)
			}
		})
	}
}

func TestRecordFailure_OpensOneDecisionForFailuresAtOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var items *hookedItems
	f := newFixture(t, 3, withHooks(&items))
	n := f.in(t, item.StateImplementing).Number
	if err := f.sched.RecordFailure(ctx, n, "implement", "a", ""); err != nil {
		t.Fatal(err)
	}
	// Each of two failures reads the item for its decision only once the
	// other has come as far, or has had the time to.
	var arrived atomic.Int32
	both := make(chan struct{})
	items.hook(func(h *hookedItems) {
		h.get = func(int64) {
			if arrived.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-time.After(200 * time.Millisecond):
			}
		}
	})

	var failing sync.WaitGroup
	for _, reason := range []string{"b", "c"} {
		failing.Go(func() {
			if err := f.sched.RecordFailure(ctx, n, "implement", reason, ""); err != nil {
				t.Errorf("RecordFailure: %v", err)
			}
		})
	}
	failing.Wait()

	if open := f.openDecisions(t, n); len(open) != 1 {
		t.Errorf("%d decisions open after two failures at once, want one: %+v", len(open), open)
	}
}
