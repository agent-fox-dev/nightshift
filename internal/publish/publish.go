// Package publish pushes a workspace's default branch to its origin once
// what landed on it is verified, and finishes the items it carries.
package publish

import (
	"context"
	"database/sql"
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
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

func init() {
	store.Register("publish",
		// One row per workspace: the pushes that failed in a row with an
		// answer that is tried again, and when the next may be asked
		// (RFC 3339 in UTC, empty for at once), the same for the syncs,
		// and the origin decision opened for it, 0 for none.
		`CREATE TABLE publish_workspaces (
			workspace TEXT PRIMARY KEY,
			push_failures INTEGER NOT NULL DEFAULT 0,
			push_next TEXT NOT NULL DEFAULT '',
			sync_failures INTEGER NOT NULL DEFAULT 0,
			sync_next TEXT NOT NULL DEFAULT '',
			origin_decision INTEGER NOT NULL DEFAULT 0
		)`,
		// Per answered origin decision: its item, 0 for one on the
		// workspace's thread, and whether its answer was carried out; a
		// row not carried out is the answer of a paused item, kept for its
		// resume.
		`CREATE TABLE publish_answers (
			decision INTEGER PRIMARY KEY,
			item INTEGER NOT NULL DEFAULT 0,
			carried INTEGER NOT NULL DEFAULT 0
		)`,
		// Per item whose push origin took: that its entries push and
		// published were written, in their transaction, before the item
		// moves to done, so that a step called again after a stop only
		// moves it.
		`CREATE TABLE publish_items (
			item INTEGER PRIMARY KEY,
			written_at TEXT NOT NULL
		)`,
	)
}

// The defaults of the tries of a push or a sync that failed.
const (
	DefaultRetryInterval = time.Minute
	DefaultRetries       = 5
)

// KindOrigin is the kind of the decision about an origin that refused a
// push or diverged.
const KindOrigin = "origin"

// OptionRetry is the one option of an origin decision.
const OptionRetry = "retry"

// Workspaces reads a registered workspace and sets its state.
type Workspaces interface {
	Get(ctx context.Context, slug string) (workspace.Workspace, error)
	SetState(ctx context.Context, slug string, state workspace.State) error
}

// Changes gives an item's change.
type Changes interface {
	Get(ctx context.Context, n int64) (change.Record, error)
}

// Sessions counts the tokens the sessions of an item spent.
type Sessions interface {
	ItemTokens(ctx context.Context, n int64) (int64, error)
}

// Health verifies a tip a sync brought in, says whether one awaits its
// health command and whether the command passed on a commit, and gives
// the repair items of an item.
type Health interface {
	TipPending(ctx context.Context, slug string) (bool, error)
	PendingTip(ctx context.Context, slug string) (commit string, pending bool, err error)
	VerifyTip(ctx context.Context, slug, commit string) error
	Verified(ctx context.Context, slug, commit string) (bool, error)
	RepairsOf(ctx context.Context, n int64) ([]int64, error)
}

// Land syncs a workspace from origin.
type Land interface {
	SyncOrigin(ctx context.Context, slug string) (land.SyncResult, error)
}

// Hub is what the service reads of the hub and asks of it.
type Hub interface {
	Available(cred hub.Credential) bool
	Workspace(ctx context.Context, slug string) (hub.Workspace, error)
	Change(ctx context.Context, slug string, number int64, include ...string) (hub.Change, error)
	Push(ctx context.Context, slug, branch string) (hub.PushResult, error)
}

// Notifier tells the person of an event, without waiting for them.
type Notifier interface {
	Notify(e notify.Event)
}

// Scheduler says whether an item is paused, calls the functions
// registered with OnResume with an item a resume lets go, and calls the
// steps again soon when woken.
type Scheduler interface {
	Paused(n int64) bool
	OnResume(fn func(ctx context.Context, it item.Item) error)
	Wake()
}

// Config is what a Service is built from.
type Config struct {
	Store      *store.Store
	Log        *event.Log
	Items      *item.Service
	Inbox      *inbox.Inbox
	Workspaces Workspaces
	Changes    Changes
	Sessions   Sessions
	Health     Health
	Land       Land
	Hub        Hub
	Notifier   Notifier
	// Sched holds the answers of a paused item until its resume and is
	// woken after an answer; nil for none.
	Sched Scheduler
	// Now is the service's clock; time.Now when nil.
	Now func() time.Time
	// RetryInterval is how long after a push that failed the next is
	// asked, DefaultRetryInterval when zero, and Retries how many further
	// tries are made, DefaultRetries when zero.
	RetryInterval time.Duration
	Retries       int
	// AfterFunc starts the timer of the next try of a sync that failed;
	// time.AfterFunc when nil.
	AfterFunc func(d time.Duration, f func()) Timer
	// Logger is where the errors of the tries of a sync are written;
	// io.Discard when nil.
	Logger io.Writer
}

// Service publishes the workspaces' default branches to origin.
type Service struct {
	cfg Config

	// mu guards locks, one per workspace, the pending tries of the syncs,
	// one per workspace at most, and whether the tries are stopped.
	mu      sync.Mutex
	locks   map[string]chan struct{}
	tries   map[string]*syncTry
	stopped bool
	// triesCtx is the context of every try, which stopTries ends, and
	// running counts the tries under way.
	triesCtx  context.Context
	stopTries context.CancelFunc
	running   sync.WaitGroup
}

// New returns a service built from cfg.
func New(cfg Config) *Service {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = DefaultRetryInterval
	}
	if cfg.Retries <= 0 {
		cfg.Retries = DefaultRetries
	}
	if cfg.AfterFunc == nil {
		cfg.AfterFunc = afterFunc
	}
	if cfg.Logger == nil {
		cfg.Logger = io.Discard
	}
	s := &Service{cfg: cfg, locks: map[string]chan struct{}{}, tries: map[string]*syncTry{}}
	s.triesCtx, s.stopTries = context.WithCancel(context.Background())
	return s
}

