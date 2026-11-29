package impl

import (
	"context"

	"github.com/agent-fox-dev/nightshift/internal/hub"
)

// SetEvaluation makes s call fn in place of its evaluation of a version of
// an item's change, and returns what it called before.
func SetEvaluation(s *Service, fn func(ctx context.Context, n int64, ch hub.Change) error) func(context.Context, int64, hub.Change) error {
	before := s.evaluate
	s.evaluate = fn
	return before
}
