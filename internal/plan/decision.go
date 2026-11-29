package plan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/spec/afspec"
)

// DecisionKind is the kind of the decision that asks the person about a
// plan, and the three are its options.
const (
	DecisionKind  = "plan"
	OptionApprove = "approve"
	OptionRevise  = "revise"
	OptionAbandon = "abandon"
)

// The reasons of the moves out of awaiting_approval.
const (
	reasonApproved  = "plan approved"
	reasonSentBack  = "plan sent back"
	reasonAbandoned = "plan abandoned"
)

// maxEvaluatedPaths is the most paths the hub evaluates a policy for in
// one request.
const maxEvaluatedPaths = 2000

var (
	// ErrNotAwaiting is the error for an item whose plan is not before the
	// person: it is not in awaiting_approval.
	ErrNotAwaiting = errors.New("not awaiting approval")
	// ErrAnswered is the error for a plan whose decision the person has
	// answered and whose answer is not carried out yet: the answer is what
	// happens to the plan.
	ErrAnswered = errors.New("the plan decision is answered")
)

// prepare is a function called before an approval or a revision is
// carried out, under the name its error is reported with.
type prepare struct {
	name string
	fn   func(ctx context.Context, n int64) error
}

// RegisterDecision declares the decision kind plan with the inbox and
// makes StoreAnswer the handler of each of its options. It is called once,
// while the daemon wires its packages; a second call is the inbox's error
// for a kind declared twice.
func (s *Service) RegisterDecision() error {
	err := s.inbox.RegisterKind(inbox.Kind{Name: DecisionKind, Options: []inbox.Option{
		{Key: OptionApprove, Does: "activates the package and makes the item ready"},
		{Key: OptionRevise, Does: "sends the plan back to the planner with your comment", CommentRequired: true},
		{Key: OptionAbandon, Does: "ends the item without landing"},
	}})
	if err != nil {
		return err
	}
	for _, option := range []string{OptionApprove, OptionRevise, OptionAbandon} {
		s.inbox.OnAnswer(DecisionKind, option, s.StoreAnswer)
	}
	return nil
}

// StoreAnswer is the handler of every option of a plan decision. It
// stores the answer of d with the plan and does nothing else: the step of
// awaiting_approval carries it out, which the scheduler does not call for
// a paused item, so that an answer takes effect at the resume. An answer
// is stored once: a call for a decision the plan has settled, as a second
// call after the answer was carried out is, stores nothing.
//
// A plan that records no decision takes the answer of a plan decision
// newer than every one it settled: a daemon that stopped after it opened
// the decision and before the plan recorded it left that one, and the
// scheduler calls no step for an item with an open decision, so nothing
// else would record it.
func (s *Service) StoreAnswer(ctx context.Context, d inbox.Decision) error {
	if d.Answer == nil || d.Item == 0 {
		return nil
	}
	p, err := s.Get(ctx, d.Item)
	if err != nil || !p.takes(d) {
		return err
	}
	it, err := s.items.Get(ctx, d.Item)
	if err != nil {
		return err
	}
	_, err = s.update(ctx, it, func(_ *event.Tx, p *Plan) error {
		if p.takes(d) {
			p.Decision = d.ID
			p.Answer = &Answer{Decision: d.ID, Option: d.Answer.Option, Comment: d.Answer.Comment}
		}
		return nil
	})
	return err
}

// takes reports whether the answer of d is stored with the plan p: p
// holds no answer, has not settled d, and d is the decision it records or,
// when it records none, a plan decision.
func (p Plan) takes(d inbox.Decision) bool {
	if p.Answer != nil || d.ID <= p.Carried {
		return false
	}
	return p.Decision == d.ID || p.Decision == 0 && d.Kind == DecisionKind
}

// RegisterPrepare registers fn, under name, to be called with an item's
// number before the approval or the revision of its plan is carried out,
// after the functions registered before it: a package that has to restore
// what the answer needs, such as a fork that expired while the item
// waited, does it there. While one returns an error the answer stays
// stored and is carried out at a later call. An abandon calls none.
func (s *Service) RegisterPrepare(name string, fn func(ctx context.Context, n int64) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prepares = append(s.prepares, prepare{name: name, fn: fn})
}