// RegisterDecisions declares the decision kind origin with the handler of
// its answer retry, and the function that carries out the answers a pause
// held at the item's resume. The daemon calls it whether or not the step
// is registered, so that the inbox serves and carries out a decision a
// stopped daemon left.
func (s *Service) RegisterDecisions() error {
	err := s.cfg.Inbox.RegisterKind(inbox.Kind{Name: KindOrigin, Options: []inbox.Option{
		{Key: OptionRetry, Does: "syncs from origin and pushes again"},
	}})
	if err != nil {
		return err
	}
	s.cfg.Inbox.OnAnswer(KindOrigin, OptionRetry, s.Retry)
	if s.cfg.Sched != nil {
		s.cfg.Sched.OnResume(s.resumed)
	}
	return nil
}

// hold holds the workspace slug for its origin: it opens an origin
// decision on the thread, of the item n or of the workspace for 0, with
// the question and the evidence, stores its id, sets a green workspace
// held and tells the person. A workspace with an origin decision open
// gets no second one and tells nobody; it is only held again, should a
// stop have come between the decision and the state.
// The decision comes before the state: a workspace held with no decision
// open would wait for nobody, while a decision open in a green workspace
// holds it at the next refusal (ADR 10). A red workspace stays red: red
// is the health's to lift.
func (s *Service) hold(ctx context.Context, slug string, n, thread int64, question string, evidence []inbox.Evidence) error {
	d, found, err := s.openOrigin(ctx, slug)
	if err != nil {
		return err
	}
	if !found {
		d, err = s.cfg.Inbox.Open(ctx, inbox.OpenRequest{
			Kind:        KindOrigin,
			Thread:      thread,
			Question:    question,
			Evidence:    evidence,
			Recommended: OptionRetry,
			Blocks:      "workspace " + slug,
		})
		if err != nil {
			return fmt.Errorf("opening the origin decision of %s: %w", slug, err)
		}
	}
	if err := s.setDecision(ctx, slug, d.ID); err != nil {
		return err
	}
	ws, err := s.cfg.Workspaces.Get(ctx, slug)
	if err != nil {
		return err
	}
	if ws.State == workspace.Green {
		if err := s.cfg.Workspaces.SetState(ctx, slug, workspace.Held); err != nil {
			return err
		}
	}
	if !found && s.cfg.Notifier != nil {
		s.cfg.Notifier.Notify(notify.Event{Event: land.EventWorkspaceHeld, Time: s.cfg.Now(), Workspace: slug, Item: n,
			Thread: threadPath(thread)})
	}
	return nil
}

