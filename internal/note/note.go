// Package note keeps the notes a person gives a running item and hands
// each one, as a finding of the person, to the package that runs the
// item's next session: the planner or the implementer, which queue it for
// that session (ADR 11). A note interrupts no session, and it is pending
// until a completed session was given it.
package note

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

// MaxText is the longest text of a note, in Unicode code points.
const MaxText = item.MaxText

// The kinds of the thread entries the service writes.
const (
	EntryNote      = "note"
	EntryDelivered = "note_delivered"
)

// reworked are the states in which a note is the implementer's and is
// reworked with no landing to withdraw.
var reworked = []string{item.StateReady, item.StateImplementing, item.StateReviewing}

// Whom a note was handed to; a note nobody holds yet has neither.
const (
	ToPlanner     = "planner"
	ToImplementer = "implementer"
)

var (
	// ErrInvalid is a text outside the bounds of a note.
	ErrInvalid = errors.New("invalid")
	// ErrLanded is a note to an item that has landed or ended: what it
	// says goes into a new item.
	ErrLanded = errors.New("landed")
	// errHub is a landing the hub could not withdraw.
	errHub = errors.New("hub error")
)

// failure is an error of the service: its message, and one of the errors
// above as what it is.
type failure struct {
	is      error
	message string
}

func (e *failure) Error() string { return e.message }
func (e *failure) Unwrap() error { return e.is }

// Planner is what the service asks of the planning: to take a note as a
// finding of the person for the plan's next revision, to send a plan that
// is before the person back with a note, closing its decisions with
// reason, and how many findings of the person no revision was given yet.
type Planner interface {
	AddFinding(ctx context.Context, n int64, text string) error
	ReviseWith(ctx context.Context, n int64, comment, reason string) error
	PendingFindings(ctx context.Context, n int64) (int, error)
}

// Implementer is what the service asks of the implementation: to take a
// note as a finding of a rework, also, refused with impl.ErrLanding, of
// an item that is not landing, and the findings an accepted rework was
// given.
type Implementer interface {
	Rework(ctx context.Context, n int64, findings []impl.Finding) error
	ReworkUnlessLanding(ctx context.Context, n int64, findings []impl.Finding) error
	History(ctx context.Context, n int64) ([]impl.Answered, error)
}

// Lander is what the service asks of the landing: to withdraw a landing
// that has not happened.
type Lander interface {
	Withdraw(ctx context.Context, n int64, summary string) error
}

// Hub is the hub's availability, which tells a failed hand-over the hub
// is missing for from one that failed otherwise.
type Hub interface {
	Available(hub.Credential) bool
}

// Config is what New builds the service over.
type Config struct {
	Store       *store.Store
	Log         *event.Log
	Items       *item.Service
	Inbox       *inbox.Inbox
	Hub         Hub
	Planner     Planner
	Implementer Implementer
	Lander      Lander
	// Clock is the time of a note and of its delivery; nil is time.Now.
	Clock func() time.Time
	// Logger takes what the follower of the event log could not do;
	// nil is io.Discard.
	Logger io.Writer
}

// Note is a note of an item: its id, the text as the person gave it and
// when, and the session it reached, nil while it is pending.
type Note struct {
	ID        int64
	Item      int64
	Text      string
	Time      time.Time
	Delivered *Delivery
}

// Delivery is the completed session a note was given, and when that was
// found out.
type Delivery struct {
	Session string
	Time    time.Time
}

// Service is the notes kept in a store. Its methods are safe for
// concurrent use.
type Service struct {
	db          *sql.DB
	log         *event.Log
	items       *item.Service
	inbox       *inbox.Inbox
	hub         Hub
	planner     Planner
	implementer Implementer
	lander      Lander
	clock       func() time.Time
	logger      io.Writer

	// cursor and sub are where the follower starts: the newest event when
	// the service was made.
	cursor int64
	sub    *event.Subscription

	// locks hold one item's notes still while one is added or handed.
	mu    sync.Mutex
	locks map[int64]*sync.Mutex
}

