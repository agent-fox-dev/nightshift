package health

import "context"

// CloseIncident closes the open incident of the workspace slug, as the
// repair that makes it green again does.
func (s *Service) CloseIncident(ctx context.Context, slug string) error {
	_, err := s.cfg.Store.DB().ExecContext(ctx, `UPDATE health_incidents SET phase = ? WHERE workspace = ? AND phase <> ?`,
		PhaseClosed, slug, PhaseClosed)
	return err
}
