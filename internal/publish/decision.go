package publish

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// entryWorkspaceGreen is the kind of the entry that says a workspace is
// green again.
const entryWorkspaceGreen = "workspace_green"

// Retry carries out the answer retry of the origin decision d: the person
// says origin is in order again, and the workspace is synced from origin
// once through the landing's SyncOrigin and its default branch pushed
// once. A sync that reports up_to_date, ahead or created, or a
// fast_forward whose tip passes the health command, followed by a push
// origin takes, makes a held workspace green, with the entries push and
// workspace_green on the decision's thread, ends the counts of failed
// pushes and syncs, and wakes the scheduler, whose next call of the step
// of each publishing item of the workspace finishes it. The push is asked
// only as the step asks it: while the workspace is red, an item of it is
// verifying, or the branch's head is not a commit the health command
// passed on, the sync that passed is followed by no push, a held
// workspace is green with the entry workspace_green, and the push is left
// to the step of publishing, which asks it once its conditions hold; a
// red workspace stays red, with no new origin decision, since the
// main_red decision is the one that holds it (ADR 10). Anything else
// opens a new origin decision on the same thread with the new reason, at
// once and without the tries a minute apart, telling nobody: the person
// is there. A sync or a push the hub could not be asked for is the error,
// and the inbox calls the handler again.
//
// The answer for an item that is paused is kept and carried out at the
// item's resume; one on the workspace's thread is carried out at once.
// That an answer was carried out is recorded with the last write of its
// effect, and a handler called again for it changes nothing.
func (s *Service) Retry(ctx context.Context, d inbox.Decision) error {
	carried, err := s.answerCarried(ctx, d.ID)
	if err != nil || carried {
		return err
	}
	if d.Item != 0 && s.cfg.Sched != nil && s.cfg.Sched.Paused(d.Item) {
		_, err := s.cfg.Store.DB().ExecContext(ctx, `INSERT INTO publish_answers (decision, item) VALUES (?, ?)
			ON CONFLICT (decision) DO NOTHING`, d.ID, d.Item)
		return err
	}
	return s.retry(ctx, d)
}

// resumed carries out the answers retry a pause of the item it kept, in
// the order they were given; the scheduler calls it at the item's resume.
func (s *Service) resumed(ctx context.Context, it item.Item) error {
	rows, err := s.cfg.Store.DB().QueryContext(ctx, `SELECT decision FROM publish_answers WHERE item = ? AND carried = 0 ORDER BY decision`,
		it.Number)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		d, err := s.cfg.Inbox.Decision(ctx, id)
		switch {
		case errors.Is(err, inbox.ErrNotFound):
			// Gone with its workspace: nothing is left to carry out.
			if _, err := s.cfg.Store.DB().ExecContext(ctx, `DELETE FROM publish_answers WHERE decision = ?`, id); err != nil {
				return err
			}
			continue
		case err != nil:
			return err
		}
		if err := s.retry(ctx, d); err != nil {
			return fmt.Errorf("decision %d: %w", id, err)
		}
	}
	return nil
}

// retry carries out the answer retry of d under the publishing's lock of
// its workspace.
func (s *Service) retry(ctx context.Context, d inbox.Decision) error {
	slug := d.Workspace
	unlock, err := s.lock(ctx, slug)
	if err != nil {
		return err
	}
	defer unlock()
	if carried, err := s.answerCarried(ctx, d.ID); err != nil || carried {
		return err
	}
	// The person is there: the tries a minute apart end.
	if err := s.syncsEnded(ctx, slug); err != nil {
		return err
	}
	res, err := s.cfg.Land.SyncOrigin(ctx, slug)
	res.Workspace = slug
	question, evidence, err := s.judgeSync(ctx, res, err)
	if err != nil {
		return err
	}
	if question != "" {
		return s.askAgain(ctx, d, question, evidence)
	}
	branch, ok, err := s.mayRetryPush(ctx, slug)
	if err != nil {
		return err
	}
	if !ok {
		return s.inOrder(ctx, d, "")
	}
	pushed, err := s.cfg.Hub.Push(ctx, slug, branch)
	var he *hub.Error
	switch {
	case err == nil:
		return s.inOrder(ctx, d, "push of "+branch+" to origin: "+pushed.Result)
	case !errors.As(err, &he) || he.Status == http.StatusUnauthorized:
		return fmt.Errorf("push of %s of %s: %w", branch, slug, err)
	}
	question = fmt.Sprintf("Origin refused the push of %s of %s: %s; retry?", branch, slug, he.Message)
	return s.askAgain(ctx, d, question, []inbox.Evidence{{Label: "reason", Text: nameOf(he) + ": " + he.Message}})
}

// mayRetryPush reports whether the push of an answer retry may be asked
// for the workspace slug, after a sync that passed, and gives the default
// branch: not while the workspace is red or an item of it is verifying,
// and only for a head the health command passed on, which the hub is read
// for last before the push.
func (s *Service) mayRetryPush(ctx context.Context, slug string) (string, bool, error) {
	ws, err := s.cfg.Workspaces.Get(ctx, slug)
	if err != nil || ws.State == workspace.Red {
		return "", false, err
	}
	verifying, err := s.cfg.Items.List(ctx, item.Filter{Workspace: slug, State: item.StateVerifying})
	if err != nil || len(verifying) > 0 {
		return "", false, err
	}
	return s.verifiedHead(ctx, slug)
}

