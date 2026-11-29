package rule

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/policy"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// approvedSummary is the summary of the checks reported for an approved
// rule: the person's approval stands for the gate, the review and the
// release, which a rule has none of.
const approvedSummary = "rule approved by the owner"

// The states of a change on the hub that end it.
const (
	changeLanded    = "landed"
	changeAbandoned = "abandoned"
)

// HandleAnswer is the inbox's handler of every answer to a rule decision.
// It records the answer on the rule the decision was opened for while the
// rule is proposed with that decision, asking nothing of the hub: approve
// makes it approved and revise has it written again with the comment.
// Discard is left to the next pass, which abandons the rule's change and
// discards the rule, reading the answer from the decision itself, as it
// does for a rule another call handles. A rule past that point is left as
// it is, so that a second call does nothing.
func (s *Service) HandleAnswer(ctx context.Context, d inbox.Decision) error {
	defer s.Wake()
	if d.Answer != nil && d.Answer.Option == OptionDiscard {
		return nil
	}
	rules, err := s.list(ctx, `rule_decision = ?`, d.ID)
	if err != nil || len(rules) == 0 {
		return err
	}
	id := rules[0].Decision
	if !s.claim(id) {
		return nil
	}
	defer s.release(id)
	r, err := s.get(ctx, id)
	if err != nil {
		return err
	}
	_, err = s.carry(ctx, r, d)
	return err
}

// decided carries out the answer to the rule decision of the proposed
// rule r, where it has one, and reports whether the rule moved on. A
// decision closed unanswered discards the rule, as discard does: the
// person can record the answer anew.
func (s *Service) decided(ctx context.Context, r Rule) (bool, error) {
	d, err := s.c.Inbox.Decision(ctx, r.RuleDecision)
	if err != nil {
		return false, fmt.Errorf("its rule decision %d: %w", r.RuleDecision, err)
	}
	if d.State == inbox.StateOpen {
		return false, nil
	}
	return s.carry(ctx, r, d)
}

// carry carries out on the rule r the answer of its rule decision d, or
// its close, and reports whether the rule moved on.
func (s *Service) carry(ctx context.Context, r Rule, d inbox.Decision) (bool, error) {
	if r.State != StateProposed || r.RuleDecision != d.ID {
		return false, nil
	}
	option := OptionDiscard
	if d.State == inbox.StateAnswered && d.Answer != nil {
		option = d.Answer.Option
	}
	switch option {
	case OptionApprove:
		return s.move(ctx, r, `state = 'approved'`)
	case OptionRevise:
		return s.move(ctx, r, `state = 'writing', revision = ?, checking = 0, failures = '[]'`, d.Answer.Comment)
	case OptionDiscard:
		if err := s.abandon(ctx, r, "the person discarded the rule"); err != nil {
			return false, err
		}
		text := fmt.Sprintf("rule for decision %d discarded", r.Decision)
		return true, s.finish(ctx, r, StateProposed, StateDiscarded, inbox.Entry{Kind: "rule_discarded", Text: text})
	}
	return false, nil
}

