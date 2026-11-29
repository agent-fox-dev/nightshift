package plan

import (
	"context"
	"errors"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// The reasons of the moves out of new.
const (
	reasonImported = "imported package"
	reasonStarted  = "planning started"
)

// StepNew is the step of the state new. An imported package needs no
// plan and becomes ready. A defect or a change request is planned: it
// moves to planning, whether or not the hub is reachable, unless it was
// made from another item and the person has not asked for its plan, in
// which case it is left as it is. The step sends the hub nothing and asks
// for no session.
func (s *Service) StepNew(ctx context.Context, it item.Item) error {
	switch {
	case it.State != item.StateNew:
		return nil
	case it.Kind == item.KindSpec:
		_, err := s.items.Transition(ctx, it.Number, item.StateReady, reasonImported)
		return err
	case it.Kind != item.KindDefect && it.Kind != item.KindChangeRequest:
		return nil
	}
	if it.Source.Type == item.SourceItem {
		p, err := s.Get(ctx, it.Number)
		if err != nil || !p.Requested {
			return err
		}
	}
	_, err := s.items.Transition(ctx, it.Number, item.StatePlanning, reasonStarted)
	return err
}

// Request stores that the person asked for the plan of the item n, and,
// when noPlanApproval is true, that the plan needs no approval; an option
// stored once stays. It returns the item. A number that is no item is
// ErrNotFound; an item that is not new, or an imported package, is
// ErrConflict. Either stores nothing.
func (s *Service) Request(ctx context.Context, n int64, noPlanApproval bool) (item.Item, error) {
	it, err := s.item(ctx, n)
	if err != nil {
		return item.Item{}, err
	}
	switch {
	case it.State != item.StateNew:
		return item.Item{}, conflict("item %d is %s, not new", n, it.State)
	case it.Kind == item.KindSpec:
		return item.Item{}, conflict("item %d is a spec package and needs no plan", n)
	}
	_, err = s.update(ctx, it, func(_ *event.Tx, p *Plan) error {
		p.Requested = true
		p.NoPlanApproval = p.NoPlanApproval || noPlanApproval
		return nil
	})
	if err != nil {
		return item.Item{}, err
	}
	return it, nil
}

// NeedsApproval reports whether the plan of the item n waits for the
// person's approval: the item was created with its plan's approval, and
// item plan was not run without it.
func (s *Service) NeedsApproval(ctx context.Context, n int64) (bool, error) {
	it, err := s.item(ctx, n)
	if err != nil {
		return false, err
	}
	p, err := s.Get(ctx, n)
	if err != nil {
		return false, err
	}
	return it.PlanApproval && !p.NoPlanApproval, nil
}

// item is the item n, ErrNotFound for a number that is none.
func (s *Service) item(ctx context.Context, n int64) (item.Item, error) {
	it, err := s.items.Get(ctx, n)
	if errors.Is(err, item.ErrNotFound) {
		return item.Item{}, notFound(n)
	}
	return it, err
}