// judgeSync judges what the sync r of a retry reported, with err its
// error, without the tries a minute apart: it gives the question and the
// evidence of the decision that asks again, both empty when the push may
// follow, or the error of a sync or a health command that could not be
// run. A fast_forward, or a tip still pending, is verified first.
func (s *Service) judgeSync(ctx context.Context, r land.SyncResult, err error) (string, []inbox.Evidence, error) {
	slug := r.Workspace
	var he *hub.Error
	reason := ""
	switch {
	case err != nil && (!errors.As(err, &he) || he.Status == http.StatusUnauthorized):
		return "", nil, fmt.Errorf("sync of %s from origin: %w", slug, err)
	case err != nil:
		reason = nameOf(he) + ": " + he.Message
	case r.Result == "":
		reason = "sync did not report " + r.Branch
	case r.Result == "diverged":
		return fmt.Sprintf("Origin and the hub have diverged on %s of %s; retry when they are reconciled?", r.Branch, slug),
			[]inbox.Evidence{{Label: "hub head", Text: r.LocalSHA}, {Label: "origin head", Text: r.OriginSHA}}, nil
	case !syncResults[r.Result]:
		reason = "sync reported " + r.Result
	}
	if reason != "" {
		return fmt.Sprintf("The sync of %s from origin failed: %s; retry?", slug, reason),
			[]inbox.Evidence{{Label: "reason", Text: reason}}, nil
	}
	tip := r.LocalSHA
	if r.Result != "fast_forward" {
		commit, pending, err := s.cfg.Health.PendingTip(ctx, slug)
		if err != nil || !pending {
			return "", nil, err
		}
		tip = commit
	}
	err = s.cfg.Health.VerifyTip(ctx, slug, tip)
	switch {
	case errors.Is(err, health.ErrUnhealthy):
		// The workspace is red as VerifyTip set it, with its main_red
		// decision; this one stays for origin.
		reason = "health command failed on " + tip
		return fmt.Sprintf("Origin brought %s to %s, on which the health command failed; retry?", tip, slug),
			[]inbox.Evidence{{Label: "reason", Text: reason}}, nil
	case err != nil:
		return "", nil, err
	}
	return "", nil, nil
}

// askAgain opens, for the answer d that origin did not bear out, a new
// origin decision on the same thread with question and evidence, unless
// one is open for the workspace, and stores it as the workspace's in the
// transaction that records the answer carried out. The workspace stays as
// it is, and nobody is told: the person has just answered.
func (s *Service) askAgain(ctx context.Context, d inbox.Decision, question string, evidence []inbox.Evidence) error {
	slug := d.Workspace
	next, found, err := s.openOrigin(ctx, slug)
	if err != nil {
		return err
	}
	if !found {
		next, err = s.cfg.Inbox.Open(ctx, inbox.OpenRequest{
			Kind:        KindOrigin,
			Thread:      d.Thread,
			Question:    question,
			Evidence:    evidence,
			Recommended: OptionRetry,
			Blocks:      "workspace " + slug,
		})
		if err != nil {
			return fmt.Errorf("opening the origin decision of %s again: %w", slug, err)
		}
	}
	return s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO publish_workspaces (workspace, origin_decision) VALUES (?, ?)
			ON CONFLICT (workspace) DO UPDATE SET origin_decision = excluded.origin_decision`, slug, next.ID); err != nil {
			return err
		}
		return markCarried(ctx, tx, d)
	})
}

// inOrder finishes the answer d, after a sync that passed and the push
// origin took, whose entry push is given, or no push, for "": a held
// workspace is green, the entries push, where there is one, and
// workspace_green are written to the decision's thread, and the counts of
// failed pushes and syncs start again, in the transaction that records the
// answer carried out; then the scheduler is woken, so that the step of
// every publishing item of the workspace is called. A red workspace stays
// red, without the entry workspace_green: red is the health's to lift.
func (s *Service) inOrder(ctx context.Context, d inbox.Decision, push string) error {
	slug := d.Workspace
	ws, err := s.cfg.Workspaces.Get(ctx, slug)
	if err != nil {
		return err
	}
	if ws.State == workspace.Held {
		if err := s.cfg.Workspaces.SetState(ctx, slug, workspace.Green); err != nil {
			return err
		}
	}
	err = s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
		if push != "" {
			if _, err := s.cfg.Inbox.AppendTx(tx, d.Thread, inbox.Entry{Kind: entryPush, Text: push}); err != nil {
				return err
			}
		}
		if ws.State != workspace.Red {
			text := fmt.Sprintf("workspace %s is green again", slug)
			if _, err := s.cfg.Inbox.AppendTx(tx, d.Thread, inbox.Entry{Kind: entryWorkspaceGreen, Text: text}); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO publish_workspaces (workspace) VALUES (?)
			ON CONFLICT (workspace) DO UPDATE SET push_failures = 0, push_next = '', sync_failures = 0, sync_next = '', origin_decision = 0`,
			slug); err != nil {
			return err
		}
		return markCarried(ctx, tx, d)
	})
	if err != nil {
		return err
	}
	if s.cfg.Sched != nil {
		s.cfg.Sched.Wake()
	}
	return nil
}

// answerCarried reports whether the answer of the decision id was carried
// out.
func (s *Service) answerCarried(ctx context.Context, id int64) (bool, error) {
	var carried bool
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT carried FROM publish_answers WHERE decision = ?`, id).Scan(&carried)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return carried, err
}

// markCarried records in tx that the answer of the decision d was carried
// out.
func markCarried(ctx context.Context, tx *event.Tx, d inbox.Decision) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO publish_answers (decision, item, carried) VALUES (?, ?, 1)
		ON CONFLICT (decision) DO UPDATE SET carried = 1`, d.ID, d.Item)
	return err
}
