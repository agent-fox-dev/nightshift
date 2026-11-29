package health

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// KindMainRed is the kind of the decision that asks the person to repair
// a main branch the service could not make healthy.
const KindMainRed = "main_red"

// OptionResume is the one option of a main_red decision.
const OptionResume = "resume"

// openMainRed opens the main_red decision of the incident inc, in
// main_red, and stores its id with the incident, unless it has one: on
// the thread of the incident's item, or on the workspace's thread for an
// incident no item is to blame for. A decision a stop left without its
// record is found on the thread by its kind, so that a workspace has one
// at most. While it is open no repair, revert or land is asked.
func (s *Service) openMainRed(ctx context.Context, inc Incident) error {
	if inc.Decision != 0 {
		return nil
	}
	var thread int64
	if inc.Item != 0 {
		it, err := s.cfg.Items.Get(ctx, inc.Item)
		if err != nil {
			return err
		}
		thread = it.Thread
	} else {
		th, err := s.cfg.Inbox.WorkspaceThread(ctx, inc.Workspace)
		if err != nil {
			return err
		}
		thread = th.ID
	}
	d, err := s.mainRedOn(ctx, inc, thread)
	if err != nil {
		return err
	}
	_, err = s.cfg.Store.DB().ExecContext(ctx, `UPDATE health_incidents SET main_red_decision = ? WHERE id = ?`, d.ID, inc.ID)
	return err
}

// mainRedOn is the open main_red decision of the thread, or, when it has
// none, the one opened there for the incident inc with its evidence.
func (s *Service) mainRedOn(ctx context.Context, inc Incident, thread int64) (inbox.Decision, error) {
	d, found, err := s.openOn(ctx, thread, KindMainRed)
	if err != nil || found {
		return d, err
	}
	output, tried := mainRedEvidence(inc)
	d, err = s.cfg.Inbox.Open(ctx, inbox.OpenRequest{
		Kind:     KindMainRed,
		Thread:   thread,
		Question: fmt.Sprintf("Main branch of %s is unhealthy; resume when it is repaired?", inc.Workspace),
		Evidence: []inbox.Evidence{
			{Label: "health command output", Text: output},
			{Label: "commits tried", Text: tried},
		},
		Recommended: OptionResume,
		Blocks:      "workspace " + inc.Workspace,
	})
	if err != nil {
		return inbox.Decision{}, fmt.Errorf("incident %d: opening its main_red decision: %w", inc.ID, err)
	}
	return d, nil
}

// mainRedOfTip makes the workspace of the incident inc of a tip red, tells
// the person once, and opens its main_red decision on the workspace's
// thread, each skipped where a stop left it done.
func (s *Service) mainRedOfTip(ctx context.Context, inc Incident) error {
	th, err := s.cfg.Inbox.WorkspaceThread(ctx, inc.Workspace)
	if err != nil {
		return err
	}
	if err := s.announce(ctx, inc, item.Item{Workspace: inc.Workspace, Thread: th.ID}); err != nil {
		return err
	}
	return s.openMainRed(ctx, inc)
}

// openOn is the open decision of kind on the thread, and whether there is
// one.
func (s *Service) openOn(ctx context.Context, thread int64, kind string) (inbox.Decision, bool, error) {
	cursor := ""
	for {
		page, err := s.cfg.Inbox.Decisions(ctx, inbox.DecisionQuery{Cursor: cursor})
		if err != nil {
			return inbox.Decision{}, false, err
		}
		for _, d := range page.Decisions {
			if d.Thread == thread && d.Kind == kind {
				return d, true, nil
			}
		}
		if cursor = page.Next; cursor == "" {
			return inbox.Decision{}, false, nil
		}
	}
}

