package sched

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// History gives the sessions an item started; *session.Service is one.
type History interface {
	Started(ctx context.Context, n int64, since time.Time, roles ...string) ([]session.Record, error)
}

// countedRoles are the roles of the sessions the limit per item counts
// and refuses; a planner's are neither.
var countedRoles = []string{session.RoleImplementer, session.RoleReviewer}

// abandonGrace is how long an item whose abandon began is held without
// having become abandoned: an abandon that was refused after its hooks,
// or failed, lets the item go on after it.
const abandonGrace = 5 * time.Minute

// RegisterWith makes items tell the scheduler when an item becomes ready,
// the time the limit per item counts from, when one is being abandoned
// and when one became done or abandoned, from when on none of its steps
// is called and none of its sessions starts, and report the marker paused
// of every item a pause flag holds and what the first waiting session of
// an item waits for. It is called before the session
// service's RegisterWith: an item's step and its waiting requests are
// ended before its sessions are ended and its directory is removed.
func (s *Scheduler) RegisterWith(items *item.Service) {
	items.RegisterMarker(MarkerPaused, func(_ context.Context, it item.Item) bool { return s.held(it) })
	items.RegisterWaits(func(_ context.Context, it item.Item) string { return s.Waiting(it.Number) })
	items.OnAbandon("scheduler", func(ctx context.Context, it item.Item) error {
		s.mu.Lock()
		s.leaving[it.Number] = s.c.Clock()
		s.mu.Unlock()
		s.quiesce(ctx, []int64{it.Number}, ErrNotStarted, true)
		return nil
	})
	items.OnChange(func(ctx context.Context, before, after item.Item) error {
		if item.Ended(after.State) && !item.Ended(before.State) {
			return s.itemEnded(ctx, after.Number)
		}
		if after.State != item.StateReady || before.State == item.StateReady {
			return nil
		}
		return s.c.Log.Tx(ctx, func(tx *event.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO sched_ready (item, ready_at) VALUES (?, ?)
				ON CONFLICT (item) DO UPDATE SET ready_at = excluded.ready_at`, after.Number, after.StateSince.UnixNano())
			return err
		})
	})
}

// goneLocked reports whether the item n is done or abandoned, or being
// abandoned; s.mu is held.
func (s *Scheduler) goneLocked(n int64) bool {
	if s.over[n] {
		return true
	}
	began, ok := s.leaving[n]
	if !ok {
		return false
	}
	if s.c.Clock().Sub(began) >= abandonGrace {
		delete(s.leaving, n)
		return false
	}
	return true
}

// itemEnded keeps the item n, now done or abandoned, from stepping and
// starting from now on: it fails its waiting requests, ends the context
// of its step, unless the step itself made the move, and of its sessions,
// which the session service ends, and clears its pause flag and the
// answers held for it, which no resume will come for.
func (s *Scheduler) itemEnded(ctx context.Context, n int64) error {
	s.mu.Lock()
	s.over[n] = true
	delete(s.leaving, n)
	delete(s.pausedItems, n)
	s.mu.Unlock()
	s.quiesce(ctx, []int64{n}, ErrNotStarted, false)
	return s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sched_paused_items WHERE item = ?`, n); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sched_held_answers WHERE item = ?`, n)
		return err
	})
}

// quiesce ends what runs for the items numbers: it ends the context of
// each one's step and of its started sessions, fails its waiting requests
// with fail unless that is nil, has the runner end its other sessions as
// interrupted and, with wait, returns once the steps and the sessions
// have returned. The step ctx is the context of, one that abandons or
// pauses its own item, is neither ended nor waited for.
func (s *Scheduler) quiesce(ctx context.Context, numbers []int64, fail error, wait bool) {
	self := stepOf(ctx)
	s.mu.Lock()
	var returned []<-chan struct{}
	for _, n := range numbers {
		if run, ok := s.stepping[n]; ok && n != self {
			run.cancel()
			returned = append(returned, run.done)
		}
	}
	for r := range s.active {
		if slices.Contains(numbers, r.Item) {
			r.cancel()
			returned = append(returned, r.done)
		}
	}
	if fail != nil {
		s.queue = slices.DeleteFunc(s.queue, func(r *request) bool {
			if !slices.Contains(numbers, r.Item) {
				return false
			}
			r.err = fail
			close(r.start)
			return true
		})
	}
	s.mu.Unlock()
	if in, ok := s.c.Runner.(Interrupter); ok && wait {
		for _, n := range numbers {
			if err := in.Interrupt(ctx, n); err != nil {
				fmt.Fprintf(s.c.Logger, "item %d: ending its sessions: %v\n", n, err)
			}
		}
	}
	if !wait {
		return
	}
	for _, done := range returned {
		<-done
	}
}

// reservation is the requests of an item that passed the check of the
// limit per item and have not returned: pending of them have no session
// in the history yet, and known are the sessions the history was seen to
// hold, which have taken the turn of the request that started them.
type reservation struct {
	inflight, pending int
	known             map[string]bool
}

// checkSessionLimit refuses an implementer or reviewer session of the
// item whose implementer and reviewer sessions started since the later of
// the time it became ready and the last answer to one of its decisions,
// with its requests that passed this check and have started none yet,
// have reached items.max_sessions: it returns ErrNotStarted, and opens a
// session_limit decision unless one is open. A request that passes is
// reserved its turn, which unreserve gives back. Checks run one at a
// time, so that one decision opens however often the item asks.
func (s *Scheduler) checkSessionLimit(ctx context.Context, spec session.Spec) (reserved bool, err error) {
	if s.c.History == nil || !slices.Contains(countedRoles, spec.Role) {
		return false, nil
	}
	s.limiting.Lock()
	defer s.limiting.Unlock()
	since, err := s.countFrom(ctx, spec.Item)
	if err != nil {
		return false, err
	}
	counted, err := s.c.History.Started(ctx, spec.Item, since, countedRoles...)
	if err != nil {
		return false, err
	}
	res := s.reserved[spec.Item]
	if res == nil {
		res = &reservation{known: map[string]bool{}}
	}
	for _, r := range counted {
		if !res.known[r.ID] {
			res.known[r.ID] = true
			res.pending = max(res.pending-1, 0)
		}
	}
	if len(counted)+res.pending < s.c.MaxSessions {
		res.inflight++
		res.pending++
		s.reserved[spec.Item] = res
		return true, nil
	}
	open, err := s.c.Inbox.OpenDecisions(ctx, spec.Item)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(open, func(d inbox.Decision) bool { return d.Kind == KindSessionLimit }) {
		if err := s.openSessionLimit(ctx, spec.Item, counted, res.pending); err != nil {
			return false, err
		}
	}
	return false, ErrNotStarted
}

// unreserve gives back the turn of a request of the item n that passed
// the check of the limit per item: id is the session it started, which
// the history counts from now on, empty for none.
func (s *Scheduler) unreserve(n int64, id string) {
	s.limiting.Lock()
	defer s.limiting.Unlock()
	res := s.reserved[n]
	if res == nil {
		return
	}
	if id == "" || !res.known[id] {
		res.pending = max(res.pending-1, 0)
	}
	if id != "" {
		res.known[id] = true
	}
	if res.inflight--; res.inflight <= 0 {
		delete(s.reserved, n)
	}
}

// countFrom is the time the item n's count of sessions starts at: the
// later of the time it last became ready and the last answer to one of
// its decisions.
func (s *Scheduler) countFrom(ctx context.Context, n int64) (time.Time, error) {
	var since time.Time
	var readyAt int64
	switch err := s.db.QueryRowContext(ctx, `SELECT ready_at FROM sched_ready WHERE item = ?`, n).Scan(&readyAt); {
	case err == nil:
		since = time.Unix(0, readyAt).UTC()
	case !errors.Is(err, sql.ErrNoRows):
		return time.Time{}, err
	}
	var cursor string
	for {
		page, err := s.c.Inbox.Decisions(ctx, inbox.DecisionQuery{All: true, Cursor: cursor})
		if err != nil {
			return time.Time{}, err
		}
		for _, d := range page.Decisions {
			if d.Item == n && d.Answer != nil && d.Answer.Time.After(since) {
				since = d.Answer.Time
			}
		}
		if page.Next == "" {
			return since, nil
		}
		cursor = page.Next
	}
}

// openSessionLimit opens a session_limit decision on the item n's thread,
// recommending continue, with each of the counted sessions, its role, its
// outcome and its tokens, as its evidence; waiting is how many more the
// item asked for that have not started.
func (s *Scheduler) openSessionLimit(ctx context.Context, n int64, counted []session.Record, waiting int) error {
	it, err := s.c.Items.Get(ctx, n)
	if err != nil {
		return err
	}
	evidence := make([]inbox.Evidence, len(counted))
	for i, r := range counted {
		evidence[i] = inbox.Evidence{Label: fmt.Sprintf("session %d", i+1),
			Text: fmt.Sprintf("%s %s, %s, %d tokens", r.Role, r.ID, r.Outcome, r.Tokens)}
	}
	question := fmt.Sprintf("Item %d has started %d implementer and reviewer sessions, its limit. Allow it as many again?", n, len(counted))
	if waiting > 0 {
		question = fmt.Sprintf("Item %d has started %d implementer and reviewer sessions and asked for %d more, its limit. Allow it as many again?",
			n, len(counted), waiting)
	}
	d, err := s.c.Inbox.Open(ctx, inbox.OpenRequest{
		Kind:        KindSessionLimit,
		Thread:      it.Thread,
		Question:    question,
		Evidence:    evidence,
		Recommended: "continue",
		Blocks:      fmt.Sprintf("the sessions of item %d", n),
	})
	if err != nil {
		return err
	}
	return s.recordDecision(ctx, d.ID, n, "")
}
