package item

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

// abandonHook is a hook registered with OnAbandon.
type abandonHook struct {
	name string
	fn   func(ctx context.Context, it Item) error
}

// OnAbandon makes fn, named name, be called with every item before it is
// abandoned, after the hooks registered before it.
func (s *Service) OnAbandon(name string, fn func(ctx context.Context, it Item) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onAbandon = append(s.onAbandon, abandonHook{name, fn})
}

// Abandon ends the item number: it calls the OnAbandon hooks in the order
// they were registered, writing the error of one to the item's thread as
// the entry abandon_hook_failed and going on, since the person asked to
// stop; closes the item's open decisions with the reason "item
// abandoned"; and moves it to abandoned through Transition with reason.
// An unknown number is ErrNotFound. An item that is verifying, publishing,
// done or abandoned is refused with an error that is ErrTransition, before
// any hook is called and with nothing changed.
func (s *Service) Abandon(ctx context.Context, number int64, reason string) (Item, error) {
	it, err := s.Get(ctx, number)
	if err != nil {
		return Item{}, err
	}
	switch it.State {
	case StateVerifying, StatePublishing, StateDone:
		return Item{}, &failure{is: ErrTransition, message: fmt.Sprintf("item %d is %s and cannot be abandoned", number, it.State)}
	case StateAbandoned:
		return Item{}, &failure{is: ErrTransition, message: fmt.Sprintf("item %d is already abandoned", number)}
	}
	// Once the first hook may have ended something, the abandon runs to
	// its end even when its caller goes away, so that it is not left half
	// done.
	ctx = context.WithoutCancel(ctx)
	s.mu.RLock()
	hooks := slices.Clone(s.onAbandon)
	s.mu.RUnlock()
	for _, h := range hooks {
		failed := h.fn(ctx, it)
		if failed == nil {
			continue
		}
		e := inbox.Entry{Kind: "abandon_hook_failed", Text: h.name + ": " + failed.Error(), Unread: true}
		if _, err := s.inbox.Append(ctx, it.Thread, e); err != nil {
			fmt.Fprintf(s.logger, "item %d: abandon hook %s: %v (and the thread: %v)\n", number, h.name, failed, err)
		}
	}
	open, err := s.inbox.OpenDecisions(ctx, number)
	if err != nil {
		return Item{}, err
	}
	for _, d := range open {
		// A decision answered since it was listed is no longer open, and
		// stays as it is.
		if _, err := s.inbox.Close(ctx, d.ID, "item abandoned"); err != nil && !errors.Is(err, inbox.ErrNotOpen) {
			return Item{}, err
		}
	}
	return s.Transition(ctx, number, StateAbandoned, reason)
}
