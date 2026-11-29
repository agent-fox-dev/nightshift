package impl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// StepName is the name of the step every implementer session is asked
// for, so that the scheduler counts a first implementation and its
// reworks as attempts at one step.
const StepName = "implement"

// startReason is the reason of an item's move to implementing.
const startReason = "implementer session started"

// Step is the step of the items this package drives. An item that is
// ready gets its implementer, an implementing item what it needs next;
// an item in any other state is left as it is. An answer that was kept
// while the item was paused, and that its resume did not carry out, is
// carried out first, and then what follows the accept of a session after
// which the daemon stopped.
func (s *Service) Step(ctx context.Context, it item.Item) error {
	carried, err := s.CarryOutKept(ctx, it.Number)
	if err != nil {
		return err
	}
	if carried > 0 {
		// An answer may have moved the item, or ended it.
		if it, err = s.items.Get(ctx, it.Number); err != nil {
			return err
		}
	}
	if it.State == item.StateReady || it.State == item.StateImplementing {
		if err := s.accepted(ctx, it.Number); err != nil {
			return err
		}
		// A ready item whose session was accepted is implementing now.
		if it, err = s.items.Get(ctx, it.Number); err != nil {
			return err
		}
	}
	switch it.State {
	case item.StateReady:
		return s.start(ctx, it)
	case item.StateImplementing:
		return s.advance(ctx, it.Number)
	}
	return nil
}

// start asks for the implementer session of the ready item it. The item
// gets its task fork where it has none, and its change, which a plan
// opened as a draft, is set open: the implementer's pushes are versions
// of a change that is meant to land. The version the change has is stored
// before the session is asked for, 0 for an item without a change, whose
// change is opened once the session pushed its branch. The item stays
// ready until the session starts, so that the scheduler's start order and
// guards hold for it; it stays ready too when the session was not started
// or did not complete, and the step is called again. After a session that
// completed the call goes on as the step of an implementing item does.
// While the hub is not available nothing is sent.
func (s *Service) start(ctx context.Context, it item.Item) error {
	if !s.hub.Available(hub.Worker) {
		return nil
	}
	// A daemon that was stopped for longer than a fork lives finds it gone.
	if err := s.RestoreFork(ctx, it.Number); err != nil {
		return err
	}
	dir, err := s.packageDir(ctx, it)
	if err != nil {
		return err
	}
	rec, err := s.changes.Get(ctx, it.Number)
	if errors.Is(err, change.ErrNotFound) {
		rec, err = s.changes.EnsureFork(ctx, it.Number)
	}
	if err != nil {
		return err
	}
	version := 0
	if rec.Change != 0 {
		ch, err := s.hub.Change(ctx, rec.Workspace, rec.Change)
		if err != nil {
			return err
		}
		if ch.State == hub.ChangeDraft {
			if ch, err = s.hub.SetChangeState(ctx, rec.Workspace, rec.Change, hub.ChangeOpen); err != nil {
				return s.refusal(ctx, it.Number, err)
			}
		}
		version = ch.Version
	}
	// The item may have moved while the hub was asked.
	if now, err := s.items.Get(ctx, it.Number); err != nil || now.State != item.StateReady {
		return err
	}
	on, err := s.implement(ctx, it.Number, rec, dir, version)
	if err != nil || !on {
		return err
	}
	return s.advance(ctx, it.Number)
}

// Follow reads the event log from where it stood when the service was
// made until ctx ends, and does what an event asks of this package: an
// item whose implementer session started moves to implementing, and an
// item whose decision was answered gets its fork back when it expired. A
// reader the log dropped reads on from the last event it saw.
func (s *Service) Follow(ctx context.Context) {
	last := s.cursor
	sub := s.sub
	for ctx.Err() == nil {
		if sub == nil {
			var err error
			sub, err = s.log.Subscribe(ctx, last)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				// The events after the cursor are no longer kept: what
				// they asked for is not made up for, and the reader goes
				// on from now.
				sub = s.log.SubscribeNow()
			}
		}
		for _, ev := range sub.Replay {
			s.handle(ctx, ev)
			last = ev.Seq
		}
		func() {
			defer sub.Close()
			for {
				select {
				case <-ctx.Done():
					return
				case ev, ok := <-sub.C:
					if !ok {
						return
					}
					s.handle(ctx, ev)
					last = ev.Seq
				}
			}
		}()
		sub = nil
	}
}

// handle does what the event ev asks of this package.
func (s *Service) handle(ctx context.Context, ev event.Event) {
	if !s.moves.Load() {
		return
	}
	switch ev.Type {
	case "session.started":
		s.sessionStarted(ctx, ev)
	case "decision.answered":
		s.decisionAnswered(ctx, ev)
	}
}

// sessionStarted moves the item of a started implementer session from
// ready to implementing. The item is ready while it waits for its session
// and implementing once it has one; a session of another role, or of an
// item in another state, moves nothing.
func (s *Service) sessionStarted(ctx context.Context, ev event.Event) {
	var data struct {
		Item int64  `json:"item"`
		Role string `json:"role"`
	}
	if err := json.Unmarshal(ev.Data, &data); err != nil || data.Role != session.RoleImplementer || data.Item == 0 {
		return
	}
	it, err := s.items.Get(ctx, data.Item)
	if errors.Is(err, item.ErrNotFound) || (err == nil && it.State != item.StateReady) {
		return
	}
	if err == nil {
		_, err = s.items.Transition(ctx, data.Item, item.StateImplementing, startReason)
	}
	// An item that left ready meanwhile was moved by someone else.
	if err != nil && !errors.Is(err, item.ErrTransition) && ctx.Err() == nil {
		fmt.Fprintf(s.logger, "item %d: moving it to implementing: %v\n", data.Item, err)
	}
}
