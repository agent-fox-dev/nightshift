package sched

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// KindSessionLimit is the decision opened when an item asked for an
// implementer or reviewer session with its count of sessions at
// items.max_sessions.
const KindSessionLimit = "session_limit"

// sessionLimitKind is the kind session_limit with its options.
var sessionLimitKind = inbox.Kind{Name: KindSessionLimit, Options: []inbox.Option{
	{Key: "continue", Does: "allow the item as many sessions again"},
	{Key: "abandon", Does: "end the item without landing"},
}}

// registerAnswers makes the inbox carry out the answers of the two kinds
// the scheduler opens. The inbox may call a handler twice for one answer;
// each has the effect of one call.
func (s *Scheduler) registerAnswers() {
	for _, a := range []struct {
		kind, option string
		fn           inbox.Handler
	}{
		{KindSessionFailed, "retry", s.answerRetry},
		{KindSessionFailed, "abandon", s.answerAbandon},
		{KindSessionLimit, "continue", s.answerContinue},
		{KindSessionLimit, "abandon", s.answerAbandon},
	} {
		s.answers[answerKey{a.kind, a.option}] = a.fn
		s.c.Inbox.OnAnswer(a.kind, a.option, s.carryOut(a.fn))
	}
}

// answerKey names the handler of one option of a kind.
type answerKey struct{ kind, option string }

// carryOut is the handler the inbox is given for fn, the one way every
// answer to the scheduler's decisions takes: the answer of an item a pause
// holds is kept, to be carried out at its release; any other is carried
// out and recorded as such, which lets the item go, then a pass is woken,
// so that the item's step is called again at once.
func (s *Scheduler) carryOut(fn inbox.Handler) inbox.Handler {
	return func(ctx context.Context, d inbox.Decision) error {
		if held, err := s.holdAnswer(ctx, d); err != nil || held {
			return err
		}
		if err := fn(ctx, d); err != nil {
			return err
		}
		if err := s.settle(ctx, d.ID); err != nil {
			return err
		}
		s.Wake()
		return nil
	}
}

// settle records that nothing of the decision id is left to carry out.
func (s *Scheduler) settle(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sched_decisions SET carried_out = 1 WHERE decision = ?`, id)
	return err
}

// pendingAnswers gives, for the item n or with 0 for every item, the
// first decision of the item whose answer is not carried out yet: one
// whose answer is held for a paused item, one the scheduler opened that
// is answered with one of its options and not settled, or one of any
// other kind or option whose handler the inbox has not run to its end. Such an item is held: neither its step
// nor a session of it starts on what the answer is about to change.
func (s *Scheduler) pendingAnswers(ctx context.Context, n int64) (map[int64]int64, error) {
	pending := map[int64]int64{}
	// Read before the scheduler's own records, so that an answer the
	// inbox carries out in between is found settled there, or still
	// unsettled here.
	answered, err := s.c.Inbox.NotCarriedOut(ctx, n)
	if err != nil {
		return nil, err
	}
	var unsettled [][2]int64
	for _, query := range []string{
		`SELECT decision, item, 1 FROM sched_held_answers WHERE (? = 0 OR item = ?) ORDER BY seq`,
		`SELECT decision, item, 0 FROM sched_decisions WHERE carried_out = 0 AND (? = 0 OR item = ?) ORDER BY decision`,
	} {
		rows, err := s.db.QueryContext(ctx, query, n, n)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, number int64
			var held bool
			if err := rows.Scan(&id, &number, &held); err != nil {
				rows.Close()
				return nil, err
			}
			if _, ok := pending[number]; held && !ok {
				pending[number] = id
			} else if !held {
				unsettled = append(unsettled, [2]int64{id, number})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	for _, u := range unsettled {
		id, number := u[0], u[1]
		d, err := s.c.Inbox.Decision(ctx, id)
		switch {
		case errors.Is(err, inbox.ErrNotFound) || err == nil && d.State == inbox.StateClosed:
			// Closed without an answer, or gone with its workspace:
			// nothing will be carried out.
			if err := s.settle(ctx, id); err != nil {
				return nil, err
			}
		case err != nil:
			return nil, err
		case d.Answer != nil && s.answers[answerKey{d.Kind, d.Answer.Option}] == nil:
			// An option another package added to the kind, such as
			// take_over, is carried out by that package's handler, which
			// settles nothing here: the item is held while the inbox has
			// not carried the answer out, as for a decision of any kind.
			left, err := s.c.Inbox.NotCarriedOut(ctx, number)
			if err != nil {
				return nil, err
			}
			if slices.ContainsFunc(left, func(o inbox.Decision) bool { return o.ID == id }) {
				if _, ok := pending[number]; !ok {
					pending[number] = id
				}
			} else if err := s.settle(ctx, id); err != nil {
				return nil, err
			}
		case d.Answer != nil:
			if _, ok := pending[number]; !ok {
				pending[number] = id
			}
		}
	}
	for _, d := range answered {
		if _, ok := pending[d.Item]; ok {
			continue
		}
		// The scheduler's own answers are settled once their effect is
		// carried out, which is before the inbox records it: one settled
		// holds nothing.
		var settled bool
		err := s.db.QueryRowContext(ctx, `SELECT carried_out FROM sched_decisions WHERE decision = ?`, d.ID).Scan(&settled)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if !settled {
			pending[d.Item] = d.ID
		}
	}
	return pending, nil
}

// answerRetry carries out retry: the count of failures in a row of the
// decision's step is set to zero, once for the answer.
func (s *Scheduler) answerRetry(ctx context.Context, d inbox.Decision) error {
	return s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		var step string
		var done bool
		err := tx.QueryRowContext(ctx, `SELECT step, carried_out FROM sched_decisions WHERE decision = ?`, d.ID).Scan(&step, &done)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// A decision whose step was not recorded: every step of the
			// item starts again.
			if _, err := tx.ExecContext(ctx, `INSERT INTO sched_decisions (decision, item, step, carried_out) VALUES (?, ?, '', 1)`, d.ID, d.Item); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM sched_failures WHERE item = ?`, d.Item)
			return err
		case err != nil:
			return err
		case done:
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sched_decisions SET carried_out = 1 WHERE decision = ?`, d.ID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM sched_failures WHERE item = ? AND step = ?`, d.Item, step)
		return err
	})
}

// answerContinue carries out continue. It keeps nothing of its own: the
// answer's time is where the item's count of sessions starts again.
func (s *Scheduler) answerContinue(context.Context, inbox.Decision) error { return nil }

// answerAbandon carries out abandon through the item service, whose
// abandon hooks end the item's sessions. An item already abandoned is
// done with.
func (s *Scheduler) answerAbandon(ctx context.Context, d inbox.Decision) error {
	_, err := s.c.Items.Abandon(ctx, d.Item, fmt.Sprintf("decision %d answered abandon", d.ID))
	if errors.Is(err, item.ErrTransition) {
		if it, gerr := s.c.Items.Get(ctx, d.Item); gerr == nil && it.State == item.StateAbandoned {
			return nil
		}
	}
	return err
}
