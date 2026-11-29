package health

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// The kinds of the entries the service writes to an item's thread.
const (
	entryHealth       = "health"
	entryHealthFailed = "health_failed"
)

// VerifyStep is the step of an item in verifying. In a green workspace
// with no open incident it runs the health command on the commit the
// item's change landed as, or on the head of the default branch when the
// item waited while the workspace was red, since its own commit holds
// without the repair what made the workspace red. A pass moves the item to
// publishing; a failure turns the workspace red and opens an incident of
// the item, which stays verifying, and starts its repair. While the
// workspace is red, or another item's incident is open, the item waits;
// in a held workspace it is left as it is. The step of the item of an
// incident carries its repair on, and the step of its repair item
// verifies what the repair landed; both carry on the revert of a repair
// that did not heal the branch. A health command that could not be run
// decides nothing: the error is returned, and the scheduler calls the
// step again. The steps of one workspace run one at a time, so that the
// item's step and its repair item's never advance an incident at once.
func (s *Service) VerifyStep(ctx context.Context, it item.Item) error {
	unlock, err := s.lock(ctx, it.Workspace)
	if err != nil {
		return err
	}
	defer unlock()
	// A pass recorded is the item's verification: only its move is left.
	if passed, err := s.passOf(ctx, it.Number); err != nil || passed {
		if err != nil {
			return err
		}
		return s.publish(ctx, it)
	}
	inc, open, err := s.Incident(ctx, it.Workspace)
	if err != nil {
		return err
	}
	healthy := false
	if open {
		if healthy, err = s.healthy(ctx, inc.ID); err != nil {
			return err
		}
	}
	switch {
	case healthy && (inc.Item == it.Number || inc.RepairItem == it.Number):
		// The branch is healthy again: what is left is the incident's end,
		// and nothing turns the workspace red for it.
		return s.finish(ctx, inc)
	case open && inc.Item == it.Number:
		if err := s.announce(ctx, inc, it); err != nil {
			return err
		}
		return s.repair(ctx, inc, it)
	case open && inc.RepairItem == it.Number:
		return s.verifyRepair(ctx, inc, it)
	case open:
		// The item waits all the same: the branch it is verified on is
		// the head of the default branch, once the incident is over.
		if _, err := s.settle(ctx, inc); err != nil {
			return err
		}
		return s.wait(ctx, it, inc.ID)
	}
	ws, err := s.cfg.Workspaces.Get(ctx, it.Workspace)
	if err != nil {
		return err
	}
	switch {
	case ws.State == workspace.Red:
		return s.wait(ctx, it, inc.ID)
	case ws.State != workspace.Green:
		return nil
	}
	commit, err := s.commitOf(ctx, it)
	if err != nil {
		return err
	}
	res, err := s.cfg.Workspaces.RunHealth(ctx, it.Workspace, commit, TailLines)
	if err != nil {
		return fmt.Errorf("item %d: the health command on %s: %w", it.Number, commit, err)
	}
	if res.ExitCode == 0 && !res.TimedOut {
		return s.pass(ctx, it, commit)
	}
	return s.fail(ctx, it, commit, res)
}

// commitOf is the commit the health command of the item runs on: the
// head of its workspace's default branch for an item that waited while
// the workspace was red, else the commit its change landed as. A change
// that cannot be read or has not landed is an error.
func (s *Service) commitOf(ctx context.Context, it item.Item) (string, error) {
	waited, err := s.waited(ctx, it.Number)
	if err != nil {
		return "", err
	}
	if waited {
		w, err := s.cfg.Hub.Workspace(ctx, it.Workspace)
		if err != nil {
			return "", fmt.Errorf("item %d: %w", it.Number, err)
		}
		if w.HeadSHA == "" {
			return "", fmt.Errorf("item %d: the hub gives no head of the default branch of %s", it.Number, it.Workspace)
		}
		return w.HeadSHA, nil
	}
	return s.landedCommit(ctx, it.Number)
}

// landedCommit is the commit the change of the item n landed as. A change
// that cannot be read or has not landed is an error.
func (s *Service) landedCommit(ctx context.Context, n int64) (string, error) {
	rec, err := s.cfg.Changes.Get(ctx, n)
	if err != nil {
		return "", fmt.Errorf("item %d: the change: %w", n, err)
	}
	ch, err := s.cfg.Hub.Change(ctx, rec.Workspace, rec.Change)
	if err != nil {
		return "", fmt.Errorf("item %d: %w", n, err)
	}
	if ch.State != "landed" || ch.Landed == nil || ch.Landed.SHA == "" {
		return "", fmt.Errorf("item %d: the change %s#%d is %s, not landed", n, rec.Workspace, rec.Change, ch.State)
	}
	return ch.Landed.SHA, nil
}

