// Package inbox keeps the threads the person reads: one per work item, one
// per registered workspace and one for the daily brief, each a list of
// entries with a mark of what is new since the person last opened it, and
// the decisions that wait in them for the person's answer. The packages
// that act on items and workspaces write to it and declare the kinds of
// decision they open; the API serves it.
package inbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/notify"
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
		// A decision keeps the options it was opened with, as JSON, so that
		// it reads the same after a later registration. carried_out,
		// failure_noted and next_attempt are the dispatch's state of an
		// answer; last_reminder is the time of its newest reminder.
		`CREATE TABLE decisions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL,
			state TEXT NOT NULL CHECK (state IN ('open', 'answered', 'closed')),
			thread_id INTEGER NOT NULL REFERENCES threads (id) ON DELETE CASCADE,
			question TEXT NOT NULL,
			evidence TEXT NOT NULL,
			options TEXT NOT NULL,
			blocks TEXT NOT NULL,
			opened_at INTEGER NOT NULL,
			answer_option TEXT,
			answer_comment TEXT,
			answer_record INTEGER,
			answered_at INTEGER,
			carried_out INTEGER NOT NULL DEFAULT 0,
			failure_noted INTEGER NOT NULL DEFAULT 0,
			next_attempt INTEGER,
			closed_reason TEXT,
			last_reminder INTEGER
		)`,
		`CREATE INDEX decisions_thread ON decisions (thread_id, opened_at, id)`,
		`CREATE INDEX decisions_state ON decisions (state, opened_at, id)`,
		// An urgent decision is listed before the others while it is open.
		`ALTER TABLE decisions ADD COLUMN urgent INTEGER NOT NULL DEFAULT 0`,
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

// Setting configures an Inbox.
type Setting func(*Inbox)

// WithPageSize makes a page of Threads and of Decisions hold n.
func WithPageSize(n int) Setting { return func(i *Inbox) { i.pageSize = n } }

// WithRetryInterval makes a handler that failed be called again d later,
// instead of DefaultRetryInterval.
func WithRetryInterval(d time.Duration) Setting { return func(i *Inbox) { i.retry = d } }

// WithReminderPeriod makes an open decision get a reminder every d,
// instead of DefaultReminderPeriod.
func WithReminderPeriod(d time.Duration) Setting { return func(i *Inbox) { i.period = d } }

// WithReminderInterval makes Run look for the reminders due every d,
// instead of DefaultReminderInterval.
func WithReminderInterval(d time.Duration) Setting {
	return func(i *Inbox) { i.remindEvery = d }
}

// WithLog makes Run write the errors of its passes to w, one line each;
// without it they are dropped.
func WithLog(w io.Writer) Setting { return func(i *Inbox) { i.logger = w } }

// Notifier tells the person of an event, without waiting for them; a
// *notify.Notifier is one.
type Notifier interface {
	Notify(notify.Event)
}

// WithNotifier makes the inbox tell n when a decision opens and when a
// reminder is written; without it nobody is told.
func WithNotifier(n Notifier) Setting { return func(i *Inbox) { i.notifier = n } }

// Inbox is the threads kept in a store. Its methods are safe for
// concurrent use. Every write goes through the event log's transaction, so
// that a change and its event are kept together and the inbox's writers
// run one at a time.
type Inbox struct {
	db          *sql.DB
	log         *event.Log
	clock       func() time.Time
	ws          Workspaces
	pageSize    int
	retry       time.Duration
	period      time.Duration
	remindEvery time.Duration
	logger      io.Writer
	// notifier is told of every decision opened and every reminder; nil
	// tells nobody.
	notifier Notifier

	// mu guards the registry of decision kinds and their handlers.
	mu       sync.RWMutex
	kinds    map[string]Kind
	handlers map[handlerKey]Handler

	// dispatching makes dispatch passes run one at a time, so that one
	// answer is not handed to two calls of its handler at once.
	dispatching sync.Mutex
	// wake asks Run for a dispatch pass; it holds one request at most.
	wake chan struct{}
}

// New returns the inbox kept in st, which appends its events to log,
// takes the time of its entries from clock and the registered workspaces
// from ws.
func New(st *store.Store, log *event.Log, clock func() time.Time, ws Workspaces, opts ...Setting) *Inbox {
	i := &Inbox{
		db:          st.DB(),
		log:         log,
		clock:       clock,
		ws:          ws,
		pageSize:    DefaultPageSize,
		retry:       DefaultRetryInterval,
		period:      DefaultReminderPeriod,
		remindEvery: DefaultReminderInterval,
		logger:      io.Discard,
		kinds:       map[string]Kind{},
		handlers:    map[handlerKey]Handler{},
		wake:        make(chan struct{}, 1),
	}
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

// notifyDecision tells the notifier of event about d at the time at. It is
// called once the transaction that stored what it tells of committed, so
// that the person who looks finds it.
func (i *Inbox) notifyDecision(event string, d Decision, at time.Time) {
	if i.notifier == nil {
		return
	}
	keys := make([]string, 0, len(d.Options))
	for _, o := range d.Options {
		keys = append(keys, o.Key)
	}
	i.notifier.Notify(notify.Event{
		Event: event, Time: at, Workspace: d.Workspace, Item: d.Item, Thread: threadPath(d.Thread),
		Decision: &notify.DecisionRef{ID: d.ID, Kind: d.Kind, Question: d.Question, Options: keys},
	})
}

// now is the clock's time as the store keeps it.
func (i *Inbox) now() time.Time { return time.Unix(0, i.clock().UnixNano()).UTC() }
