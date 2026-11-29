// Package takeover hands a work item to the person: it holds the item
// with the scheduler's pause flag, keeps beside it the version of the
// item's change at that moment, and tells the person where to push (ADR
// 11).
package takeover

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/review"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

const (
	// Marker is the marker of an item that is taken over, and the name of
	// the landing condition that holds it.
	Marker = "taken over"
	// EntryTakenOver is the kind of the thread entry of a take-over.
	EntryTakenOver = "taken_over"
	// ViaCommand is how a take-over by the command came.
	ViaCommand = "command"
	// ReasonTakenOver is the reason the decisions a take-over closes are
	// closed with.
	ReasonTakenOver = "taken over"
)

// DefaultGiveBackTimeout is how long the give back waits for the hub's
// answer of the version: it waits under the scheduler's pause lock, which
// every pause and resume takes.
const DefaultGiveBackTimeout = 5 * time.Second

// Kinds are the decision kinds that offer the take-over, in the order
// their option is added; a take-over by the command closes the item's
// open decisions of these kinds.
var Kinds = []string{sched.KindSessionFailed, sched.KindSessionLimit, review.KindDisagreement, impl.KindBlocked, land.KindConflict}

var (
	// ErrInvalid is a request the route cannot read.
	ErrInvalid = errors.New("invalid")
	// ErrEnded is an item that has landed or ended.
	ErrEnded = errors.New("ended")
	// ErrNoChange is an item that has no change yet.
	ErrNoChange = errors.New("no change")
	// ErrTakenOver is an item that is taken over already.
	ErrTakenOver = errors.New("taken over")
	// ErrHubUnavailable is a version that cannot be read while the hub
	// is unavailable to the worker token.
	ErrHubUnavailable = errors.New("hub unavailable")
	// ErrHub is a version the hub answered an error for.
	ErrHub = errors.New("hub error")
)

// failure is an error of the service: its message, and one of the errors
// above as what it is.
type failure struct {
	is      error
	message string
}

func (e *failure) Error() string { return e.message }
func (e *failure) Unwrap() error { return e.is }

// Changes gives an item's fork, branch, git URL and change; package 05's
// *change.Service is one, which answers change.ErrNotFound for an item
// with no fork.
type Changes interface {
	Get(ctx context.Context, n int64) (change.Record, error)
}

// Versions reads the current version of an item's change from the hub;
// package 06's *impl.Service is one.
type Versions interface {
	Version(ctx context.Context, n int64) (impl.Version, error)
}

// Hub is the hub's availability.
type Hub interface {
	Available(hub.Credential) bool
}

// Holder holds an item with its own pause flag, and writes with, when it
// is not nil, in the transaction that sets the flag, under the lock a
// resume takes; *sched.Scheduler is one.
type Holder interface {
	HoldItem(ctx context.Context, n int64, with func(tx *event.Tx) error) error
}

// Lander takes a landing condition; *land.Service is one.
type Lander interface {
	AddCondition(name string, fn func(ctx context.Context, n int64) bool) error
}

// Config is what New builds the service over.
type Config struct {
	Store    *store.Store
	Log      *event.Log
	Items    *item.Service
	Inbox    *inbox.Inbox
	Changes  Changes
	Versions Versions
	Hub      Hub
	Holder   Holder
	// Clock is the time a take-over starts and ends; nil is time.Now.
	Clock func() time.Time
	// Logger takes what a take-over could not do and went on without;
	// nil is io.Discard.
	Logger io.Writer
	// GiveBackTimeout bounds the give back's read of the version; zero
	// is DefaultGiveBackTimeout.
	GiveBackTimeout time.Duration
}

// Record is a take-over of an item that lasts: the version of its change
// when it was taken over, and how it came and when.
type Record struct {
	ID      int64
	Item    int64
	Version int
	Via     string
	Started time.Time
}

// Result is what a take-over answers: the item as it is then, where the
// person pushes, and the version it was taken over at.
type Result struct {
	Item    item.Item
	GitURL  string
	Branch  string
	Version int
}

// Service is the take-overs kept in a store. Its methods are safe for
// concurrent use.
type Service struct {
	db       *sql.DB
	log      *event.Log
	items    *item.Service
	inbox    *inbox.Inbox
	changes  Changes
	versions Versions
	hub      Hub
	holder   Holder
	clock    func() time.Time
	logger   io.Writer
	timeout  time.Duration
}

