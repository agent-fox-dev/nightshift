// Package forge writes back to the issue a work item was imported from:
// a comment when the item's plan is approved, when it is done (and then
// the issue's close), and when it was reverted or abandoned.
package forge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

func init() {
	store.Register("forge",
		// One row per write to the issue an item was imported from: the
		// item, its workspace and thread, the issue's number, what the
		// write is for (approved, done, reverted or abandoned) and when
		// the item made the move it is for, in UnixNano; its body, built
		// when it is recorded for an approval, else empty until its first
		// try builds it; whether the hub took its comment,
		// whether a close follows and whether the hub took that; the times
		// of its first try and of its next one, 0 for none, in UnixNano;
		// and whether it was given up.
		`CREATE TABLE forge_writes (
			id INTEGER PRIMARY KEY,
			item INTEGER NOT NULL,
			workspace TEXT NOT NULL,
			thread INTEGER NOT NULL,
			issue INTEGER NOT NULL,
			purpose TEXT NOT NULL CHECK (purpose IN ('approved', 'done', 'reverted', 'abandoned')),
			moved_at INTEGER NOT NULL,
			body TEXT NOT NULL DEFAULT '',
			commented INTEGER NOT NULL DEFAULT 0,
			closes INTEGER NOT NULL DEFAULT 0,
			closed INTEGER NOT NULL DEFAULT 0,
			first_try INTEGER NOT NULL DEFAULT 0,
			next_try INTEGER NOT NULL DEFAULT 0,
			given_up INTEGER NOT NULL DEFAULT 0,
			UNIQUE (item, purpose, moved_at)
		)`,
		`CREATE INDEX forge_writes_item ON forge_writes (item, id)`,
	)
}

// What a write is for.
const (
	forApproved  = "approved"
	forDone      = "done"
	forReverted  = "reverted"
	forAbandoned = "abandoned"
)

// The bodies of the writes that read nothing.
const (
	bodyReverted  = "nightshift: the change was reverted after a failed health command."
	bodyAbandoned = "nightshift: the item was abandoned."
)

// The defaults of a Config's intervals.
const (
	DefaultInterval = time.Second
	DefaultRetry    = 10 * time.Minute
	DefaultGiveUp   = 24 * time.Hour
)

// EntryForgeFailed is the kind of the entry of a write given up.
const EntryForgeFailed = "forge_failed"

// Hub is what the writer sends to the hub.
type Hub interface {
	Available(cred hub.Credential) bool
	CommentIssue(ctx context.Context, slug string, number int64, body, key string) (string, error)
	CloseIssue(ctx context.Context, slug string, number int64) error
}

// Items is what the writer reads of the work items.
type Items interface {
	List(ctx context.Context, f item.Filter) ([]item.Item, error)
}

// Threads is what the writer writes to the items' threads.
type Threads interface {
	AppendTx(tx *event.Tx, thread int64, e inbox.Entry) (inbox.Entry, error)
}

// Config is what New takes.
type Config struct {
	Store *store.Store
	Log   *event.Log
	Items Items
	Inbox Threads
	Hub   Hub
	// Change gives the item's fork and change; Landing what the landing
	// keeps of the item, with the commit its change landed as.
	Change  func(ctx context.Context, item int64) (change.Record, error)
	Landing func(ctx context.Context, item int64) (land.Record, error)
	// Endpoint is the hub's endpoint, which the approval's comment names.
	Endpoint string
	// Clock is the time; nil is time.Now.
	Clock func() time.Time
	// Retry is how long after a failed try a write is tried again, and
	// GiveUp how long after its first try a write that still fails is
	// given up; zero is DefaultRetry and DefaultGiveUp.
	Retry, GiveUp time.Duration
	// Interval is how often Run passes over the writes when nothing woke
	// it; zero is DefaultInterval.
	Interval time.Duration
	// Logger takes the errors of Run's passes; nil drops them.
	Logger io.Writer
}

// Service is the writer. Its methods are safe for concurrent use.
type Service struct {
	c    Config
	wake chan struct{}
	// passing runs one pass at a time, so that a write is not sent twice
	// at once.
	passing sync.Mutex
}

// New returns the writer with c.
func New(c Config) *Service {
	if c.Clock == nil {
		c.Clock = time.Now
	}
	if c.Retry <= 0 {
		c.Retry = DefaultRetry
	}
	if c.GiveUp <= 0 {
		c.GiveUp = DefaultGiveUp
	}
	if c.Interval <= 0 {
		c.Interval = DefaultInterval
	}
	if c.Logger == nil {
		c.Logger = io.Discard
	}
	return &Service{c: c, wake: make(chan struct{}, 1)}
}

// RegisterWith registers the writer's hook on the item's state changes:
// for an item imported from an issue it records the write the move
// starts and wakes Run, sending nothing itself, since the hook runs in
// the mover.
func (s *Service) RegisterWith(items *item.Service) { items.OnChange(s.changed) }

