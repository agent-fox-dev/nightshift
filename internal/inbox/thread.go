package inbox

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
)

// The kinds of thread.
const (
	// KindItem is the thread of one work item.
	KindItem = "item"
	// KindWorkspace is the thread of one registered workspace.
	KindWorkspace = "workspace"
	// KindBrief is the one thread of the daily brief.
	KindBrief = "brief"
)

// The views of Threads.
const (
	// ViewAll is every thread.
	ViewAll = "all"
	// ViewUnread is the threads with an entry since they were last read.
	ViewUnread = "unread"
	// ViewAction is the threads with a decision that waits for the person.
	ViewAction = "action"
)

// entryKind is the form of an entry's kind: a free name, since the kinds
// belong to the packages that write them.
var entryKind = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Thread is a thread as the store holds it.
type Thread struct {
	ID   int64
	Kind string
	// Workspace is the slug of the thread's workspace, empty for the brief.
	Workspace string
	// Item is the number of the thread's item, 0 unless Kind is KindItem.
	Item  int64
	Title string
	// Unread is whether an entry marked the thread since it was last read.
	Unread bool
	// LastActivity is the time of the newest entry, or of the creation
	// while there is none.
	LastActivity time.Time
}

// Entry is one entry of a thread. Given to Append, Unread says whether the
// entry marks the thread unread; read back, whether it is the first unread
// entry of the thread or a later one.
type Entry struct {
	Seq    int64
	Time   time.Time
	Kind   string
	Text   string
	Unread bool
}

// Query selects the threads of Threads.
type Query struct {
	// View is ViewAll, ViewUnread or ViewAction; empty is ViewAll.
	View string
	// Workspace, when not empty, keeps the threads of that workspace.
	Workspace string
	// Cursor is the Next of the page before, empty for the first page.
	Cursor string
}

// Page is a page of threads, newest activity first.
type Page struct {
	Threads []Thread
	// Next is the cursor of the next page, empty after the last one.
	Next string
}

// threadUpdated is the data of the event thread.updated: the thread and
// its unread mark after the change.
type threadUpdated struct {
	Thread int64 `json:"thread"`
	Unread bool  `json:"unread"`
}

// querier is what the reads run on: the store, or a transaction.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

const threadColumns = `id, kind, COALESCE(workspace, ''), COALESCE(item, 0), title, first_unread_seq IS NOT NULL, last_activity`

type scanner interface{ Scan(dest ...any) error }

func scanThread(s scanner) (Thread, error) {
	var th Thread
	var nanos int64
	if err := s.Scan(&th.ID, &th.Kind, &th.Workspace, &th.Item, &th.Title, &th.Unread, &nanos); err != nil {
		return Thread{}, err
	}
	th.LastActivity = time.Unix(0, nanos).UTC()
	return th, nil
}

