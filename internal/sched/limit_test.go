package sched_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// ran is a session a limit test runs: its role, outcome and tokens.
type ran struct {
	role    string
	outcome string
	tokens  int64
}

func impl(outcome string, tokens int64) ran { return ran{session.RoleImplementer, outcome, tokens} }

// runOne asks for a session of the item n in role that ends with res,
// runs passes until the request returned, and returns its error.
func (f *fixture) runOne(t *testing.T, n int64, role string, res session.RunResult) error {
	t.Helper()
	f.runner.mu.Lock()
	f.runner.script = []session.RunResult{res}
	f.runner.mu.Unlock()
	errc := make(chan error, 1)
	go func() {
		_, err := f.sched.RunSession(context.Background(), sched.Request{Spec: session.Spec{Item: n, Role: role, Step: "implement"}})
		errc <- err
	}()
	var err error
	f.passUntil(t, fmt.Sprintf("the %s request of item %d returns", role, n), func() bool {
		select {
		case err = <-errc:
			return true
		default:
			return false
		}
	})
	f.runner.mu.Lock()
	f.runner.script = nil
	f.runner.mu.Unlock()
	return err
}

func TestRunSession_RefusesASessionAtTheLimitPerItem(t *testing.T) {
	t.Parallel()
	planner := ran{session.RolePlanner, session.Completed, 5}
	for _, tc := range []struct {
		name string
		// before run while the item is planning, after once it is ready;
		// with answer, a decision of the item is then answered, and then
		// run after it.
		before, after []ran
		answer        bool
		then          []ran
		// role is the role of the request that follows them.
		role    string
		refused bool
		// listed is what the session_limit decision's evidence holds.
		listed []string
	}{
		{
			name:  "the request after three implementer and reviewer sessions",
			after: []ran{impl(session.Completed, 100), {session.RoleReviewer, session.Failed, 200}, impl(session.Completed, 300)},
			role:  session.RoleImplementer, refused: true,
			listed: []string{"implementer session-1, completed, 100 tokens", "reviewer session-2, failed, 200 tokens",
				"implementer session-3, completed, 300 tokens"},
		},
		{
			name:  "a planner request is not refused",
			after: []ran{impl(session.Completed, 1), impl(session.Completed, 1), impl(session.Completed, 1)},
			role:  session.RolePlanner,
		},
		{
			name:   "planner sessions are not counted",
			before: []ran{planner, planner},
			after:  []ran{planner, planner, planner},
			role:   session.RoleImplementer,
		},
		{
			name:   "sessions before the item became ready are not counted",
			before: []ran{impl(session.Completed, 1), impl(session.Completed, 1), impl(session.Completed, 1)},
			role:   session.RoleImplementer,
		},
		{
			name:   "an answer to a decision of the item starts the count again",
			after:  []ran{impl(session.Completed, 1), impl(session.Completed, 1), impl(session.Completed, 1)},
			answer: true,
			then:   []ran{impl(session.Completed, 1), impl(session.Completed, 1)},
			role:   session.RoleImplementer,
		},
		{
			name:  "an interrupted session is counted",
			after: []ran{impl(session.Completed, 1), impl(session.Interrupted, 2), impl(session.Completed, 3)},
			role:  session.RoleImplementer, refused: true,
			listed: []string{"implementer session-2, interrupted, 2 tokens"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t, 3, func(c *sched.Config) { c.MaxSessions = 3 })
			it := f.in(t, "planning")
			n := it.Number
			minute := 1
			runAll := func(sessions []ran) {
				t.Helper()
				for _, r := range sessions {
					f.clock.Set(at(minute))
					minute++
					if err := f.runOne(t, n, r.role, session.RunResult{Outcome: r.outcome, Usage: session.Usage{OutputTokens: r.tokens}}); err != nil {
						t.Fatalf("the %s session %d: %v, want it started", r.role, minute-1, err)
					}
				}
			}
			runAll(tc.before)
			f.clock.Set(at(minute))
			minute++
			f.walk(t, n, "ready")
			runAll(tc.after)
			if tc.answer {
				d, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: "test", Thread: it.Thread, Question: "Go on?", Recommended: "yes"})
				if err != nil {
					t.Fatal(err)
				}
				f.clock.Set(at(minute))
				minute++
				if _, err := f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: "yes"}); err != nil {
					t.Fatal(err)
				}
				if err := f.inbox.Dispatch(ctx); err != nil {
					t.Fatal(err)
				}
			}
			runAll(tc.then)

			f.clock.Set(at(minute))
			started := len(f.runner.started())
			err := f.runOne(t, n, tc.role, session.RunResult{Outcome: session.Completed})
			if !tc.refused {
				if err != nil || len(f.runner.started()) != started+1 {
					t.Fatalf("the request returned %v and %d sessions started, want it started", err, len(f.runner.started())-started)
				}
				if open := f.openDecisions(t, n); len(open) != 0 {
					t.Errorf("open decisions = %+v, want none", open)
				}
				return
			}
			if !errors.Is(err, sched.ErrNotStarted) {
				t.Fatalf("the request returned %v, want sched.ErrNotStarted", err)
			}
			for range 2 {
				if err := f.runOne(t, n, tc.role, session.RunResult{Outcome: session.Completed}); !errors.Is(err, sched.ErrNotStarted) {
					t.Fatalf("a further request returned %v, want sched.ErrNotStarted", err)
				}
			}
			if got := len(f.runner.started()); got != started {
				t.Errorf("%d sessions started at the limit, want none", got-started)
			}
			open := f.openDecisions(t, n)
			if len(open) != 1 || open[0].Kind != sched.KindSessionLimit {
				t.Fatalf("open decisions = %+v, want one session_limit", open)
			}
			var keys []string
			for _, o := range open[0].Options {
				keys = append(keys, o.Key)
			}
			if strings.Join(keys, ",") != "continue,abandon" || open[0].Recommended != "continue" {
				t.Errorf("the decision's options = %v recommending %q, want [continue abandon] recommending continue", keys, open[0].Recommended)
			}
			text := evidenceText(open[0])
			if got := strings.Count(text, "\n"); got != 3 {
				t.Errorf("the evidence %q lists %d sessions, want 3", text, got)
			}
			for _, w := range tc.listed {
				if !strings.Contains(text, w) {
					t.Errorf("the evidence %q does not hold %q", text, w)
				}
			}
		})
	}
}