// purposeOf is what the move of an item from before to after writes to its
// issue, "" for nothing.
func purposeOf(before, after string) string {
	switch {
	case after == item.StateReady && (before == item.StatePlanning || before == item.StateAwaitingApproval):
		return forApproved
	case after == item.StateDone:
		return forDone
	case before == item.StateVerifying && after == item.StateAwaitingApproval:
		return forReverted
	case after == item.StateAbandoned:
		return forAbandoned
	}
	return ""
}

func (s *Service) changed(ctx context.Context, before, after item.Item) error {
	purpose := purposeOf(before.State, after.State)
	if after.Source.Type != item.SourceIssue || purpose == "" {
		return nil
	}
	// The mover's cancel does not lose the write: it is what tells the
	// issue.
	ctx = context.WithoutCancel(ctx)
	// The approval names the change approved, which the item has now: a
	// write held behind an earlier one of the item is tried when the item
	// may have another. A change not found here is looked up at the first
	// try.
	body := ""
	if purpose == forApproved {
		body, _ = s.approvedBody(ctx, after.Number, after.Workspace)
	}
	if err := s.record(ctx, after, purpose, body, false); err != nil {
		return fmt.Errorf("forge: recording the %s write of item %d: %w", purpose, after.Number, err)
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

// record stores the write for purpose of it, which made the move at
// it.StateSince, with its body, empty for one its first try builds; once
// stored for that move, or with once for any move, it stores none.
func (s *Service) record(ctx context.Context, it item.Item, purpose, body string, once bool) error {
	cond := `NOT EXISTS (SELECT 1 FROM forge_writes WHERE item = ? AND purpose = ? AND (? OR moved_at = ?))`
	movedAt := it.StateSince.UnixNano()
	return s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO forge_writes (item, workspace, thread, issue, purpose, moved_at, body, closes)
			SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE `+cond,
			it.Number, it.Workspace, it.Thread, it.Source.Issue, purpose, movedAt, body, purpose == forDone,
			it.Number, purpose, once, movedAt)
		return err
	})
}

// Start records the write of the state of every item imported from an
// issue that is done or abandoned and has none for that state, which a
// hook lost to a stop of the daemon leaves.
func (s *Service) Start(ctx context.Context) error {
	for _, state := range []string{item.StateDone, item.StateAbandoned} {
		items, err := s.c.Items.List(ctx, item.Filter{State: state})
		if err != nil {
			return fmt.Errorf("forge: the items %s: %w", state, err)
		}
		for _, it := range items {
			if it.Source.Type != item.SourceIssue {
				continue
			}
			if err := s.record(ctx, it, state, "", true); err != nil {
				return fmt.Errorf("forge: recording the %s write of item %d: %w", state, it.Number, err)
			}
		}
	}
	return nil
}

// Run passes over the writes at the interval, and when the hook recorded
// one, until ctx ends; the error of a pass is written to the logger and
// the next one tries again.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(s.c.Interval)
	defer ticker.Stop()
	for {
		if err := s.Pass(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintln(s.c.Logger, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

// write is a stored write.
type write struct {
	id, item, thread, issue   int64
	workspace, purpose, body  string
	commented, closes, closed bool
	firstTry, nextTry         int64
}

// Pass goes over the items with writes not yet taken or given up, each
// item's writes in the order recorded: it sends a write whose try is due,
// its comment with the worker credential and the Idempotency-Key
// nightshift-forge-<id>, and for done, once the comment was taken, the
// close; a write that fails holds the item's later ones until it is taken
// or given up, and the other items' writes go on. A failed try is tried
// again Retry later; one that fails GiveUp or more after the first try is
// given up with an entry forge_failed in the item's thread, which does not
// mark it unread. The error is the store's; a failed try is none.
func (s *Service) Pass(ctx context.Context) error {
	s.passing.Lock()
	defer s.passing.Unlock()
	writes, err := s.pending(ctx)
	if err != nil {
		return err
	}
	held := map[int64]bool{}
	for _, w := range writes {
		if held[w.item] {
			continue
		}
		now := s.c.Clock()
		if w.nextTry > now.UnixNano() {
			held[w.item] = true
			continue
		}
		tryErr := s.try(ctx, &w)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.store(ctx, w, now, tryErr); err != nil {
			return err
		}
		if tryErr != nil {
			held[w.item] = true
		}
	}
	return nil
}

// pending is every write not yet taken or given up, in the order recorded.
func (s *Service) pending(ctx context.Context) ([]write, error) {
	rows, err := s.c.Store.DB().QueryContext(ctx, `SELECT id, item, thread, issue, workspace, purpose, body,
		commented, closes, closed, first_try, next_try
		FROM forge_writes WHERE given_up = 0 AND (commented = 0 OR (closes = 1 AND closed = 0)) ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("forge: the writes: %w", err)
	}
	defer rows.Close()
	var out []write
	for rows.Next() {
		var w write
		if err := rows.Scan(&w.id, &w.item, &w.thread, &w.issue, &w.workspace, &w.purpose, &w.body,
			&w.commented, &w.closes, &w.closed, &w.firstTry, &w.nextTry); err != nil {
			return nil, fmt.Errorf("forge: the writes: %w", err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("forge: the writes: %w", err)
	}
	return out, nil
}

// callTimeout bounds each request of a try.
const callTimeout = 30 * time.Second

// errUnavailable is a try while the hub is not available to the worker
// credential, which counts as a failed one.
var errUnavailable = errors.New("the hub is not available to the worker token")

// try makes one try of w, building its body where it has none, and marks
// in w what the hub took.
func (s *Service) try(ctx context.Context, w *write) error {
	if w.body == "" {
		body, err := s.body(ctx, *w)
		if err != nil {
			return err
		}
		w.body = body
	}
	if !s.c.Hub.Available(hub.Worker) {
		return errUnavailable
	}
	// A hub that takes the request and never answers holds no pass.
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if !w.commented {
		key := "nightshift-forge-" + strconv.FormatInt(w.id, 10)
		if _, err := s.c.Hub.CommentIssue(ctx, w.workspace, w.issue, w.body, key); err != nil {
			return err
		}
		w.commented = true
	}
	if w.closes && !w.closed {
		if err := s.c.Hub.CloseIssue(ctx, w.workspace, w.issue); err != nil {
			return err
		}
		w.closed = true
	}
	return nil
}

// body is the comment of w: the approval names the item's change and the
// hub, done the commit the change landed as.
func (s *Service) body(ctx context.Context, w write) (string, error) {
	switch w.purpose {
	case forApproved:
		return s.approvedBody(ctx, w.item, w.workspace)
	case forDone:
		rec, err := s.c.Landing(ctx, w.item)
		if err != nil {
			return "", err
		}
		if rec.LandedSHA == "" {
			return "", fmt.Errorf("item %d has no landed commit", w.item)
		}
		return "nightshift: done. Commit " + rec.LandedSHA + " is on origin.", nil
	case forReverted:
		return bodyReverted, nil
	default:
		return bodyAbandoned, nil
	}
}

// approvedBody is the comment of the approval of the item n of the
// workspace slug: the item's change and the hub.
func (s *Service) approvedBody(ctx context.Context, n int64, slug string) (string, error) {
	rec, err := s.c.Change(ctx, n)
	if err != nil {
		return "", err
	}
	if rec.Change == 0 {
		return "", fmt.Errorf("item %d has no change", n)
	}
	if rec.Workspace != "" {
		slug = rec.Workspace
	}
	return fmt.Sprintf("nightshift: the plan is approved. The work is change %d of %s on %s.", rec.Change, slug, s.c.Endpoint), nil
}

// store keeps what the try of w at now did: what the hub took, and for a
// failed try, tryErr, the time of the next try, or the write given up
// with its entry.
func (s *Service) store(ctx context.Context, w write, now time.Time, tryErr error) error {
	if w.firstTry == 0 {
		w.firstTry = now.UnixNano()
	}
	givenUp := tryErr != nil && now.Sub(time.Unix(0, w.firstTry)) >= s.c.GiveUp
	next := int64(0)
	if tryErr != nil {
		next = now.Add(s.c.Retry).UnixNano()
	}
	err := s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE forge_writes SET body = ?, commented = ?, closed = ?, first_try = ?,
			next_try = ?, given_up = ? WHERE id = ?`, w.body, w.commented, w.closed, w.firstTry, next, givenUp, w.id)
		if err != nil {
			return err
		}
		// The workspace was removed meanwhile, and the thread with it.
		if n, err := res.RowsAffected(); err != nil || n == 0 || !givenUp {
			return err
		}
		_, err = s.c.Inbox.AppendTx(tx, w.thread, inbox.Entry{Kind: EntryForgeFailed,
			Text: fmt.Sprintf("could not write to issue #%d: %s", w.issue, errorText(tryErr))})
		return err
	})
	if err != nil {
		return fmt.Errorf("forge: the write %d of item %d: %w", w.id, w.item, err)
	}
	return nil
}

// errorText is "<error_type>: <message>" of an answer of the hub, else
// err's text.
func errorText(err error) string {
	var he *hub.Error
	if !errors.As(err, &he) {
		return err.Error()
	}
	name := he.ErrorType
	if name == "" {
		name = he.Code
	}
	if name == "" {
		name = strconv.Itoa(he.Status)
	}
	return name + ": " + he.Message
}

// RemoveWorkspace removes the writes of the items of the workspace slug,
// whose threads went with it; a failure is written to the logger.
func (s *Service) RemoveWorkspace(ctx context.Context, slug string) {
	err := s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM forge_writes WHERE workspace = ?`, slug)
		return err
	})
	if err != nil {
		fmt.Fprintf(s.c.Logger, "forge: removing the writes of %s: %v\n", slug, err)
	}
}
