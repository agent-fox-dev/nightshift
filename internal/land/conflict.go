package land

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// OptionRetry is the option of a conflict decision that starts the
// implementer on the conflict once more. The decision's kind is
// KindConflict, the kind of the outcome it follows.
const OptionRetry = "retry"

// conflictsToAsk is how many conflicts in a row make the person decide:
// the implementer resolves the first, and a change that keeps colliding
// is a question for the person.
const conflictsToAsk = 2

// registerConflict declares the decision kind conflict and registers the
// handlers of its answers through the implementation's OnAnswer, which
// keeps the answers of a paused item and carries them out at its resume.
func (s *Service) registerConflict() error {
	err := s.cfg.Inbox.RegisterKind(inbox.Kind{Name: KindConflict, Options: []inbox.Option{
		{Key: OptionRetry, Does: "start the implementer on the conflict once more"},
		{Key: OptionAbandon, Does: "end the item without landing"},
	}})
	if err != nil {
		return err
	}
	s.cfg.Impl.OnAnswer(KindConflict, OptionRetry, s.retry)
	s.cfg.Impl.OnAnswer(KindConflict, OptionAbandon, s.abandon)
	return nil
}

// conflicted follows the conflict report of the land of the version v of
// the change rec of it: the report is stored and counted, and the land
// entry written. The first conflict in a row goes to the implementer as
// one binding finding; the second opens the conflict decision, on which
// the item waits in landing.
func (s *Service) conflicted(ctx context.Context, it item.Item, rec change.Record, v int, report hub.ConflictReport) error {
	text, err := json.Marshal(report)
	if err != nil {
		return err
	}
	if err := s.updateItem(ctx, it.Number, `land_sent = 0, conflicts = conflicts + 1, last_conflict = ?, conflict_version = ?`,
		string(text), v); err != nil {
		return err
	}
	if err := s.entry(ctx, it, fmt.Sprintf("land of version %d: conflict in %d files", v, len(report.Files))); err != nil {
		return err
	}
	stored, err := s.Landing(ctx, it.Number)
	if err != nil {
		return err
	}
	if stored.Conflicts < conflictsToAsk {
		return s.rework(ctx, it.Number, v, report)
	}
	return s.askAboutConflict(ctx, it, rec, v, report)
}

// rework starts the implementer of the item n on the conflict report of
// the land of the version v. An item that ended meanwhile has no one to
// send it to.
func (s *Service) rework(ctx context.Context, n int64, v int, report hub.ConflictReport) error {
	// The source is the implementation's own for a conflict: Rework takes
	// no other (ADR 09).
	finding := impl.Finding{ID: fmt.Sprintf("conflict-%d", v), Source: impl.SourceConflict, Text: conflictText(report), Binding: true}
	err := s.cfg.Impl.Rework(ctx, n, []impl.Finding{finding})
	if errors.Is(err, impl.ErrState) {
		if s.cfg.Logger != nil {
			fmt.Fprintf(s.cfg.Logger, "item %d: the conflict of version %d is not sent back: %v\n", n, v, err)
		}
		return nil
	}
	return err
}

// askAboutConflict opens on the thread of it the decision whether to try
// the change rec once more after the conflict report of the land of its
// version v, unless one is open already, and keeps its id, so that the
// step knows when its answer is carried out. One open already is kept,
// for a stop between an open and its keeping.
func (s *Service) askAboutConflict(ctx context.Context, it item.Item, rec change.Record, v int, report hub.ConflictReport) error {
	open, err := s.cfg.Inbox.OpenDecisions(ctx, it.Number)
	if err != nil {
		return err
	}
	for _, d := range open {
		if d.Kind == KindConflict {
			return s.updateItem(ctx, it.Number, `conflict_decision = ?`, d.ID)
		}
	}
	ref := rec.Workspace + "#" + strconv.FormatInt(rec.Change, 10)
	d, err := s.cfg.Inbox.Open(ctx, inbox.OpenRequest{
		Kind:        KindConflict,
		Thread:      it.Thread,
		Question:    fmt.Sprintf("Change %s conflicted with the main branch twice in a row. Try once more?", ref),
		Evidence:    []inbox.Evidence{{Label: fmt.Sprintf("conflict of version %d", v), Text: conflictText(report)}},
		Recommended: OptionRetry,
		Blocks:      fmt.Sprintf("the landing of item %d", it.Number),
	})
	if err != nil {
		return err
	}
	return s.updateItem(ctx, it.Number, `conflict_decision = ?`, d.ID)
}

// conflictAnswering is whether the conflict decision opened last for the
// item n, as stored with rec, is answered and its answer not carried out
// yet: a land asked for meanwhile would count a conflict more and ask the
// person again, the answered decision being no longer open, or land an
// item the person is ending. What the service stores of an answer
// carried out tells it apart: the retried decision for retry; abandon
// ends the item, which the step, called for an item in landing alone,
// finds still landing until then.
func (s *Service) conflictAnswering(ctx context.Context, rec Record) (bool, error) {
	if rec.ConflictDecision == 0 {
		return false, nil
	}
	d, err := s.cfg.Inbox.Decision(ctx, rec.ConflictDecision)
	if errors.Is(err, inbox.ErrNotFound) {
		return false, nil
	}
	if err != nil || d.State != inbox.StateAnswered || d.Answer == nil {
		return false, err
	}
	if d.Answer.Option == OptionRetry {
		return rec.RetriedDecision != d.ID, nil
	}
	return true, nil
}

// retry carries out the answer retry of the conflict decision d: the
// implementer is started on the conflict stored last, and the count of
// conflicts in a row starts again. A decision carried out already is not
// carried out again.
func (s *Service) retry(ctx context.Context, d inbox.Decision) error {
	rec, err := s.Landing(ctx, d.Item)
	if err != nil {
		return err
	}
	if rec.RetriedDecision == d.ID {
		return nil
	}
	if rec.LastConflict == nil {
		return fmt.Errorf("the conflict decision %d: no conflict of item %d is stored", d.ID, d.Item)
	}
	if err := s.rework(ctx, d.Item, rec.ConflictVersion, *rec.LastConflict); err != nil {
		return err
	}
	return s.updateItem(ctx, d.Item, `conflicts = 0, retried_decision = ?`, d.ID)
}

// conflictText is the conflict report as one text: the target head, the
// first commit that did not apply, each conflicted file with its kind,
// and each landed change that touched one.
func conflictText(report hub.ConflictReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "target head: %s\n", report.TargetSHA)
	fmt.Fprintf(&b, "first commit that did not apply: %s\n", report.CommitSHA)
	b.WriteString("files in conflict:\n")
	for _, f := range report.Files {
		fmt.Fprintf(&b, "%s (%s)\n", f.Path, f.Kind)
	}
	if len(report.LandedChanges) > 0 {
		b.WriteString("landed changes that touched them:\n")
		for _, c := range report.LandedChanges {
			fmt.Fprintf(&b, "#%d %s\n", c.Number, c.Title)
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}
