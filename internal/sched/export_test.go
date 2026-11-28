package sched

import (
	"context"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

// Pass runs one pass, for the tests that drive the passes themselves.
func (s *Scheduler) Pass(ctx context.Context) { s.pass(ctx) }

// Queued is how many requests wait for their start.
func (s *Scheduler) Queued() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue)
}

// QueuedFor is how many requests of the item n wait for their start.
func (s *Scheduler) QueuedFor(n int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, r := range s.queue {
		if r.Item == n {
			count++
		}
	}
	return count
}

// Stepping reports whether the step of the item n runs.
func (s *Scheduler) Stepping(n int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.stepping[n]
	return ok
}

// TokensOn is the workspace slug's count of the local day of t.
func (s *Scheduler) TokensOn(slug string, t time.Time) int64 {
	n, err := s.tokensOn(context.Background(), slug, t)
	if err != nil {
		panic(err)
	}
	return n
}

// Handler is the scheduler's handler of the answer option to a decision
// of kind.
func (s *Scheduler) Handler(kind, option string) inbox.Handler {
	switch {
	case kind == KindSessionFailed && option == "retry":
		return s.answerRetry
	case kind == KindSessionLimit && option == "continue":
		return s.answerContinue
	case option == "abandon":
		return s.answerAbandon
	}
	return nil
}

// Failures is the number of failures in a row of the item n's step.
func (s *Scheduler) Failures(n int64, step string) int {
	var count int
	if err := s.c.Log.Tx(context.Background(), func(tx *event.Tx) error {
		return tx.QueryRowContext(tx.Context(), `SELECT COUNT(*) FROM sched_failures WHERE item = ? AND step = ?`, n, step).Scan(&count)
	}); err != nil {
		panic(err)
	}
	return count
}

// AbandonGrace is how long an abandon that did not go through holds its
// item.
const AbandonGrace = abandonGrace
