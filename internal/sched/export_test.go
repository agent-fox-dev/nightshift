package sched

import "context"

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
