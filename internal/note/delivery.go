package note

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// Follow reads the event log from where it stood when the service was
// made until ctx ends, and marks the notes the item's sessions were given
// as delivered (HandleEvent). A reader the log dropped reads on from the
// last event it saw.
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
				// The events after the cursor are no longer kept: the
				// notes they would have marked are marked at the item's
				// next event.
				sub = s.log.SubscribeNow()
			}
		}
		for _, ev := range sub.Replay {
			s.HandleEvent(ctx, ev)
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
					s.HandleEvent(ctx, ev)
					last = ev.Seq
				}
			}
		}()
		sub = nil
	}
}

// ended is what the service reads of the event session.ended.
type ended struct {
	Session string `json:"session"`
	Item    int64  `json:"item"`
	Role    string `json:"role"`
	Outcome string `json:"outcome"`
}

// HandleEvent marks the pending notes of an item that its sessions were
// given. At the end of a completed implementer session, the notes handed
// to the implementer whose finding the implementation's History holds are
// delivered to that session. A completed planner session becomes the
// carrier of the notes handed to the planner, and they are delivered to
// it at that event, or at any later end of a session or update of the
// item, once the planner holds no finding of the person as waiting: the
// planning settles what a session carried only after the session's end
// is logged (ADR 11). A session that failed or was interrupted is given
// nothing. At an update of the item, the notes no session will carry are
// handed to its implementer first (handOver), and the decisions a note
// left open are closed (closeLeft).
func (s *Service) HandleEvent(ctx context.Context, ev event.Event) {
	var n int64
	implementer := ""
	switch ev.Type {
	case "session.ended":
		var data ended
		if json.Unmarshal(ev.Data, &data) != nil || data.Item == 0 {
			return
		}
		n = data.Item
		if data.Outcome == session.Completed {
			switch data.Role {
			case session.RoleImplementer:
				implementer = data.Session
			case session.RolePlanner:
				if err := s.carry(ctx, n, data.Session); err != nil {
					s.report(ctx, n, err)
					return
				}
			}
		}
	case "item.updated":
		var data struct {
			Item int64 `json:"item"`
		}
		if json.Unmarshal(ev.Data, &data) != nil || data.Item == 0 {
			return
		}
		n = data.Item
		// A note whose hand-over failed, or that no session will carry, is
		// handed to the implementer at the item's next change.
		if err := s.handOver(ctx, n); err != nil && ctx.Err() == nil {
			fmt.Fprintf(s.logger, "item %d: handing over its notes: %v\n", n, err)
		}
		if err := s.closeLeft(ctx, n); err != nil && ctx.Err() == nil {
			fmt.Fprintf(s.logger, "%v\n", err)
		}
	default:
		return
	}
	if err := s.deliver(ctx, n, implementer); err != nil {
		s.report(ctx, n, err)
	}
}

// report writes err of the delivery of the notes of the item n to the
// log, unless the follower is stopping.
func (s *Service) report(ctx context.Context, n int64, err error) {
	if ctx.Err() == nil {
		fmt.Fprintf(s.logger, "item %d: delivering its notes: %v\n", n, err)
	}
}

// carry makes the planner session id the carrier of the pending notes of
// the item n that were handed to the planner.
func (s *Service) carry(ctx context.Context, n int64, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE notes SET carrier = ? WHERE item = ? AND handed_to = ? AND delivered_session = ''`,
		id, n, ToPlanner)
	return err
}

// deliver marks the pending notes of the item n that were given to a
// completed session, from the oldest on and up to the first that was
// not: a note handed to the implementer once History holds its finding,
// to implementer, the session that ended ("" for none); one handed to the
// planner once the planner holds no finding of the person as waiting, to
// its carrier.
func (s *Service) deliver(ctx context.Context, n int64, implementer string) error {
	pending, err := s.rows(ctx, n, "")
	if err != nil || len(pending) == 0 {
		return err
	}
	given, err := s.given(ctx, n, implementer, pending)
	if err != nil {
		return err
	}
	planned, err := s.planned(ctx, n, pending)
	if err != nil {
		return err
	}
	var to string
	var through int64
	for _, r := range pending {
		var reached string
		switch {
		case r.handedTo == ToImplementer && given[findingID(r.ID)]:
			reached = implementer
		case r.handedTo == ToPlanner && r.carrier != "" && planned:
			reached = r.carrier
		}
		if reached == "" {
			break
		}
		if to != "" && to != reached {
			if err := s.MarkDelivered(ctx, n, through, to); err != nil {
				return err
			}
		}
		to, through = reached, r.ID
	}
	if to == "" {
		return nil
	}
	return s.MarkDelivered(ctx, n, through, to)
}

// given is the ids of the findings the implementation's History holds for
// the item n, read only when the implementer session that ended is one
// and a pending note was handed to the implementer.
func (s *Service) given(ctx context.Context, n int64, implementer string, pending []row) (map[string]bool, error) {
	if implementer == "" || !anyHandedTo(pending, ToImplementer) {
		return nil, nil
	}
	history, err := s.implementer.History(ctx, n)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, a := range history {
		out[a.ID] = true
	}
	return out, nil
}

// planned is whether the planner holds no finding of the person of the
// item n as waiting, asked only when a pending note handed to the planner
// has a carrier.
func (s *Service) planned(ctx context.Context, n int64, pending []row) (bool, error) {
	carried := false
	for _, r := range pending {
		carried = carried || (r.handedTo == ToPlanner && r.carrier != "")
	}
	if !carried {
		return false, nil
	}
	count, err := s.planner.PendingFindings(ctx, n)
	return count == 0, err
}

// anyHandedTo is whether one of rows was handed to to.
func anyHandedTo(rows []row, to string) bool {
	for _, r := range rows {
		if r.handedTo == to {
			return true
		}
	}
	return false
}
