package health

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/review"
	"github.com/agent-fox-dev/nightshift/internal/runes"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// GuardName is the name the start guard of the repair items is
// registered under.
const GuardName = "repair"

// The kinds of the entries the repair writes to the thread of the item
// whose landing failed.
const (
	entryRepair         = "repair"
	entryWorkspaceGreen = "workspace_green"
)

// The names of what the repair of an incident was asked, in the order it
// is asked, each recorded with the incident once it was done, so that a
// step called again asks only for what is missing.
const (
	donePackage = "package"
	doneClass   = "class"
	doneMark    = "mark"
	doneReady   = "ready"
	doneRework  = "rework"
	doneEntry   = "entry"
	// doneEnded is that the repair ended, with the reason stored, before
	// its decision is closed and its item abandoned.
	doneEnded = "ended"
	// doneGreen is that the entries of a repair that healed the branch
	// were written.
	doneGreen = "green"
)

// endReason is the reason the decision of a repair that ended is closed
// and its item abandoned with.
const endReason = "repair ended; the landing is reverted"

// repair carries the incident inc of the item it, whose landing failed,
// on in the phase repairing. The incident gets one repair item, a linked
// defect of the item, whose number is stored before anything is asked of
// it; then the repair item gets the item's package, the repair class, the
// repair mark, the state ready and one finding with the health command's
// output, and the item's thread the repair entry, each asked once and
// recorded. From there the repair item is implemented, gated, reviewed
// and landed as any item, and the item's step changes nothing, until the
// repair item is abandoned or waits on a decision other than an approval:
// then the repair ends, and the incident goes on to the revert at the
// step's next call.
func (s *Service) repair(ctx context.Context, inc Incident, it item.Item) error {
	if inc.Phase != PhaseRepairing {
		return s.after(ctx, inc)
	}
	done, err := s.repairDone(ctx, inc.ID)
	if err != nil {
		return err
	}
	rec, err := s.cfg.Changes.Get(ctx, it.Number)
	if err != nil {
		return fmt.Errorf("item %d: the change: %w", it.Number, err)
	}
	r := inc.RepairItem
	if r == 0 {
		if r, err = s.createRepair(ctx, inc, it, rec); err != nil {
			return err
		}
	}
	rep, err := s.cfg.Items.Get(ctx, r)
	if err != nil {
		return err
	}
	if rep.State != item.StateAbandoned && !slices.Contains(done, doneEnded) {
		if err := s.startRepair(ctx, inc, it, rec, r, done); err != nil {
			return err
		}
	}
	return s.endRepair(ctx, inc, r, done)
}

// createRepair creates the repair item of the incident inc of the item it,
// whose change is rec, and stores its number with the incident. A linked
// item of the incident's text that a stop left without its record is
// taken instead of a second one.
func (s *Service) createRepair(ctx context.Context, inc Incident, it item.Item, rec change.Record) (int64, error) {
	text := repairText(rec.ChangeRef, inc.Commit, inc.Output)
	parent, err := s.cfg.Items.Get(ctx, it.Number)
	if err != nil {
		return 0, err
	}
	var r int64
	for _, n := range parent.Children {
		child, err := s.cfg.Items.Get(ctx, n)
		if err != nil {
			return 0, err
		}
		if child.Kind == item.KindDefect && child.Source.Type == item.SourceItem && child.Source.Text == text {
			r = n
			break
		}
	}
	if r == 0 {
		child, err := s.cfg.Items.CreateLinked(ctx, it.Number, item.KindDefect, text)
		if err != nil {
			return 0, fmt.Errorf("item %d: creating its repair item: %w", it.Number, err)
		}
		r = child.Number
	}
	if _, err := s.cfg.Store.DB().ExecContext(ctx, `UPDATE health_incidents SET repair_item = ? WHERE id = ? AND repair_item = 0`, r, inc.ID); err != nil {
		return 0, fmt.Errorf("item %d: storing its repair item %d: %w", it.Number, r, err)
	}
	return r, nil
}

