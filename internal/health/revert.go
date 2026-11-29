package health

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/gate"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/review"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// OwnerRevert is the owner the approvals of the lands of reverting changes
// are opened for, under which the service registers the function their
// answers are handed to.
const OwnerRevert = "revert"

// entryRevert is the kind of the entries that say a landing is reverted.
const entryRevert = "revert"

// reopenReason is the reason an item whose landing was reverted is moved
// to awaiting_approval with.
const reopenReason = "reverted after failed health command"

// doneImported is that the entry that a reverted item's package was
// imported was written, before the item is moved to awaiting_approval.
const doneImported = "imported"

// Revert is one reverting change of an incident: the change it reverts,
// the reverting change and its version once the hub opened it, whether
// its checks were reported, the approval decision of its land and its
// answer, the commit it landed as, and the hub's refusal of the revert or
// of its land.
type Revert struct {
	Of        int64  `json:"of"`
	Change    int64  `json:"change,omitempty"`
	Version   int    `json:"version,omitempty"`
	Checked   bool   `json:"checked,omitempty"`
	Approval  int64  `json:"approval,omitempty"`
	Answer    string `json:"answer,omitempty"`
	LandedSHA string `json:"landed_sha,omitempty"`
	Refusal   string `json:"refusal,omitempty"`
}

// RegisterDecisions declares the decision kind main_red with the handler
// of its answer resume, and the function that carries out the answers a
// pause held at the item's resume, and registers the function the answers
// to the approvals of the lands of reverting changes are handed to, which
// the landing requires before it opens one.
func (s *Service) RegisterDecisions() error {
	err := s.cfg.Inbox.RegisterKind(inbox.Kind{Name: KindMainRed, Options: []inbox.Option{
		{Key: OptionResume, Does: "runs the health command once more on the main branch"},
	}})
	if err != nil {
		return err
	}
	s.cfg.Land.OnApprovalAnswered(OwnerRevert, s.approvalAnswered)
	s.cfg.Inbox.OnAnswer(KindMainRed, OptionResume, s.Resume)
	if s.cfg.Sched != nil {
		s.cfg.Sched.OnResume(s.resumed)
	}
	return nil
}

// approvalAnswered keeps the answer to the approval of the land of a
// reverting change with its incident, under the lock of the workspace,
// and has the scheduler call the steps again: the step asks the same land
// again after approve, and turns to the person after reject and abandon.
// An answer kept already is kept once.
func (s *Service) approvalAnswered(ctx context.Context, a land.Approval) error {
	unlock, err := s.lock(ctx, a.Workspace)
	if err != nil {
		return err
	}
	defer unlock()
	inc, open, err := s.Incident(ctx, a.Workspace)
	if err != nil || !open {
		return err
	}
	i := slices.IndexFunc(inc.Reverts, func(r Revert) bool { return r.Change == a.Change && r.Version == a.Version })
	if i < 0 || inc.Reverts[i].Answer == a.Option {
		return nil
	}
	inc.Reverts[i].Answer = a.Option
	if err := s.storeReverts(ctx, inc); err != nil {
		return err
	}
	if s.cfg.Wake != nil {
		s.cfg.Wake()
	}
	return nil
}

// revert carries the incident inc on in the phase reverting: it plans the
// reverting changes once, the repair's change first where it landed, then
// the item's, and asks for each in turn its revert, its three checks and
// its land, each stored before the next is asked, so that a step called
// again asks the hub for nothing the record says is done. Once every
// reverting change has landed the health command runs on the commit the
// last one landed as. A refusal of the hub, a land that does not land or
// the failed health command take the incident to main_red.
func (s *Service) revert(ctx context.Context, inc Incident) error {
	if len(inc.Reverts) == 0 {
		if err := s.planReverts(ctx, inc); err != nil {
			return err
		}
		var err error
		if inc, _, err = s.Incident(ctx, inc.Workspace); err != nil {
			return err
		}
	}
	for i := range inc.Reverts {
		if inc.Reverts[i].LandedSHA != "" {
			continue
		}
		if stop, err := s.revertOne(ctx, &inc, i); stop || err != nil {
			return err
		}
	}
	return s.verifyReverts(ctx, inc)
}

