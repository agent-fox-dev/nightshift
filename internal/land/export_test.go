package land

import (
	"context"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

// PolicyHandler is the service's handler of the answer option to a
// policy decision, nil for an option it has none of.
func (s *Service) PolicyHandler(option string) inbox.Handler {
	switch option {
	case OptionAdopt:
		return s.adopt
	case OptionRecheck:
		return s.recheck
	}
	return nil
}

// SetApprovedVersion stores version as the version of the item n the
// person approved.
func (s *Service) SetApprovedVersion(ctx context.Context, n int64, version int) error {
	return s.updateItem(ctx, n, `approved_version = ?`, version)
}

// AbandonHandler is the service's handler of the answer abandon, which
// the decisions of the kinds approval and conflict share.
func (s *Service) AbandonHandler() inbox.Handler { return s.abandon }
