package plan

import (
	"context"

	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// Planned stores what the planner's completed session res left on the
// fork of it, as the step does after a planner session of its own, for
// the tests of a later result of one item.
func (s *Service) Planned(ctx context.Context, it item.Item, res session.RunResult) error {
	return s.planned(ctx, it, res, nil)
}