// New returns the service kept in c.Store, and has the notes no session
// will carry handed to an item's implementer when it becomes ready
// (handOver).
func New(c Config) *Service {
	s := &Service{
		db: c.Store.DB(), log: c.Log, items: c.Items, inbox: c.Inbox, hub: c.Hub,
		planner: c.Planner, implementer: c.Implementer, lander: c.Lander, clock: c.Clock, logger: c.Logger,
		cursor: c.Log.Newest(), locks: map[int64]*sync.Mutex{},
	}
	s.sub = c.Log.SubscribeNow()
	if s.clock == nil {
		s.clock = time.Now
	}
	if s.logger == nil {
		s.logger = io.Discard
	}
	c.Items.OnChange(s.changed)
	return s
}

// lock takes the lock of the item n and returns its release.
func (s *Service) lock(n int64) func() {
	s.mu.Lock()
	l := s.locks[n]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[n] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Add stores text as a note of the item n with the next id and the
// clock's time, hands it over as a finding of the person and appends it
// to the item's thread as an entry of kind note, which does not mark the
// thread unread. An item in new or planning has it handed to the planner,
// one in ready, implementing or reviewing to the implementer as the
// finding note-<id>; a note the planner takes no finding for, as for an
// item of kind spec, is kept for nobody until the item is ready. There it
// ends no session and closes no decision. An item in awaiting_approval
// has its plan sent back with the note, and one in landing its landing
// withdrawn and the note reworked, each closing decisions (effects.go),
// as one the implementer finds landing does (handFailed).
//
// A text of 0 or more than MaxText code points is ErrInvalid, an unknown
// item the item service's ErrNotFound, an item that is verifying,
// publishing, done or abandoned ErrLanded; each stores nothing. A
// hand-over that fails otherwise removes the note and returns its error.
func (s *Service) Add(ctx context.Context, n int64, text string) (Note, error) {
	if count := utf8.RuneCountInString(text); count < 1 || count > MaxText {
		return Note{}, &failure{is: ErrInvalid, message: "text must be 1 to 20,000 characters"}
	}
	defer s.lock(n)()
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return Note{}, err
	}
	var to string
	switch it.State {
	case item.StateVerifying, item.StatePublishing, item.StateDone, item.StateAbandoned:
		return Note{}, landed(n)
	case item.StateNew, item.StatePlanning:
		to = ToPlanner
	case item.StateReady, item.StateImplementing, item.StateReviewing:
		to = ToImplementer
	case item.StateAwaitingApproval:
		return s.sendBack(ctx, it, text)
	case item.StateLanding:
		return s.withdraw(ctx, it, text)
	default:
		return Note{}, fmt.Errorf("item %d is in the state %s, which no note is for", n, it.State)
	}
	nt, err := s.store(ctx, n, text)
	if err != nil {
		return Note{}, err
	}
	handed, err := s.hand(ctx, nt, to)
	if err != nil {
		return s.handFailed(ctx, it, nt, err)
	}
	if err := s.keep(ctx, it, nt, handed, ""); err != nil {
		return Note{}, err
	}
	return nt, nil
}

// handFailed is Add for the stored note nt of it whose hand-over failed
// with err. An item the implementer finds landing, which the review let
// land since it was read, has its landing withdrawn and the note
// reworked, as for an item read in landing; one that landed since is
// ErrLanded. The note is removed otherwise, and when the withdrawal
// fails.
func (s *Service) handFailed(ctx context.Context, it item.Item, nt Note, err error) (Note, error) {
	if errors.Is(err, impl.ErrLanding) {
		if err := s.withdrawLanding(ctx, it.Number); err != nil {
			s.remove(ctx, nt)
			return Note{}, err
		}
		return s.reworkWithdrawn(ctx, it, nt)
	}
	s.remove(ctx, nt)
	if errors.Is(err, impl.ErrState) {
		if now, getErr := s.items.Get(ctx, it.Number); getErr == nil && !slices.Contains(reworked, now.State) &&
			now.State != item.StateLanding {
			return Note{}, landed(it.Number)
		}
	}
	return Note{}, err
}