// startRepair asks, of what the repair item r of the incident inc of the
// item it was not asked yet, in order: the package of the item, the
// repair class, the repair mark, the move to ready and the finding, and
// then writes the repair entry. The item is ready before it gets its
// finding, because a new item takes none (ADR 10); the start guard holds
// its sessions until it has it.
func (s *Service) startRepair(ctx context.Context, inc Incident, it item.Item, rec change.Record, r int64, done []string) error {
	finding := impl.Finding{
		ID:     fmt.Sprintf("health-%d", inc.ID),
		Source: impl.SourceHealth,
		Text:   fmt.Sprintf("health command failed on %s after change %s landed", inc.Commit, rec.ChangeRef),
		Output: strings.Join(inc.Output, "\n"),
	}
	steps := []struct {
		name string
		do   func() error
	}{
		{donePackage, func() error { return s.cfg.Impl.UsePackageOf(ctx, r, it.Number) }},
		{doneClass, func() error { return s.cfg.Impl.SetClass(ctx, r, sched.ClassRepair) }},
		{doneMark, func() error { return s.cfg.Land.SetRepair(ctx, r, true) }},
		{doneReady, func() error { return s.ready(ctx, r) }},
		{doneRework, func() error { return s.cfg.Impl.Rework(ctx, r, []impl.Finding{finding}) }},
	}
	for _, st := range steps {
		if slices.Contains(done, st.name) {
			continue
		}
		if err := st.do(); err != nil {
			return fmt.Errorf("item %d: its repair item %d: %w", it.Number, r, err)
		}
		if err := s.markDone(ctx, nil, inc.ID, st.name); err != nil {
			return err
		}
	}
	if slices.Contains(done, doneEntry) {
		return nil
	}
	return s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
		text := fmt.Sprintf("workspace %s is red; repair started for change %d", inc.Workspace, rec.Change)
		if _, err := s.cfg.Inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: entryRepair, Text: text, Unread: true}); err != nil {
			return err
		}
		return s.markDone(ctx, tx, inc.ID, doneEntry)
	})
}

// ready moves the repair item r from new to ready; one that has left new
// already was moved.
func (s *Service) ready(ctx context.Context, r int64) error {
	_, err := s.cfg.Items.Transition(ctx, r, item.StateReady, "repair started")
	if errors.Is(err, item.ErrTransition) {
		if rep, gerr := s.cfg.Items.Get(ctx, r); gerr == nil && rep.State != item.StateNew {
			return nil
		}
	}
	return err
}