// New returns the service kept in c.Store.
func New(c Config) *Service {
	s := &Service{db: c.Store.DB(), log: c.Log, items: c.Items, inbox: c.Inbox, changes: c.Changes, versions: c.Versions,
		hub: c.Hub, holder: c.Holder, clock: c.Clock, logger: c.Logger, timeout: c.GiveBackTimeout}
	if s.timeout <= 0 {
		s.timeout = DefaultGiveBackTimeout
	}
	if s.clock == nil {
		s.clock = time.Now
	}
	if s.logger == nil {
		s.logger = io.Discard
	}
	return s
}

// TakeOver takes the item n over for the person, by how it came, via:
// ViaCommand or "decision <id>". It reads the item's fork, branch and git
// URL and the number of its change's current version, stores the
// take-over, holds the item with the holder, which ends its running
// session as interrupted, appends to the item's thread an entry of kind
// taken_over that says where to push, which does not mark the thread
// unread, and the event item.updated. A take-over by the command also
// closes the item's open decisions of the Kinds with ReasonTakenOver; a
// close that fails is written to the log and the take-over goes on. It
// answers the item as it is then, where to push and the version.
//
// Refused, changing nothing: an unknown item with the item service's
// ErrNotFound; one that is verifying, publishing, done or abandoned with
// ErrEnded; one with no change yet with ErrNoChange; one that is taken
// over already with ErrTakenOver; and, when the version cannot be read,
// ErrHubUnavailable while the hub is unavailable to the worker token,
// else ErrHub with the first line of the error. The take-over is stored
// with the hold's flag, under the scheduler's lock of a pause and a
// resume, so that a resume, which gives the item back under that lock,
// comes either before it, and the item is taken over and held, or after
// it, and gives it back; a hold that fails stores nothing and returns the
// error. Once the hold begins it goes on though ctx ends.
//
// TakeOver holds no lock of its own across the hold, so that a function
// the scheduler calls at a resume may read the take-overs; at most one
// take-over of an item lasts, which the store ensures.
func (s *Service) TakeOver(ctx context.Context, n int64, via string) (Result, error) {
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return Result{}, err
	}
	switch it.State {
	case item.StateVerifying, item.StatePublishing, item.StateDone, item.StateAbandoned:
		return Result{}, &failure{is: ErrEnded, message: fmt.Sprintf("item %d is %s", n, it.State)}
	}
	rec, err := s.changes.Get(ctx, n)
	switch {
	case errors.Is(err, change.ErrNotFound) || err == nil && rec.Change == 0:
		return Result{}, &failure{is: ErrNoChange, message: fmt.Sprintf("item %d has no change yet", n)}
	case err != nil:
		return Result{}, err
	}
	if _, lasting, err := s.Lasting(ctx, n); err != nil {
		return Result{}, err
	} else if lasting {
		return Result{}, alreadyTakenOver(n)
	}
	if !s.hub.Available(hub.Worker) {
		return Result{}, &failure{is: ErrHubUnavailable, message: "hub unavailable"}
	}
	v, err := s.versions.Version(ctx, n)
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		message, _, _ := strings.Cut(err.Error(), "\n")
		return Result{}, &failure{is: ErrHub, message: message}
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	// The hold stores the take-over: what follows it is done though the
	// caller goes away.
	ctx = context.WithoutCancel(ctx)
	err = s.holder.HoldItem(ctx, n, func(tx *event.Tx) error { return s.insert(ctx, tx, n, v.Number, via) })
	if err != nil {
		if errors.Is(err, ErrTakenOver) {
			return Result{}, err
		}
		return Result{}, fmt.Errorf("item %d: holding it: %w", n, err)
	}
	if via == ViaCommand {
		// The item is held: a decision left open does not keep the person
		// from pushing, and the take-over is answered all the same.
		if err := s.closeOpen(ctx, n, Kinds, ReasonTakenOver); err != nil {
			fmt.Fprintf(s.logger, "%v\n", err)
		}
	}
	if it, err = s.items.Get(ctx, n); err != nil {
		return Result{}, err
	}
	text := fmt.Sprintf("taken over at version %d; push to branch %s of %s, then run nightshift item resume %d",
		v.Number, rec.Branch, rec.GitURL, n)
	err = s.log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := s.inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: EntryTakenOver, Text: text}); err != nil {
			return err
		}
		// The hold appends none for an item that a pause held already.
		return item.AppendUpdated(tx, it)
	})
	if err != nil {
		return Result{}, fmt.Errorf("item %d: writing its take-over: %w", n, err)
	}
	return Result{Item: it, GitURL: rec.GitURL, Branch: rec.Branch, Version: v.Number}, nil
}

