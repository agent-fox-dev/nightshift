// Package item keeps the work items of the registered workspaces: what
// each is, where it came from, the one state it is in and the thread the
// inbox keeps of it. The packages that plan, implement, land and publish
// move an item through Transition; the API serves the items.
package item

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/keylock"
	"github.com/agent-fox-dev/nightshift/internal/runes"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

func init() {
	// The numbers come from AUTOINCREMENT, so that a number is never given
	// again once its item is removed, and a creation that is rolled back
	// leaves no gap. thread_id is set in the transaction that creates the
	// item, once its thread exists.
	store.Register("item",
		`CREATE TABLE items (
			number INTEGER PRIMARY KEY AUTOINCREMENT,
			workspace TEXT NOT NULL,
			kind TEXT NOT NULL,
			title TEXT NOT NULL,
			state TEXT NOT NULL,
			state_since INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			plan_approval INTEGER NOT NULL,
			source TEXT NOT NULL,
			parent INTEGER REFERENCES items (number) ON DELETE SET NULL,
			thread_id INTEGER
		)`,
		`CREATE INDEX items_workspace ON items (workspace, state)`,
		`CREATE INDEX items_parent ON items (parent)`,
	)
}

// The kinds of work item.
const (
	KindSpec          = "spec"
	KindDefect        = "defect"
	KindChangeRequest = "change_request"
)

// The types of an item's source.
const (
	SourceText  = "text"
	SourceIssue = "issue"
	SourceSpec  = "spec"
	SourceItem  = "item"
)

// MaxText is the longest text an item is created from, in Unicode code
// points.
const MaxText = 20000

// maxTitle is the longest title cut from a text, in Unicode code points.
const maxTitle = 80

var (
	// ErrNotFound is the error for an item, or a workspace, that does not
	// exist.
	ErrNotFound = errors.New("not found")
	// ErrInvalid is the error for an argument the item service refuses.
	ErrInvalid = errors.New("invalid")
	// ErrTransition is the error for a move of an item its state does not
	// allow.
	ErrTransition = errors.New("transition not allowed")
)

// failure is an error of the item service: its message, and ErrNotFound,
// ErrInvalid or ErrTransition as what it is.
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
type Workspaces = inbox.Workspaces

// Source is where an item came from; Type says which of its members are
// set.
// The store keeps it as its JSON.
type Source struct {
	Type string `json:"type"`
	// Text is the text of a text item and of an item created from another.
	Text string `json:"text,omitempty"`
	// Issue, URL, Title, Body, Labels, Comments and CommentsTruncated are
	// those of the issue an issue item was imported from.
	Issue             int64     `json:"issue,omitempty"`
	URL               string    `json:"url,omitempty"`
	Title             string    `json:"title,omitempty"`
	Body              string    `json:"body,omitempty"`
	Labels            []string  `json:"labels,omitempty"`
	Comments          []Comment `json:"comments,omitempty"`
	CommentsTruncated bool      `json:"comments_truncated,omitempty"`
	// SpecID, SpecName and Dir are those of the package a spec item was
	// imported from, Dir relative to the repository's root.
	SpecID   string `json:"spec_id,omitempty"`
	SpecName string `json:"spec_name,omitempty"`
	Dir      string `json:"dir,omitempty"`
	// Item is the number of the item an item was created from.
	Item int64 `json:"item,omitempty"`
}

