package land

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// KindApproval is the kind of the decision that asks the person to
// approve a version of a change the policy wants an approval for.
const KindApproval = "approval"

// The options of an approval decision.
const (
	OptionApprove = "approve"
	OptionReject  = "reject"
	OptionAbandon = "abandon"
)

// ApprovalRequest is what OpenApproval asks the person about: the version
// Version of the change Change of the workspace Workspace, on the thread
// of the item Item, for the requirements of the policy that want an
// approval. Owner is the name a function was registered under with
// OnApprovalAnswered, which the answer is handed to; empty for the item's
// own landing.
type ApprovalRequest struct {
	Item         int64
	Workspace    string
	Change       int64
	Version      int
	Requirements []hub.Requirement
	Owner        string
}

// Approval is an answer to an approval decision opened for an owner: the
// item, the change and the version it was opened for, the option chosen
// and its comment.
type Approval struct {
	Item      int64
	Workspace string
	Change    int64
	Version   int
	Option    string
	Comment   string
}

// registerApproval declares the kind approval and registers the handlers
// of its answers through the implementation's OnAnswer, which keeps the
// answers of a paused item and carries them out at its resume: the
// service keeps no answers of its own.
func (s *Service) registerApproval() error {
	err := s.cfg.Inbox.RegisterKind(inbox.Kind{Name: KindApproval, Options: []inbox.Option{
		{Key: OptionApprove, Does: "record your approval on the hub and land the change"},
		{Key: OptionReject, Does: "record your rejection and send the change back with your comment", CommentRequired: true},
		{Key: OptionAbandon, Does: "end the item without landing"},
	}})
	if err != nil {
		return err
	}
	s.cfg.Impl.OnAnswer(KindApproval, OptionApprove, s.approve)
	s.cfg.Impl.OnAnswer(KindApproval, OptionReject, s.reject)
	s.cfg.Impl.OnAnswer(KindApproval, OptionAbandon, s.abandon)
	return nil
}

// OnApprovalAnswered registers fn as what an answer to an approval
// decision opened for owner is handed to, once its verdict is recorded;
// a second registration of owner replaces the first.
func (s *Service) OnApprovalAnswered(owner string, fn func(ctx context.Context, a Approval) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owners == nil {
		s.owners = map[string]func(context.Context, Approval) error{}
	}
	s.owners[owner] = fn
}

// owner is the function registered for owner, nil for none.
func (s *Service) owner(owner string) func(context.Context, Approval) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owners[owner]
}

