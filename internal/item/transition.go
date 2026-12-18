package item

import (
	"context"
	"fmt"
	"slices"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

// The states of a work item.
const (
	StateNew              = "new"
	StatePlanning         = "planning"
	StateAwaitingApproval = "awaiting_approval"
	StateReady            = "ready"
	StateImplementing     = "implementing"
	StateReviewing        = "reviewing"
	StateLanding          = "landing"
	StateVerifying        = "verifying"
	StatePublishing       = "publishing"
	StateDone             = "done"
	StateAbandoned        = "abandoned"
)

// states are the eleven states, in the order an item goes through them.
var states = []string{StateNew, StatePlanning, StateAwaitingApproval, StateReady, StateImplementing, StateReviewing,
	StateLanding, StateVerifying, StatePublishing, StateDone, StateAbandoned}

// Ended reports whether state is done or abandoned, the states an item
// does not leave.
func Ended(state string) bool { return state == StateDone || state == StateAbandoned }

// transitions are the moves an item may make, by the state it is in: by
// the state alone, whatever the item's kind. A move to the state an item
// is in is not one of them. verifying to awaiting_approval is the revert,
// landing to implementing a conflict, a rejection or a note.
var transitions = map[string][]string{
	StateNew:              {StatePlanning, StateReady, StateAbandoned},
	StatePlanning:         {StateAwaitingApproval, StateReady, StateAbandoned},
	StateAwaitingApproval: {StatePlanning, StateReady, StateAbandoned},
	StateReady:            {StateImplementing, StateAbandoned},
	StateImplementing:     {StateReviewing, StateAbandoned},
	StateReviewing:        {StateImplementing, StateLanding, StateAbandoned},
	StateLanding:          {StateImplementing, StateVerifying, StateAbandoned},
	StateVerifying:        {StatePublishing, StateAwaitingApproval},
	StatePublishing:       {StateDone},
}

// refused is the error for the move of the item number from to to.
func refused(number int64, from, to string) error {
	return &failure{is: ErrTransition, message: fmt.Sprintf("item %d: %s -> %s is not allowed", number, from, to)}
}

// Transition moves the item number to the state to, which the item's
// current state has to allow, sets the time it is in it since, appends to
// its thread the entry state, "<from> -> <to>" with ": <reason>" when
// reason is not empty, which marks the thread unread for done and
// abandoned, and appends the event item.updated, all in one transaction;
// then it calls the OnChange hooks and returns the item. An unknown
// number is ErrNotFound; a move the state does not allow, a state that is
// not one of the eleven included, is ErrTransition. Either changes
// nothing.
func (s *Service) Transition(ctx context.Context, number int64, to, reason string) (Item, error) {
	return s.transition(ctx, number, "", to, reason, nil)
}

// TransitionFrom is Transition for an item that is in the state from: an
// item in another state is ErrTransition and changes nothing, so that a
// caller that read the item moves it only from the state it read.
func (s *Service) TransitionFrom(ctx context.Context, number int64, from, to, reason string) (Item, error) {
	return s.transition(ctx, number, from, to, reason, nil)
}

// TransitionWith is TransitionFrom with within called in the move's
// transaction, once the move is known to be allowed and before it is
// made: what within writes is kept with the move or not at all, and an
// error of within is returned and changes nothing. within must not call
// the event log's Append or Tx; the OnChange hooks run after the commit.
func (s *Service) TransitionWith(ctx context.Context, number int64, from, to, reason string, within func(tx *event.Tx) error) (Item, error) {
	return s.transition(ctx, number, from, to, reason, within)
}

// transition is Transition from the state from, from any state for an
// empty one, with within, when not nil, run in its transaction.
func (s *Service) transition(ctx context.Context, number int64, from, to, reason string, within func(tx *event.Tx) error) (Item, error) {
	var before, after Item
	err := s.log.Tx(ctx, func(tx *event.Tx) error {
		var err error
		if before, err = readItem(ctx, tx, number); err != nil {
			return err
		}
		if from != "" && before.State != from {
			return &failure{is: ErrTransition, message: fmt.Sprintf("item %d is %s, not %s", number, before.State, from)}
		}
		if !slices.Contains(transitions[before.State], to) {
			return refused(number, before.State, to)
		}
		if within != nil {
			if err := within(tx); err != nil {
				return err
			}
		}
		// The update applies to the state the move starts from only, so
		// that of two moves of one item one goes through even if they were
		// not run one at a time.
		res, err := tx.ExecContext(ctx, `UPDATE items SET state = ?, state_since = ? WHERE number = ? AND state = ?`,
			to, s.now().UnixNano(), number, before.State)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return refused(number, before.State, to)
		}
		text := before.State + " -> " + to
		if reason != "" {
			text += ": " + reason
		}
		unread := Ended(to)
		if _, err := s.inbox.AppendTx(tx, before.Thread, inbox.Entry{Kind: "state", Text: text, Unread: unread}); err != nil {
			return err
		}
		if after, err = readItem(ctx, tx, number); err != nil {
			return err
		}
		return tx.Append("item.updated", eventOf(after))
	})
	if err != nil {
		return Item{}, err
	}
	s.mu.RLock()
	hooks := slices.Clone(s.onChange)
	s.mu.RUnlock()
	for _, fn := range hooks {
		if err := fn(ctx, before, after); err != nil {
			fmt.Fprintf(s.logger, "item %d: change hook (%s -> %s): %v\n", number, before.State, to, err)
		}
	}
	return s.decorate(ctx, after)
}
