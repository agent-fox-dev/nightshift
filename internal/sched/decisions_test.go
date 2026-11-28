package sched_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

func TestAnswer_CarriesOutTheSchedulersDecisions(t *testing.T) {
	t.Parallel()
	completed := session.RunResult{Outcome: session.Completed, Tokens: 10}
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := storetest.Path(t)
			limit := func(c *sched.Config) { c.MaxSessions = 2 }
			f := newFixtureAt(t, path, &clock{now: t0}, 3, limit)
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
			if tc.restart {
				f = f.reopen(t, path, limit)
				sessions = 0
			}
			s := newStepper(f, []action{{step: "implement", result: completed}})

			if _, err := f.sched.ResumeItem(ctx, n); err != nil {
				t.Fatalf("ResumeItem: %v", err)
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
