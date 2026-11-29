package note

import (
	"context"
	"errors"
	"fmt"
	"math"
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
	// everyKind is the kind of closeOpen that closes a decision of any
	// kind.
	everyKind = "*"
)

// sendBack is Add for the item it in awaiting_approval: the note is
// stored and the plan sent back with it, which makes the note a pending
// finding of the person for the planner's revision and moves the item to
// planning; every plan decision of the item is closed as superseded by a
// note, and the note is appended last. A plan whose decision the person
// answered is the planner's ErrAnswered, a 409: the answer decides, and
// the note is sent again once it is carried out. A send back that fails
// removes the note and closes nothing; a close that fails is kept with
// the note and tried again (closeLeft).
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
	closes := ""
	if err := s.closeOpen(ctx, it.Number, plan.DecisionKind, math.MaxInt64); err != nil {
		fmt.Fprintf(s.logger, "item %d: closing its plan decisions after note %d: %v\n", it.Number, nt.ID, err)
		closes = plan.DecisionKind
	}
	if err := s.keep(ctx, it, nt, ToPlanner, closes); err != nil {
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
// fails removes the note and closes nothing; the withdrawal stays. A
// close that fails is kept with the note and tried again (closeLeft), so
// that the decision does not hold the rework.
func (s *Service) reworkWithdrawn(ctx context.Context, it item.Item, nt Note) (Note, error) {
	if err := s.implementer.Rework(ctx, it.Number, []impl.Finding{finding(nt)}); err != nil {
		s.remove(ctx, nt)
		return Note{}, err
	}
	closes := ""
	if err := s.closeOpen(ctx, it.Number, everyKind, math.MaxInt64); err != nil {
		fmt.Fprintf(s.logger, "item %d: closing its decisions after note %d: %v\n", it.Number, nt.ID, err)
		closes = everyKind
	}
	if err := s.keep(ctx, it, nt, ToImplementer, closes); err != nil {
		return Note{}, err
	}
	return nt, nil
}

// closeOpen closes every open decision of the item n of the kind kind,
// of every kind for everyKind, whose id is at most through, as superseded
// by a note. One the person answered or that was closed in between is
// left as it is.
func (s *Service) closeOpen(ctx context.Context, n int64, kind string, through int64) error {
	open, err := s.inbox.OpenDecisions(ctx, n)
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range open {
		if kind != everyKind && d.Kind != kind || d.ID > through {
			continue
		}
		if _, err := s.inbox.Close(ctx, d.ID, ReasonSuperseded); err != nil && !errors.Is(err, inbox.ErrNotOpen) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// closeLeft closes, under the lock of the item n, the decisions each note
// of the item was to close when it was kept and could not: those of its
// kind opened up to the note's keep, as closeOpen does, so that one asked
// since, about what the note led to, stays open. A note whose close
// succeeds has it cleared; one whose close fails again is tried at the
// item's next update or the next start. It is called at every update of
// the item and at the start (Recover).
func (s *Service) closeLeft(ctx context.Context, n int64) error {
	defer s.locks.Lock(n)()
	q, err := s.db.QueryContext(ctx, `SELECT id, closes, closes_through FROM notes WHERE item = ? AND closes != '' ORDER BY id`, n)
	if err != nil {
		return fmt.Errorf("item %d: reading its notes: %w", n, err)
	}
	type left struct {
		id, through int64
		kind        string
	}
	var lefts []left
	for q.Next() {
		var l left
		if err := q.Scan(&l.id, &l.kind, &l.through); err != nil {
			q.Close()
			return fmt.Errorf("item %d: reading its notes: %w", n, err)
		}
		lefts = append(lefts, l)
	}
	q.Close()
	if err := q.Err(); err != nil {
		return fmt.Errorf("item %d: reading its notes: %w", n, err)
	}
	var errs []error
	for _, l := range lefts {
		if err := s.closeOpen(ctx, n, l.kind, l.through); err != nil {
			errs = append(errs, fmt.Errorf("item %d: closing the decisions note %d left open: %w", n, l.id, err))
			continue
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE notes SET closes = '' WHERE id = ?`, l.id); err != nil {
			errs = append(errs, fmt.Errorf("item %d: note %d: %w", n, l.id, err))
		}
	}
	return errors.Join(errs...)
}

// landed is ErrLanded for the item n.
func landed(n int64) error {
	return &failure{is: ErrLanded, message: fmt.Sprintf("item %d has landed; create a new item", n)}
}