// mainRedEvidence is what the main_red decision of the incident inc
// shows: the output of its last failed health command, and every commit a
// health command ran on with its result, one per line, followed by every
// refusal of a revert or of its land, and then by the runs for the answers
// resume, which came after them.
func mainRedEvidence(inc Incident) (output, tried string) {
	var lines, answered []string
	for _, r := range inc.Runs {
		if r.Answered {
			answered = append(answered, r.Commit+": "+r.Result)
		} else {
			lines = append(lines, r.Commit+": "+r.Result)
		}
		if r.Result != resultPassed {
			output = strings.Join(r.Output, "\n")
		}
	}
	for _, rv := range inc.Reverts {
		if rv.Refusal != "" {
			lines = append(lines, rv.Refusal)
		}
	}
	return output, strings.Join(append(lines, answered...), "\n")
}

// Resume carries out the answer resume of the main_red decision d: the
// person says they repaired the main branch, and the health command runs
// once on the head of its default branch. A pass makes the workspace green
// and closes the incident, with the entries health and workspace_green on
// the decision's thread; the item of the incident goes on to publishing,
// or, when its change's revert landed, has its plan opened again, as
// after a revert, and a repair item still verifying is moved on as its
// change's revert says. A failure records the run and opens a new
// main_red decision on the same thread with its output; the workspace
// stays red. A health command that could not be run, or a head the hub
// did not give, is the error, and the inbox calls the handler again.
//
// The answer for an item that is paused is kept and carried out at the
// item's resume; one on the workspace's thread is carried out at once.
// That an answer was carried out is recorded with the last write of its
// effect, and a handler called again for it changes nothing.
func (s *Service) Resume(ctx context.Context, d inbox.Decision) error {
	carried, err := s.answerCarried(ctx, d.ID)
	if err != nil || carried {
		return err
	}
	if d.Item != 0 && s.cfg.Sched != nil && s.cfg.Sched.Paused(d.Item) {
		_, err := s.cfg.Store.DB().ExecContext(ctx, `INSERT INTO health_answers (decision, item) VALUES (?, ?)
			ON CONFLICT (decision) DO NOTHING`, d.ID, d.Item)
		return err
	}
	return s.resume(ctx, d)
}

// resumed carries out the answers resume a pause of the item it kept, in
// the order they were given; the scheduler calls it at the item's resume.
func (s *Service) resumed(ctx context.Context, it item.Item) error {
	rows, err := s.cfg.Store.DB().QueryContext(ctx, `SELECT decision FROM health_answers WHERE item = ? AND carried = 0 ORDER BY decision`,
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
			if _, err := s.cfg.Store.DB().ExecContext(ctx, `DELETE FROM health_answers WHERE decision = ?`, id); err != nil {
				return err
			}
			continue
		case err != nil:
			return err
		}
		if err := s.resume(ctx, d); err != nil {
			return fmt.Errorf("decision %d: %w", id, err)
		}
	}
	return nil
}

// resume carries out the answer resume of d, under the lock of its
// workspace. An answer to a decision that is no longer the one of the
// open incident in main_red has nothing to carry out.
func (s *Service) resume(ctx context.Context, d inbox.Decision) error {
	slug := d.Workspace
	unlock, err := s.lock(ctx, slug)
	if err != nil {
		return err
	}
	defer unlock()
	if carried, err := s.answerCarried(ctx, d.ID); err != nil || carried {
		return err
	}
	inc, open, err := s.Incident(ctx, slug)
	if err != nil {
		return err
	}
	if !open || inc.Phase != PhaseMainRed || (inc.Decision != 0 && inc.Decision != d.ID) {
		return s.cfg.Log.Tx(ctx, func(tx *event.Tx) error { return markCarried(ctx, tx, d) })
	}
	w, err := s.cfg.Hub.Workspace(ctx, slug)
	if err != nil {
		return fmt.Errorf("incident %d: %w", inc.ID, err)
	}
	if w.HeadSHA == "" {
		return fmt.Errorf("incident %d: the hub gives no head of the default branch of %s", inc.ID, slug)
	}
	res, err := s.cfg.Workspaces.RunHealth(ctx, slug, w.HeadSHA, TailLines)
	if err != nil {
		return fmt.Errorf("incident %d: the health command on %s: %w", inc.ID, w.HeadSHA, err)
	}
	run := runOf(w.HeadSHA, res)
	run.Answered = true
	if run.Result != resultPassed {
		return s.stillRed(ctx, inc, d, run)
	}
	return s.repaired(ctx, inc, d, w.HeadSHA)
}

