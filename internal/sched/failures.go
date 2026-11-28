package sched

import (
	"context"
	"fmt"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

func init() {
	// The failures in a row of each item's step, oldest first: a failure
	// adds a row, a completed session of the step removes them.
	store.Register("sched",
		`CREATE TABLE sched_failures (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			item INTEGER NOT NULL,
			step TEXT NOT NULL,
			reason TEXT NOT NULL,
			stream_path TEXT NOT NULL,
			failed_at INTEGER NOT NULL
		)`,
		`CREATE INDEX sched_failures_step ON sched_failures (item, step, seq)`,
		// The time each item last became ready, which its limit per item
		// counts from beside the answers to its decisions.
		`CREATE TABLE sched_ready (
			item INTEGER PRIMARY KEY,
			ready_at INTEGER NOT NULL
		)`,
		// The decisions the scheduler opened, the step of each
		// session_failed one, and whether its answer was carried out: its
		// item is held from the answer until then, and a second call of
		// the handler of retry changes nothing.
		`CREATE TABLE sched_decisions (
			decision INTEGER PRIMARY KEY,
			item INTEGER NOT NULL,
			step TEXT NOT NULL,
			carried_out INTEGER NOT NULL DEFAULT 0
		)`,
		// Each workspace's count of tokens per local day, and whether the
		// day's "daily limit reached" entry was written.
		`CREATE TABLE sched_daily (
			workspace TEXT NOT NULL,
			day TEXT NOT NULL,
			tokens INTEGER NOT NULL DEFAULT 0,
			reached INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace, day)
		)`,
		// The pause flags of the items and of the workspaces, and the
		// answers to the scheduler's decisions of a paused item, which are
		// carried out, in the order they were given, at its release.
		`CREATE TABLE sched_paused_items (item INTEGER PRIMARY KEY)`,
		`CREATE TABLE sched_paused_workspaces (workspace TEXT PRIMARY KEY)`,
		`CREATE TABLE sched_held_answers (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			decision INTEGER NOT NULL UNIQUE,
			item INTEGER NOT NULL
		)`,
	)
}

// KindSessionFailed is the decision opened when a step failed twice in a
// row.
const KindSessionFailed = "session_failed"

// failuresToAsk is the number of failures in a row of a step that opens
// a session_failed decision.
const failuresToAsk = 2

// sessionFailedKind is the kind session_failed with its options.
var sessionFailedKind = inbox.Kind{Name: KindSessionFailed, Options: []inbox.Option{
	{Key: "retry", Does: "start the step again"},
	{Key: "abandon", Does: "end the item without landing"},
}}

// Failure is one failure of a step: why, and the stream of its session,
// empty for a failure that was not a session's.
type Failure struct {
	Reason     string
	StreamPath string
}

// count records how the session spec of an item's step ended: a failure
// adds to the step's failures in a row, a completed session sets them to
// zero, an interrupted one changes nothing. An error is written to the
// log, since the session itself has ended either way.
func (s *Scheduler) count(spec session.Spec, res session.RunResult) {
	// The session has ended: what it leaves is recorded even when its
	// caller has gone.
	ctx := context.WithoutCancel(s.base)
	var err error
	switch res.Outcome {
	case session.Failed:
		err = s.RecordFailure(ctx, spec.Item, spec.Step, res.Reason, res.StreamPath)
	case session.Completed:
		err = s.ResetFailures(ctx, spec.Item, spec.Step)
	}
	if err != nil {
		fmt.Fprintf(s.c.Logger, "item %d: counting the session's end of the step %s: %v\n", spec.Item, spec.Step, err)
	}
}

// RecordFailure records a failure of the item n's step, such as a failed
// gate, with its reason and the stream of its session, empty for none. At
// the second failure in a row it opens a session_failed decision on the
// item's thread, unless one is open for the item, so that no further step
// of the item is called before the person answered.
func (s *Scheduler) RecordFailure(ctx context.Context, n int64, step, reason, streamPath string) error {
	var failures []Failure
	err := s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sched_failures (item, step, reason, stream_path, failed_at) VALUES (?, ?, ?, ?, ?)`,
			n, step, reason, streamPath, s.c.Clock().UnixNano()); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT reason, stream_path FROM sched_failures WHERE item = ? AND step = ? ORDER BY seq`, n, step)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var f Failure
			if err := rows.Scan(&f.Reason, &f.StreamPath); err != nil {
				return err
			}
			failures = append(failures, f)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	if len(failures) < failuresToAsk {
		return nil
	}
	// One at a time, so that of two failures at once the second finds
	// the decision the first opened.
	s.asking.Lock()
	defer s.asking.Unlock()
	open, err := s.c.Inbox.OpenDecisions(ctx, n)
	if err != nil {
		return err
	}
	for _, d := range open {
		if d.Kind == KindSessionFailed {
			return nil
		}
	}
	_, err = s.OpenSessionFailed(ctx, n, step, failures[len(failures)-failuresToAsk:])
	return err
}

// ResetFailures sets the count of the item n's step's failures in a row
// to zero.
func (s *Scheduler) ResetFailures(ctx context.Context, n int64, step string) error {
	return s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM sched_failures WHERE item = ? AND step = ?`, n, step)
		return err
	})
}

// OpenSessionFailed opens a session_failed decision on the item n's
// thread for its step, recommending retry, with the reason and the stream
// of each of failures as its evidence; a package that counts failures of
// its own opens one with it.
func (s *Scheduler) OpenSessionFailed(ctx context.Context, n int64, step string, failures []Failure) (inbox.Decision, error) {
	it, err := s.c.Items.Get(ctx, n)
	if err != nil {
		return inbox.Decision{}, err
	}
	evidence := make([]inbox.Evidence, 0, 2*len(failures))
	for i, f := range failures {
		reason := f.Reason
		if reason == "" {
			reason = "no reason given"
		}
		evidence = append(evidence, inbox.Evidence{Label: fmt.Sprintf("failure %d", i+1), Text: reason})
		if f.StreamPath != "" {
			evidence = append(evidence, inbox.Evidence{Label: fmt.Sprintf("stream of failure %d", i+1), Text: f.StreamPath})
		}
	}
	d, err := s.c.Inbox.Open(ctx, inbox.OpenRequest{
		Kind:        KindSessionFailed,
		Thread:      it.Thread,
		Question:    fmt.Sprintf("The step %s of item %d failed %d times in a row. Start it again?", step, n, len(failures)),
		Evidence:    evidence,
		Recommended: "retry",
		Blocks:      fmt.Sprintf("the step %s of item %d", step, n),
	})
	if err != nil {
		return inbox.Decision{}, err
	}
	// The answer retry starts this step again; were the step not recorded,
	// it would start every step of the item again.
	return d, s.recordDecision(ctx, d.ID, n, step)
}

// recordDecision records the decision id the scheduler opened for the
// item n and its step, empty for none: the item is held from the
// decision's answer until the answer is carried out.
func (s *Scheduler) recordDecision(ctx context.Context, id, n int64, step string) error {
	return s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sched_decisions (decision, item, step) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, id, n, step)
		return err
	})
}