// pass writes that the health command passed on commit to the item's
// thread, with the pass recorded in the same transaction, and moves the
// item to publishing. A step called again after a move that failed finds
// the pass and only moves the item: it neither runs the command again nor
// writes the entry twice.
func (s *Service) pass(ctx context.Context, it item.Item, commit string) error {
	err := s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := s.cfg.Inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: entryHealth, Text: "health command passed on " + commit}); err != nil {
			return err
		}
		return s.passed(ctx, tx, it.Workspace, commit, it.Number)
	})
	if err != nil {
		return fmt.Errorf("item %d: recording the pass: %w", it.Number, err)
	}
	return s.publish(ctx, it)
}

// publish moves the item, whose pass is recorded, to publishing, and then
// forgets that it waited.
func (s *Service) publish(ctx context.Context, it item.Item) error {
	if _, err := s.cfg.Items.Transition(ctx, it.Number, item.StatePublishing, ""); err != nil {
		return err
	}
	_, err := s.cfg.Store.DB().ExecContext(ctx, `DELETE FROM health_waited WHERE item = ?`, it.Number)
	return err
}

// fail opens the incident of the item's failed health command on commit,
// with the entry that says so in the same transaction, announces it and
// starts its repair.
// The incident comes before the workspace's state: a stop between the two
// leaves an open incident, which the item's next step announces, rather
// than a red workspace no incident would ever make green again.
func (s *Service) fail(ctx context.Context, it item.Item, commit string, res command.Result) error {
	run := runOf(commit, res)
	reason := "health command " + run.Result + " on " + commit
	runs, err := json.Marshal([]Run{run})
	if err != nil {
		return err
	}
	var id int64
	err = s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
		row := tx.QueryRowContext(ctx, `INSERT INTO health_incidents (workspace, item, commit_sha, phase, reason, runs, opened_at)
			VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			it.Workspace, it.Number, commit, PhaseRepairing, reason, string(runs), s.now())
		if err := row.Scan(&id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM health_waited WHERE item = ?`, it.Number); err != nil {
			return err
		}
		_, err := s.cfg.Inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: entryHealthFailed, Text: reason})
		return err
	})
	if err != nil {
		return fmt.Errorf("item %d: storing the incident: %w", it.Number, err)
	}
	if err := s.announce(ctx, Incident{ID: id, Workspace: it.Workspace, Item: it.Number}, it); err != nil {
		return err
	}
	inc, _, err := s.Incident(ctx, it.Workspace)
	if err != nil {
		return err
	}
	return s.repair(ctx, inc, it)
}

// runOf is the run of the health command on commit that ended with res,
// with the last lines of the output of one that failed.
func runOf(commit string, res command.Result) Run {
	switch {
	case res.TimedOut:
		return Run{Commit: commit, Result: "timed out", Output: res.Tail[max(0, len(res.Tail)-TailLines):]}
	case res.ExitCode != 0:
		return Run{Commit: commit, Result: "exited " + strconv.Itoa(res.ExitCode), Output: res.Tail[max(0, len(res.Tail)-TailLines):]}
	}
	return Run{Commit: commit, Result: resultPassed}
}

// announce makes the workspace of the incident inc of the item it red,
// and tells the person once per incident. An incident that records its
// branch healthy again turns nothing red.
func (s *Service) announce(ctx context.Context, inc Incident, it item.Item) error {
	if healthy, err := s.healthy(ctx, inc.ID); err != nil || healthy {
		return err
	}
	ws, err := s.cfg.Workspaces.Get(ctx, inc.Workspace)
	if err != nil {
		return err
	}
	if ws.State != workspace.Red {
		if err := s.cfg.Workspaces.SetState(ctx, inc.Workspace, workspace.Red); err != nil {
			return err
		}
	}
	db := s.cfg.Store.DB()
	var notified bool
	if err := db.QueryRowContext(ctx, `SELECT notified FROM health_incidents WHERE id = ?`, inc.ID).Scan(&notified); err != nil {
		return err
	}
	if notified {
		return nil
	}
	if s.cfg.Notifier != nil {
		s.cfg.Notifier.Notify(notify.Event{Event: EventWorkspaceRed, Time: s.cfg.Now(), Workspace: inc.Workspace, Item: inc.Item,
			Thread: threadPath(it.Thread)})
	}
	_, err = db.ExecContext(ctx, `UPDATE health_incidents SET notified = 1 WHERE id = ?`, inc.ID)
	return err
}

