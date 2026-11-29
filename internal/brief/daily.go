package brief

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

func init() {
	store.Register("brief",
		// The local days, YYYY-MM-DD in the daemon's zone, a brief was
		// made for, written or left out, and when, in UnixNano.
		`CREATE TABLE brief_days (
			day TEXT PRIMARY KEY,
			made_at INTEGER NOT NULL
		)`,
	)
}

// EntryBrief is the kind of the brief's entry in the brief thread.
const EntryBrief = "brief"

// Run checks whether the brief is due at the interval until ctx ends; the
// check at start is the caller's, made before anything else can happen
// that day. The error of a check is written to the logger and the next
// one tries again.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(s.c.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.logCheck(ctx)
	}
}

// Start is the check at start: it makes the brief whose time passed while
// the daemon was stopped, or records that there was nothing to say, and
// writes its error to the logger.
func (s *Service) Start(ctx context.Context) { s.logCheck(ctx) }

func (s *Service) logCheck(ctx context.Context) {
	if err := s.Check(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintln(s.c.Logger, "brief:", err)
	}
}

// Check makes today's brief when the configured time of day has passed
// and no brief was made for today, the day and the time taken in the
// clock's zone, which is the daemon's. The day is recorded as made in
// either case; a brief is written only when an item of any workspace was
// created or changed its state since the last brief, or a decision is
// open: then it is appended to the brief thread, marking it unread, and
// the person is told with the event brief. A day that passed with the
// daemon stopped is not made up: only today is looked at.
func (s *Service) Check(ctx context.Context) error {
	now := s.c.Clock()
	due, err := dueAt(now, s.c.At)
	if err != nil {
		return err
	}
	if now.Before(due) {
		return nil
	}
	day := now.Format(time.DateOnly)
	var made bool
	if err := s.c.Store.DB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM brief_days WHERE day = ?)`, day).Scan(&made); err != nil {
		return fmt.Errorf("the days made: %w", err)
	}
	if made {
		return nil
	}

	thread, err := s.c.Inbox.BriefThread(ctx)
	if err != nil {
		return err
	}
	since, err := s.since(ctx, thread.ID, now)
	if err != nil {
		return err
	}
	worth, err := s.happened(ctx, since, now)
	if err != nil {
		return err
	}
	var b Brief
	if worth {
		if b, err = s.Build(ctx, since, now); err != nil {
			return err
		}
	}

	var written *inbox.Entry
	err = s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		res, err := tx.ExecContext(tx.Context(), `INSERT INTO brief_days (day, made_at) VALUES (?, ?) ON CONFLICT DO NOTHING`,
			day, now.UnixNano())
		if err != nil {
			return err
		}
		// Another check made the day in the meantime.
		if n, err := res.RowsAffected(); err != nil || n == 0 || !worth {
			return err
		}
		// The entry carries the end of its period, which the next brief
		// starts at: what happened while this one was made is in that.
		e, err := s.c.Inbox.AppendTx(tx, thread.ID, inbox.Entry{Kind: EntryBrief, Text: b.Text, Unread: true, Time: now})
		written = &e
		return err
	})
	if err != nil {
		return fmt.Errorf("the brief of %s: %w", day, err)
	}
	if written != nil && s.c.Notifier != nil {
		s.c.Notifier.Notify(notify.Event{Event: "brief", Time: written.Time, Thread: "/api/v1/threads/" + strconv.FormatInt(thread.ID, 10)})
	}
	return nil
}

// dueAt is the time at, HH:MM, on the day of now in now's zone.
func dueAt(now time.Time, at string) (time.Time, error) {
	t, err := time.Parse("15:04", at)
	if err != nil {
		return time.Time{}, fmt.Errorf("the time of the brief %q: %w", at, err)
	}
	y, m, d := now.Date()
	return time.Date(y, m, d, t.Hour(), t.Minute(), 0, 0, now.Location()), nil
}

// since is the start of the period of a brief made at now: the time of the
// last brief in the brief thread, or 24 hours before now when it holds
// none.
func (s *Service) since(ctx context.Context, thread int64, now time.Time) (time.Time, error) {
	entries, err := s.c.Inbox.Entries(ctx, thread)
	if err != nil {
		return time.Time{}, fmt.Errorf("the brief thread: %w", err)
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Kind == EntryBrief {
			return entries[i].Time, nil
		}
	}
	return now.Add(-24 * time.Hour), nil
}

// happened reports whether there is something to brief on: an item of
// any workspace created or moved after since and not after until, or a
// decision open.
func (s *Service) happened(ctx context.Context, since, until time.Time) (bool, error) {
	items, err := s.c.Items.List(ctx, item.Filter{})
	if err != nil {
		return false, fmt.Errorf("the items: %w", err)
	}
	in := func(t time.Time) bool { return t.After(since) && !t.After(until) }
	for _, it := range items {
		if in(it.CreatedAt) || in(it.StateSince) {
			return true, nil
		}
	}
	page, err := s.c.Inbox.Decisions(ctx, inbox.DecisionQuery{})
	if err != nil {
		return false, fmt.Errorf("the open decisions: %w", err)
	}
	return len(page.Decisions) > 0, nil
}
