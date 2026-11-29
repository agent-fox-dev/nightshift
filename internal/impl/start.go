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
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// StepName is the name of the step every implementer session is asked
// for, so that the scheduler counts a first implementation and its
// reworks as attempts at one step.
const StepName = "implement"

// startReason is the reason of an item's move to implementing.
const startReason = "implementer session started"

// Step is the step of the items this package drives. An item that is
// ready gets its implementer; an item in any other state is left as it
// is.
func (s *Service) Step(ctx context.Context, it item.Item) error {
	if it.State == item.StateReady {
		return s.start(ctx, it)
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
// or did not complete, and the step is called again. While the hub is not
// available nothing is sent.
func (s *Service) start(ctx context.Context, it item.Item) error {
	if !s.hub.Available(hub.Worker) {
		return nil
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
				return err
			}
		}
		version = ch.Version
	}
	st, err := s.read(ctx, it.Number)
	if err != nil {
		return err
	}
	if err := s.storeStart(ctx, it.Number, dir, rec.Change, version); err != nil {
		return err
	}
	// The item may have moved while the hub was asked.
	if now, err := s.items.Get(ctx, it.Number); err != nil || now.State != item.StateReady {
		return err
	}
	res, err := s.sessions.RunSession(ctx, sched.Request{
		Spec: session.Spec{
			Item: it.Number, Role: session.RoleImplementer, Step: StepName, Fork: rec.Fork, Branch: rec.Branch,
			Prompt: "/af-impl " + dir + " --unattended --no-merge --result {result}",
			Accept: func(ctx context.Context, res session.RunResult) error { return s.accept(ctx, it.Number, res) },
		},
		Class: st.class,
	})
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, sched.ErrNotStarted):
		return nil
	case err != nil:
		return err
	}
	if res.Outcome != session.Completed {
		return nil
	}
	return s.implemented(ctx, it.Number, res)
}

// accept is the accept function of an implementer session of the item n:
// what decides, from the hub's change and the package at its head,
// whether the session res counts. It takes every session until the
// acceptance reads the hub.
func (s *Service) accept(ctx context.Context, n int64, res session.RunResult) error {
	return nil
}

// implemented is what follows an implementer session of the item n that
// completed, and so was accepted: the open items of its result and the
// evaluation of the version it pushed. Nothing follows yet.
func (s *Service) implemented(ctx context.Context, n int64, res session.RunResult) error {
	return nil
}

// Follow reads the event log from where it stood when the service was
// made until ctx ends, and does what an event asks of this package: an
// item whose implementer session started moves to implementing. A reader
// the log dropped reads on from the last event it saw.
func (s *Service) Follow(ctx context.Context) {
	last := s.cursor
	for ctx.Err() == nil {
		sub, err := s.log.Subscribe(ctx, last)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			// The events after the cursor are no longer kept: what they
			// asked for is not made up for, and the reader goes on from
			// now.
			sub = s.log.SubscribeNow()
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
	}
}

// handle does what the event ev asks of this package.
func (s *Service) handle(ctx context.Context, ev event.Event) {
	if ev.Type == "session.started" && s.moves.Load() {
		s.sessionStarted(ctx, ev)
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
