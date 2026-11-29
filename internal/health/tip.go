package health

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

// ErrUnhealthy is what VerifyTip's error wraps when the health command
// failed on the tip.
var ErrUnhealthy = errors.New("unhealthy")

// TipPending reports whether a tip a sync brought in to the workspace slug
// awaits its health command.
func (s *Service) TipPending(ctx context.Context, slug string) (bool, error) {
	_, pending, err := s.PendingTip(ctx, slug)
	return pending, err
}

// PendingTip is the tip of the workspace slug that awaits its health
// command, and whether there is one.
func (s *Service) PendingTip(ctx context.Context, slug string) (string, bool, error) {
	var commit string
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT commit_sha FROM health_tips WHERE workspace = ?`, slug).Scan(&commit)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("the pending tip of %s: %w", slug, err)
	}
	return commit, true, nil
}

// VerifyTip runs the health command on the tip commit a sync moved the
// default branch of the workspace slug to, before anything lands or is
// pushed on top of it. The tip is stored as pending first, so that a run
// a stop cut off is run again (Recover), and while it is pending no push
// is asked. A pass removes the mark and writes the entry health to the
// workspace's thread. A failure makes the workspace red: an incident
// without an item, in main_red, the person told and asked on the
// workspace's thread; no repair and no revert are asked, since nothing
// nightshift landed is to blame. Its error wraps ErrUnhealthy. A health
// command that could not be run decides nothing: the mark stays and the
// error is returned. While the workspace has an open incident the tip is
// not run: the incident's own runs, on commits that hold the tip, decide.
func (s *Service) VerifyTip(ctx context.Context, slug, commit string) error {
	unlock, err := s.lock(ctx, slug)
	if err != nil {
		return err
	}
	defer unlock()
	if inc, open, err := s.Incident(ctx, slug); err != nil {
		return err
	} else if open {
		// An incident a stop left open after it healed the branch is
		// closed first, so that it does not hold the tip.
		closed, err := s.settle(ctx, inc)
		if err != nil {
			return err
		}
		if !closed {
			return s.dropTip(ctx, nil, slug, commit)
		}
	}
	if _, err := s.cfg.Store.DB().ExecContext(ctx, `INSERT INTO health_tips (workspace, commit_sha, since) VALUES (?, ?, ?)
		ON CONFLICT (workspace) DO UPDATE SET commit_sha = excluded.commit_sha, since = excluded.since`, slug, commit, s.now()); err != nil {
		return fmt.Errorf("storing the tip %s of %s: %w", commit, slug, err)
	}
	res, err := s.cfg.Workspaces.RunHealth(ctx, slug, commit, TailLines)
	if err != nil {
		return fmt.Errorf("workspace %s: the health command on %s: %w", slug, commit, err)
	}
	th, err := s.cfg.Inbox.WorkspaceThread(ctx, slug)
	if err != nil {
		return err
	}
	if res.ExitCode == 0 && !res.TimedOut {
		return s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
			if _, err := s.cfg.Inbox.AppendTx(tx, th.ID, inbox.Entry{Kind: entryHealth, Text: "health command passed on " + commit}); err != nil {
				return err
			}
			if err := s.passed(ctx, tx, slug, commit, 0); err != nil {
				return err
			}
			return s.dropTip(ctx, tx, slug, commit)
		})
	}
	return s.tipFailed(ctx, slug, commit, res)
}

// tipFailed stores the incident of the health command that failed with
// res on the tip commit of the workspace slug, with the removal of the
// tip's mark in one transaction, then makes the workspace red, tells the
// person and opens the main_red decision.
func (s *Service) tipFailed(ctx context.Context, slug, commit string, res command.Result) error {
	run := runOf(commit, res)
	reason := "health command " + run.Result + " on " + commit
	runs, err := json.Marshal([]Run{run})
	if err != nil {
		return err
	}
	err = s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO health_incidents (workspace, item, commit_sha, phase, reason, runs, opened_at)
			VALUES (?, 0, ?, ?, ?, ?, ?)`, slug, commit, PhaseMainRed, reason, string(runs), s.now()); err != nil {
			return err
		}
		return s.dropTip(ctx, tx, slug, commit)
	})
	if err != nil {
		return fmt.Errorf("workspace %s: storing the incident: %w", slug, err)
	}
	inc, _, err := s.Incident(ctx, slug)
	if err != nil {
		return err
	}
	if err := s.mainRedOfTip(ctx, inc); err != nil {
		return err
	}
	return fmt.Errorf("workspace %s: %s: %w", slug, reason, ErrUnhealthy)
}

// dropTip removes the mark of the tip commit of the workspace slug, in tx
// when it is not nil; a mark of another tip stays.
func (s *Service) dropTip(ctx context.Context, tx *event.Tx, slug, commit string) error {
	const q = `DELETE FROM health_tips WHERE workspace = ? AND commit_sha = ?`
	var err error
	if tx != nil {
		_, err = tx.ExecContext(ctx, q, slug, commit)
	} else {
		_, err = s.cfg.Store.DB().ExecContext(ctx, q, slug, commit)
	}
	return err
}

// Recover carries on, before the scheduler starts, what a stopped daemon
// left of the tips: an incident of a tip whose workspace is not yet red,
// told or asked is finished, and the health command runs on every tip
// still pending. An unhealthy tip is handled as VerifyTip handles it and is
// no error of Recover's; a tip whose command could not be run stays
// pending, for the next sync to run it again.
func (s *Service) Recover(ctx context.Context) error {
	incidents, err := s.pairs(ctx, `SELECT workspace, '' FROM health_incidents WHERE item = 0 AND phase = ?`, PhaseMainRed)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range incidents {
		errs = append(errs, s.finishTip(ctx, p[0]))
	}
	tips, err := s.pairs(ctx, `SELECT workspace, commit_sha FROM health_tips ORDER BY workspace`)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, p := range tips {
		if err := s.VerifyTip(ctx, p[0], p[1]); err != nil && !errors.Is(err, ErrUnhealthy) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// finishTip finishes the open incident of a tip of the workspace slug,
// under the workspace's lock.
func (s *Service) finishTip(ctx context.Context, slug string) error {
	unlock, err := s.lock(ctx, slug)
	if err != nil {
		return err
	}
	defer unlock()
	inc, open, err := s.Incident(ctx, slug)
	if err != nil || !open || inc.Item != 0 || inc.Phase != PhaseMainRed {
		return err
	}
	return s.mainRedOfTip(ctx, inc)
}

// pairs is the two text columns of every row the query q selects.
func (s *Service) pairs(ctx context.Context, q string, args ...any) ([][2]string, error) {
	rows, err := s.cfg.Store.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var p [2]string
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
