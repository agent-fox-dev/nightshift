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

// RegisterWith makes items tell the scheduler when an item becomes ready,
// the time the limit per item counts from, and report the marker paused
// of every item a pause flag holds.
func (s *Scheduler) RegisterWith(items *item.Service) {
	items.RegisterMarker(MarkerPaused, func(_ context.Context, it item.Item) bool { return s.held(it) })
	items.OnChange(func(ctx context.Context, before, after item.Item) error {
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

// checkSessionLimit refuses an implementer or reviewer session of the
// item whose implementer and reviewer sessions started since the later of
// the time it became ready and the last answer to one of its decisions
// have reached items.max_sessions: it returns ErrNotStarted, and opens a
// session_limit decision unless one is open. Checks run one at a time, so
// that one decision opens however often the item asks.
func (s *Scheduler) checkSessionLimit(ctx context.Context, spec session.Spec) error {
	if s.c.History == nil || !slices.Contains(countedRoles, spec.Role) {
		return nil
	}
	s.limiting.Lock()
	defer s.limiting.Unlock()
	since, err := s.countFrom(ctx, spec.Item)
	if err != nil {
		return err
	}
	counted, err := s.c.History.Started(ctx, spec.Item, since, countedRoles...)
	if err != nil {
		return err
	}
	if len(counted) < s.c.MaxSessions {
		return nil
	}
	open, err := s.c.Inbox.OpenDecisions(ctx, spec.Item)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(open, func(d inbox.Decision) bool { return d.Kind == KindSessionLimit }) {
		if err := s.openSessionLimit(ctx, spec.Item, counted); err != nil {
			return err
		}
	}
	return ErrNotStarted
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
// outcome and its tokens, as its evidence.
func (s *Scheduler) openSessionLimit(ctx context.Context, n int64, counted []session.Record) error {
	it, err := s.c.Items.Get(ctx, n)
	if err != nil {
		return err
	}
	evidence := make([]inbox.Evidence, len(counted))
	for i, r := range counted {
		evidence[i] = inbox.Evidence{Label: fmt.Sprintf("session %d", i+1),
			Text: fmt.Sprintf("%s %s, %s, %d tokens", r.Role, r.ID, r.Outcome, r.Tokens)}
	}
	_, err = s.c.Inbox.Open(ctx, inbox.OpenRequest{
		Kind:   KindSessionLimit,
		Thread: it.Thread,
		Question: fmt.Sprintf("Item %d has started %d implementer and reviewer sessions, its limit. Allow it as many again?",
			n, len(counted)),
		Evidence:    evidence,
		Recommended: "continue",
		Blocks:      fmt.Sprintf("the sessions of item %d", n),
	})
	return err
}