// Comment is a comment of an imported issue.
type Comment struct {
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

// Waiting is the open decision an item waits for.
type Waiting struct {
	ID       int64
	Kind     string
	Question string
}

// Item is a work item.
type Item struct {
	Number       int64
	Workspace    string
	Kind         string
	Title        string
	State        string
	StateSince   time.Time
	CreatedAt    time.Time
	PlanApproval bool
	Source       Source
	// Parent is the number of the item it was created from, 0 for none.
	Parent int64
	// Children are the numbers of the items created from it, ascending.
	Children []int64
	// Thread is the id of its thread.
	Thread int64
	// WaitingOn is its oldest open decision, nil when none is open.
	WaitingOn *Waiting
	// Markers are the names of the registered markers that hold for it, in
	// the order they were registered.
	Markers []string
	// WaitsFor is what its next session waits for, as the function
	// registered with RegisterWaits says, "" for nothing.
	WaitsFor string
}

// NewItem is what Create takes.
type NewItem struct {
	Workspace string
	Text      string
	// Kind is KindDefect or KindChangeRequest; empty is KindChangeRequest.
	Kind string
	// NoPlanApproval stores that the item's plan needs no approval.
	NoPlanApproval bool
}

// Filter selects the items of List.
type Filter struct {
	// Workspace, when not empty, keeps the items of that workspace.
	Workspace string
	// State, when not empty, keeps the items in that state.
	State string
	// Open keeps the items that are not done or abandoned.
	Open bool
}

// Service is the work items kept in a store. Its methods are safe for
// concurrent use. Every write goes through the event log's transaction, so
// that a change, its thread's entry and its event are kept together and
// the writers run one at a time.
type Service struct {
	db     *sql.DB
	inbox  *inbox.Inbox
	log    *event.Log
	ws     Workspaces
	clock  func() time.Time
	logger io.Writer
	// hub is nil, and checkout too, for a service that imports nothing.
	hub      *hub.Client
	checkout Checkout
	// imports runs one import of a package per workspace at a time, so
	// that a checkout is read before the next one changes it.
	imports keylock.Map[string]

	// mu guards the hooks, the markers and waits.
	mu        sync.RWMutex
	onCreated []func(ctx context.Context, it Item) error
	onChange  []func(ctx context.Context, before, after Item) error
	onAbandon []abandonHook
	markers   []marker
	waits     func(ctx context.Context, it Item) string
}

// marker is a marker function registered with RegisterMarker or
// RegisterMarkerFunc: the name of the marker that holds for an item, ""
// for none.
type marker func(ctx context.Context, it Item) string

// New returns the item service kept in st, whose items' threads are
// kept by in, which appends its events to log, takes the registered
// workspaces from ws and the time from clock, and writes the errors of
// its hooks to logger. It imports issues and packages once opts give it
// the hub (WithHub) and a checkout (WithCheckout).
func New(st *store.Store, in *inbox.Inbox, log *event.Log, ws Workspaces, clock func() time.Time, logger io.Writer, opts ...Option) *Service {
	s := &Service{db: st.DB(), inbox: in, log: log, ws: ws, clock: clock, logger: logger}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// OnCreated makes fn be called with every item created from now on, once
// it is stored; an error of fn is written to the log and undoes nothing.
func (s *Service) OnCreated(fn func(ctx context.Context, it Item) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onCreated = append(s.onCreated, fn)
}

// OnChange makes fn be called with the item before and after every
// transition from now on, once it is stored; an error of fn is written to
// the log and undoes nothing.
func (s *Service) OnChange(fn func(ctx context.Context, before, after Item) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onChange = append(s.onChange, fn)
}

// RegisterWaits makes fn say what the next session of an item waits for
// when the item is read, "" for nothing, replacing the function
// registered before.
func (s *Service) RegisterWaits(fn func(ctx context.Context, it Item) string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waits = fn
}

// RegisterMarker makes name a marker of every item for which fn reports
// true when the item is read; the markers of an item are in the order
// they were registered.
func (s *Service) RegisterMarker(name string, fn func(ctx context.Context, it Item) bool) {
	s.RegisterMarkerFunc(func(ctx context.Context, it Item) string {
		if fn(ctx, it) {
			return name
		}
		return ""
	})
}

// RegisterMarkerFunc makes the name fn gives a marker of every item it
// gives one for when the item is read, "" giving none: one call names one
// of a set of markers that share their work, at the place of the
// registration among the others.
func (s *Service) RegisterMarkerFunc(fn func(ctx context.Context, it Item) string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markers = append(s.markers, fn)
}

// Create stores a work item made from n.Text in the registered workspace
// n.Workspace, in the state new, with its thread, the thread's entry
// created and the event item.created, in one transaction, then calls the
// OnCreated hooks. Its title is the text's first line that is not blank,
// cut to 80 code points. A missing workspace, a text outside 1 to MaxText
// code points or a kind other than defect and change_request is
// ErrInvalid; a workspace not registered is ErrNotFound. Either stores
// nothing.
func (s *Service) Create(ctx context.Context, n NewItem) (Item, error) {
	if n.Workspace == "" {
		return Item{}, invalid("workspace is missing")
	}
	kind, err := textKind(n.Kind, KindChangeRequest)
	if err != nil {
		return Item{}, err
	}
	if err := validText(n.Text); err != nil {
		return Item{}, err
	}
	if _, err := s.ws.Get(ctx, n.Workspace); errors.Is(err, workspace.ErrNotFound) {
		return Item{}, notFound("workspace %s is not registered", n.Workspace)
	} else if err != nil {
		return Item{}, err
	}
	return s.insert(ctx, record{workspace: n.Workspace, kind: kind, title: TitleOf(n.Text), planApproval: !n.NoPlanApproval,
		source: Source{Type: SourceText, Text: n.Text}})
}

// CreateLinked stores a work item made from text, of the kind defect or
// change_request, in the workspace of the item parent and as its child,
// with the source item, as Create does, and appends the entry linked_item
// to the parent's thread without marking it unread. An unknown parent is
// ErrNotFound; another kind or a text outside 1 to MaxText code points is
// ErrInvalid. Either stores nothing.
func (s *Service) CreateLinked(ctx context.Context, parent int64, kind, text string) (Item, error) {
	if _, err := textKind(kind, ""); err != nil {
		return Item{}, err
	}
	if err := validText(text); err != nil {
		return Item{}, err
	}
	return s.insert(ctx, record{kind: kind, title: TitleOf(text), planApproval: true, parent: parent,
		source: Source{Type: SourceItem, Item: parent, Text: text}})
}

// textKind is the kind of an item made from a text, def when kind is
// empty.
func textKind(kind, def string) (string, error) {
	if kind == "" && def != "" {
		return def, nil
	}
	if kind != KindDefect && kind != KindChangeRequest {
		return "", invalid("kind must be defect or change_request, not %q", kind)
	}
	return kind, nil
}

func validText(text string) error {
	if n := utf8.RuneCountInString(text); n < 1 || n > MaxText {
		return invalid("text must have 1 to %d characters, not %d", MaxText, n)
	}
	return nil
}

// TitleOf is the title of an item made from text: its first line that is
// not blank, cut to 80 code points, and untitled when every line is
// blank. The first line alone could be empty, and a thread needs a title
// (ADR 02).
func TitleOf(text string) string {
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		return runes.Cut(line, maxTitle)
	}
	return "untitled"
}

// record is an item as insert stores it.
type record struct {
	// workspace is empty for a child, which takes its parent's.
	workspace    string
	kind         string
	title        string
	planApproval bool
	source       Source
	parent       int64
	// unique, when set, refuses the item in the transaction that would
	// store it, so that two imports of one source do not both store it.
	unique func(ctx context.Context, q querier) error
}

// itemEvent is the data of the events item.created and item.updated.
type itemEvent struct {
	Item      int64  `json:"item"`
	Workspace string `json:"workspace"`
	State     string `json:"state"`
	Thread    string `json:"thread"`
}

func eventOf(it Item) itemEvent {
	return itemEvent{Item: it.Number, Workspace: it.Workspace, State: it.State, Thread: inbox.ThreadPath(it.Thread)}
}

// AppendUpdated appends to tx the event item.updated of it, for a package
// that changes what is reported of an item without a transition, such as
// its markers.
func AppendUpdated(tx *event.Tx, it Item) error { return tx.Append("item.updated", eventOf(it)) }

// insert stores rec as a new item with the next number, its thread and the
// entry created, the parent's entry linked_item for a child, and the
// event item.created, in one transaction, then calls the OnCreated hooks.
func (s *Service) insert(ctx context.Context, rec record) (Item, error) {
	raw, err := json.Marshal(rec.source)
	if err != nil {
		return Item{}, err
	}
	var it Item
	err = s.log.Tx(ctx, func(tx *event.Tx) error {
		if rec.unique != nil {
			if err := rec.unique(ctx, tx); err != nil {
				return err
			}
		}
		var parent Item
		var parentNumber sql.NullInt64
		if rec.parent != 0 {
			var err error
			if parent, err = readItem(ctx, tx, rec.parent); err != nil {
				return err
			}
			rec.workspace, parentNumber = parent.Workspace, sql.NullInt64{Int64: parent.Number, Valid: true}
		}
		// Asked again under the log's transaction, which a removal's hook
		// waits for: a workspace removed since the caller's check gets no
		// item, and one removed after this read takes the item with it.
		if _, err := s.ws.Get(ctx, rec.workspace); errors.Is(err, workspace.ErrNotFound) {
			return notFound("workspace %s is not registered", rec.workspace)
		} else if err != nil {
			return err
		}
		now := s.now().UnixNano()
		res, err := tx.ExecContext(ctx, `INSERT INTO items (workspace, kind, title, state, state_since, created_at, plan_approval, source, parent)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			rec.workspace, rec.kind, rec.title, StateNew, now, now, rec.planApproval, string(raw), parentNumber)
		if err != nil {
			return err
		}
		number, err := res.LastInsertId()
		if err != nil {
			return err
		}
		th, err := s.inbox.CreateItemThread(tx, rec.workspace, number, rec.title)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE items SET thread_id = ? WHERE number = ?`, th.ID, number); err != nil {
			return err
		}
		text := fmt.Sprintf("item %d created: %s", number, rec.title)
		if _, err := s.inbox.AppendTx(tx, th.ID, inbox.Entry{Kind: "created", Text: text}); err != nil {
			return err
		}
		if rec.parent != 0 {
			if _, err := s.inbox.AppendTx(tx, parent.Thread, inbox.Entry{Kind: "linked_item", Text: text}); err != nil {
				return err
			}
		}
		if it, err = readItem(ctx, tx, number); err != nil {
			return err
		}
		return tx.Append("item.created", eventOf(it))
	})
	if err != nil {
		return Item{}, err
	}
	// The item is stored: what the hooks start for it must not depend on
	// the caller staying.
	ctx = context.WithoutCancel(ctx)
	s.mu.RLock()
	hooks := slices.Clone(s.onCreated)
	s.mu.RUnlock()
	for _, fn := range hooks {
		if err := fn(ctx, it); err != nil {
			fmt.Fprintf(s.logger, "item %d: creation hook: %v\n", it.Number, err)
		}
	}
	return s.decorate(ctx, it)
}

// querier is what the reads run on: the store, or a transaction.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

const itemColumns = `number, workspace, kind, title, state, state_since, created_at, plan_approval, source, COALESCE(parent, 0), COALESCE(thread_id, 0)`

type scanner interface{ Scan(dest ...any) error }

func scanItem(sc scanner) (Item, error) {
	var it Item
	var since, created int64
	var source string
	if err := sc.Scan(&it.Number, &it.Workspace, &it.Kind, &it.Title, &it.State, &since, &created, &it.PlanApproval, &source,
		&it.Parent, &it.Thread); err != nil {
		return Item{}, err
	}
	it.StateSince, it.CreatedAt = time.Unix(0, since).UTC(), time.Unix(0, created).UTC()
	if err := json.Unmarshal([]byte(source), &it.Source); err != nil {
		return Item{}, fmt.Errorf("item %d: source: %w", it.Number, err)
	}
	return it, nil
}

// readItem reads the item number with its children; an unknown number is
// ErrNotFound.
func readItem(ctx context.Context, q querier, number int64) (Item, error) {
	it, err := scanItem(q.QueryRowContext(ctx, `SELECT `+itemColumns+` FROM items WHERE number = ?`, number))
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, notFound("item %d does not exist", number)
	}
	if err != nil {
		return Item{}, err
	}
	children, err := childrenOf(ctx, q, `parent = ?`, number)
	if err != nil {
		return Item{}, err
	}
	it.Children = children[number]
	if it.Children == nil {
		it.Children = []int64{}
	}
	return it, nil
}