// OpenApproval opens on the thread of the item req.Item the decision that
// asks the person to approve the version req.Version of the change
// req.Change, and returns it: the question names the rules that want an
// approval, the evidence is the change's path on the hub and each such
// rule with the files that selected it, one per line. The rules are the
// requirements that have fewer counted approvals than they require, or
// every requirement given when none says so. A decision of the same
// request that is open is returned instead of a second. An owner that has
// no function registered with OnApprovalAnswered is refused, and nothing
// is opened.
func (s *Service) OpenApproval(ctx context.Context, req ApprovalRequest) (inbox.Decision, error) {
	if req.Owner != "" && s.owner(req.Owner) == nil {
		return inbox.Decision{}, fmt.Errorf("opening an approval for %s: no function is registered for the owner", req.Owner)
	}
	it, err := s.cfg.Items.Get(ctx, req.Item)
	if err != nil {
		return inbox.Decision{}, err
	}
	s.approving.Lock()
	defer s.approving.Unlock()
	ids, err := s.approvalsFor(ctx, req.Item, req.Workspace, req.Change, req.Version, req.Owner)
	if err != nil {
		return inbox.Decision{}, err
	}
	for _, id := range ids {
		d, err := s.cfg.Inbox.Decision(ctx, id)
		if err != nil && !errors.Is(err, inbox.ErrNotFound) {
			return inbox.Decision{}, err
		}
		if err == nil && d.State == inbox.StateOpen {
			return d, nil
		}
	}
	a := approvalRow{item: req.Item, workspace: req.Workspace, change: req.Change, version: req.Version, owner: req.Owner}
	if d, ok, err := s.unkept(ctx, a); ok || err != nil {
		return d, err
	}
	// The request is kept before its decision is opened: a stop between
	// the two leaves a decision that is found from it.
	if err := s.putRequest(ctx, a); err != nil {
		return inbox.Decision{}, err
	}
	ref := req.Workspace + "#" + strconv.FormatInt(req.Change, 10)
	evidence := []inbox.Evidence{{
		Label: "change " + ref,
		URL:   s.cfg.Hub.Endpoint() + "/api/v1/workspaces/" + req.Workspace + "/changes/" + strconv.FormatInt(req.Change, 10),
	}}
	var names []string
	asked := lackingApproval(req.Requirements)
	if len(asked) == 0 {
		asked = req.Requirements
	}
	for _, r := range asked {
		if !slices.Contains(names, r.Rule) {
			names = append(names, r.Rule)
		}
		evidence = append(evidence, inbox.Evidence{Label: "rule " + r.Rule, Text: strings.Join(r.Paths, "\n")})
	}
	d, err := s.cfg.Inbox.Open(ctx, inbox.OpenRequest{
		Kind:        KindApproval,
		Thread:      it.Thread,
		Question:    asks(a) + fmt.Sprintf("which touches paths of rule %s?", strings.Join(names, ", ")),
		Evidence:    evidence,
		Recommended: OptionApprove,
		Blocks:      fmt.Sprintf("the landing of item %d", it.Number),
	})
	if err != nil {
		return inbox.Decision{}, err
	}
	a.decision = d.ID
	if err := s.keepApproval(ctx, a); err != nil {
		return inbox.Decision{}, err
	}
	return d, nil
}

// asks is how the question of the approval decision of a begins: it names
// the version and the change, from which the decision is found again.
func asks(a approvalRow) string {
	return fmt.Sprintf("Approve version %d of change %s#%d, ", a.version, a.workspace, a.change)
}

// unkept is the open approval decision of the request a that a stop left
// unkept, which it keeps now, and whether there is one.
func (s *Service) unkept(ctx context.Context, a approvalRow) (inbox.Decision, bool, error) {
	open, err := s.cfg.Inbox.OpenDecisions(ctx, a.item)
	if err != nil {
		return inbox.Decision{}, false, err
	}
	for _, d := range open {
		if d.Kind != KindApproval {
			continue
		}
		_, kept, err := s.approvalOf(ctx, d.ID)
		if err != nil {
			return inbox.Decision{}, false, err
		}
		if kept {
			continue
		}
		got, ok, err := s.orphan(ctx, d)
		if err != nil {
			return inbox.Decision{}, false, err
		}
		if ok && got.item == a.item && got.workspace == a.workspace && got.change == a.change &&
			got.version == a.version && got.owner == a.owner {
			return d, true, nil
		}
	}
	return inbox.Decision{}, false, nil
}

// orphan keeps the approval decision d, which a stop left unkept, as the
// decision of the request of its item it asks about, and returns it; ok
// is false when no request is kept for it. Two requests that differ in
// their owner alone cannot be told apart, and are an error.
func (s *Service) orphan(ctx context.Context, d inbox.Decision) (approvalRow, bool, error) {
	reqs, err := s.requestsOf(ctx, d.Item)
	if err != nil {
		return approvalRow{}, false, err
	}
	var found []approvalRow
	for _, a := range reqs {
		if strings.HasPrefix(d.Question, asks(a)) {
			found = append(found, a)
		}
	}
	switch len(found) {
	case 0:
		return approvalRow{}, false, nil
	case 1:
	default:
		return approvalRow{}, false, fmt.Errorf("the approval decision %d: %d requests of item %d ask for it", d.ID, len(found), d.Item)
	}
	a := found[0]
	a.decision = d.ID
	if err := s.keepApproval(ctx, a); err != nil {
		return approvalRow{}, false, err
	}
	return a, true, nil
}

