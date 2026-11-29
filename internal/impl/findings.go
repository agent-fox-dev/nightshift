package impl

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

var (
	// ErrInvalid is the error for findings that are not stored: none at
	// all, one without a text, or one of a source that is not known.
	ErrInvalid = errors.New("invalid findings")
	// ErrState is the error for a finding for an item in a state in which
	// nothing is implemented any more, or not yet.
	ErrState = errors.New("the item's state takes no finding")
	// ErrLanding is the error of ReworkUnlessLanding for an item that is
	// landing: its landing has to be withdrawn before it is reworked.
	ErrLanding = errors.New("the item is landing")
)

// The sources of a finding: who found what the implementer is to fix or
// answer.
const (
	SourceGate     = "gate"
	SourceReview   = "review"
	SourcePerson   = "person"
	SourceHealth   = "health"
	SourceConflict = "conflict"
)

// givenFirst is the reply a finding of the person holds that was given
// to the first implementation, which answers no finding.
const givenFirst = "given with the first implementation"

// sources are the sources a finding may have.
var sources = []string{SourceGate, SourceReview, SourcePerson, SourceHealth, SourceConflict}

// reworkable are the states in which an item takes a finding: those with
// an implementation ahead, running or not landed yet.
var reworkable = []string{item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding}

// Finding is one thing the implementer has to fix or answer. Its JSON
// form is its entry in the findings file a rework session is given, in
// which a member that is not set is left out.
type Finding struct {
	// ID names the finding among the item's; a finding stored without one
	// gets the item's next f<n>.
	ID string `json:"id"`
	// Source is who found it: one of the Source constants.
	Source string `json:"source"`
	Text   string `json:"text"`
	// File and Line are where it was found, Criterion the criterion it is
	// about, and Output what a command printed.
	File      string `json:"file,omitempty"`
	Line      int    `json:"line,omitempty"`
	Criterion string `json:"criterion,omitempty"`
	Output    string `json:"output,omitempty"`
	// Binding is a finding that has to be fixed, not answered; a person's
	// always is.
	Binding bool `json:"binding,omitempty"`
}

// Reply is what the implementer answered to a finding: what it did about
// it, and its words. The zero Reply is none.
type Reply struct {
	Action string
	Text   string
}

// Answered is a finding an accepted rework was given, with the last reply
// a rework gave to it.
type Answered struct {
	Finding
	Reply Reply
}

// Rework stores findings for the item n, after those that wait for it
// already, and sends the item back to its implementer: an item that is
// reviewing or landing moves to implementing, an item that is ready or
// implementing stays as it is, and the scheduler is woken. A finding
// without an ID gets the item's next f<n>; one whose ID the item has
// already is not stored again, so that a caller that is called twice may
// call twice: a call that stores nothing, and none of whose findings
// still waits, moves nothing and wakes no one, while one whose findings
// wait from a call whose move failed makes the move. Findings that are
// none, lack a text or name an unknown
// source are ErrInvalid, an item in another state is ErrState and an
// unknown item the item service's ErrNotFound; each stores nothing.
func (s *Service) Rework(ctx context.Context, n int64, findings []Finding) error {
	return s.sendBack(ctx, n, findings, false)
}

// ReworkUnlessLanding is Rework for a caller that has to withdraw a
// landing before it reworks the item: an item that is landing, when it is
// read or when it is moved, is ErrLanding, and the findings the call
// stored are removed again. The move of an item read as reviewing is made
// from reviewing only, so that an item the review let land meanwhile is
// not reworked under its landing; one that moved on to implementing
// meanwhile keeps the findings for its rework.
func (s *Service) ReworkUnlessLanding(ctx context.Context, n int64, findings []Finding) error {
	return s.sendBack(ctx, n, findings, true)
}

