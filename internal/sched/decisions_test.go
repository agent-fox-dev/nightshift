package sched_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/stats/statstest"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

func TestAnswer_CarriesOutTheSchedulersDecisions(t *testing.T) {
	t.Parallel()
	completed := session.RunResult{Outcome: session.Completed, Usage: session.Usage{OutputTokens: 10}}
	for _, tc := range []struct {
		name, kind, option string
	}{
		{name: "session_failed answered retry", kind: sched.KindSessionFailed, option: "retry"},
		{name: "session_limit answered continue", kind: sched.KindSessionLimit, option: "continue"},
		{name: "session_failed answered abandon", kind: sched.KindSessionFailed, option: "abandon"},
		{name: "session_limit answered abandon", kind: sched.KindSessionLimit, option: "abandon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t, 3, func(c *sched.Config) { c.MaxSessions = 2 })
			// The item's directory, which the abandon hooks remove; the
			// session service's hook does it in the daemon.
			dir := filepath.Join(t.TempDir(), "items", "1")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			f.items.OnAbandon("sessions", func(context.Context, item.Item) error { return os.RemoveAll(dir) })
			var actions []action
			if tc.kind == sched.KindSessionFailed {
				for _, reason := range []string{"a", "b", "c", "d"} {
					actions = append(actions, action{step: "implement", result: failed(reason, "/streams/"+reason+".jsonl")})
				}
			} else {
				for range 6 {
					actions = append(actions, action{step: "implement", result: completed})
				}
			}
			s := newStepper(f, actions)
			it := f.in(t, "implementing")
			n := it.Number

			// untilDecision drives passes until a decision other than
			// those seen is open, and returns it.
			seen := map[int64]bool{}
			untilDecision := func(t *testing.T) inbox.Decision {
				t.Helper()
				for range 20 {
					for _, d := range f.openDecisions(t, n) {
						if !seen[d.ID] {
							seen[d.ID] = true
							return d
						}
					}
					f.drive(t, n, 1)
				}
				t.Fatalf("no new decision opened for item %d; open: %+v", n, f.openDecisions(t, n))
				return inbox.Decision{}
			}
			first := untilDecision(t)
			if first.Kind != tc.kind {
				t.Fatalf("the first decision is %s, want %s", first.Kind, tc.kind)
			}
			f.clock.Set(at(1))
			f.answer(t, first.ID, tc.option)
			calls, sessions := s.count(), len(f.runner.started())

			// check asserts what the answer brought about, again after the
			// handler's second call.
			var check func(t *testing.T)
			switch tc.option {
			case "retry":
				// The first pass calls the step, which asks; the next one
				// starts its session.
				f.drive(t, n, 2)
				if got := len(f.runner.started()); got <= sessions {
					t.Fatalf("no session started in the two passes after retry")
				}
				second := untilDecision(t)
				check = func(t *testing.T) {
					t.Helper()
					open := f.openDecisions(t, n)
					if len(open) != 1 || open[0].ID != second.ID || open[0].Kind != sched.KindSessionFailed {
						t.Fatalf("open decisions = %+v, want the second session_failed %d alone", open, second.ID)
					}
					text := evidenceText(open[0])
					for _, w := range []string{": c\n", ": d\n"} {
						if !strings.Contains(text, w) {
							t.Errorf("the second decision's evidence %q does not hold %q", text, w)
						}
					}
					if got := f.sched.Failures(n, "implement"); got != 2 {
						t.Errorf("the step has %d failures in a row, want 2", got)
					}
				}
			case "continue":
				second := untilDecision(t)
				check = func(t *testing.T) {
					t.Helper()
					if got := len(f.runner.started()) - sessions; got != 2 {
						t.Errorf("%d sessions started after continue, want items.max_sessions (2)", got)
					}
					open := f.openDecisions(t, n)
					if len(open) != 1 || open[0].ID != second.ID || open[0].Kind != sched.KindSessionLimit {
						t.Fatalf("open decisions = %+v, want the second session_limit %d alone", open, second.ID)
					}
				}
			case "abandon":
				f.drive(t, n, 3)
				check = func(t *testing.T) {
					t.Helper()
					if got := f.get(t, n); got.State != item.StateAbandoned {
						t.Errorf("the item is %s, want abandoned", got.State)
					}
					if _, err := os.Stat(dir); !os.IsNotExist(err) {
						t.Errorf("the item's directory: %v, want it removed", err)
					}
					if s.count() != calls {
						t.Errorf("the step was called %d times after the abandon, want none", s.count()-calls)
					}
				}
			}
			check(t)

			again, err := f.inbox.Decision(ctx, first.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.sched.Handler(tc.kind, tc.option)(ctx, again); err != nil {
				t.Fatalf("the handler's second call: %v", err)
			}
			f.drive(t, n, 3)
			check(t)
		})
	}
}

