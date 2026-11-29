package impl

import (
	"context"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
)

// SetEvaluation makes s call fn in place of its evaluation of a version of
// an item's change, and returns what it called before.
func SetEvaluation(s *Service, fn func(ctx context.Context, n int64, ch hub.Change) error) func(context.Context, int64, hub.Change) error {
	before := s.evaluate
	s.evaluate = fn
	return before
}

// SetGate makes s call fn in place of its gate of a version of an item's
// change.
func SetGate(s *Service, fn func(ctx context.Context, n int64, ch hub.Change) error) { s.gate = fn }

// SetReport makes s call fn in place of sending the check reports of an
// item the hub has not taken.
func SetReport(s *Service, fn func(ctx context.Context, n int64) error) { s.report = fn }

// MarkEvaluated notes the version ch has as one s evaluated for the item
// n.
func MarkEvaluated(ctx context.Context, s *Service, n int64, ch hub.Change) error {
	return s.setEvaluated(ctx, n, ch.Number, ch.Version, ch.HeadSHA)
}

// StoreGate stores the verdict of the gate on the version ch has for the
// item n: passed, or failed.
func StoreGate(ctx context.Context, s *Service, n int64, ch hub.Change, passed bool) error {
	verdict := gateFailed
	if passed {
		verdict = gatePassed
	}
	return s.setGate(ctx, n, ch.Number, ch.Version, ch.HeadSHA, verdict, "", "")
}

// AddReport stores a check report of the version ch has for the item n as
// one the hub has not taken.
func AddReport(ctx context.Context, s *Service, n int64, ch hub.Change, name, status string) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO impl_checks (item, change_number, version, name, status) VALUES (?, ?, ?, ?, ?)`,
			n, ch.Number, ch.Version, name, status)
		return err
	})
}

// SettleReports notes every check report of the item n as taken by the
// hub and followed.
func SettleReports(ctx context.Context, s *Service, n int64) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE impl_checks SET taken = 1, followed = 1 WHERE item = ?`, n)
		return err
	})
}
