package impl

import (
	"context"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

// SetEvaluation makes s call fn in place of its evaluation of a version of
// an item's change, and returns what it called before.
func SetEvaluation(s *Service, fn func(ctx context.Context, n int64, ch hub.Change) error) func(context.Context, int64, hub.Change) error {
	before := s.evaluate
	s.evaluate = fn
	return before
}

// SetGate makes s call fn in place of its gate of a version of an item's
// change, and returns what it called before.
func SetGate(s *Service, fn func(ctx context.Context, n int64, ch hub.Change) error) func(context.Context, int64, hub.Change) error {
	before := s.gate
	s.gate = fn
	return before
}

// CarryOut calls the handler s registered with the inbox for the kind and
// the answer of the decision d, as the inbox does when it carries the
// answer out.
func CarryOut(ctx context.Context, s *Service, d inbox.Decision) error {
	return s.answered(d.Kind, d.Answer.Option)(ctx, d)
}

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
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		return storeGate(ctx, tx, n, ch.Number, ch.Version, ch.HeadSHA, verdict, "", "")
	})
}

// AddReport stores a check report of the version ch has for the item n as
// one the hub has not taken.
func AddReport(ctx context.Context, s *Service, n int64, ch hub.Change, name, status string) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		return storeReport(ctx, tx, n, Report{Change: ch.Number, Version: ch.Version, Name: name, Status: status})
	})
}

// SettleReports notes every check report of the item n as taken by the
// hub and followed.
func SettleReports(ctx context.Context, s *Service, n int64) error {
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	pending, err := s.reports(ctx, n)
	if err != nil {
		return err
	}
	for _, p := range pending {
		if err := s.reportTaken(ctx, n, it.Thread, p.Report); err != nil {
			return err
		}
		if err := s.reportFollowed(ctx, n, p.Report); err != nil {
			return err
		}
	}
	return nil
}

// Follow does what follows the report r of the item n once the hub took
// it, as a step does that is repeated after the daemon stopped before the
// report was noted as followed.
func Follow(ctx context.Context, s *Service, n int64, r Report) error {
	if follow := s.follower(r.Name); follow != nil {
		return follow(ctx, n, r)
	}
	return nil
}

// OnStored makes s call fn in ReworkUnlessLanding once the findings of
// the item n are stored and before the item is moved, so that a test can
// move the item in between.
func OnStored(s *Service, fn func(n int64)) { s.stored = fn }