func TestAnswer_HoldsTheAnswerOfAPausedItemUntilItsResume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	completed := session.RunResult{Outcome: session.Completed}
	for _, tc := range []struct {
		name, kind, option string
		// restart closes the store and builds a new scheduler over it
		// between the answer and the resume.
		restart bool
	}{
		{name: "session_failed answered abandon", kind: sched.KindSessionFailed, option: "abandon"},
		{name: "session_failed answered retry", kind: sched.KindSessionFailed, option: "retry"},
		{name: "session_limit answered continue across a restart", kind: sched.KindSessionLimit, option: "continue", restart: true},
		{name: "session_failed answered retry across a restart", kind: sched.KindSessionFailed, option: "retry", restart: true},
		{name: "session_failed answered abandon across a restart", kind: sched.KindSessionFailed, option: "abandon", restart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := storetest.Path(t)
			limit := func(c *sched.Config) { c.MaxSessions = 2 }
			f := newFixtureAt(t, path, statstest.NewClock(t0), 3, limit)
			var actions []action
			if tc.kind == sched.KindSessionFailed {
				actions = []action{{step: "implement", result: failed("a", "")}, {step: "implement", result: failed("b", "")}}
			} else {
				actions = []action{{step: "implement", result: completed}, {step: "implement", result: completed}, {step: "implement", result: completed}}
			}
			newStepper(f, actions)
			n := f.in(t, item.StateImplementing).Number
			for range 10 {
				if len(f.openDecisions(t, n)) > 0 {
					break
				}
				f.drive(t, n, 1)
			}
			open := f.openDecisions(t, n)
			if len(open) != 1 || open[0].Kind != tc.kind {
				t.Fatalf("open decisions = %+v, want one %s", open, tc.kind)
			}
			if _, err := f.sched.PauseItem(ctx, n); err != nil {
				t.Fatalf("PauseItem: %v", err)
			}
			f.clock.Set(at(1))

			f.answer(t, open[0].ID, tc.option)

			sessions := len(f.runner.started())
			f.drive(t, n, 3)
			if got := f.get(t, n).State; got != item.StateImplementing {
				t.Errorf("the paused item is %s after the answer, want it still implementing", got)
			}
			if got := len(f.runner.started()); got != sessions {
				t.Errorf("%d sessions started for the paused item after the answer, want none", got-sessions)
			}
			failures := 0
			if tc.kind == sched.KindSessionFailed {
				failures = 2
			}
			if got := f.sched.Failures(n, "implement"); got != failures {
				t.Errorf("the step has %d failures in a row while its item is paused, want the %d from before the answer", got, failures)
			}
			if tc.restart {
				f = f.reopen(t, path, limit)
				sessions = 0
			}
			s := newStepper(f, []action{{step: "implement", result: completed}})

			if _, err := f.sched.ResumeItem(ctx, n); err != nil {
				t.Fatalf("ResumeItem: %v", err)
			}

			if tc.option == "retry" {
				if got := f.sched.Failures(n, "implement"); got != 0 {
					t.Errorf("the step has %d failures in a row once the resume carried out retry, want 0", got)
				}
			}
			f.drive(t, n, 3)
			if tc.option == "abandon" {
				if got := f.get(t, n).State; got != item.StateAbandoned {
					t.Errorf("the item is %s after the resume, want abandoned", got)
				}
				return
			}
			if s.count() == 0 || len(f.runner.started()) <= sessions {
				t.Errorf("after the resume the step was called %d times and %d sessions started, want the step called and a session started",
					s.count(), len(f.runner.started())-sessions)
			}
		})
	}
}