// sendBack is Rework, and ReworkUnlessLanding for an unlanding one.
func (s *Service) sendBack(ctx context.Context, n int64, findings []Finding, unlanding bool) error {
	if len(findings) == 0 {
		return fmt.Errorf("item %d: %w: no finding", n, ErrInvalid)
	}
	var from []string
	for i, f := range findings {
		if strings.TrimSpace(f.Text) == "" {
			return fmt.Errorf("item %d: %w: finding %d has no text", n, ErrInvalid, i+1)
		}
		if !slices.Contains(sources, f.Source) {
			return fmt.Errorf("item %d: %w: finding %d has the source %q, want one of %s", n, ErrInvalid, i+1, f.Source,
				strings.Join(sources, ", "))
		}
		if !slices.Contains(from, f.Source) {
			from = append(from, f.Source)
		}
	}
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	if !slices.Contains(reworkable, it.State) {
		return fmt.Errorf("item %d: %w: it is %s", n, ErrState, it.State)
	}
	if unlanding && it.State == item.StateLanding {
		return fmt.Errorf("item %d: %w", n, ErrLanding)
	}
	stored, pending, err := s.storeFindings(ctx, n, findings)
	if err != nil {
		return err
	}
	if pending == 0 {
		// Every finding was stored by an earlier call, and an accepted
		// rework was given each: the item was sent back for them already.
		return nil
	}
	if unlanding && s.stored != nil {
		s.stored(n)
	}
	if it.State == item.StateReviewing || it.State == item.StateLanding {
		reason := fmt.Sprintf("rework: %d findings (%s)", len(findings), strings.Join(from, ", "))
		if !unlanding {
			if _, err := s.items.Transition(ctx, n, item.StateImplementing, reason); err != nil {
				return err
			}
		} else if err := s.moveFrom(ctx, n, it.State, reason, stored); err != nil {
			return err
		}
	}
	s.sessions.Wake()
	return nil
}

// moveFrom moves the item n from the state from to implementing for a
// rework that stored the findings stored. An item that left from for
// landing meanwhile has those findings removed again and is ErrLanding;
// one that went on to implementing is where the rework runs already.
func (s *Service) moveFrom(ctx context.Context, n int64, from, reason string, stored []string) error {
	_, err := s.items.TransitionFrom(ctx, n, from, item.StateImplementing, reason)
	if !errors.Is(err, item.ErrTransition) {
		return err
	}
	it, getErr := s.items.Get(ctx, n)
	switch {
	case getErr != nil:
		return errors.Join(err, getErr)
	case it.State == item.StateImplementing:
		return nil
	case it.State != item.StateLanding:
		return err
	}
	if len(stored) > 0 {
		marks := strings.TrimSuffix(strings.Repeat("?, ", len(stored)), ", ")
		args := []any{n}
		for _, id := range stored {
			args = append(args, id)
		}
		if _, err := s.db.ExecContext(context.WithoutCancel(ctx),
			`DELETE FROM impl_findings WHERE item = ? AND history = 0 AND id IN (`+marks+`)`, args...); err != nil {
			return fmt.Errorf("item %d: removing the findings of a rework refused for its landing: %w", n, err)
		}
	}
	return fmt.Errorf("item %d: %w", n, ErrLanding)
}