// store stores text as a pending note of the item n, held by nobody,
// with the clock's time, and returns it with its id.
func (s *Service) store(ctx context.Context, n int64, text string) (Note, error) {
	nt := Note{Item: n, Text: text, Time: s.clock().UTC()}
	var err error
	nt.ID, err = s.insert(ctx, nt)
	return nt, err
}

// remove deletes the note nt, whose hand-over failed; its id is not given
// again.
func (s *Service) remove(ctx context.Context, nt Note) {
	if _, err := s.db.ExecContext(context.WithoutCancel(ctx), `DELETE FROM notes WHERE id = ?`, nt.ID); err != nil {
		fmt.Fprintf(s.logger, "item %d: removing note %d after its hand-over failed: %v\n", nt.Item, nt.ID, err)
	}
}

// keep records that the note nt of it was handed to handed, nobody for an
// empty one, and that the decisions of the kind closes, none for an empty
// one, are left to close (closeLeft), and appends it to the item's thread,
// in one transaction.
func (s *Service) keep(ctx context.Context, it item.Item, nt Note, handed, closes string) error {
	err := s.log.Tx(ctx, func(tx *event.Tx) error {
		if handed != "" {
			if _, err := tx.ExecContext(tx.Context(), `UPDATE notes SET handed_to = ? WHERE id = ?`, handed, nt.ID); err != nil {
				return err
			}
		}
		if closes != "" {
			if _, err := tx.ExecContext(tx.Context(), `UPDATE notes SET closes = ?,
				closes_through = (SELECT COALESCE(MAX(id), 0) FROM decisions WHERE thread_id = ?) WHERE id = ?`,
				closes, it.Thread, nt.ID); err != nil {
				return err
			}
		}
		_, err := s.inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: EntryNote, Text: nt.Text})
		return err
	})
	if err != nil {
		return fmt.Errorf("item %d: keeping note %d: %w", it.Number, nt.ID, err)
	}
	return nil
}