// endRepair ends the repair item r of the incident inc when it is
// abandoned or waits on a decision other than an approval: the reason is
// stored first, then the repair item's decisions are closed and the item
// abandoned, and the incident goes on to the revert. A repair item that
// goes on is left alone.
func (s *Service) endRepair(ctx context.Context, inc Incident, r int64, done []string) error {
	rep, err := s.cfg.Items.Get(ctx, r)
	if err != nil {
		return err
	}
	open, err := s.cfg.Inbox.OpenDecisions(ctx, r)
	if err != nil {
		return err
	}
	if !slices.Contains(done, doneEnded) {
		reason := ""
		if rep.State == item.StateAbandoned {
			reason = "repair abandoned"
		}
		for _, d := range open {
			if reason == "" && d.Kind != land.KindApproval {
				reason = endedBy(d.Kind)
			}
		}
		if reason == "" {
			return nil
		}
		err := s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE health_incidents SET reason = ? WHERE id = ?`, reason, inc.ID); err != nil {
				return err
			}
			return s.markDone(ctx, tx, inc.ID, doneEnded)
		})
		if err != nil {
			return fmt.Errorf("incident %d: storing the end of its repair: %w", inc.ID, err)
		}
	}
	for _, d := range open {
		if d.Kind == land.KindApproval {
			continue
		}
		if _, err := s.cfg.Inbox.Close(ctx, d.ID, endReason); err != nil && !errors.Is(err, inbox.ErrNotOpen) {
			return err
		}
	}
	if rep.State != item.StateAbandoned {
		if _, err := s.cfg.Items.Abandon(ctx, r, endReason); err != nil {
			return fmt.Errorf("abandoning the repair item %d: %w", r, err)
		}
	}
	_, err = s.cfg.Store.DB().ExecContext(ctx, `UPDATE health_incidents SET phase = ? WHERE id = ? AND phase = ?`,
		PhaseReverting, inc.ID, PhaseRepairing)
	return err
}

// endedBy is the reason a repair ends for when its item waits on a
// decision of kind.
func endedBy(kind string) string {
	switch kind {
	case sched.KindSessionFailed:
		return "session failed twice"
	case review.KindDisagreement:
		return "review disagreement"
	}
	return "repair stopped: " + kind
}

// verifyRepair is the step of the repair item it of the incident inc in
// verifying: it runs the health command on the commit the repair item's
// change landed as, once, and records the run with the incident. A pass
// makes the workspace green, removes the repair mark, writes the entries
// health and workspace_green to the thread of the item whose landing
// failed, moves both items to publishing and closes the incident, each
// step of it done again only where it is not done yet. A failure stores
// its output and the reason with the incident, which goes on to the
// revert at the step's next call.
func (s *Service) verifyRepair(ctx context.Context, inc Incident, it item.Item) error {
	if inc.Phase != PhaseRepairing {
		return s.after(ctx, inc)
	}
	commit, err := s.landedCommit(ctx, it.Number)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(inc.Runs, func(r Run) bool { return r.Commit == commit })
	if i < 0 {
		res, err := s.cfg.Workspaces.RunHealth(ctx, inc.Workspace, commit, TailLines)
		if err != nil {
			return fmt.Errorf("item %d: the health command on %s: %w", it.Number, commit, err)
		}
		run := runOf(commit, res)
		runs, err := json.Marshal(append(slices.Clone(inc.Runs), run))
		if err != nil {
			return err
		}
		phase, reason := inc.Phase, inc.Reason
		if run.Result != resultPassed {
			phase, reason = PhaseReverting, "health command "+run.Result
		}
		if _, err := s.cfg.Store.DB().ExecContext(ctx, `UPDATE health_incidents SET runs = ?, phase = ?, reason = ? WHERE id = ?`,
			string(runs), phase, reason, inc.ID); err != nil {
			return fmt.Errorf("incident %d: storing the run on %s: %w", inc.ID, commit, err)
		}
		if run.Result != resultPassed {
			return nil
		}
	} else if inc.Runs[i].Result != resultPassed {
		return nil
	}
	return s.healed(ctx, inc, commit)
}

// after carries the incident inc on once its repair is over, from the
// step of its item or of its repair item: in reverting the revert goes on,
// and in main_red the decision is opened unless it is.
func (s *Service) after(ctx context.Context, inc Incident) error {
	switch inc.Phase {
	case PhaseReverting:
		return s.revert(ctx, inc)
	case PhaseMainRed:
		return s.openMainRed(ctx, inc)
	}
	return nil
}

// healed closes the incident inc, whose repair item landed as commit, on
// which the health command passed. The entries health and
// workspace_green come first, with the pass and the record that the
// branch is healthy again (doneGreen) in one transaction, so that from
// there on no step turns the workspace red for the incident, and any step
// of the workspace finishes it after a stop (ADR 10).
func (s *Service) healed(ctx context.Context, inc Incident, commit string) error {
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
	if err := s.cfg.Land.SetRepair(ctx, inc.RepairItem, false); err != nil {
		return err
	}
	for _, n := range []int64{failed.Number, inc.RepairItem} {
		cur, err := s.cfg.Items.Get(ctx, n)
		if err != nil {
			return err
		}
		if cur.State != item.StateVerifying {
			continue
		}
		if _, err := s.cfg.Items.Transition(ctx, n, item.StatePublishing, ""); err != nil {
			return err
		}
	}
	_, err = s.cfg.Store.DB().ExecContext(ctx, `UPDATE health_incidents SET phase = ?, closed_at = ? WHERE id = ?`, PhaseClosed, s.now(), inc.ID)
	return err
}

// RepairGuard is the start guard of the repair items: it holds a session
// of the repair item of an open incident until the item has its finding,
// since a repair item is ready before it is given one (ADR 10). Any other
// item is allowed.
func (s *Service) RepairGuard(ctx context.Context, it item.Item) (allowed bool, reason string, err error) {
	var raw string
	err = s.cfg.Store.DB().QueryRowContext(ctx, `SELECT repair_done FROM health_incidents WHERE repair_item = ? AND phase <> ?`,
		it.Number, PhaseClosed).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return true, "", nil
	}
	if err != nil {
		return false, "", err
	}
	var done []string
	if err := json.Unmarshal([]byte(raw), &done); err != nil {
		return false, "", fmt.Errorf("item %d: what its repair was asked: %w", it.Number, err)
	}
	if slices.Contains(done, doneRework) {
		return true, "", nil
	}
	return false, "the finding of its repair", nil
}

// repairDone is what the repair of the incident id was asked and did.
func (s *Service) repairDone(ctx context.Context, id int64) ([]string, error) {
	var raw string
	if err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT repair_done FROM health_incidents WHERE id = ?`, id).Scan(&raw); err != nil {
		return nil, fmt.Errorf("incident %d: what its repair did: %w", id, err)
	}
	var done []string
	if err := json.Unmarshal([]byte(raw), &done); err != nil {
		return nil, fmt.Errorf("incident %d: what its repair did: %w", id, err)
	}
	return done, nil
}