// wait records that the item waited while its workspace was red, for the
// incident id, 0 for none, so that its health command later runs on the
// head of the default branch.
func (s *Service) wait(ctx context.Context, it item.Item, id int64) error {
	_, err := s.cfg.Store.DB().ExecContext(ctx, `INSERT INTO health_waited (item, workspace, incident, since) VALUES (?, ?, ?, ?)
		ON CONFLICT (item) DO NOTHING`, it.Number, it.Workspace, id, s.now())
	return err
}

// waited reports whether the item n waited while its workspace was red.
func (s *Service) waited(ctx context.Context, n int64) (bool, error) {
	var one int
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT 1 FROM health_waited WHERE item = ?`, n).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Incident is the open incident of the workspace slug, and whether it has
// one.
func (s *Service) Incident(ctx context.Context, slug string) (Incident, bool, error) {
	inc := Incident{Workspace: slug}
	var runs, reverts, opened string
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT id, item, commit_sha, phase, reason, runs, repair_item, reverts,
		main_red_decision, opened_at FROM health_incidents WHERE workspace = ? AND phase <> ?`, slug, PhaseClosed).
		Scan(&inc.ID, &inc.Item, &inc.Commit, &inc.Phase, &inc.Reason, &runs, &inc.RepairItem, &reverts, &inc.Decision, &opened)
	if errors.Is(err, sql.ErrNoRows) {
		return Incident{}, false, nil
	}
	if err != nil {
		return Incident{}, false, err
	}
	if err := json.Unmarshal([]byte(runs), &inc.Runs); err != nil {
		return Incident{}, false, fmt.Errorf("the runs of incident %d: %w", inc.ID, err)
	}
	if err := json.Unmarshal([]byte(reverts), &inc.Reverts); err != nil {
		return Incident{}, false, fmt.Errorf("the reverting changes of incident %d: %w", inc.ID, err)
	}
	for _, r := range inc.Runs {
		if r.Result != resultPassed {
			inc.Output = r.Output
			break
		}
	}
	if inc.OpenedAt, err = time.Parse(time.RFC3339Nano, opened); err != nil {
		return Incident{}, false, fmt.Errorf("the time incident %d was opened: %w", inc.ID, err)
	}
	return inc, true, nil
}

// resultPassed is the result of a run of the health command that passed.
const resultPassed = "passed"

// now is the clock's time as the store keeps it.
func (s *Service) now() string { return s.cfg.Now().UTC().Format(time.RFC3339Nano) }

// lock takes the lock of the workspace slug, waiting while another step of
// it holds it, and returns what gives it back; a wait the context ends
// returns its error. One step at a time per workspace makes two failures
// on it one incident.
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

// Verified reports whether the health command passed on commit of the
// workspace slug: the commit an item in verifying was verified on, the
// commit a repair or the last revert of an incident landed as, a tip a
// sync brought in, or the head a resume ran on. The push publishes only
// such a head, since the hub pushes the branch's head, whatever it is
// (ADR 10).
func (s *Service) Verified(ctx context.Context, slug, commit string) (bool, error) {
	if commit == "" {
		return false, nil
	}
	var one int
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT 1 FROM health_passes WHERE workspace = ? AND commit_sha = ? LIMIT 1`,
		slug, commit).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("whether %s of %s is verified: %w", commit, slug, err)
	}
	return true, nil
}

// passed records in tx, or on its own when tx is nil, that the health
// command passed on commit of the workspace slug, run by the step of the
// item n, 0 for none.
func (s *Service) passed(ctx context.Context, tx *event.Tx, slug, commit string, n int64) error {
	const q = `INSERT INTO health_passes (workspace, commit_sha, item, at) VALUES (?, ?, ?, ?)
		ON CONFLICT (workspace, commit_sha, item) DO NOTHING`
	var err error
	if tx != nil {
		_, err = tx.ExecContext(ctx, q, slug, commit, n, s.now())
	} else {
		_, err = s.cfg.Store.DB().ExecContext(ctx, q, slug, commit, n, s.now())
	}
	if err != nil {
		return fmt.Errorf("recording the pass on %s of %s: %w", commit, slug, err)
	}
	return nil
}

// passOf reports whether the step of the item n recorded a pass of its
// health command, with its entry.
func (s *Service) passOf(ctx context.Context, n int64) (bool, error) {
	var one int
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT 1 FROM health_passes WHERE item = ? LIMIT 1`, n).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("item %d: its pass: %w", n, err)
	}
	return true, nil
}