// Recover holds the item of every take-over that lasts, which the
// holder leaves as it is where its own flag is set: a daemon that stopped
// once a take-over was stored and before its hold holds the item at its
// next start. An item that is done or abandoned is not held; the errors
// of the others are returned together, each of the rest held.
func (s *Service) Recover(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT item FROM takeovers WHERE ended IS NULL ORDER BY item`)
	if err != nil {
		return fmt.Errorf("reading the take-overs: %w", err)
	}
	var numbers []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return fmt.Errorf("reading the take-overs: %w", err)
		}
		numbers = append(numbers, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading the take-overs: %w", err)
	}
	var errs []error
	for _, n := range numbers {
		it, err := s.items.Get(ctx, n)
		switch {
		case errors.Is(err, item.ErrNotFound):
			continue
		case err != nil:
			errs = append(errs, err)
			continue
		case it.State == item.StateDone || it.State == item.StateAbandoned:
			continue
		}
		if err := s.holder.HoldItem(ctx, n, nil); err != nil {
			errs = append(errs, fmt.Errorf("item %d: holding it: %w", n, err))
		}
	}
	return errors.Join(errs...)
}

// alreadyTakenOver is ErrTakenOver for the item n.
func alreadyTakenOver(n int64) error {
	return &failure{is: ErrTakenOver, message: fmt.Sprintf("item %d is already taken over", n)}
}

// insert stores in tx a take-over of the item n at version, by via,
// started at the clock's time; one that lasts already is ErrTakenOver.
func (s *Service) insert(ctx context.Context, tx *event.Tx, n int64, version int, via string) error {
	var lasting int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM takeovers WHERE item = ? AND ended IS NULL`, n).Scan(&lasting); err != nil {
		return fmt.Errorf("item %d: reading its take-over: %w", n, err)
	}
	if lasting > 0 {
		// Another take-over of the item was stored since it was read.
		return alreadyTakenOver(n)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO takeovers (item, version, via, started) VALUES (?, ?, ?, ?)`,
		n, version, via, s.clock().UnixNano()); err != nil {
		return fmt.Errorf("item %d: storing its take-over: %w", n, err)
	}
	return nil
}

// closeOpen closes the open decisions of the item n of the kinds, of
// every kind for none, with reason; one closed meanwhile is left as it
// is.
func (s *Service) closeOpen(ctx context.Context, n int64, kinds []string, reason string) error {
	open, err := s.inbox.OpenDecisions(ctx, n)
	if err != nil {
		return fmt.Errorf("item %d: reading its decisions: %w", n, err)
	}
	for _, d := range open {
		if len(kinds) > 0 && !slices.Contains(kinds, d.Kind) {
			continue
		}
		if _, err := s.inbox.Close(ctx, d.ID, reason); err != nil && !errors.Is(err, inbox.ErrNotOpen) {
			return fmt.Errorf("item %d: closing decision %d: %w", n, d.ID, err)
		}
	}
	return nil
}

// Lasting is the take-over of the item n that lasts, and whether there is
// one.
func (s *Service) Lasting(ctx context.Context, n int64) (Record, bool, error) {
	r := Record{Item: n}
	var started int64
	err := s.db.QueryRowContext(ctx, `SELECT id, version, via, started FROM takeovers WHERE item = ? AND ended IS NULL`, n).
		Scan(&r.ID, &r.Version, &r.Via, &started)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Record{}, false, nil
	case err != nil:
		return Record{}, false, fmt.Errorf("item %d: reading its take-over: %w", n, err)
	}
	r.Started = time.Unix(0, started).UTC()
	return r, true, nil
}

// RegisterMarker registers with the item service the marker Marker of an
// item that is taken over and not abandoned. It reads the take-overs
// alone, so that an item read for its markers is not read again.
func (s *Service) RegisterMarker() {
	s.items.RegisterMarker(Marker, func(ctx context.Context, it item.Item) bool {
		if it.State == item.StateAbandoned {
			return false
		}
		_, lasting, err := s.Lasting(ctx, it.Number)
		return err == nil && lasting
	})
}

// RegisterCondition registers with the landing the condition Marker,
// which does not hold for an item that is taken over, nor while its
// take-overs cannot be read.
func (s *Service) RegisterCondition(l Lander) error {
	return l.AddCondition(Marker, func(ctx context.Context, n int64) bool {
		_, lasting, err := s.Lasting(ctx, n)
		return err == nil && !lasting
	})
}
