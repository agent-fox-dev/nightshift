package takeover

import (
	"context"
	"errors"
	"fmt"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

const (
	// OptionTakeOver is the option of the Kinds that takes the item over.
	OptionTakeOver = "take_over"
	// EntryRefused is the kind of the thread entry of a take-over by a
	// decision that was refused.
	EntryRefused = "take_over_refused"
)

// optionDoes is what the option OptionTakeOver says it does.
const optionDoes = "hands the item's branch to you; nothing runs for it until you resume it"

// Options are the decision kinds of an inbox, to which RegisterOption
// adds the option of the take-over; *inbox.Inbox is one.
type Options interface {
	Kind(name string) (inbox.Kind, bool)
	AddOption(kind string, o inbox.Option) error
	OnAnswer(kind, option string, fn inbox.Handler)
}

// RegisterOption adds the option OptionTakeOver, with no comment
// required, to each of the Kinds of opts, after the options the kind was
// declared with, and registers its handler, which takes the decision's
// item over. Every kind is looked up first: the first of the Kinds not
// declared is an error naming it, and nothing is added. The kinds have to
// be declared, and RegisterOption called, before the API serves.
//
// The handler is registered with opts itself, not through the
// scheduler's or the implementation's hold of a paused item's answers,
// so that an item paused before is taken over at once (ADR 11).
func (s *Service) RegisterOption(opts Options) error {
	for _, kind := range Kinds {
		if _, ok := opts.Kind(kind); !ok {
			return fmt.Errorf("take_over: decision kind %q is not declared", kind)
		}
	}
	for _, kind := range Kinds {
		if err := opts.AddOption(kind, inbox.Option{Key: OptionTakeOver, Does: optionDoes}); err != nil {
			return fmt.Errorf("take_over: %w", err)
		}
		opts.OnAnswer(kind, OptionTakeOver, func(ctx context.Context, d inbox.Decision) error {
			return s.answered(ctx, d)
		})
	}
	return nil
}

// answered carries out the answer OptionTakeOver of the decision d: it
// takes d's item over by the decision, which closes none of its
// decisions. An item taken over already or unknown changes nothing; an
// item that ended is told so on its thread; an item with no change yet is
// told so and asked again, unless a decision of d's kind is open for it
// (refuse). A version that cannot be read is the error, so that the inbox
// calls it again; nothing is changed then. Called again for one answer it
// changes nothing, but for an item that ended, or one with no change and
// a decision of d's kind that was open before, which is told once more.
func (s *Service) answered(ctx context.Context, d inbox.Decision) error {
	n := d.Item
	if n == 0 {
		return nil
	}
	if _, lasting, err := s.Lasting(ctx, n); err != nil {
		return err
	} else if lasting {
		return nil
	}
	_, err := s.TakeOver(ctx, n, fmt.Sprintf("decision %d", d.ID))
	switch {
	case err == nil, errors.Is(err, ErrTakenOver), errors.Is(err, item.ErrNotFound):
		return nil
	case errors.Is(err, ErrNoChange), errors.Is(err, ErrEnded):
		return s.refuse(ctx, d, err)
	}
	return err
}

// refuse tells d's thread that the take-over by d was refused for why,
// marking it unread, and, for an item that has no change yet, opens
// again a decision of d's kind with d's question, evidence,
// recommendation, blocks and urgency, so that the person answers once
// the item has one, unless a decision of the kind is open for the item.
// An open decision of the kind newer than d is the one a first call for
// d opened again, and a second call writes nothing.
func (s *Service) refuse(ctx context.Context, d inbox.Decision, why error) error {
	reopen := errors.Is(why, ErrNoChange)
	if reopen {
		open, err := s.inbox.OpenDecisions(ctx, d.Item)
		if err != nil {
			return fmt.Errorf("item %d: reading its decisions: %w", d.Item, err)
		}
		for _, o := range open {
			if o.Kind != d.Kind {
				continue
			}
			if o.ID > d.ID {
				return nil
			}
			reopen = false
		}
	}
	if _, err := s.inbox.Append(ctx, d.Thread, inbox.Entry{Kind: EntryRefused, Text: "take-over refused: " + why.Error(), Unread: true}); err != nil {
		return fmt.Errorf("item %d: writing the refused take-over: %w", d.Item, err)
	}
	if !reopen {
		return nil
	}
	_, err := s.inbox.Open(ctx, inbox.OpenRequest{Kind: d.Kind, Thread: d.Thread, Question: d.Question, Evidence: d.Evidence,
		Recommended: d.Recommended, Blocks: d.Blocks, Urgent: d.Urgent})
	if err != nil {
		return fmt.Errorf("item %d: asking again: %w", d.Item, err)
	}
	return nil
}