// markDone records name as done for the repair of the incident id, in tx,
// or on its own when tx is nil.
func (s *Service) markDone(ctx context.Context, tx *event.Tx, id int64, name string) error {
	const query = `UPDATE health_incidents SET repair_done = json_insert(repair_done, '$[#]', ?)
		WHERE id = ? AND NOT EXISTS (SELECT 1 FROM json_each(repair_done) WHERE value = ?)`
	var err error
	if tx == nil {
		_, err = s.cfg.Store.DB().ExecContext(ctx, query, name, id, name)
	} else {
		_, err = tx.ExecContext(ctx, query, name, id, name)
	}
	if err != nil {
		return fmt.Errorf("incident %d: recording %s of its repair: %w", id, name, err)
	}
	return nil
}

// repairText is the text of the repair item of the change ref whose
// landed commit failed the health command with output, cut to what an
// item takes by leaving out the oldest lines of the output.
func repairText(ref, commit string, output []string) string {
	head := fmt.Sprintf("Repair main after change %s: the health command failed on %s", ref, commit)
	for {
		text := head
		if len(output) > 0 {
			text += "\n\n" + strings.Join(output, "\n")
		}
		if utf8.RuneCountInString(text) <= item.MaxText {
			return text
		}
		if len(output) <= 1 {
			return runes.Cut(text, item.MaxText)
		}
		output = output[1:]
	}
}

// RepairsOf is the repair items of the incidents of the item n, in the
// order they were started: the tokens their sessions spent are the item's
// too.
func (s *Service) RepairsOf(ctx context.Context, n int64) ([]int64, error) {
	rows, err := s.cfg.Store.DB().QueryContext(ctx, `SELECT repair_item FROM health_incidents WHERE item = ? AND repair_item <> 0 ORDER BY id`, n)
	if err != nil {
		return nil, fmt.Errorf("item %d: its repair items: %w", n, err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var r int64
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// healthy reports whether the incident id records its branch healthy
// again: the entries health and workspace_green are written, and the
// workspace is green or about to be.
func (s *Service) healthy(ctx context.Context, id int64) (bool, error) {
	done, err := s.repairDone(ctx, id)
	return slices.Contains(done, doneGreen), err
}

// finish carries the incident inc, which records its branch healthy
// again, on to its close, from where a stop or an error left it: through
// what a repair that healed the branch does after its pass, or what the
// reverts that healed it do. An incident in main_red is left to the
// answer resume, whose handler is called again.
func (s *Service) finish(ctx context.Context, inc Incident) error {
	switch inc.Phase {
	case PhaseRepairing:
		for i := len(inc.Runs) - 1; i >= 0; i-- {
			if r := inc.Runs[i]; r.Result == resultPassed && !r.Answered {
				return s.healed(ctx, inc, r.Commit)
			}
		}
		return fmt.Errorf("incident %d: no pass of the health command on the repair's commit", inc.ID)
	case PhaseReverting:
		if len(inc.Reverts) == 0 {
			return fmt.Errorf("incident %d: no reverting change", inc.ID)
		}
		return s.reverted(ctx, inc, inc.Reverts[len(inc.Reverts)-1].LandedSHA)
	}
	return nil
}
