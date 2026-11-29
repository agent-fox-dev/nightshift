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

// OnReleaseWait makes fn be called with the item n whenever a report of
// its release check waits for another one to end.
func (s *Service) OnReleaseWait(fn func(n int64)) { s.releases.Waiting = fn }

// StopAfterOpeningApproval leaves the approval decision id as a daemon
// that stopped between its open and its keeping leaves it.
func (s *Service) StopAfterOpeningApproval(ctx context.Context, id int64) error {
	db := s.cfg.Store.DB()
	if _, err := db.ExecContext(ctx, `INSERT INTO land_approval_requests (item, workspace, change_number, version, owner)
		SELECT item, workspace, change_number, version, owner FROM land_approvals WHERE decision = ?`, id); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `DELETE FROM land_approvals WHERE decision = ?`, id)
	return err
}