// insert stores nt, pending and held by nobody, and returns its id.
func (s *Service) insert(ctx context.Context, nt Note) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO notes (item, text, time) VALUES (?, ?, ?)`, nt.Item, nt.Text, nt.Time.UnixNano())
	if err != nil {
		return 0, fmt.Errorf("item %d: storing a note: %w", nt.Item, err)
	}
	return res.LastInsertId()
}

// hand hands the note nt to the package to and returns whom it was
// handed to: nobody for a note the planner takes no finding for. The
// implementer takes it only while the item is not landing.
func (s *Service) hand(ctx context.Context, nt Note, to string) (string, error) {
	if to == ToPlanner {
		err := s.planner.AddFinding(ctx, nt.Item, nt.Text)
		if errors.Is(err, plan.ErrNotPlanning) {
			return "", nil
		}
		return ToPlanner, err
	}
	return ToImplementer, s.implementer.ReworkUnlessLanding(ctx, nt.Item, []impl.Finding{finding(nt)})
}

// finding is the note nt as a finding of the person for a rework.
func finding(nt Note) impl.Finding {
	return impl.Finding{ID: findingID(nt.ID), Source: impl.SourcePerson, Text: nt.Text}
}

// findingID is the id of the finding of the note id.
func findingID(id int64) string { return "note-" + strconv.FormatInt(id, 10) }

// changed hands the notes no session will carry of an item that became
// ready to its implementer (handOver).
func (s *Service) changed(ctx context.Context, _, after item.Item) error {
	if after.State != item.StateReady {
		return nil
	}
	return s.handOver(ctx, after.Number)
}

// handOver hands to the implementer, for an item in one of the states
// reworked, in id order and each as the finding note-<id>, the pending
// notes of the item n no session will carry otherwise, and records them
// as handed to the implementer: those handed to nobody, given while the
// planner took no finding for the item, and those handed to the planner
// while it holds a finding of the person as waiting, given as the
// planning ended, so that no revision carries them. The implementer skips
// a finding it holds already, so a repeat after a failure is safe; it is
// called at the item's ready, at each of its updates and at the start
// (Recover), and an item that is landing is left to a note's withdrawal.
func (s *Service) handOver(ctx context.Context, n int64) error {
	defer s.lock(n)()
	pending, err := s.rows(ctx, n, "")
	if err != nil {
		return err
	}
	var rows []row
	for _, r := range pending {
		if r.handedTo != ToImplementer {
			rows = append(rows, r)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	it, err := s.items.Get(ctx, n)
	if err != nil || !slices.Contains(reworked, it.State) {
		return err
	}
	if anyHandedTo(rows, ToPlanner) {
		count, err := s.planner.PendingFindings(ctx, n)
		if err != nil {
			return fmt.Errorf("item %d: reading its plan's findings: %w", n, err)
		}
		if count == 0 {
			rows = slices.DeleteFunc(rows, func(r row) bool { return r.handedTo == ToPlanner })
		}
	}
	if len(rows) == 0 {
		return nil
	}
	findings := make([]impl.Finding, 0, len(rows))
	for _, r := range rows {
		findings = append(findings, finding(r.Note))
	}
	if err := s.implementer.ReworkUnlessLanding(ctx, n, findings); err != nil {
		return fmt.Errorf("item %d: handing its notes to the implementer: %w", n, err)
	}
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		for _, r := range rows {
			if _, err := tx.ExecContext(tx.Context(), `UPDATE notes SET handed_to = ? WHERE id = ? AND delivered_session = ''`,
				ToImplementer, r.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

// Recover hands over, as handOver does, the notes no session will carry
// of every item that has one, so that a note a daemon left when it
// stopped, or whose hand-over failed, reaches the item's implementer, and
// closes the decisions a note of an item left open (closeLeft). The
// errors of the items are returned together, each of the rest handed.
func (s *Service) Recover(ctx context.Context) error {
	handing, err := s.itemsWhere(ctx, `delivered_session = '' AND handed_to != ?`, ToImplementer)
	if err != nil {
		return err
	}
	closing, err := s.itemsWhere(ctx, `closes != ''`)
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range handing {
		if err := s.handOver(ctx, n); err != nil && !errors.Is(err, item.ErrNotFound) {
			errs = append(errs, err)
		}
	}
	for _, n := range closing {
		if err := s.closeLeft(ctx, n); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// itemsWhere is the items, in ascending order, that have a note the
// condition where selects.
func (s *Service) itemsWhere(ctx context.Context, where string, args ...any) ([]int64, error) {
	q, err := s.db.QueryContext(ctx, `SELECT DISTINCT item FROM notes WHERE `+where+` ORDER BY item`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading the notes: %w", err)
	}
	defer q.Close()
	var numbers []int64
	for q.Next() {
		var n int64
		if err := q.Scan(&n); err != nil {
			return nil, fmt.Errorf("reading the notes: %w", err)
		}
		numbers = append(numbers, n)
	}
	if err := q.Err(); err != nil {
		return nil, fmt.Errorf("reading the notes: %w", err)
	}
	return numbers, nil
}

// row is a pending note as stored, with whom it was handed to and the
// planner session that carries it.
type row struct {
	Note
	handedTo, carrier string
}

// rows is the pending notes of the item n in ascending order of id, those
// the condition where, which follows the item's, selects.
func (s *Service) rows(ctx context.Context, n int64, where string) ([]row, error) {
	q, err := s.db.QueryContext(ctx, `SELECT id, text, time, handed_to, carrier FROM notes
		WHERE item = ? AND delivered_session = '' `+where+` ORDER BY id`, n)
	if err != nil {
		return nil, fmt.Errorf("item %d: reading its notes: %w", n, err)
	}
	defer q.Close()
	var out []row
	for q.Next() {
		r := row{Note: Note{Item: n}}
		var at int64
		if err := q.Scan(&r.ID, &r.Text, &at, &r.handedTo, &r.carrier); err != nil {
			return nil, err
		}
		r.Time = time.Unix(0, at).UTC()
		out = append(out, r)
	}
	return out, q.Err()
}

// Pending is the notes of the item n no completed session was given, in
// ascending order of id, which is the order they were given in; none for
// an unknown item.
func (s *Service) Pending(ctx context.Context, n int64) ([]Note, error) {
	rows, err := s.rows(ctx, n, "")
	if err != nil {
		return nil, err
	}
	out := make([]Note, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Note)
	}
	return out, nil
}

// Notes is every note of the item n, delivered or not, in ascending
// order of id.
func (s *Service) Notes(ctx context.Context, n int64) ([]Note, error) {
	q, err := s.db.QueryContext(ctx, `SELECT id, text, time, delivered_session, delivered_time FROM notes
		WHERE item = ? ORDER BY id`, n)
	if err != nil {
		return nil, fmt.Errorf("item %d: reading its notes: %w", n, err)
	}
	defer q.Close()
	var out []Note
	for q.Next() {
		nt := Note{Item: n}
		var at, deliveredAt int64
		var session string
		if err := q.Scan(&nt.ID, &nt.Text, &at, &session, &deliveredAt); err != nil {
			return nil, err
		}
		nt.Time = time.Unix(0, at).UTC()
		if session != "" {
			nt.Delivered = &Delivery{Session: session, Time: time.Unix(0, deliveredAt).UTC()}
		}
		out = append(out, nt)
	}
	return out, q.Err()
}

// MarkDelivered marks every pending note of the item n whose id is at
// most through as delivered to session at the clock's time, and appends
// to the item's thread one entry of kind note_delivered naming them and
// the session, which does not mark the thread unread, in one
// transaction. With no note to mark, as for a through of 0, an item with
// nothing pending or a second call, it writes nothing.
func (s *Service) MarkDelivered(ctx context.Context, n, through int64, session string) error {
	if through < 1 {
		return nil
	}
	pending, err := s.rows(ctx, n, "")
	if err != nil || len(pending) == 0 || pending[0].ID > through {
		return err
	}
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	now := s.clock().UTC()
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		q, err := tx.QueryContext(tx.Context(), `SELECT id FROM notes WHERE item = ? AND delivered_session = '' AND id <= ? ORDER BY id`,
			n, through)
		if err != nil {
			return err
		}
		var ids []string
		for q.Next() {
			var id int64
			if err := q.Scan(&id); err != nil {
				q.Close()
				return err
			}
			ids = append(ids, strconv.FormatInt(id, 10))
		}
		q.Close()
		if err := q.Err(); err != nil || len(ids) == 0 {
			return err
		}
		if _, err := tx.ExecContext(tx.Context(), `UPDATE notes SET delivered_session = ?, delivered_time = ?
			WHERE item = ? AND delivered_session = '' AND id <= ?`, session, now.UnixNano(), n, through); err != nil {
			return err
		}
		text := fmt.Sprintf("note %s given to session %s", strings.Join(ids, ", "), session)
		_, err = s.inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: EntryDelivered, Text: text})
		return err
	})
}

// Findings is the findings source over the notes of the service: the
// notes no completed session was given, and their delivery.
type Findings struct{ s *Service }

// Source is the findings source over the service's notes.
func (s *Service) Source() Findings { return Findings{s} }

// Pending is the texts of the pending notes of the item n, in the order
// they were given, and the id of the last of them, 0 for none.
func (f Findings) Pending(ctx context.Context, n int64) ([]string, int64, error) {
	notes, err := f.s.Pending(ctx, n)
	if err != nil {
		return nil, 0, err
	}
	texts := make([]string, 0, len(notes))
	var through int64
	for _, nt := range notes {
		texts = append(texts, nt.Text)
		through = nt.ID
	}
	return texts, through, nil
}

// Delivered marks the pending notes of the item n up to through as given
// to session, as MarkDelivered does.
func (f Findings) Delivered(ctx context.Context, n, through int64, session string) error {
	return f.s.MarkDelivered(ctx, n, through, session)
}