// storeFindings appends findings to those of the item n, in one
// transaction: each gets the next place in the item's order, one without
// an id the next f<n> the item has not used, and one of a person is
// binding. A finding whose id the item has is left out. It returns how
// many of findings wait for the item after it: those it stored, and those
// left out that no accepted rework was given yet, and the ids of those it
// stored.
func (s *Service) storeFindings(ctx context.Context, n int64, findings []Finding) ([]string, int, error) {
	pending := 0
	var stored []string
	err := s.log.Tx(ctx, func(tx *event.Tx) error {
		pending, stored = 0, nil
		var last, seq int
		err := tx.QueryRowContext(ctx, `SELECT last_finding FROM impl_items WHERE item = ?`, n).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM impl_findings WHERE item = ?`, n).Scan(&seq); err != nil {
			return err
		}
		// has reports whether the item has a finding with the id, and
		// whether that one still waits.
		has := func(id string) (stored, waits bool, err error) {
			var settled bool
			err = tx.QueryRowContext(ctx, `SELECT history FROM impl_findings WHERE item = ? AND id = ?`, n, id).Scan(&settled)
			if errors.Is(err, sql.ErrNoRows) {
				return false, false, nil
			}
			return err == nil, err == nil && !settled, err
		}
		for _, f := range findings {
			if f.ID != "" {
				stored, waits, err := has(f.ID)
				if err != nil {
					return err
				}
				if stored {
					if waits {
						pending++
					}
					continue
				}
			}
			// A caller may have given an id of the form the service counts
			// in: the next number is one no finding of the item has.
			for f.ID == "" {
				last++
				id := "f" + strconv.Itoa(last)
				stored, _, err := has(id)
				if err != nil {
					return err
				}
				if !stored {
					f.ID = id
				}
			}
			seq++
			pending++
			stored = append(stored, f.ID)
			if _, err := tx.ExecContext(ctx, `INSERT INTO impl_findings (item, id, seq, source, text, file, line, criterion, output, binding)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, n, f.ID, seq, f.Source, f.Text, f.File, f.Line, f.Criterion, f.Output,
				f.Binding || f.Source == SourcePerson); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO impl_items (item, last_finding) VALUES (?, ?)
			ON CONFLICT (item) DO UPDATE SET last_finding = excluded.last_finding`, n, last)
		return err
	})
	return stored, pending, err
}

// findings is the findings of the item n in the order they were stored,
// each with the reply it has: those an accepted rework was given for
// settled, else those that wait.
func (s *Service) findings(ctx context.Context, n int64, settled bool) ([]Answered, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, source, text, file, line, criterion, output, binding, reply_action, reply_text
		FROM impl_findings WHERE item = ? AND history = ? ORDER BY seq`, n, settled)
	if err != nil {
		return nil, fmt.Errorf("item %d: reading its findings: %w", n, err)
	}
	defer rows.Close()
	var out []Answered
	for rows.Next() {
		var a Answered
		if err := rows.Scan(&a.ID, &a.Source, &a.Text, &a.File, &a.Line, &a.Criterion, &a.Output, &a.Binding,
			&a.Reply.Action, &a.Reply.Text); err != nil {
			return nil, fmt.Errorf("item %d: reading its findings: %w", n, err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("item %d: reading its findings: %w", n, err)
	}
	return out, nil
}

// Waiting is the findings that wait for the item n, in the order they
// were stored: those no accepted rework was given yet. An item without
// any, an unknown one included, has none.
func (s *Service) Waiting(ctx context.Context, n int64) ([]Finding, error) {
	all, err := s.findings(ctx, n, false)
	if err != nil {
		return nil, err
	}
	var out []Finding
	for _, a := range all {
		out = append(out, a.Finding)
	}
	return out, nil
}

// History is the findings of the item n that an accepted rework was
// given, in the order they were stored, each with the reply it got.
func (s *Service) History(ctx context.Context, n int64) ([]Answered, error) {
	return s.findings(ctx, n, true)
}

// storeReplies appends the entries replies to the thread of an item and
// keeps each reply that names a finding of the item n with that finding,
// in one transaction.
func (s *Service) storeReplies(ctx context.Context, n, thread int64, replies []reply) error {
	if len(replies) == 0 {
		return nil
	}
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		for _, r := range replies {
			if _, err := s.inbox.AppendTx(tx, thread, r.entry()); err != nil {
				return err
			}
			if !r.given {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE impl_findings SET reply_action = ?, reply_text = ? WHERE item = ? AND id = ?`,
				r.Action, r.Text, n, r.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

// settle moves the findings ids of the item n, which the accepted rework
// session was given, from those waiting to the item's history, and keeps
// the session's result document for what follows the accept, in one
// transaction: the findings are no longer what tells that a session's open
// items are still to be linked.
func (s *Service) settle(ctx context.Context, n int64, ids []string, session string, result json.RawMessage) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		if err := keepResult(ctx, tx, n, result); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE impl_findings SET history = 1, session = ? WHERE item = ? AND id = ?`,
				session, n, id); err != nil {
				return err
			}
		}
		return nil
	})
}