// planReverts stores the reverting changes of the incident inc, the
// repair's change first when it landed, since the hub builds a revert on
// the head of the branch, on which the repair sits, and writes the unread
// revert entry to the thread of the item whose landing failed, in one
// transaction, once.
func (s *Service) planReverts(ctx context.Context, inc Incident) error {
	rec, err := s.cfg.Changes.Get(ctx, inc.Item)
	if err != nil {
		return fmt.Errorf("item %d: the change: %w", inc.Item, err)
	}
	var reverts []Revert
	if inc.RepairItem != 0 {
		repaired, err := s.repairLanded(ctx, inc.RepairItem)
		if err != nil {
			return err
		}
		if repaired != 0 {
			reverts = append(reverts, Revert{Of: repaired})
		}
	}
	reverts = append(reverts, Revert{Of: rec.Change})
	text := fmt.Sprintf("repair did not help (%s); reverting change %d", inc.Reason, reverts[0].Of)
	if len(reverts) == 2 {
		text += fmt.Sprintf(" and change %d", reverts[1].Of)
	}
	raw, err := json.Marshal(reverts)
	if err != nil {
		return err
	}
	failed, err := s.cfg.Items.Get(ctx, inc.Item)
	if err != nil {
		return err
	}
	return s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE health_incidents SET reverts = ? WHERE id = ? AND reverts = '[]'`, string(raw), inc.ID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		_, err = s.cfg.Inbox.AppendTx(tx, failed.Thread, inbox.Entry{Kind: entryRevert, Text: text, Unread: true})
		return err
	})
}

// repairLanded is the number of the change of the repair item r when it
// landed, 0 for a repair item with no change or one that did not land.
func (s *Service) repairLanded(ctx context.Context, r int64) (int64, error) {
	rec, err := s.cfg.Changes.Get(ctx, r)
	if errors.Is(err, change.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("the repair item %d: the change: %w", r, err)
	}
	ch, err := s.cfg.Hub.Change(ctx, rec.Workspace, rec.Change)
	if err != nil {
		return 0, fmt.Errorf("the repair item %d: %w", r, err)
	}
	if ch.State != "landed" || ch.Landed == nil {
		return 0, nil
	}
	return rec.Change, nil
}

// revertOne asks what the reverting change i of the incident inc still
// lacks: its revert, its checks and its land, storing each. stop is
// whether the step ends there: at an approval the person has not
// answered, or with the incident in main_red.
func (s *Service) revertOne(ctx context.Context, inc *Incident, i int) (stop bool, err error) {
	rv := &inc.Reverts[i]
	slug := inc.Workspace
	if rv.Change == 0 {
		ch, err := s.cfg.Hub.Revert(ctx, slug, rv.Of)
		var he *hub.Error
		switch {
		case errors.As(err, &he) && he.Named("already_reverted"):
			// A stop between the hub's answer and the store asks again; the
			// change the hub names is the one it opened then.
			n, perr := revertedBy(he.Details)
			if perr != nil {
				return false, fmt.Errorf("the revert of the change %d: %w", rv.Of, perr)
			}
			if ch, err = s.cfg.Hub.Change(ctx, slug, n); err != nil {
				return false, err
			}
		case errors.As(err, &he):
			return true, s.toMainRed(ctx, *inc, i, fmt.Sprintf("revert of change %d refused: %s", rv.Of, refusalOf(he)))
		case err != nil:
			return false, err
		}
		rv.Change, rv.Version = ch.Number, ch.Version
		if err := s.storeReverts(ctx, *inc); err != nil {
			return false, err
		}
	}
	if !rv.Checked {
		summary := "revert after failed health command on " + inc.Commit
		for _, name := range []string{gate.CheckName, review.CheckName, land.ReleaseCheck} {
			if err := s.cfg.Hub.ReportCheck(ctx, slug, rv.Change, name, hub.CheckPassed, rv.Version, summary); err != nil {
				return false, err
			}
		}
		rv.Checked = true
		if err := s.storeReverts(ctx, *inc); err != nil {
			return false, err
		}
	}
	switch {
	case rv.Approval == 0 && rv.Answer == "":
	case rv.Answer == "":
		return true, nil
	case rv.Answer != land.OptionApprove:
		return true, s.toMainRed(ctx, *inc, i, fmt.Sprintf("land of change %d: approval answered %s", rv.Change, rv.Answer))
	}
	// A stop between the hub's land and the store left the change landed.
	ch, err := s.cfg.Hub.Change(ctx, slug, rv.Change)
	if err != nil {
		return false, err
	}
	if ch.State == "landed" && ch.Landed != nil && ch.Landed.SHA != "" {
		rv.LandedSHA = ch.Landed.SHA
		return false, s.storeReverts(ctx, *inc)
	}
	out, err := s.cfg.Land.LandChange(ctx, land.Request{Workspace: slug, Change: rv.Change, Version: rv.Version})
	if err != nil {
		return false, fmt.Errorf("landing the reverting change %d: %w", rv.Change, err)
	}
	switch out.Kind {
	case land.KindLanded:
		rv.LandedSHA = out.LandedSHA
		return false, s.storeReverts(ctx, *inc)
	case land.KindPendingApproval:
		d, err := s.cfg.Land.OpenApproval(ctx, land.ApprovalRequest{
			Item: inc.Item, Workspace: slug, Change: rv.Change, Version: rv.Version, Requirements: out.Requirements, Owner: OwnerRevert,
		})
		if err != nil {
			return false, err
		}
		if err := s.cfg.Inbox.SetUrgent(ctx, d.ID, true); err != nil {
			return false, err
		}
		if d.ID != rv.Approval {
			rv.Approval, rv.Answer = d.ID, ""
		}
		return true, s.storeReverts(ctx, *inc)
	}
	refusal := fmt.Sprintf("land of change %d answered %s", rv.Change, out.Kind)
	if out.Reason != "" {
		refusal += ": " + out.Reason
	}
	return true, s.toMainRed(ctx, *inc, i, refusal)
}

// verifyReverts runs the health command, once, on the commit the last
// reverting change of the incident inc landed as, and records the run. A
// pass makes the workspace green again; a failure takes the incident to
// main_red.
func (s *Service) verifyReverts(ctx context.Context, inc Incident) error {
	commit := inc.Reverts[len(inc.Reverts)-1].LandedSHA
	i := slices.IndexFunc(inc.Runs, func(r Run) bool { return r.Commit == commit })
	if i >= 0 {
		if inc.Runs[i].Result != resultPassed {
			return s.openMainRed(ctx, inc)
		}
		return s.reverted(ctx, inc, commit)
	}
	res, err := s.cfg.Workspaces.RunHealth(ctx, inc.Workspace, commit, TailLines)
	if err != nil {
		return fmt.Errorf("incident %d: the health command on %s: %w", inc.ID, commit, err)
	}
	run := runOf(commit, res)
	inc.Runs = append(inc.Runs, run)
	runs, err := json.Marshal(inc.Runs)
	if err != nil {
		return err
	}
	phase := inc.Phase
	if run.Result != resultPassed {
		phase = PhaseMainRed
	}
	if _, err := s.cfg.Store.DB().ExecContext(ctx, `UPDATE health_incidents SET runs = ?, phase = ? WHERE id = ?`, string(runs), phase, inc.ID); err != nil {
		return fmt.Errorf("incident %d: storing the run on %s: %w", inc.ID, commit, err)
	}
	if run.Result != resultPassed {
		inc.Phase = PhaseMainRed
		return s.openMainRed(ctx, inc)
	}
	return s.reverted(ctx, inc, commit)
}

// reverted closes the incident inc, whose reverting changes all landed,
// the last as commit, on which the health command passed: the entries
// health and workspace_green are written, the workspace is green, the
// repair mark is removed, a repair item that landed is moved to
// awaiting_approval and abandoned, the item whose landing failed is given
// its plan decision again, or told that its package was imported, and
// the incident is closed, each done again only where it is not done yet.
// The entries come first, with the record that the branch is healthy
// again: from there on no step turns the workspace red for the incident.
func (s *Service) reverted(ctx context.Context, inc Incident, commit string) error {
	failed, err := s.cfg.Items.Get(ctx, inc.Item)
	if err != nil {
		return err
	}
	if err := s.greenEntries(ctx, inc, failed.Thread, commit); err != nil {
		return err
	}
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
	}
	if inc.RepairItem != 0 {
		if err := s.dropRepair(ctx, inc.RepairItem); err != nil {
			return err
		}
	}
	if failed.State == item.StateVerifying {
		if err := s.reopen(ctx, inc, failed); err != nil {
			return err
		}
	}
	_, err = s.cfg.Store.DB().ExecContext(ctx, `UPDATE health_incidents SET phase = ?, closed_at = ? WHERE id = ?`, PhaseClosed, s.now(), inc.ID)
	return err
}

// greenEntries writes the entries health, for commit, and workspace_green
// to the thread, once, with the pass on commit and the record that the
// incident's branch is healthy again (doneGreen) in the same transaction.
// The pass is recorded whenever it is not yet, for a resume called again
// on a head that moved.
func (s *Service) greenEntries(ctx context.Context, inc Incident, thread int64, commit string) error {
	done, err := s.repairDone(ctx, inc.ID)
	if err != nil {
		return err
	}
	if slices.Contains(done, doneGreen) {
		return s.passed(ctx, nil, inc.Workspace, commit, 0)
	}
	return s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
		if err := s.passed(ctx, tx, inc.Workspace, commit, 0); err != nil {
			return err
		}
		if _, err := s.cfg.Inbox.AppendTx(tx, thread, inbox.Entry{Kind: entryHealth, Text: "health command passed on " + commit}); err != nil {
			return err
		}
		text := fmt.Sprintf("workspace %s is green again", inc.Workspace)
		if _, err := s.cfg.Inbox.AppendTx(tx, thread, inbox.Entry{Kind: entryWorkspaceGreen, Text: text}); err != nil {
			return err
		}
		return s.markDone(ctx, tx, inc.ID, doneGreen)
	})
}

// dropRepair abandons the repair item r of a reverted incident, through
// awaiting_approval for one that is verifying, which is neither published
// nor planned again: verifying leads nowhere else.
func (s *Service) dropRepair(ctx context.Context, r int64) error {
	rep, err := s.cfg.Items.Get(ctx, r)
	if err != nil {
		return err
	}
	if rep.State == item.StateVerifying {
		if rep, err = s.cfg.Items.Transition(ctx, r, item.StateAwaitingApproval, reopenReason); err != nil {
			return err
		}
	}
	if rep.State == item.StateAbandoned {
		return nil
	}
	_, err = s.cfg.Items.Abandon(ctx, r, reopenReason)
	return err
}

// reopen has the plan of the reverted item it opened again, with the
// output of the health command that failed on its landed commit and that
// commit. An item whose package was imported has no plan: it is moved to
// awaiting_approval with an unread entry that says what the person can do,
// written first, so that a stop in between writes it once.
func (s *Service) reopen(ctx context.Context, inc Incident, it item.Item) error {
	done, err := s.repairDone(ctx, inc.ID)
	if err != nil {
		return err
	}
	if !slices.Contains(done, doneImported) {
		extra := []plan.Evidence{
			{Label: "health command output", Text: strings.Join(inc.Output, "\n")},
			{Label: "failed on", Text: inc.Commit},
		}
		err := s.cfg.Plans.Reopen(ctx, it.Number, reopenReason, extra)
		if !errors.Is(err, plan.ErrNotFound) {
			return err
		}
		err = s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
			text := fmt.Sprintf("item %d was reverted; its package was imported and has no plan to approve again: "+
				"abandon it and import a corrected package", it.Number)
			if _, err := s.cfg.Inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: entryRevert, Text: text, Unread: true}); err != nil {
				return err
			}
			return s.markDone(ctx, tx, inc.ID, doneImported)
		})
		if err != nil {
			return err
		}
	}
	_, err = s.cfg.Items.Transition(ctx, it.Number, item.StateAwaitingApproval, reopenReason)
	return err
}

// settle closes the incident inc, whose repair or reverts healed the
// branch and whose item and repair item have both left verifying, for a
// stop between their moves and the incident's close, after which neither
// the item's step nor its repair item's is called again: any other step
// of the workspace closes it. It reports whether it closed it.
func (s *Service) settle(ctx context.Context, inc Incident) (bool, error) {
	if inc.Phase != PhaseReverting && inc.Phase != PhaseRepairing {
		return false, nil
	}
	if healthy, err := s.healthy(ctx, inc.ID); err != nil || !healthy {
		return false, err
	}
	for _, n := range []int64{inc.Item, inc.RepairItem} {
		if n == 0 {
			continue
		}
		it, err := s.cfg.Items.Get(ctx, n)
		if err != nil || it.State == item.StateVerifying {
			return false, err
		}
	}
	_, err := s.cfg.Store.DB().ExecContext(ctx, `UPDATE health_incidents SET phase = ?, closed_at = ? WHERE id = ?`, PhaseClosed, s.now(), inc.ID)
	return err == nil, err
}

// toMainRed records the refusal of the reverting change i of the incident
// inc and moves the incident to main_red, in one write, and opens its
// decision.
func (s *Service) toMainRed(ctx context.Context, inc Incident, i int, refusal string) error {
	inc.Reverts[i].Refusal = refusal
	raw, err := json.Marshal(inc.Reverts)
	if err != nil {
		return err
	}
	if _, err := s.cfg.Store.DB().ExecContext(ctx, `UPDATE health_incidents SET reverts = ?, phase = ? WHERE id = ?`,
		string(raw), PhaseMainRed, inc.ID); err != nil {
		return fmt.Errorf("incident %d: storing the refusal: %w", inc.ID, err)
	}
	inc.Phase = PhaseMainRed
	return s.openMainRed(ctx, inc)
}

// storeReverts stores the reverting changes of the incident inc.
func (s *Service) storeReverts(ctx context.Context, inc Incident) error {
	raw, err := json.Marshal(inc.Reverts)
	if err != nil {
		return err
	}
	if _, err := s.cfg.Store.DB().ExecContext(ctx, `UPDATE health_incidents SET reverts = ? WHERE id = ?`, string(raw), inc.ID); err != nil {
		return fmt.Errorf("incident %d: storing its reverting changes: %w", inc.ID, err)
	}
	return nil
}

// revertedBy is the number of the reverting change the details of a 409
// already_reverted name, as a number or as a change object.
func revertedBy(details json.RawMessage) (int64, error) {
	var d struct {
		RevertedBy json.RawMessage `json:"reverted_by"`
	}
	if err := json.Unmarshal(details, &d); err != nil {
		return 0, fmt.Errorf("the hub's details %s: %w", details, err)
	}
	var n int64
	if err := json.Unmarshal(d.RevertedBy, &n); err == nil && n > 0 {
		return n, nil
	}
	var obj struct {
		Number int64 `json:"number"`
	}
	if err := json.Unmarshal(d.RevertedBy, &obj); err == nil && obj.Number > 0 {
		return obj.Number, nil
	}
	return 0, fmt.Errorf("the hub's details %s name no reverting change", details)
}

// refusalOf is "<status> <name>: <message>" for an error the hub answered.
func refusalOf(he *hub.Error) string {
	if he.Message == "" {
		return he.Error()
	}
	return he.Error() + ": " + he.Message
}