// approvalFor is what the service keeps of the approval decision d, and
// whether it keeps anything; a decision a stop left unkept is kept now.
func (s *Service) approvalFor(ctx context.Context, d inbox.Decision) (approvalRow, bool, error) {
	a, ok, err := s.approvalOf(ctx, d.ID)
	if ok || err != nil {
		return a, ok, err
	}
	return s.orphan(ctx, d)
}

// kept is what the service keeps of the approval decision d; an approval
// decision it keeps nothing of is an error.
func (s *Service) kept(ctx context.Context, d inbox.Decision) (approvalRow, error) {
	a, ok, err := s.approvalFor(ctx, d)
	if err != nil {
		return approvalRow{}, err
	}
	if !ok {
		return approvalRow{}, fmt.Errorf("the approval decision %d is not kept by the landing", d.ID)
	}
	return a, nil
}

// approve carries out the answer approve of the approval decision d. For
// the item's own landing it records the approval with the approver token
// on the version the decision was opened for, which is what the person
// was shown, and keeps that version as approved; the item's next step
// lands it. A change that a restore of an expired fork replaced is
// another change, on which nothing is recorded.
func (s *Service) approve(ctx context.Context, d inbox.Decision) error {
	a, err := s.kept(ctx, d)
	if err != nil {
		return err
	}
	if a.owner != "" {
		return s.answerForOwner(ctx, d, a, OptionApprove)
	}
	same, err := s.sameChange(ctx, a)
	if err != nil || !same {
		return err
	}
	if err := s.verdict(ctx, a, hub.VerdictApprove, ""); err != nil {
		return err
	}
	return s.updateItem(ctx, a.item, `approved_version = ?`, a.version)
}

// answering is whether the conflict decision of the item n, or an
// approval decision of the version v of its change rec, is answered and
// its answer not carried out yet. The scheduler calls the item's step
// once the decision is answered, which may be before the inbox carries
// the answer out, and a land asked for meanwhile would be pending on the
// approval not yet recorded and ask the person again, or land a version
// the person rejected. What the service stores of an answer carried out
// tells the two apart: the approved version for approve, the rework for
// reject; abandon ends the item.
func (s *Service) answering(ctx context.Context, n int64, rec change.Record, v int) (bool, error) {
	stored, err := s.Landing(ctx, n)
	if err != nil {
		return false, err
	}
	if waits, err := s.conflictAnswering(ctx, stored); waits || err != nil {
		return waits, err
	}
	ids, err := s.approvalsFor(ctx, n, rec.Workspace, rec.Change, v, "")
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		d, err := s.cfg.Inbox.Decision(ctx, id)
		if errors.Is(err, inbox.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if d.Answer == nil {
			continue
		}
		switch d.Answer.Option {
		case OptionApprove:
			if stored.ApprovedVersion != v {
				return true, nil
			}
		case OptionReject:
			a, _, err := s.approvalOf(ctx, id)
			if err != nil {
				return false, err
			}
			if !a.reworked {
				return true, nil
			}
		default:
			return true, nil
		}
	}
	return false, nil
}

