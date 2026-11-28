package plan

import (
	"context"
	"slices"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// Reopen brings the plan of the item n back before the person, for
// reason, after it was approved: what was approved did not hold, as when
// the landed change was reverted. The item moves to awaiting_approval,
// whose step opens a plan decision that shows what the first one showed,
// built from the kept package, the item's change and the stored verdict,
// and then the entries of extra, in order, with revise recommended. It is
// opened whether or not the plan needed an approval: the person should
// see why it came back before it is tried again.
//
// An item without a kept package is ErrNotFound. A state from which the
// item cannot move to awaiting_approval is the item service's error.
// Either leaves the item and its plan as they were.
func (s *Service) Reopen(ctx context.Context, n int64, reason string, extra []Evidence) error {
	if _, err := s.Kept(ctx, n); err != nil {
		return err
	}
	it, err := s.item(ctx, n)
	if err != nil {
		return err
	}
	// The plan is marked before the item moves: the step of
	// awaiting_approval may be called as soon as the item is there, and
	// must find what the decision shows. An answer or a decision the plan
	// still holds, which a daemon that died while it carried an approval
	// out left, is of the plan as it was approved, and would be carried
	// out again.
	var before Plan
	_, err = s.update(ctx, it, func(_ *event.Tx, p *Plan) error {
		before = *p
		p.Phase, p.Reopened = PhaseEnded, true
		p.Evidence, p.Answer, p.Decision = slices.Clone(extra), nil, 0
		return nil
	})
	if err != nil {
		return err
	}
	if _, err := s.items.Transition(ctx, n, item.StateAwaitingApproval, reason); err != nil {
		// The move was refused: the plan is again what it was.
		if _, undo := s.update(ctx, it, func(_ *event.Tx, p *Plan) error {
			*p = before
			return nil
		}); undo != nil {
			return undo
		}
		return err
	}
	return nil
}