// CreateItemThread creates the thread of the work item item of workspace,
// titled title, in the caller's transaction, so that the item and its
// thread are kept together. An item has one thread: a second call for it
// fails.
func (i *Inbox) CreateItemThread(tx *event.Tx, workspace string, item int64, title string) (Thread, error) {
	switch {
	case workspace == "":
		return Thread{}, invalid("an item thread needs its workspace")
	case item < 1:
		return Thread{}, invalid("an item thread needs an item number of 1 or more")
	case title == "":
		return Thread{}, invalid("an item thread needs a title")
	}
	ctx := tx.Context()
	var existing int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM threads WHERE kind = 'item' AND item = ?`, item).Scan(&existing)
	if err == nil {
		return Thread{}, invalid("item %d already has thread %d", item, existing)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Thread{}, err
	}
	now := i.now()
	res, err := tx.ExecContext(ctx, `INSERT INTO threads (kind, workspace, item, title, last_activity) VALUES ('item', ?, ?, ?, ?)`,
		workspace, item, title, now.UnixNano())
	if err != nil {
		return Thread{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Thread{}, err
	}
	return Thread{ID: id, Kind: KindItem, Workspace: workspace, Item: item, Title: title, LastActivity: now}, nil
}

// WorkspaceThread returns the thread of the registered workspace slug,
// creating it at the first call. A slug that is not registered is
// ErrNotFound.
func (i *Inbox) WorkspaceThread(ctx context.Context, slug string) (Thread, error) {
	return i.ensure(ctx, KindWorkspace, slug, "workspace "+slug)
}

// BriefThread returns the installation's thread of the daily brief,
// creating it at the first call.
func (i *Inbox) BriefThread(ctx context.Context) (Thread, error) {
	return i.ensure(ctx, KindBrief, "", "daily brief")
}

// ensure returns the one thread of kind for slug, creating it when there
// is none; the uniqueness of the store makes concurrent first calls agree.
func (i *Inbox) ensure(ctx context.Context, kind, slug, title string) (Thread, error) {
	var ws sql.NullString
	if slug != "" {
		ws = sql.NullString{String: slug, Valid: true}
	}
	var th Thread
	err := i.log.Tx(ctx, func(tx *event.Tx) error {
		// Asked under the log's transaction, which a removal's hook waits
		// for, so that no thread outlives its workspace.
		if kind == KindWorkspace {
			if err := i.registered(ctx, slug); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO threads (kind, workspace, title, last_activity) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			kind, ws, title, i.now().UnixNano()); err != nil {
			return err
		}
		var err error
		th, err = scanThread(tx.QueryRowContext(ctx, `SELECT `+threadColumns+` FROM threads WHERE kind = ? AND workspace IS ?`, kind, ws))
		return err
	})
	if err != nil {
		return Thread{}, fmt.Errorf("%s thread: %w", kind, err)
	}
	return th, nil
}

// Append adds an entry to the thread id with the thread's next seq and the
// clock's time, or e.Time where it is set, makes the clock's time the
// thread's last activity, marks the
// thread unread when e.Unread says so, and appends the event
// thread.updated, all in one transaction. It returns the entry as stored.
// An unknown thread is ErrNotFound; a kind that is not a lower-case name
// or an empty text is ErrInvalid; either writes nothing.
func (i *Inbox) Append(ctx context.Context, id int64, e Entry) (Entry, error) {
	if err := validEntry(e); err != nil {
		return Entry{}, err
	}
	var out Entry
	err := i.log.Tx(ctx, func(tx *event.Tx) error {
		var err error
		out, err = i.AppendTx(tx, id, e)
		return err
	})
	return out, err
}

// AppendTx is Append in the caller's transaction, for a writer that keeps
// its own change and the entry together.
func (i *Inbox) AppendTx(tx *event.Tx, id int64, e Entry) (Entry, error) {
	if err := validEntry(e); err != nil {
		return Entry{}, err
	}
	ctx := tx.Context()
	var first sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT first_unread_seq FROM threads WHERE id = ?`, id).Scan(&first)
	if errors.Is(err, sql.ErrNoRows) {
		return Entry{}, notFound("thread %d does not exist", id)
	}
	if err != nil {
		return Entry{}, err
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM entries WHERE thread_id = ?`, id).Scan(&seq); err != nil {
		return Entry{}, err
	}
	now := i.now()
	// A writer whose entry closes a period it read up to, as the brief's
	// does, gives the entry that time, so that the next period starts
	// where this one ended.
	when := now
	if !e.Time.IsZero() {
		when = time.Unix(0, e.Time.UnixNano()).UTC()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO entries (thread_id, seq, time, kind, text) VALUES (?, ?, ?, ?, ?)`,
		id, seq, when.UnixNano(), e.Kind, e.Text); err != nil {
		return Entry{}, err
	}
	if e.Unread && !first.Valid {
		first = sql.NullInt64{Int64: seq, Valid: true}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE threads SET last_activity = ?, first_unread_seq = ? WHERE id = ?`,
		now.UnixNano(), first, id); err != nil {
		return Entry{}, err
	}
	if err := tx.Append("thread.updated", threadUpdated{Thread: id, Unread: first.Valid}); err != nil {
		return Entry{}, err
	}
	return Entry{Seq: seq, Time: when, Kind: e.Kind, Text: e.Text, Unread: first.Valid && seq >= first.Int64}, nil
}

func validEntry(e Entry) error {
	if !entryKind.MatchString(e.Kind) {
		return invalid("the entry kind %q is not a lower-case name of letters, digits and _", e.Kind)
	}
	if e.Text == "" {
		return invalid("the entry text is empty")
	}
	return nil
}

// MarkRead marks the thread id read and returns it, appending the event
// thread.updated only when it was unread. An unknown thread is
// ErrNotFound.
func (i *Inbox) MarkRead(ctx context.Context, id int64) (Thread, error) {
	var th Thread
	err := i.log.Tx(ctx, func(tx *event.Tx) error {
		var err error
		if th, err = thread(ctx, tx, id); err != nil {
			return err
		}
		if err := markRead(tx, th); err != nil {
			return err
		}
		th.Unread = false
		return nil
	})
	return th, err
}

// Read returns the thread id and its entries as they are, and marks it
// read in the same transaction, so that what is marked read is what was
// returned. An unknown thread is ErrNotFound.
func (i *Inbox) Read(ctx context.Context, id int64) (Thread, []Entry, error) {
	th, entries, _, err := i.read(ctx, id)
	return th, entries, err
}

// read is Read with the thread's decisions, oldest first, read in the
// same transaction.
func (i *Inbox) read(ctx context.Context, id int64) (Thread, []Entry, []Decision, error) {
	var th Thread
	var entries []Entry
	var list []Decision
	err := i.log.Tx(ctx, func(tx *event.Tx) error {
		var err error
		if th, err = thread(ctx, tx, id); err != nil {
			return err
		}
		if entries, err = threadEntries(ctx, tx, id); err != nil {
			return err
		}
		if list, err = decisions(ctx, tx, `d.thread_id = ? ORDER BY d.opened_at, d.id`, id); err != nil {
			return err
		}
		return markRead(tx, th)
	})
	if err != nil {
		return Thread{}, nil, nil, err
	}
	return th, entries, list, nil
}

// markRead clears the unread mark of th, when it has one, with its event.
func markRead(tx *event.Tx, th Thread) error {
	if !th.Unread {
		return nil
	}
	if _, err := tx.ExecContext(tx.Context(), `UPDATE threads SET first_unread_seq = NULL WHERE id = ?`, th.ID); err != nil {
		return err
	}
	return tx.Append("thread.updated", threadUpdated{Thread: th.ID})
}

// threadRemoved is the data of the event thread.removed.
type threadRemoved struct {
	Thread int64 `json:"thread"`
}

// RemoveWorkspace removes, in the caller's transaction, every thread of the
// workspace slug, the threads of its items and its own, with their entries
// and their decisions, and appends the event thread.removed for each, so
// that a removed workspace leaves nothing in the inbox. The brief's thread
// belongs to no workspace and stays.
func (i *Inbox) RemoveWorkspace(tx *event.Tx, slug string) error {
	ctx := tx.Context()
	rows, err := tx.QueryContext(ctx, `SELECT id FROM threads WHERE workspace = ? ORDER BY id`, slug)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		for _, del := range []string{
			`DELETE FROM decisions WHERE thread_id = ?`,
			`DELETE FROM entries WHERE thread_id = ?`,
			`DELETE FROM threads WHERE id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, del, id); err != nil {
				return err
			}
		}
		if err := tx.Append("thread.removed", threadRemoved{Thread: id}); err != nil {
			return err
		}
	}
	return nil
}