// openOrigin is the origin decision open for the workspace slug, and
// whether there is one: the one whose id is stored, else one a stop left
// without its record, found among the open decisions by its kind and
// workspace.
func (s *Service) openOrigin(ctx context.Context, slug string) (inbox.Decision, bool, error) {
	row, err := s.row(ctx, slug)
	if err != nil {
		return inbox.Decision{}, false, err
	}
	if row.decision != 0 {
		d, err := s.cfg.Inbox.Decision(ctx, row.decision)
		if err != nil && !errors.Is(err, inbox.ErrNotFound) {
			return inbox.Decision{}, false, err
		}
		if err == nil && d.State == inbox.StateOpen {
			return d, true, nil
		}
	}
	q := inbox.DecisionQuery{}
	for {
		page, err := s.cfg.Inbox.Decisions(ctx, q)
		if err != nil {
			return inbox.Decision{}, false, err
		}
		for _, d := range page.Decisions {
			if d.Kind == KindOrigin && d.Workspace == slug && d.State == inbox.StateOpen {
				return d, true, nil
			}
		}
		if page.Next == "" {
			return inbox.Decision{}, false, nil
		}
		q.Cursor = page.Next
	}
}

// workspaceRow is what the store keeps for a workspace.
type workspaceRow struct {
	pushFailures int
	pushNext     time.Time
	syncFailures int
	syncNext     time.Time
	decision     int64
}

// row is what the store keeps for the workspace slug; the zero row for
// one it keeps nothing for.
func (s *Service) row(ctx context.Context, slug string) (workspaceRow, error) {
	var r workspaceRow
	var pushNext, syncNext string
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT push_failures, push_next, sync_failures, sync_next, origin_decision
		FROM publish_workspaces WHERE workspace = ?`, slug).Scan(&r.pushFailures, &pushNext, &r.syncFailures, &syncNext, &r.decision)
	if errors.Is(err, sql.ErrNoRows) {
		return workspaceRow{}, nil
	}
	if err != nil {
		return workspaceRow{}, fmt.Errorf("the publishing of %s: %w", slug, err)
	}
	if pushNext != "" {
		if r.pushNext, err = time.Parse(time.RFC3339Nano, pushNext); err != nil {
			return workspaceRow{}, fmt.Errorf("the time of the next push of %s: %w", slug, err)
		}
	}
	if syncNext != "" {
		if r.syncNext, err = time.Parse(time.RFC3339Nano, syncNext); err != nil {
			return workspaceRow{}, fmt.Errorf("the time of the next sync of %s: %w", slug, err)
		}
	}
	return r, nil
}

// setPushes stores the count of failed pushes in a row of the workspace
// slug and the time the next may be asked, the zero time for at once.
func (s *Service) setPushes(ctx context.Context, slug string, failures int, next time.Time) error {
	at := ""
	if !next.IsZero() {
		at = next.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.cfg.Store.DB().ExecContext(ctx, `INSERT INTO publish_workspaces (workspace, push_failures, push_next) VALUES (?, ?, ?)
		ON CONFLICT (workspace) DO UPDATE SET push_failures = excluded.push_failures, push_next = excluded.push_next`,
		slug, failures, at)
	return err
}

// setDecision stores id as the origin decision of the workspace slug.
func (s *Service) setDecision(ctx context.Context, slug string, id int64) error {
	_, err := s.cfg.Store.DB().ExecContext(ctx, `INSERT INTO publish_workspaces (workspace, origin_decision) VALUES (?, ?)
		ON CONFLICT (workspace) DO UPDATE SET origin_decision = excluded.origin_decision`, slug, id)
	return err
}

// lock takes the lock of the workspace slug, waiting while another step
// of it holds it, and returns what gives it back; a wait the context ends
// returns its error. One push of a workspace at a time keeps its count of
// failures one count.
func (s *Service) lock(ctx context.Context, slug string) (func(), error) {
	s.mu.Lock()
	ch, ok := s.locks[slug]
	if !ok {
		ch = make(chan struct{}, 1)
		s.locks[slug] = ch
	}
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// threadPath is the API path of the thread id.
func threadPath(id int64) string { return "/api/v1/threads/" + strconv.FormatInt(id, 10) }

// zeroTime is the time of a next try that may be asked at once.
var zeroTime time.Time