// childrenOf is the numbers of the children the condition where selects,
// by parent, ascending.
func childrenOf(ctx context.Context, q querier, where string, args ...any) (map[int64][]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT parent, number FROM items WHERE `+where+` ORDER BY number`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var parent, number int64
		if err := rows.Scan(&parent, &number); err != nil {
			return nil, err
		}
		out[parent] = append(out[parent], number)
	}
	return out, rows.Err()
}

// decorate adds to it what is read rather than stored: the oldest open
// decision of its thread, its markers and what its next session waits
// for.
func (s *Service) decorate(ctx context.Context, it Item) (Item, error) {
	open, err := s.inbox.OpenDecisions(ctx, it.Number)
	if err != nil {
		return Item{}, err
	}
	it.WaitingOn = nil
	if len(open) > 0 {
		it.WaitingOn = &Waiting{ID: open[0].ID, Kind: open[0].Kind, Question: open[0].Question}
	}
	s.mu.RLock()
	markers := slices.Clone(s.markers)
	waits := s.waits
	s.mu.RUnlock()
	it.Markers = []string{}
	for _, m := range markers {
		if name := m(ctx, it); name != "" {
			it.Markers = append(it.Markers, name)
		}
	}
	it.WaitsFor = ""
	if waits != nil {
		it.WaitsFor = waits(ctx, it)
	}
	return it, nil
}

// Get returns the item number; an unknown number is ErrNotFound.
func (s *Service) Get(ctx context.Context, number int64) (Item, error) {
	it, err := readItem(ctx, s.db, number)
	if err != nil {
		return Item{}, err
	}
	return s.decorate(ctx, it)
}

// List returns the items f selects, ascending by number. A state that is
// not one of the eleven is ErrInvalid; a workspace that is not registered
// is ErrNotFound.
func (s *Service) List(ctx context.Context, f Filter) ([]Item, error) {
	where, args := []string{"1"}, []any{}
	if f.State != "" {
		if !slices.Contains(states, f.State) {
			return nil, invalid("state must be one of %s, not %q", strings.Join(states, ", "), f.State)
		}
		where, args = append(where, "state = ?"), append(args, f.State)
	}
	if f.Open {
		where, args = append(where, "state NOT IN (?, ?)"), append(args, StateDone, StateAbandoned)
	}
	if f.Workspace != "" {
		if _, err := s.ws.Get(ctx, f.Workspace); errors.Is(err, workspace.ErrNotFound) {
			return nil, notFound("workspace %s is not registered", f.Workspace)
		} else if err != nil {
			return nil, err
		}
		where, args = append(where, "workspace = ?"), append(args, f.Workspace)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT `+itemColumns+` FROM items WHERE `+strings.Join(where, " AND ")+` ORDER BY number`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Item{}
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	children, err := childrenOf(ctx, tx, `parent IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for n := range items {
		items[n].Children = children[items[n].Number]
		if items[n].Children == nil {
			items[n].Children = []int64{}
		}
		if items[n], err = s.decorate(ctx, items[n]); err != nil {
			return nil, err
		}
	}
	return items, nil
}

// OpenCounts returns how many items of the workspace slug are in each
// state that is not done or abandoned; a state no such item is in is left
// out, so that a workspace without open items gives an empty map.
func (s *Service) OpenCounts(ctx context.Context, slug string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT state, COUNT(*) FROM items WHERE workspace = ? AND state NOT IN (?, ?) GROUP BY state`,
		slug, StateDone, StateAbandoned)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return nil, err
		}
		out[state] = n
	}
	return out, rows.Err()
}

// now is the clock's time as the store keeps it.
func (s *Service) now() time.Time { return time.Unix(0, s.clock().UnixNano()).UTC() }
