package sched

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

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
// out, then a pass is woken, so that the item's step is called again at
// once.
func (s *Scheduler) carryOut(fn inbox.Handler) inbox.Handler {
	return func(ctx context.Context, d inbox.Decision) error {
		if held, err := s.holdAnswer(ctx, d); err != nil || held {
			return err
		}
		if err := fn(ctx, d); err != nil {
			return err
		}
		s.Wake()
		return nil
	}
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