// move sets the columns set of the rule r, with args, while it is
// proposed with the rule decision it was read with, and reports whether
// it did.
func (s *Service) move(ctx context.Context, r Rule, set string, args ...any) (bool, error) {
	args = append(args, r.Decision, r.RuleDecision)
	res, err := s.db.ExecContext(ctx, `UPDATE rules SET `+set+` WHERE decision = ? AND state = 'proposed' AND rule_decision = ?`, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// land lands the approved rule r, while its workspace is green and not
// paused, the hub is available to the worker token and the sync from
// origin lets a landing go on: the three checks are reported passed on
// the change's current version, once for a version, and the hub is asked
// to land that version. A change the hub reports landed is taken as
// landed, one it reports abandoned fails the rule, and so does a land
// that does not end landed. Until then the rule stays approved and the
// next pass asks again.
func (s *Service) land(ctx context.Context, r Rule) error {
	if r.refusal != "" {
		return s.refuse(ctx, r)
	}
	ws, err := s.c.Workspaces.Get(ctx, r.Workspace)
	if err != nil {
		return err
	}
	if ws.State != workspace.Green || s.c.Paused(r.Workspace) || !s.c.Hub.Available(hub.Worker) {
		return nil
	}
	// A sync that does not let a landing go on is publish's to count, hold
	// and tell the person of; the rule waits for one that does.
	if err := s.c.Sync(ctx, r.Workspace); err != nil {
		return nil
	}
	ch, err := s.c.Hub.Change(ctx, r.Workspace, r.Change)
	if err != nil {
		return err
	}
	switch ch.State {
	case changeLanded:
		sha := ch.HeadSHA
		if ch.Landed != nil && ch.Landed.SHA != "" {
			sha = ch.Landed.SHA
		}
		return s.landed(ctx, r, sha)
	case changeAbandoned:
		return s.refused(ctx, r, fmt.Sprintf("rule for decision %d not landed: change abandoned", r.Decision))
	}
	if r.reported != ch.Version {
		for _, name := range policy.Checks {
			if err := s.c.Hub.ReportCheck(ctx, r.Workspace, r.Change, name, hub.CheckPassed, ch.Version, approvedSummary); err != nil {
				return err
			}
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE rules SET reported_version = ? WHERE decision = ?`, ch.Version, r.Decision); err != nil {
			return err
		}
	}
	out, err := s.c.Land(ctx, land.Request{Workspace: r.Workspace, Change: r.Change, Version: ch.Version})
	if err != nil {
		return err
	}
	if out.Kind == land.KindLanded {
		return s.landed(ctx, r, out.LandedSHA)
	}
	text := fmt.Sprintf("rule for decision %d not landed: %s", r.Decision, out.Kind)
	if out.Reason != "" {
		text += ": " + out.Reason
	}
	return s.refused(ctx, r, text)
}

// refused stores text, the entry of a land of the approved rule r the
// hub refused, before its change is abandoned, so that a stop in between
// asks for no second land, and fails the rule.
func (s *Service) refused(ctx context.Context, r Rule, text string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE rules SET refusal = ? WHERE decision = ? AND state = ?`,
		text, r.Decision, StateApproved); err != nil {
		return err
	}
	r.refusal = text
	return s.refuse(ctx, r)
}

// refuse abandons the change of the approved rule r whose land the hub
// refused and fails the rule with the unread entry rule_failed.
func (s *Service) refuse(ctx context.Context, r Rule) error {
	if err := s.abandon(ctx, r, "the rule did not land"); err != nil {
		return err
	}
	return s.finish(ctx, r, StateApproved, StateFailed, inbox.Entry{Kind: "rule_failed", Text: r.refusal, Unread: true})
}

// landed stores the approved rule r as landed as sha, with the entry
// rule_landed, and hands the commit over.
func (s *Service) landed(ctx context.Context, r Rule, sha string) error {
	err := s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		res, err := tx.ExecContext(tx.Context(), `UPDATE rules SET state = ?, landed_sha = ? WHERE decision = ? AND state = ?`,
			StateLanded, sha, r.Decision, StateApproved)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		text := fmt.Sprintf("rule for decision %d landed as %s", r.Decision, sha)
		_, err = s.c.Inbox.AppendTx(tx, r.Thread, inbox.Entry{Kind: "rule_landed", Text: text})
		return err
	})
	if err != nil {
		return err
	}
	r.State, r.LandedSHA = StateLanded, sha
	return s.handOver(ctx, r)
}

// handOver runs the health command on the commit the landed rule r
// landed as and, when it passed, pushes the workspace's default branch to
// origin, once for a rule: the mark is stored before the calls. A rule
// whose health command failed (the workspace is red then, with the
// decision of the health command's own) or whose push did not reach
// origin stays landed, its scope's directory removed and the passes
// leaving it out: its commit reaches origin with the next push of the
// branch.
func (s *Service) handOver(ctx context.Context, r Rule) error {
	if r.HandedOver {
		return nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE rules SET handed_over = 1 WHERE decision = ? AND state = ? AND handed_over = 0`,
		r.Decision, StateLanded)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if err := s.c.Verify(ctx, r.Workspace, r.LandedSHA); err != nil {
		fmt.Fprintf(s.c.Logger, "rule of decision %d: the health command on %s: %v\n", r.Decision, r.LandedSHA, err)
		s.removeScope(ctx, r)
		return nil
	}
	pushed, err := s.c.Push(ctx, r.Workspace)
	if !pushed {
		if err == nil {
			err = errors.New("origin does not have it")
		}
		fmt.Fprintf(s.c.Logger, "rule of decision %d: the push of %s: %v\n", r.Decision, r.Workspace, err)
		s.removeScope(ctx, r)
		return nil
	}
	text := fmt.Sprintf("rule for decision %d is on origin", r.Decision)
	return s.finish(ctx, r, StateLanded, StatePublished, inbox.Entry{Kind: "rule_published", Text: text})
}

// abandon abandons the change of the rule r, where it has one, with
// reason; a change closed already counts as abandoned.
func (s *Service) abandon(ctx context.Context, r Rule, reason string) error {
	if r.Change == 0 {
		return nil
	}
	_, err := s.c.Hub.AbandonChange(ctx, r.Workspace, r.Change, reason)
	var he *hub.Error
	if err != nil && !(errors.As(err, &he) && he.Status == http.StatusConflict && he.Named("change_closed")) {
		return err
	}
	return nil
}

// finish moves the rule r from the state from to the final state to,
// with the entry e on its thread, and removes its scope's directory. A
// rule that is not in from any more is left as it is.
func (s *Service) finish(ctx context.Context, r Rule, from, to string, e inbox.Entry) error {
	err := s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		res, err := tx.ExecContext(tx.Context(), `UPDATE rules SET state = ? WHERE decision = ? AND state = ?`, to, r.Decision, from)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		_, err = s.c.Inbox.AppendTx(tx, r.Thread, e)
		return err
	})
	if err != nil {
		return err
	}
	s.removeScope(ctx, r)
	return nil
}

// removeScope removes the directory of the scope of the rule r, which no
// session of it follows; a failure is written to the logger.
func (s *Service) removeScope(ctx context.Context, r Rule) {
	if err := s.c.Scopes.RemoveScope(ctx, r.key()); err != nil {
		fmt.Fprintf(s.c.Logger, "rule of decision %d: removing its directory: %v\n", r.Decision, err)
	}
}