// reject carries out the answer reject of the approval decision d. For
// the item's own landing it records the rejection with the comment on
// the decision's version, unless a restore replaced the change, and sends
// the comment to the implementer as a binding finding named after the
// decision. A rework started for the decision is not started again.
func (s *Service) reject(ctx context.Context, d inbox.Decision) error {
	a, err := s.kept(ctx, d)
	if err != nil {
		return err
	}
	if a.owner != "" {
		return s.answerForOwner(ctx, d, a, OptionReject)
	}
	if a.reworked {
		return nil
	}
	same, err := s.sameChange(ctx, a)
	if err != nil {
		return err
	}
	comment := commentOf(d)
	if same {
		if err := s.verdict(ctx, a, hub.VerdictReject, comment); err != nil {
			return err
		}
	}
	finding := impl.Finding{ID: fmt.Sprintf("approval-%d", d.ID), Source: impl.SourcePerson, Text: comment, Binding: true}
	err = s.cfg.Impl.Rework(ctx, a.item, []impl.Finding{finding})
	if errors.Is(err, impl.ErrState) {
		// The item ended meanwhile; there is no one to send it back to.
		if s.cfg.Logger != nil {
			fmt.Fprintf(s.cfg.Logger, "item %d: the rejection of the decision %d is not sent back: %v\n", a.item, d.ID, err)
		}
	} else if err != nil {
		return err
	}
	return s.setReworked(ctx, d.ID)
}

// abandon carries out the answer abandon of the decision d, of the kind
// approval or conflict: the item is abandoned, and nothing is recorded on
// the hub. An item abandoned already was abandoned by an earlier call. An
// approval decision opened for an owner is handed to the owner alone.
func (s *Service) abandon(ctx context.Context, d inbox.Decision) error {
	if d.Kind == KindApproval {
		a, ok, err := s.approvalFor(ctx, d)
		if err != nil {
			return err
		}
		if ok && a.owner != "" {
			return s.answerForOwner(ctx, d, a, OptionAbandon)
		}
	}
	_, err := s.cfg.Items.Abandon(ctx, d.Item, fmt.Sprintf("abandoned at the %s decision", d.Kind))
	if errors.Is(err, item.ErrTransition) {
		if it, got := s.cfg.Items.Get(ctx, d.Item); got == nil && it.State == item.StateAbandoned {
			return nil
		}
	}
	return err
}

// answerForOwner carries out the answer option of the approval decision
// d, opened for the owner of a: approve and reject record their verdict
// on the change and the version of a, and every option is then handed to
// the owner's function, whose error is the handler's.
func (s *Service) answerForOwner(ctx context.Context, d inbox.Decision, a approvalRow, option string) error {
	fn := s.owner(a.owner)
	if fn == nil {
		return fmt.Errorf("the approval decision %d: no function is registered for the owner %s", d.ID, a.owner)
	}
	comment := commentOf(d)
	switch option {
	case OptionApprove:
		if err := s.verdict(ctx, a, hub.VerdictApprove, ""); err != nil {
			return err
		}
	case OptionReject:
		if err := s.verdict(ctx, a, hub.VerdictReject, comment); err != nil {
			return err
		}
	}
	return fn(ctx, Approval{Item: a.item, Workspace: a.workspace, Change: a.change, Version: a.version, Option: option, Comment: comment})
}

// sameChange restores the fork of the item of a, which may have expired
// while the decision waited, and reports whether the item's change is
// still the one the decision was opened for. An item with no fork has no
// change of its own.
func (s *Service) sameChange(ctx context.Context, a approvalRow) (bool, error) {
	if err := s.cfg.Impl.RestoreFork(ctx, a.item); err != nil {
		return false, err
	}
	rec, err := s.cfg.Changes.Get(ctx, a.item)
	if errors.Is(err, change.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return rec.Workspace == a.workspace && rec.Change == a.change, nil
}

// verdict records the verdict with the comment on the change and the
// version of a, with the approver token: the worker's created the
// change's versions, and a verdict of its own would not count.
func (s *Service) verdict(ctx context.Context, a approvalRow, verdict, comment string) error {
	if !s.cfg.Hub.Available(hub.Approver) {
		return fmt.Errorf("recording the verdict %s on version %d of the change %s#%d: the hub cannot be used with the approver token",
			verdict, a.version, a.workspace, a.change)
	}
	return s.cfg.Hub.Verdict(ctx, a.workspace, a.change, verdict, a.version, comment)
}

// commentOf is the comment of the answer of d.
func commentOf(d inbox.Decision) string {
	if d.Answer == nil {
		return ""
	}
	return d.Answer.Comment
}
