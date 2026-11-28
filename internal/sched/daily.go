package sched

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// ReasonDailyLimit is what a session waits for while its workspace's
// count of the day is at or above the workspace's daily limit.
const ReasonDailyLimit = "the daily limit"

// Workspaces reads a workspace and its daily limit, and gives the object
// the API answers for it; *workspace.Service is one.
type Workspaces interface {
	Get(ctx context.Context, slug string) (workspace.Workspace, error)
	// Object is the workspace object the API answers for w.
	Object(w workspace.Workspace) map[string]any
}

// dayOf is the local day of t, in t's own location: the clock's, which
// is the daemon's time zone.
func dayOf(t time.Time) string { return t.Format(time.DateOnly) }

// ObserveUsage adds the growth of a session's count to its workspace's
// count of the day it is observed on, so that a running session counts
// and one that crosses midnight is split between the two days; the
// session service calls it with every change. When the count reaches the
// workspace's daily limit for the first time that day, the workspace's
// thread gets the entry "daily limit reached: <count> of <limit> tokens",
// unread; an entry that could not be written then is written at a pass.
// An error is written to the log.
func (s *Scheduler) ObserveUsage(ch session.UsageChange) {
	if ch.Workspace == "" || ch.Delta <= 0 {
		return
	}
	if err := s.addTokens(context.WithoutCancel(s.base), ch.Workspace, ch.Delta); err != nil {
		fmt.Fprintf(s.c.Logger, "workspace %s: counting %d tokens of session %s: %v\n", ch.Workspace, ch.Delta, ch.Session, err)
	}
}

// addTokens adds n to the count of the workspace slug's day, and writes
// the day's entry once when the count reached the limit.
func (s *Scheduler) addTokens(ctx context.Context, slug string, n int64) error {
	day := dayOf(s.c.Clock())
	var count int64
	var reached bool
	err := s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sched_daily (workspace, day, tokens) VALUES (?, ?, ?)
			ON CONFLICT (workspace, day) DO UPDATE SET tokens = tokens + excluded.tokens`, slug, day, n); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT tokens, reached FROM sched_daily WHERE workspace = ? AND day = ?`, slug, day).Scan(&count, &reached)
	})
	if err != nil || reached {
		return err
	}
	return s.noteReached(ctx, slug, day, count)
}

// noteReached writes the entry of day to the workspace slug's thread
// when count is at or above its daily limit, once for the day.
func (s *Scheduler) noteReached(ctx context.Context, slug, day string, count int64) error {
	limit, err := s.dailyLimit(ctx, slug)
	if err != nil || limit <= 0 || count < limit {
		return err
	}
	th, err := s.c.Inbox.WorkspaceThread(ctx, slug)
	if err != nil {
		return err
	}
	return s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		// The mark is set with the entry, so that the day gets one entry
		// whatever observations come at once, and across a restart.
		res, err := tx.ExecContext(ctx, `UPDATE sched_daily SET reached = 1 WHERE workspace = ? AND day = ? AND reached = 0`, slug, day)
		if err != nil {
			return err
		}
		if marked, err := res.RowsAffected(); err != nil || marked == 0 {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT tokens FROM sched_daily WHERE workspace = ? AND day = ?`, slug, day).Scan(&count); err != nil {
			return err
		}
		_, err = s.c.Inbox.AppendTx(tx, th.ID, inbox.Entry{
			Kind: "daily_limit", Text: fmt.Sprintf("daily limit reached: %d of %d tokens", count, limit), Unread: true,
		})
		return err
	})
}

// writeReached writes the entry of today for every workspace whose count
// is at or above its daily limit without it: the count and the entry are
// written one after the other, and an observation that failed between
// them, or a limit that was lowered, left the entry unwritten. A
// workspace that is no longer registered is passed over.
func (s *Scheduler) writeReached(ctx context.Context) {
	if s.c.Workspaces == nil {
		return
	}
	day := dayOf(s.c.Clock())
	rows, err := s.db.QueryContext(ctx, `SELECT workspace, tokens FROM sched_daily WHERE day = ? AND reached = 0 AND tokens > 0`, day)
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(s.c.Logger, "scheduler: reading the counts of the day: %v\n", err)
		}
		return
	}
	counts := map[string]int64{}
	for rows.Next() {
		var slug string
		var count int64
		if err := rows.Scan(&slug, &count); err != nil {
			break
		}
		counts[slug] = count
	}
	rows.Close()
	for slug, count := range counts {
		if err := s.noteReached(ctx, slug, day, count); err != nil && !errors.Is(err, workspace.ErrNotFound) && ctx.Err() == nil {
			fmt.Fprintf(s.c.Logger, "workspace %s: writing that the daily limit is reached: %v\n", slug, err)
		}
	}
}

// dailyLimit is the workspace slug's daily limit, 0 for none.
func (s *Scheduler) dailyLimit(ctx context.Context, slug string) (int64, error) {
	if s.c.Workspaces == nil {
		return 0, nil
	}
	w, err := s.c.Workspaces.Get(ctx, slug)
	if err != nil {
		return 0, err
	}
	return w.DailyTokens, nil
}

// TokensToday is the count of the tokens the workspace slug's sessions
// used today, the source of the workspaces' tokens used today. An error
// is written to the log and counts 0.
func (s *Scheduler) TokensToday(slug string) int64 {
	n, err := s.tokensOn(context.WithoutCancel(s.base), slug, s.c.Clock())
	if err != nil {
		fmt.Fprintf(s.c.Logger, "workspace %s: reading the tokens used today: %v\n", slug, err)
		return 0
	}
	return n
}

// tokensOn is the workspace slug's count of the local day of t.
func (s *Scheduler) tokensOn(ctx context.Context, slug string, t time.Time) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT tokens FROM sched_daily WHERE workspace = ? AND day = ?`, slug, dayOf(t)).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// dailyLimitCheck holds a session of an item whose workspace's count of
// the day is at or above its daily limit, unless it is a repair; running
// sessions and the steps of the workspace's items go on. A limit or a
// count that cannot be read holds it too, with the error's first line.
func (s *Scheduler) dailyLimitCheck(ctx context.Context, r *request, it item.Item) (string, error) {
	if r.Class == ClassRepair || s.c.Workspaces == nil || it.Workspace == "" {
		return "", nil
	}
	limit, err := s.dailyLimit(ctx, it.Workspace)
	if err != nil {
		return firstLine(err.Error()), nil
	}
	if limit <= 0 {
		return "", nil
	}
	count, err := s.tokensOn(ctx, it.Workspace, s.c.Clock())
	switch {
	case err != nil:
		return firstLine(err.Error()), nil
	case count >= limit:
		return ReasonDailyLimit, nil
	}
	return "", nil
}