// stillRed records the run of the health command that failed for the
// answer d of the incident inc and opens a new main_red decision on the
// same thread with its output, stored with the incident in the
// transaction that records the answer carried out.
func (s *Service) stillRed(ctx context.Context, inc Incident, d inbox.Decision, run Run) error {
	inc.Runs = append(inc.Runs, run)
	next, err := s.mainRedOn(ctx, inc, d.Thread)
	if err != nil {
		return err
	}
	runs, err := json.Marshal(inc.Runs)
	if err != nil {
		return err
	}
	return s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE health_incidents SET runs = ?, main_red_decision = ? WHERE id = ?`,
			string(runs), next.ID, inc.ID); err != nil {
			return err
		}
		return markCarried(ctx, tx, d)
	})
}

// repaired closes the incident inc, whose head passed the health command
// for the answer d: the workspace is green, the repair mark is removed, a
// repair item still verifying is abandoned where its change's revert
// landed and published where it did not, the entries health and
// workspace_green are written to the decision's thread once, the item has
// its plan opened again where its change's revert landed and goes on to
// publishing where it did not, and the incident is closed with the answer
// recorded carried out, each done again only where it is not done yet.
func (s *Service) repaired(ctx context.Context, inc Incident, d inbox.Decision, head string) error {
	ws, err := s.cfg.Workspaces.Get(ctx, inc.Workspace)
	if err != nil {
		return err
	}
	if ws.State != workspace.Green {
		if err := s.cfg.Workspaces.SetState(ctx, inc.Workspace, workspace.Green); err != nil {
			return err
		}
	}
	if inc.RepairItem != 0 {
		if err := s.cfg.Land.SetRepair(ctx, inc.RepairItem, false); err != nil {
			return err
		}
		if err := s.moveOn(ctx, inc, inc.RepairItem, func(item.Item) error { return s.dropRepair(ctx, inc.RepairItem) }); err != nil {
			return err
		}
	}
	if err := s.greenEntries(ctx, inc, d.Thread, head); err != nil {
		return err
	}
	if inc.Item != 0 {
		if err := s.moveOn(ctx, inc, inc.Item, func(it item.Item) error { return s.reopen(ctx, inc, it) }); err != nil {
			return err
		}
	}
	err = s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE health_incidents SET phase = ?, closed_at = ? WHERE id = ?`, PhaseClosed, s.now(), inc.ID); err != nil {
			return err
		}
		return markCarried(ctx, tx, d)
	})
	if err != nil {
		return err
	}
	if s.cfg.Wake != nil {
		s.cfg.Wake()
	}
	return nil
}

// moveOn moves the item n of the incident inc on from verifying once the
// main branch is healthy again: through reverted where the revert of its
// change landed, else to publishing. An item that has left verifying is
// left as it is.
func (s *Service) moveOn(ctx context.Context, inc Incident, n int64, reverted func(item.Item) error) error {
	it, err := s.cfg.Items.Get(ctx, n)
	if err != nil || it.State != item.StateVerifying {
		return err
	}
	rec, err := s.cfg.Changes.Get(ctx, n)
	if err != nil {
		return fmt.Errorf("item %d: the change: %w", n, err)
	}
	if slices.ContainsFunc(inc.Reverts, func(r Revert) bool { return r.Of == rec.Change && r.LandedSHA != "" }) {
		return reverted(it)
	}
	_, err = s.cfg.Items.Transition(ctx, n, item.StatePublishing, "")
	return err
}

// answerCarried reports whether the answer of the decision id was carried
// out.
func (s *Service) answerCarried(ctx context.Context, id int64) (bool, error) {
	var carried bool
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT carried FROM health_answers WHERE decision = ?`, id).Scan(&carried)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return carried, err
}

// markCarried records in tx that the answer of the decision d was carried
// out.
func markCarried(ctx context.Context, tx *event.Tx, d inbox.Decision) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO health_answers (decision, item, carried) VALUES (?, ?, 1)
		ON CONFLICT (decision) DO UPDATE SET carried = 1`, d.ID, d.Item)
	return err
}