// Thread returns the thread id; an unknown thread is ErrNotFound.
func (i *Inbox) Thread(ctx context.Context, id int64) (Thread, error) {
	return thread(ctx, i.db, id)
}

func thread(ctx context.Context, q querier, id int64) (Thread, error) {
	th, err := scanThread(q.QueryRowContext(ctx, `SELECT `+threadColumns+` FROM threads WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Thread{}, notFound("thread %d does not exist", id)
	}
	return th, err
}

// Entries returns the entries of the thread id in seq order; an unknown
// thread is ErrNotFound.
func (i *Inbox) Entries(ctx context.Context, id int64) ([]Entry, error) {
	tx, err := i.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := thread(ctx, tx, id); err != nil {
		return nil, err
	}
	return threadEntries(ctx, tx, id)
}

func threadEntries(ctx context.Context, q querier, id int64) ([]Entry, error) {
	rows, err := q.QueryContext(ctx, `SELECT e.seq, e.time, e.kind, e.text,
			t.first_unread_seq IS NOT NULL AND e.seq >= t.first_unread_seq
		FROM entries e JOIN threads t ON t.id = e.thread_id
		WHERE e.thread_id = ? ORDER BY e.seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := []Entry{}
	for rows.Next() {
		var e Entry
		var nanos int64
		if err := rows.Scan(&e.Seq, &nanos, &e.Kind, &e.Text, &e.Unread); err != nil {
			return nil, err
		}
		e.Time = time.Unix(0, nanos).UTC()
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// Threads returns a page of the threads q selects, ordered by last
// activity newest first and by id descending among equals. An unknown view
// or a cursor Threads did not give is ErrInvalid; a workspace that is not
// registered is ErrNotFound. A workspace's threads leave out the brief.
func (i *Inbox) Threads(ctx context.Context, q Query) (Page, error) {
	view := q.View
	if view == "" {
		view = ViewAll
	}
	if view != ViewAll && view != ViewUnread && view != ViewAction {
		return Page{}, invalid("view must be all, unread or action")
	}
	cursor, err := decodeCursor(q.Cursor)
	if err != nil {
		return Page{}, err
	}
	if q.Workspace != "" {
		if err := i.registered(ctx, q.Workspace); err != nil {
			return Page{}, err
		}
	}
	where, args := []string{"1"}, []any{}
	switch view {
	case ViewUnread:
		where = append(where, "first_unread_seq IS NOT NULL")
	case ViewAction:
		where = append(where, "EXISTS (SELECT 1 FROM decisions d WHERE d.thread_id = threads.id AND d.state = 'open')")
	}
	if q.Workspace != "" {
		where, args = append(where, "workspace = ?"), append(args, q.Workspace)
	}
	if cursor != nil {
		where = append(where, "(last_activity < ? OR (last_activity = ? AND id < ?))")
		args = append(args, cursor.nanos, cursor.nanos, cursor.id)
	}
	// One more than a page is read, so that a page knows whether another
	// follows it.
	rows, err := i.db.QueryContext(ctx, `SELECT `+threadColumns+` FROM threads WHERE `+strings.Join(where, " AND ")+
		` ORDER BY last_activity DESC, id DESC LIMIT ?`, append(args, i.pageSize+1)...)
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	threads := []Thread{}
	for rows.Next() {
		th, err := scanThread(rows)
		if err != nil {
			return Page{}, err
		}
		threads = append(threads, th)
	}
	if err := rows.Err(); err != nil {
		return Page{}, err
	}
	page := Page{Threads: threads}
	if len(threads) > i.pageSize {
		page.Threads = threads[:i.pageSize]
		last := page.Threads[i.pageSize-1]
		page.Next = encodeCursor(last.LastActivity.UnixNano(), last.ID)
	}
	return page, nil
}

// cursor is the position after the last thread of a page.
type cursor struct{ nanos, id int64 }

func encodeCursor(nanos, id int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(nanos, 10) + ":" + strconv.FormatInt(id, 10)))
}

// decodeCursor reads a cursor encodeCursor gave; empty is the first page.
func decodeCursor(s string) (*cursor, error) {
	if s == "" {
		return nil, nil
	}
	bad := invalid("the cursor is not one this API gave")
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, bad
	}
	nanos, id, ok := strings.Cut(string(raw), ":")
	if !ok {
		return nil, bad
	}
	c := &cursor{}
	if c.nanos, err = strconv.ParseInt(nanos, 10, 64); err != nil {
		return nil, bad
	}
	if c.id, err = strconv.ParseInt(id, 10, 64); err != nil || c.id < 1 {
		return nil, bad
	}
	return c, nil
}
