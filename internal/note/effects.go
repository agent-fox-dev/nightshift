package note

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/plan"
)

const (
	// ReasonSuperseded is why a note closes a decision: the plan or the
	// version it asks about is the one no longer.
	ReasonSuperseded = "superseded by a note"
	// SummaryWithdrawn is the summary of the release check a note to a
	// landing item has reported failed.
	SummaryWithdrawn = "note from the owner"
)

// sendBack is Add for the item it in awaiting_approval: the note is
// stored and the plan sent back with it, which makes the note a pending
// finding of the person for the planner's revision and moves the item to
// planning; every plan decision of the item is closed as superseded by a
// note, and the note is appended last. A plan whose decision the person
// answered is the planner's ErrAnswered, a 409: the answer decides, and
// the note is sent again once it is carried out. A send back that fails
// removes the note and closes nothing.
func (s *Service) sendBack(ctx context.Context, it item.Item, text string) (Note, error) {
	nt, err := s.store(ctx, it.Number, text)
	if err != nil {
		return Note{}, err
	}
	if err := s.planner.ReviseWith(ctx, it.Number, text, ReasonSuperseded); err != nil {
		s.remove(ctx, nt)
		return Note{}, err
	}
	// The planning closes its decisions itself; one it left open asks
	// about the plan no longer, and would hold the item.
	if err := s.closeOpen(ctx, it.Number, plan.DecisionKind); err != nil {
		fmt.Fprintf(s.logger, "item %d: closing its plan decisions after note %d: %v\n", it.Number, nt.ID, err)
	}
	if err := s.keep(ctx, it, nt, ToPlanner); err != nil {
		return Note{}, err
	}
	return nt, nil
}

// withdraw is Add for the item it in landing. The landing is withdrawn
// first, before anything is stored (withdrawLanding). Then the note is
// stored and reworked (reworkWithdrawn).
func (s *Service) withdraw(ctx context.Context, it item.Item, text string) (Note, error) {
	if err := s.withdrawLanding(ctx, it.Number); err != nil {
		return Note{}, err
	}
	nt, err := s.store(ctx, it.Number, text)
	if err != nil {
		return Note{}, err
	}
	return s.reworkWithdrawn(ctx, it, nt)
}

// withdrawLanding withdraws the landing of the item n: the release check
// is reported failed with SummaryWithdrawn once no land of the item is
// being answered, so the version that waited does not land. A change
// that landed is ErrLanded, as for an item that is verifying; a
// withdrawal that fails otherwise is the hub's error, a 503 or a 502.
func (s *Service) withdrawLanding(ctx context.Context, n int64) error {
	if err := s.lander.Withdraw(ctx, n, SummaryWithdrawn); err != nil {
		if errors.Is(err, land.ErrLanded) {
			return landed(n)
		}
		message, _, _ := strings.Cut(err.Error(), "\n")
		return &failure{is: errHub, message: message}
	}
	return nil
}

// reworkWithdrawn hands the stored note nt of the item it, whose landing
// was withdrawn, to the implementer as a rework, which moves the item to
// implementing, and closes every open decision of the item as superseded
// by a note: the scheduler calls no step of an item that waits on one,
// and an approval asks about the version being reworked. A rework that
// fails removes the note and closes nothing; the withdrawal stays.
func (s *Service) reworkWithdrawn(ctx context.Context, it item.Item, nt Note) (Note, error) {
	if err := s.implementer.Rework(ctx, it.Number, []impl.Finding{finding(nt)}); err != nil {
		s.remove(ctx, nt)
		return Note{}, err
	}
	if err := s.closeOpen(ctx, it.Number, ""); err != nil {
		fmt.Fprintf(s.logger, "item %d: closing its decisions after note %d: %v\n", it.Number, nt.ID, err)
	}
	if err := s.keep(ctx, it, nt, ToImplementer); err != nil {
		return Note{}, err
	}
	return nt, nil
}

// closeOpen closes every open decision of the item n of the kind kind,
// of every kind for an empty one, as superseded by a note. One the person
// answered or that was closed in between is left as it is.
func (s *Service) closeOpen(ctx context.Context, n int64, kind string) error {
	open, err := s.inbox.OpenDecisions(ctx, n)
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range open {
		if kind != "" && d.Kind != kind {
			continue
		}
		if _, err := s.inbox.Close(ctx, d.ID, ReasonSuperseded); err != nil && !errors.Is(err, inbox.ErrNotOpen) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// landed is ErrLanded for the item n.
func landed(n int64) error {
	return &failure{is: ErrLanded, message: fmt.Sprintf("item %d has landed; create a new item", n)}
}