// heldDecision walks a new item to implementing, fails its step implement
// twice and pauses it, and returns the item's number and the session_failed
// decision that is open then.
func heldDecision(t *testing.T, f *fixture) (int64, inbox.Decision) {
	t.Helper()
	newStepper(f, []action{{step: "implement", record: "a"}, {step: "implement", record: "b"}})
	n := f.in(t, item.StateImplementing).Number
	for range 10 {
		if len(f.openDecisions(t, n)) > 0 {
			break
		}
		f.drive(t, n, 1)
	}
	open := f.openDecisions(t, n)
	if len(open) != 1 || open[0].Kind != sched.KindSessionFailed {
		t.Fatalf("open decisions = %+v, want one session_failed", open)
	}
	if _, err := f.sched.PauseItem(context.Background(), n); err != nil {
		t.Fatalf("PauseItem: %v", err)
	}
	return n, open[0]
}

func TestAnswer_CarriesOutTheHeldAnswersInTheOrderAnswered(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// retryFirst answers retry before abandon.
		retryFirst bool
		// failures is the step's failures in a row when the item is
		// abandoned.
		failures int
	}{
		{"retry, then abandon", true, 0},
		{"abandon, then retry", false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, 3)
			n, retried := heldDecision(t, f)
			abandoned, err := f.sched.OpenSessionFailed(ctx, n, "review", []sched.Failure{{Reason: "c"}, {Reason: "d"}})
			if err != nil {
				t.Fatal(err)
			}
			failures := -1
			f.items.OnAbandon("counts", func(context.Context, item.Item) error {
				failures = f.sched.Failures(n, "implement")
				return nil
			})
			answers := []struct {
				id     int64
				option string
			}{{retried.ID, "retry"}, {abandoned.ID, "abandon"}}
			if !tc.retryFirst {
				slices.Reverse(answers)
			}
			for i, a := range answers {
				f.clock.Set(at(i + 1))
				f.answer(t, a.id, a.option)
			}
			if failures != -1 || f.sched.Failures(n, "implement") != 2 {
				t.Fatalf("an answer was carried out while the item is paused")
			}

			if _, err := f.sched.ResumeItem(ctx, n); err != nil {
				t.Fatalf("ResumeItem: %v", err)
			}

			if got := f.get(t, n).State; got != item.StateAbandoned {
				t.Fatalf("the item is %s after the resume, want abandoned", got)
			}
			if failures != tc.failures {
				t.Errorf("the step had %d failures in a row when the item was abandoned, want %d", failures, tc.failures)
			}
		})
	}
}

func TestResumeItem_CarriesOutTheHeldAnswersBeforeTheItemsStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, option := range []string{"abandon", "retry"} {
		t.Run(option, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, 3)
			n, d := heldDecision(t, f)
			f.clock.Set(at(1))
			f.answer(t, d.ID, option)
			s := newStepper(f, []action{{step: "implement", result: failed("c", "")}})
			// Passes run as soon as the item's flag is cleared.
			f.sched.OnResume(func(context.Context, item.Item) error {
				f.drive(t, n, 2)
				return nil
			})

			if _, err := f.sched.ResumeItem(ctx, n); err != nil {
				t.Fatalf("ResumeItem: %v", err)
			}

			f.drive(t, n, 3)
			if option == "abandon" {
				if got := f.get(t, n).State; got != item.StateAbandoned {
					t.Errorf("the item is %s after the resume, want abandoned", got)
				}
				if s.count() != 0 || len(f.runner.started()) != 0 {
					t.Errorf("the step was called %d times and %d sessions started before the held abandon was carried out, want neither",
						s.count(), len(f.runner.started()))
				}
				return
			}
			if got := f.sched.Failures(n, "implement"); s.count() == 0 || got != 1 {
				t.Errorf("the step was called %d times and has %d failures in a row, want it called and the one failure since the retry", s.count(), got)
			}
			if open := f.openDecisions(t, n); len(open) != 0 {
				t.Errorf("decisions open after one failure since the retry: %+v, want none", open)
			}
		})
	}
}