// prepare calls the registered prepare functions for the item n, in the
// order registered, and returns the first error as "prepare <name>:
// <error>".
func (s *Service) prepare(ctx context.Context, n int64) error {
	s.mu.Lock()
	prepares := slices.Clone(s.prepares)
	s.mu.Unlock()
	for _, p := range prepares {
		if err := p.fn(ctx, n); err != nil {
			return fmt.Errorf("prepare %s: %w", p.name, err)
		}
	}
	return nil
}

// StepAwaiting is the step of the state awaiting_approval. With an answer
// stored it carries the answer out; with no decision open for the plan it
// opens one; otherwise the person has not answered yet, and it does
// nothing. A decision that was closed without an answer is forgotten, and
// the person is asked again. While the hub is not available it does
// nothing: a decision shows what the hub says of the plan's paths, and
// every answer ends in a request to it.
func (s *Service) StepAwaiting(ctx context.Context, it item.Item) error {
	if it.State != item.StateAwaitingApproval || !s.hub.Available(hub.Worker) {
		return nil
	}
	// Under the item's lock a plan being sent back is not asked about
	// again between the close of its decision and its move to planning.
	// The answer is carried out after it, since an approval moves the item
	// on and the hooks of that move may send a note back to the plan.
	unlock := s.lockAwaiting(it.Number)
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	it, err := s.items.Get(ctx, it.Number)
	if err != nil || it.State != item.StateAwaitingApproval {
		return err
	}
	p, err := s.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	if p.Answer == nil && p.Phase == PhaseRevise {
		// The plan was sent back and the daemon stopped before the item
		// moved.
		_, err := s.items.Transition(ctx, it.Number, item.StatePlanning, reasonSentBack)
		return err
	}
	if p.Answer == nil && p.Decision != 0 {
		d, err := s.inbox.Decision(ctx, p.Decision)
		switch {
		case errors.Is(err, inbox.ErrNotFound) || err == nil && d.State == inbox.StateClosed:
			p, err = s.update(ctx, it, func(_ *event.Tx, p *Plan) error {
				p.settleDecision()
				return nil
			})
			if err != nil {
				return err
			}
		case err != nil:
			return err
		case d.State == inbox.StateOpen:
			return nil
		default:
			// Answered, and the handler has not stored the answer yet.
			if err := s.StoreAnswer(ctx, d); err != nil {
				return err
			}
			if p, err = s.Get(ctx, it.Number); err != nil {
				return err
			}
		}
	}
	if p.Answer != nil {
		locked = false
		unlock()
		return s.carryOut(ctx, it, p)
	}
	return s.ask(ctx, it, p)
}