func TestRunSession_CountsTheRequestsThatWaitAtTheLimitPerItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, 1, func(c *sched.Config) { c.MaxSessions = 2 })
	n := f.in(t, "ready").Number
	if err := f.runOne(t, n, session.RoleImplementer, session.RunResult{Outcome: session.Completed}); err != nil {
		t.Fatal(err)
	}
	other := f.in(t, "new").Number
	f.ask(t, ctx, other, sched.ClassItem)
	f.passUntil(t, "the other item's session takes the place", func() bool { return len(f.runner.started()) == 2 })

	// The item's second session waits for the place; one that gives up
	// leaves its turn to the next.
	gone, cancel := context.WithCancel(ctx)
	waiting := f.ask(t, gone, n, sched.ClassItem)
	cancel()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled request returned %v, want context.Canceled", err)
	}
	f.ask(t, ctx, n, sched.ClassItem)

	third := f.request(ctx, n)

	if err := f.returns(t, "the request beyond the limit returns", third); !errors.Is(err, sched.ErrNotStarted) {
		t.Errorf("the request asked with one session started and one waiting returned %v, want sched.ErrNotStarted at max_sessions 2", err)
	}
	if open := f.openDecisions(t, n); len(open) != 1 || open[0].Kind != sched.KindSessionLimit {
		t.Errorf("open decisions = %+v, want one session_limit", open)
	}
}