func TestPass_CarriesOutTheHeldAnswersAResumeLeft(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// leave resumes the item n so that its held answer stays, and
		// returns the fixture it goes on in and what lets the answer be
		// carried out.
		leave func(t *testing.T, f *fixture, items **hookedItems, n int64, path string) (*fixture, func())
	}{
		{"a daemon that died once the flag was cleared", func(t *testing.T, f *fixture, items **hookedItems, n int64, path string) (*fixture, func()) {
			if _, err := f.store.DB().Exec(`DELETE FROM sched_paused_items WHERE item = ?`, n); err != nil {
				t.Fatal(err)
			}
			return f.reopen(t, path, withHooks(items)), func() {}
		}},
		{"a handler that failed at the resume", func(t *testing.T, f *fixture, items **hookedItems, n int64, _ string) (*fixture, func()) {
			h := *items
			h.hook(func(h *hookedItems) { h.abandon = func() error { return errors.New("the store is busy") } })
			if _, err := f.sched.ResumeItem(ctx, n); err != nil {
				t.Fatalf("ResumeItem: %v", err)
			}
			return f, func() { h.hook(func(h *hookedItems) { h.abandon = nil }) }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := storetest.Path(t)
			var items *hookedItems
			f := newFixtureAt(t, path, statstest.NewClock(t0), 3, withHooks(&items))
			n, d := heldDecision(t, f)
			f.clock.Set(at(1))
			f.answer(t, d.ID, "abandon")

			f, mend := tc.leave(t, f, &items, n, path)

			s := newStepper(f, []action{{step: "implement", result: blocks}})
			if f.sched.Paused(n) {
				t.Fatal("the item is still paused")
			}
			mend()
			f.passUntil(t, "the held abandon is carried out", func() bool { return f.get(t, n).State == item.StateAbandoned })
			if s.count() != 0 || len(f.runner.started()) != 0 {
				t.Errorf("the step was called %d times and %d sessions started before the held abandon was carried out, want neither",
					s.count(), len(f.runner.started()))
			}
		})
	}
}

func TestPass_HoldsAnItemWhoseAnswerIsNotCarriedOutYet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	completed := session.RunResult{Outcome: session.Completed}
	for _, tc := range []struct {
		name, kind, option string
		// added is whether another service added the option to the kind,
		// and carries it out with a handler of its own.
		added bool
	}{
		{"session_failed answered retry", sched.KindSessionFailed, "retry", false},
		{"session_limit answered continue", sched.KindSessionLimit, "continue", false},
		{"a decision another service opened answered", "test", "yes", false},
		{"session_failed answered an option another service added", sched.KindSessionFailed, "elsewhere", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, 3, func(c *sched.Config) { c.MaxSessions = 2 })
			if tc.added {
				if err := f.inbox.AddOption(tc.kind, inbox.Option{Key: tc.option, Does: "handled elsewhere"}); err != nil {
					t.Fatal(err)
				}
				f.inbox.OnAnswer(tc.kind, tc.option, func(context.Context, inbox.Decision) error { return nil })
			}
			var actions []action
			switch tc.kind {
			case sched.KindSessionFailed:
				actions = []action{{step: "implement", record: "a"}, {step: "implement", record: "b"}}
			case sched.KindSessionLimit:
				actions = []action{{step: "implement", result: completed}, {step: "implement", result: completed}, {step: "implement", result: completed}}
			}
			newStepper(f, actions)
			it := f.in(t, item.StateImplementing)
			n := it.Number
			if tc.kind == "test" {
				if _, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: tc.kind, Thread: it.Thread, Question: "Go on?", Recommended: "yes"}); err != nil {
					t.Fatal(err)
				}
			}
			for range 10 {
				if len(f.openDecisions(t, n)) > 0 {
					break
				}
				f.drive(t, n, 1)
			}
			open := f.openDecisions(t, n)
			if len(open) != 1 || open[0].Kind != tc.kind {
				t.Fatalf("open decisions = %+v, want one %s", open, tc.kind)
			}
			f.runner.mu.Lock()
			f.runner.script = nil
			f.runner.mu.Unlock()
			s := newStepper(f, []action{{step: "implement", result: blocks}})
			sessions := len(f.runner.started())
			f.clock.Set(at(1))

			// The answer is stored; the inbox has not come to it yet.
			f.answerOnly(t, open[0].ID, tc.option)

			f.ask(t, ctx, n, sched.ClassRepair)
			f.drive(t, n, 3)
			if s.count() != 0 || len(f.runner.started()) != sessions {
				t.Errorf("with the answer not carried out the step was called %d times and %d sessions started, want neither",
					s.count(), len(f.runner.started())-sessions)
			}
			if got, want := f.sched.Waiting(n), fmt.Sprintf("the carrying out of decision %d", open[0].ID); got != want {
				t.Errorf("Waiting = %q, want %q", got, want)
			}

			if err := f.inbox.Dispatch(ctx); err != nil {
				t.Fatal(err)
			}
			f.passUntil(t, "the step is called and a session starts", func() bool { return s.count() > 0 && len(f.runner.started()) > sessions })
		})
	}
}
