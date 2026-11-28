package inbox

import (
	"context"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
)

const (
	// DefaultReminderPeriod is how long an open decision waits for each
	// reminder, unless WithReminderPeriod says otherwise.
	DefaultReminderPeriod = 24 * time.Hour
	// DefaultReminderInterval is how often Run looks for the reminders
	// due, unless WithReminderInterval says otherwise.
	DefaultReminderInterval = time.Minute
)

// RemindDue writes an unread decision_reminder entry to the thread of
// every open decision whose opening or last reminder, whichever is later,
// is at least a reminder period ago, and makes now its last reminder. A
// decision whose periods passed several times over while the daemon was
// stopped gets one reminder. Once the reminders are stored the notifier is
// told of each. No option is ever taken for a decision.
func (i *Inbox) RemindDue(ctx context.Context) error {
	now := i.now()
	var due []Decision
	err := i.log.Tx(ctx, func(tx *event.Tx) error {
		var err error
		due, err = decisions(ctx, tx, `d.state = 'open' AND MAX(d.opened_at, COALESCE(d.last_reminder, 0)) <= ? ORDER BY d.opened_at, d.id`,
			now.Add(-i.period).UnixNano())
		if err != nil {
			return err
		}
		for _, d := range due {
			text := d.Kind + ": open since " + d.OpenedAt.Format(time.RFC3339) + ": " + d.Question
			if _, err := i.AppendTx(tx, d.Thread, Entry{Kind: "decision_reminder", Text: text, Unread: true}); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE decisions SET last_reminder = ? WHERE id = ?`, now.UnixNano(), d.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, d := range due {
		i.notifyDecision("decision_reminder", d, now)
	}
	return nil
}
