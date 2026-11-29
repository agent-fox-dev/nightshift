package inbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
)

// DefaultRetryInterval is how long after a handler failed it is called
// again, unless WithRetryInterval says otherwise.
const DefaultRetryInterval = 30 * time.Second

// Dispatch carries out the stored answers whose next attempt is due: it
// calls the handler of each answer's kind and option, outside any store
// transaction, and marks the answer carried out when the handler returns
// nil or none is registered. A handler that returns an error is called
// again a retry interval later; its first error is written to the
// decision's thread as an unread decision_effect_failed entry. Passes run
// one at a time. The error is the store's, not a handler's.
func (i *Inbox) Dispatch(ctx context.Context) error {
	i.dispatching.Lock()
	defer i.dispatching.Unlock()
	due, err := decisions(ctx, i.db, `d.state = 'answered' AND d.carried_out = 0 AND d.next_attempt <= ? ORDER BY d.answered_at, d.id`,
		i.now().UnixNano())
	if err != nil {
		return fmt.Errorf("dispatch: %w", err)
	}
	var errs []error
	for _, d := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := i.carryOut(ctx, d); err != nil {
			errs = append(errs, fmt.Errorf("decision %d: %w", d.ID, err))
		}
	}
	return errors.Join(errs...)
}

// carryOut calls the handler of the answered decision d and records what
// came of it.
func (i *Inbox) carryOut(ctx context.Context, d Decision) error {
	if h := i.handler(d.Kind, d.Answer.Option); h != nil {
		if err := call(ctx, h, d); err != nil {
			// A pass cut off by the daemon's stop leaves the answer to the
			// next start, which is not the handler's failure.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return i.noteFailure(ctx, d, err)
		}
	}
	return i.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE decisions SET carried_out = 1 WHERE id = ?`, d.ID)
		return err
	})
}

// call runs h, turning a panic into its error, so that one handler cannot
// end the daemon.
func call(ctx context.Context, h Handler, d Decision) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the handler panicked: %v", r)
		}
	}()
	return h(ctx, d)
}

// noteFailure sets the next attempt of d's answer a retry interval from
// now and, at its first failure only, writes it to the thread.
func (i *Inbox) noteFailure(ctx context.Context, d Decision, failed error) error {
	return i.log.Tx(ctx, func(tx *event.Tx) error {
		var noted bool
		if err := tx.QueryRowContext(ctx, `SELECT failure_noted FROM decisions WHERE id = ?`, d.ID).Scan(&noted); err != nil {
			return err
		}
		if !noted {
			text := fmt.Sprintf("%s: %s could not be carried out: %v", d.Kind, d.Answer.Option, failed)
			if _, err := i.AppendTx(tx, d.Thread, Entry{Kind: "decision_effect_failed", Text: text, Unread: true}); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE decisions SET failure_noted = 1, next_attempt = ? WHERE id = ?`,
			i.now().Add(i.retry).UnixNano(), d.ID)
		return err
	})
}

// NotCarriedOut returns the answered decisions of the work item item,
// with 0 of every item, whose answer is not carried out yet, in the order
// they were answered. The answers of a detached kind are left out: they
// hold nothing of the item, however long their handler fails (ADR 12).
func (i *Inbox) NotCarriedOut(ctx context.Context, item int64) ([]Decision, error) {
	where, args := i.holding(`d.state = 'answered' AND d.carried_out = 0 AND t.kind = 'item' AND (? = 0 OR t.item = ?)`, item, item)
	return decisions(ctx, i.db, where+` ORDER BY d.answered_at, d.id`, args...)
}

// Pending is the number of stored answers not carried out yet.
func (i *Inbox) Pending(ctx context.Context) (int, error) {
	var n int
	err := i.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE state = 'answered' AND carried_out = 0`).Scan(&n)
	return n, err
}

// Run carries out the stored answers and writes the reminders due, first
// at once, which at a start takes over what a stopped daemon left, then
// from one loop: a dispatch pass after every answer and at the retry
// interval, a reminder pass at the reminder interval. It returns when ctx
// is done. The handlers have to be registered before it is called.
func (i *Inbox) Run(ctx context.Context) {
	i.pass(ctx, "dispatch", i.Dispatch)
	i.pass(ctx, "reminders", i.RemindDue)
	retry := time.NewTicker(i.retry)
	defer retry.Stop()
	remind := time.NewTicker(i.remindEvery)
	defer remind.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-i.wake:
			i.pass(ctx, "dispatch", i.Dispatch)
		case <-retry.C:
			i.pass(ctx, "dispatch", i.Dispatch)
		case <-remind.C:
			i.pass(ctx, "reminders", i.RemindDue)
		}
	}
}

// pass runs one pass of Run, writing its error to the log unless Run is
// stopping.
func (i *Inbox) pass(ctx context.Context, name string, fn func(context.Context) error) {
	if err := fn(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintf(i.logger, "inbox: %s: %v\n", name, err)
	}
}

// poke asks Run for a dispatch pass without waiting for it; a request
// already waiting covers this one.
func (i *Inbox) poke() {
	select {
	case i.wake <- struct{}{}:
	default:
	}
}
