package rule

import "context"

// Revised puts the proposed rule of the decision id back to writing, as
// the answer revise to its rule decision does, keeping its change.
func (s *Service) Revised(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE rules SET state = 'writing' WHERE decision = ?`, id)
	return err
}