// lockAwaiting takes the lock of the item n under which its plan is sent
// back and returns its release.
func (s *Service) lockAwaiting(n int64) func() {
	s.mu.Lock()
	l := s.awaiting[n]
	if l == nil {
		l = &sync.Mutex{}
		s.awaiting[n] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// ask opens the plan decision of it, with what the plan p holds as its
// evidence, and records it with the plan. approve is recommended for a
// plan the reviewer agreed to; revise for one it objected to the end, for
// one that comes back with further evidence, such as an activation that
// failed, and for one that was re-opened after its approval. An open plan decision the plan does not know of, which a
// daemon that died after opening it left, is taken as the plan's. When
// the evidence cannot be built, nothing is opened.
func (s *Service) ask(ctx context.Context, it item.Item, p Plan) error {
	open, err := s.inbox.OpenDecisions(ctx, it.Number)
	if err != nil {
		return err
	}
	id := int64(0)
	if n := slices.IndexFunc(open, func(d inbox.Decision) bool { return d.Kind == DecisionKind }); n >= 0 {
		id = open[n].ID
	} else {
		evidence, err := s.evidence(ctx, it, p)
		if err != nil {
			return err
		}
		recommended := OptionApprove
		if p.Verdict != session.VerdictAgree || len(p.Evidence) > 0 || p.Reopened {
			recommended = OptionRevise
		}
		d, err := s.inbox.Open(ctx, inbox.OpenRequest{
			Kind: DecisionKind, Thread: it.Thread, Question: fmt.Sprintf("Approve the plan for item %d?", it.Number),
			Evidence: evidence, Recommended: recommended, Blocks: fmt.Sprintf("item %d", it.Number),
		})
		if err != nil {
			return fmt.Errorf("item %d: opening its plan decision: %w", it.Number, err)
		}
		id = d.ID
	}
	_, err = s.update(ctx, it, func(_ *event.Tx, p *Plan) error {
		p.Decision = id
		return nil
	})
	return err
}

// evidence is what the plan decision of it shows, in this order: the
// package as one document; the item's draft change; the files the
// package's tasks expect to touch; the rules of the workspace's policy
// those files would select, as far as they block or need an approval; the
// reviewer's verdict; for a plan the reviewer objected to the end, each
// finding of its last review with the planner's reply; each split part
// with its item; and the further evidence the plan holds.
//
// The package is the kept text, which is the package at the accepted
// head and is there also when the fork is gone. An evaluation the hub
// does not answer is the error.
func (s *Service) evidence(ctx context.Context, it item.Item, p Plan) ([]inbox.Evidence, error) {
	spec, err := s.keptSpec(ctx, it.Number)
	if err != nil {
		return nil, err
	}
	rec, err := s.changes.Get(ctx, it.Number)
	if err != nil {
		return nil, err
	}
	var touches []string
	if spec.Tasks != nil {
		for _, task := range spec.Tasks.Tasks {
			for _, t := range task.Touches {
				if !slices.Contains(touches, t) {
					touches = append(touches, t)
				}
			}
		}
	}
	files := "none"
	if len(touches) > 0 {
		files = strings.Join(touches, "\n")
	}
	evidence := []inbox.Evidence{
		{Label: "plan", Text: spec.RenderCombined()},
		{Label: "draft change", URL: rec.ChangeURL, Text: rec.ChangeRef},
		{Label: "files the tasks expect to touch", Text: files},
	}
	// The hub takes repository paths, none from the root, and so many.
	paths := slices.DeleteFunc(slices.Clone(touches), func(t string) bool { return strings.HasPrefix(t, "/") })
	if len(paths) > maxEvaluatedPaths {
		paths = paths[:maxEvaluatedPaths]
	}
	if len(paths) > 0 {
		ev, err := s.hub.EvaluatePaths(ctx, it.Workspace, paths)
		if err != nil {
			return nil, err
		}
		for _, req := range ev.Requirements {
			switch {
			case req.Block:
				evidence = append(evidence, inbox.Evidence{Label: "policy", Text: "blocked by rule " + req.Rule})
			case req.Approvals.Required >= 1:
				evidence = append(evidence, inbox.Evidence{Label: "policy", Text: "likely to need your approval under rule " + req.Rule})
			}
		}
	}
	evidence = append(evidence, inbox.Evidence{Label: "reviewer's verdict", Text: p.Verdict})
	if p.Verdict == session.VerdictObject {
		for _, f := range p.Findings {
			reply := f.Reply
			if strings.TrimSpace(reply) == "" {
				reply = noReply
			}
			evidence = append(evidence, inbox.Evidence{Label: "open finding", Text: f.Text + "\nplanner's reply: " + reply})
		}
	}
	for _, part := range p.Parts {
		if part.Item == 0 {
			continue
		}
		child, err := s.items.Get(ctx, part.Item)
		if err != nil {
			return nil, err
		}
		evidence = append(evidence, inbox.Evidence{Label: "split off", Text: fmt.Sprintf("item %d: %s", child.Number, child.Title)})
	}
	for _, e := range p.Evidence {
		evidence = append(evidence, inbox.Evidence(e))
	}
	return evidence, nil
}

// keptSpec loads the kept package of the item n, written to a directory
// of its own for the time of the load.
func (s *Service) keptSpec(ctx context.Context, n int64) (*afspec.Spec, error) {
	kept, err := s.Kept(ctx, n)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "nightshift-plan-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	// The directory carries the package's name, which the package's own
	// id and name are checked against.
	dir := filepath.Join(tmp, path.Base(kept.Dir))
	for name, content := range kept.Files {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(file, content, 0o600); err != nil {
			return nil, err
		}
	}
	spec, err := afspec.LoadSpec(dir)
	if err != nil {
		return nil, fmt.Errorf("item %d: its kept package %s: %w", n, path.Base(kept.Dir), err)
	}
	return spec, nil
}

// carryOut carries out the answer stored with the plan p of it. The
// answer stays stored until it is carried out, so that an error leaves it
// to the step's next call.
func (s *Service) carryOut(ctx context.Context, it item.Item, p Plan) error {
	switch p.Answer.Option {
	case OptionApprove:
		if err := s.prepare(ctx, it.Number); err != nil {
			return err
		}
		// A prepare function that restored the item's fork gave the plan
		// the head of the restored branch: the approval is of the plan as
		// it is now.
		p, err := s.Get(ctx, it.Number)
		if err != nil {
			return err
		}
		return s.approve(ctx, it, p)
	case OptionRevise:
		if err := s.prepare(ctx, it.Number); err != nil {
			return err
		}
		return s.sendBack(ctx, it, p.Answer.Comment, true, nil)
	case OptionAbandon:
		// An abandoned item needs nothing restored: no prepare function.
		if _, err := s.items.Abandon(ctx, it.Number, reasonAbandoned); err != nil {
			return err
		}
		return s.settled(ctx, it, nil)
	}
	return fmt.Errorf("item %d: its plan decision was answered with %q, which the plan cannot carry out", it.Number, p.Answer.Option)
}

// approve carries out the approval of the plan p of it: the package is
// activated on the item's branch and the item becomes ready. A package
// that cannot be activated as it is brings the person a new decision that
// shows why, at once; a fetch, a push or a hub request that failed is the
// error, and the approval is carried out again.
func (s *Service) approve(ctx context.Context, it item.Item, p Plan) error {
	act, err := s.activate(ctx, it, p)
	if err != nil {
		return err
	}
	if act.Refused {
		if err := s.activationFailed(ctx, it, act.Output); err != nil {
			return err
		}
		if p, err = s.Get(ctx, it.Number); err != nil {
			return err
		}
		return s.ask(ctx, it, p)
	}
	return s.approved(ctx, it, "package "+act.Package+" activated", reasonApproved)
}

// approved ends the planning of it, whose package is active on its
// branch: the thread holds the entry plan_approved with text, once
// however often an approval is carried out, the item is ready for the
// reason given, and the plan holds neither an answer nor a decision nor
// further evidence.
func (s *Service) approved(ctx context.Context, it item.Item, text, reason string) error {
	entries, err := s.inbox.Entries(ctx, it.Thread)
	if err != nil {
		return err
	}
	const kind = "plan_approved"
	if !slices.ContainsFunc(entries, func(e inbox.Entry) bool { return e.Kind == kind && e.Text == text }) {
		if _, err := s.inbox.Append(ctx, it.Thread, inbox.Entry{Kind: kind, Text: text}); err != nil {
			return err
		}
	}
	if _, err := s.items.Transition(ctx, it.Number, item.StateReady, reason); err != nil {
		return err
	}
	return s.settled(ctx, it, nil)
}

// settled stores that the answer to the plan decision of it was carried
// out: the plan holds no answer, no decision and no further evidence, and
// is re-opened no longer, after change, when not nil, altered it.
func (s *Service) settled(ctx context.Context, it item.Item, change func(p *Plan) error) error {
	_, err := s.update(ctx, it, settling(change))
	return err
}

// settling is the change of settled, for update or updateTx.
func settling(change func(p *Plan) error) func(_ *event.Tx, p *Plan) error {
	return func(_ *event.Tx, p *Plan) error {
		if change != nil {
			if err := change(p); err != nil {
				return err
			}
		}
		p.settleDecision()
		p.Evidence, p.Reopened = nil, false
		return nil
	}
}

// Revise sends the plan of the item n, which is in awaiting_approval, back
// to its planner with comment: after the prepare functions, every open
// plan decision of the item is closed, the comment is a pending finding
// of the person, the rounds are counted again from zero, the findings of
// the reviews before are dropped, and the item moves to planning, where
// its next session is the revision. It is what another part of nightshift
// calls to the end the answer revise has.
//
// The decisions are closed, the plan changed and the item moved in one
// transaction: a send back that fails or a daemon that stops in it leaves
// the decisions open and the plan as it was. An item in another state is ErrNotAwaiting, a
// blank comment ErrInvalid, an unknown number the item service's error,
// and a plan whose decision the person has answered, the answer not
// carried out yet, ErrAnswered; each changes nothing. The decisions are
// closed as "plan sent back".
func (s *Service) Revise(ctx context.Context, n int64, comment string) error {
	return s.ReviseWith(ctx, n, comment, reasonSentBack)
}

// ReviseWith is Revise with reason as what the close of each open plan
// decision says: another part of nightshift that sends the plan back says
// why, as a note does (ADR 11).
func (s *Service) ReviseWith(ctx context.Context, n int64, comment, reason string) error {
	if strings.TrimSpace(comment) == "" {
		return &failure{is: ErrInvalid, message: "a plan is sent back with a comment"}
	}
	defer s.lockAwaiting(n)()
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	if it.State != item.StateAwaitingApproval {
		return &failure{is: ErrNotAwaiting, message: fmt.Sprintf("item %d is %s, not awaiting_approval", n, it.State)}
	}
	p, err := s.Get(ctx, n)
	if err != nil {
		return err
	}
	if p.Answer != nil {
		return answered(n)
	}
	if p.Decision != 0 {
		d, err := s.inbox.Decision(ctx, p.Decision)
		if err != nil && !errors.Is(err, inbox.ErrNotFound) {
			return err
		}
		if err == nil && d.State == inbox.StateAnswered {
			return answered(n)
		}
	}
	if err := s.prepare(ctx, n); err != nil {
		return err
	}
	open, err := s.inbox.OpenDecisions(ctx, n)
	if err != nil {
		return err
	}
	return s.sendBack(ctx, it, comment, false, func(tx *event.Tx) error {
		for _, d := range open {
			if d.Kind != DecisionKind {
				continue
			}
			// The plan the decision asks about is the plan no longer.
			_, err := s.inbox.CloseTx(tx, d.ID, reason)
			switch {
			case errors.Is(err, inbox.ErrNotOpen):
				// The person answered it in between.
				return answered(n)
			case err != nil && !errors.Is(err, inbox.ErrNotFound):
				return err
			}
		}
		if s.sentBack != nil {
			s.sentBack(n)
		}
		return nil
	})
}

// answered is ErrAnswered for the item n.
func answered(n int64) error {
	return &failure{is: ErrAnswered, message: fmt.Sprintf("item %d: its plan decision is answered, and the answer is not carried out yet", n)}
}

// sendBack makes comment a pending finding of the person for the plan of
// it and moves the item to planning for its revision, the rounds counted
// from zero and what the reviews before found dropped, in one transaction
// with what first, when not nil, writes before the plan changes. carrying
// says that it carries the plan's stored answer out; otherwise a stored
// answer is ErrAnswered. An error changes nothing.
func (s *Service) sendBack(ctx context.Context, it item.Item, comment string, carrying bool, first func(tx *event.Tx) error) error {
	_, err := s.items.TransitionWith(ctx, it.Number, "", item.StatePlanning, reasonSentBack, func(tx *event.Tx) error {
		if first != nil {
			if err := first(tx); err != nil {
				return err
			}
		}
		_, err := updateTx(tx.Context(), tx, it, settling(func(p *Plan) error {
			if p.Answer != nil && !carrying {
				return answered(it.Number)
			}
			p.PersonFindings++
			p.Pending = append(p.Pending, Finding{ID: fmt.Sprintf("p%d", p.PersonFindings), Source: SourcePerson, Text: comment})
			p.Findings, p.History, p.Round, p.Phase = nil, nil, 0, PhaseRevise
			return nil
		}))
		return err
	})
	return err
}
