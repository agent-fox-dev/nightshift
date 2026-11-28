// Package inbox keeps the threads the person reads: one per work item, one
// per registered workspace and one for the daily brief, each a list of
// entries with a mark of what is new since the person last opened it. The
// packages that act on items and workspaces write to it; the API serves
// it.
package inbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// DefaultPageSize is how many threads a page of Threads holds unless
// WithPageSize says otherwise.
const DefaultPageSize = 50

func init() {
	// The ids come from AUTOINCREMENT, so that an id is never given again
	// once its thread is removed. A thread is unread while first_unread_seq
	// holds the seq of its first entry since it was last read.
	store.Register("inbox",
		`CREATE TABLE threads (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL CHECK (kind IN ('item', 'workspace', 'brief')),
			workspace TEXT,
			item INTEGER,
			title TEXT NOT NULL,
			first_unread_seq INTEGER,
			last_activity INTEGER NOT NULL
		)`,
		`CREATE UNIQUE INDEX threads_item ON threads (item) WHERE kind = 'item'`,
		`CREATE UNIQUE INDEX threads_workspace ON threads (workspace) WHERE kind = 'workspace'`,
		`CREATE UNIQUE INDEX threads_brief ON threads (kind) WHERE kind = 'brief'`,
		`CREATE INDEX threads_activity ON threads (last_activity, id)`,
		`CREATE TABLE entries (
			thread_id INTEGER NOT NULL REFERENCES threads (id) ON DELETE CASCADE,
			seq INTEGER NOT NULL,
			time INTEGER NOT NULL,
			kind TEXT NOT NULL,
			text TEXT NOT NULL,
			PRIMARY KEY (thread_id, seq)
		)`,
	)
}

var (
	// ErrNotFound is the error for a thread, or a workspace, that does not
	// exist.
	ErrNotFound = errors.New("not found")
	// ErrInvalid is the error for an argument the inbox refuses.
	ErrInvalid = errors.New("invalid")
)

// failure is an error of the inbox: its message, and ErrNotFound or
// ErrInvalid as what it is.
type failure struct {
	is      error
	message string
}

func (e *failure) Error() string { return e.message }
func (e *failure) Unwrap() error { return e.is }

func notFound(format string, args ...any) error {
	return &failure{is: ErrNotFound, message: fmt.Sprintf(format, args...)}
}

func invalid(format string, args ...any) error {
	return &failure{is: ErrInvalid, message: fmt.Sprintf(format, args...)}
}

// Workspaces is the source of the registered workspaces, which
// *workspace.Service is.
type Workspaces interface {
	// Get returns the registered workspace slug, or an error wrapping
	// workspace.ErrNotFound.
	Get(ctx context.Context, slug string) (workspace.Workspace, error)
	// List returns every registered workspace.
	List(ctx context.Context) ([]workspace.Workspace, error)
}

// Option configures an Inbox.
type Option func(*Inbox)

// WithPageSize makes a page of Threads hold n threads.
func WithPageSize(n int) Option { return func(i *Inbox) { i.pageSize = n } }

// Inbox is the threads kept in a store. Its methods are safe for
// concurrent use. Every write goes through the event log's transaction, so
// that a change and its event are kept together and the inbox's writers
// run one at a time.
type Inbox struct {
	db       *sql.DB
	log      *event.Log
	clock    func() time.Time
	ws       Workspaces
	pageSize int
}

// New returns the inbox kept in st, which appends its events to log,
// takes the time of its entries from clock and the registered workspaces
// from ws.
func New(st *store.Store, log *event.Log, clock func() time.Time, ws Workspaces, opts ...Option) *Inbox {
	i := &Inbox{db: st.DB(), log: log, clock: clock, ws: ws, pageSize: DefaultPageSize}
	for _, opt := range opts {
		opt(i)
	}
	return i
}

// registered checks that slug is a registered workspace.
func (i *Inbox) registered(ctx context.Context, slug string) error {
	_, err := i.ws.Get(ctx, slug)
	if errors.Is(err, workspace.ErrNotFound) {
		return notFound("workspace %s is not registered", slug)
	}
	return err
}

// now is the clock's time as the store keeps it.
func (i *Inbox) now() time.Time { return time.Unix(0, i.clock().UnixNano()).UTC() }
