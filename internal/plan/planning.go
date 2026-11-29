package plan

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// stepPlan is the step name of the planner's sessions. The reviews of a
// plan carry another, since the scheduler counts failures per item and
// step and a failing reviewer is not a failing planner.
const stepPlan = "plan"

// StepPlanning is the step of the state planning. It does one thing per
// call and returns, and the scheduler calls it again: it creates the
// item's fork where it has none, gives the item its package number, and
// acts on the phase of the plan. In PhaseDraft that is the planner's
// session, whose package is accepted from the fork; in PhaseReview the
// reviewer's session, and in PhaseRevise the planner's revision that
// answers the findings. In PhaseEnded the item moves on: to the person
// where the plan needs their approval or the reviewer objected to the
// end, and to ready, its package activated, where it needs none and the
// reviewer agreed. While the hub is not available it does nothing.
func (s *Service) StepPlanning(ctx context.Context, it item.Item) error {
	if it.State != item.StatePlanning || !s.hub.Available(hub.Worker) {
		return nil
	}
	rec, err := s.changes.EnsureFork(ctx, it.Number)
	if err != nil {
		return err
	}
	if _, err := s.dropStaleClone(ctx, rec); err != nil {
		return err
	}
	if _, err := s.Number(ctx, it.Number); err != nil {
		return err
	}
	p, err := s.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	if p.Phase == PhaseDraft {
		return s.draft(ctx, it, p)
	}
	// What an accepted package asks for beside the store is done at the
	// call that accepted it; a call it failed in left it for this one,
	// which does that and nothing else.
	if rec, err = s.changes.Get(ctx, it.Number); err != nil {
		return err
	}
	if rec.Change == 0 || slices.ContainsFunc(p.Parts, func(part Part) bool { return part.Item == 0 }) {
		return s.settle(ctx, it)
	}
	switch p.Phase {
	case PhaseReview:
		return s.review(ctx, it, p)
	case PhaseRevise:
		return s.revise(ctx, it, p)
	case PhaseEnded:
		return s.ended(ctx, it, p)
	}
	return nil
}

const (
	// reasonForApproval is the reason of the move to awaiting_approval of
	// an item whose plan goes before the person.
	reasonForApproval = "plan ready for approval"
	// reasonAtCreation is the reason of the move to ready of an item whose
	// plan needs no approval, and what its thread says of the approval.
	reasonAtCreation = "plan approved at creation"
)

// ended is the step of a plan whose rounds are over, for which no session
// is asked. A plan that needs the person's approval, and any plan the
// reviewer objected to the end, goes before the person: the item moves to
// awaiting_approval, whose step opens the plan decision. A plan that
// needs no approval and that the reviewer agreed to waits for no one: its
// package is activated as an approval activates it, and the item is
// ready. A package that cannot be activated as it is goes before the
// person all the same, with the failure.
//
// A daemon that died between the push of the activation and the item's
// move finds the package active at its next call and only moves the item.
//
// A finding of the person that came after the last round, during its
// revision or since, is followed first: planning does not end while one
// waits (ADR 11). The plan goes back to a revision for the person's
// findings alone, which is reviewed as any other: the verdict that ended
// the rounds is not the revision's.
func (s *Service) ended(ctx context.Context, it item.Item, p Plan) error {
	if len(p.Pending) > 0 {
		_, err := s.update(ctx, it, func(_ *event.Tx, p *Plan) error {
			if p.Phase == PhaseEnded && len(p.Pending) > 0 {
				p.Findings, p.Verdict, p.Phase = nil, "", PhaseRevise
			}
			return nil
		})
		return err
	}
	if (it.PlanApproval && !p.NoPlanApproval) || p.Verdict != session.VerdictAgree {
		_, err := s.items.Transition(ctx, it.Number, item.StateAwaitingApproval, reasonForApproval)
		return err
	}
	act, err := s.activate(ctx, it, p)
	if err != nil {
		return err
	}
	if act.Refused {
		return s.activationFailed(ctx, it, act.Output)
	}
	rec, err := s.changes.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	return s.approved(ctx, it, reasonAtCreation+": "+rec.ChangeURL, reasonAtCreation)
}

// draft is the step of a plan with no accepted package. A branch that
// already holds the item's package is what a daemon that died after the
// planner's session and before its own record left, and a second planner
// would be refused the number: the package is taken without a session.
// Otherwise the planner is asked for.
func (s *Service) draft(ctx context.Context, it item.Item, p Plan) error {
	got, err := s.onFork(ctx, it, p.Number)
	var refused *refusal
	switch {
	case err == nil:
		return s.planned(ctx, it, session.RunResult{}, got, nil)
	case !errors.As(err, &refused):
		return err
	}
	rec, err := s.changes.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	prompt := "/af-spec {input:text} --unattended --number " + p.Number + " --no-activate --result {result}"
	if it.Kind == item.KindDefect {
		prompt += " --defect"
	}
	got = nil
	res, completed, err := s.run(ctx, sched.Request{Spec: session.Spec{
		Item: it.Number, Role: session.RolePlanner, Step: stepPlan, Fork: rec.Fork, Branch: rec.Branch,
		Prompt: prompt, Inputs: map[string]string{"text": textOf(it)},
		Accept: func(ctx context.Context, res session.RunResult) error {
			a, err := s.accept(ctx, it, p.Number, res)
			got = a
			return err
		},
	}})
	if err != nil || !completed {
		return err
	}
	return s.planned(ctx, it, res, got, nil)
}

// run asks for the session req and reports whether it completed. A
// session that failed, was interrupted or was not started changed
// nothing, so its step returns and asks for it again at its next call:
// completed is false and err nil. A context that ended is its error.
// Every session of a plan is asked for through here.
func (s *Service) run(ctx context.Context, req sched.Request) (res session.RunResult, completed bool, err error) {
	res, err = s.sessions.RunSession(ctx, req)
	switch {
	case ctx.Err() != nil:
		return res, false, ctx.Err()
	case errors.Is(err, sched.ErrNotStarted):
		return res, false, nil
	case err != nil:
		return res, false, err
	}
	return res, res.Outcome == session.Completed, nil
}

// planned stores what the planner's completed session res left: the
// package got that its acceptance took from the fork, or, where the
// acceptance did not run in this call, the one it takes now. Then it
// does what the package asks for beside the store. A first planner and a
// revision end here alike; round, of a revision, is what the accepted
// result changes of the plan beside its package. The session's id is
// kept with the plan while the item has no change, which is opened with
// it, at this call or a later one.
func (s *Service) planned(ctx context.Context, it item.Item, res session.RunResult, got *accepted, round func(p *Plan, got *accepted)) error {
	if got == nil {
		p, err := s.Get(ctx, it.Number)
		if err != nil {
			return err
		}
		if got, err = s.accept(ctx, it, p.Number, res); err != nil {
			return err
		}
	}
	rec, err := s.changes.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	with := func(p *Plan) {
		if round != nil {
			round(p, got)
		}
		if rec.Change == 0 && res.ID != "" {
			p.Session = res.ID
		}
	}
	if err := s.keep(ctx, it, got, with); err != nil {
		return err
	}
	return s.settle(ctx, it)
}

// settle does what an accepted package asks for beside the store, each
// thing once: an item for every split part that has none, in the order
// the planner listed them, and the item's draft change, opened with the
// intent of the package kept last and the planner's session the plan
// holds. It is called again until both are done.
//
// A part's item is created and then recorded with the plan. A daemon
// that stopped between the two left the item without the record: a child
// of the item made from the part's text that no part holds yet is that
// item, and is recorded in place of a second one.
func (s *Service) settle(ctx context.Context, it item.Item) error {
	p, err := s.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	for _, part := range p.Parts {
		if part.Item != 0 {
			continue
		}
		text := part.Text
		if strings.TrimSpace(text) == "" {
			text = part.Summary
		}
		text = cut(text, item.MaxText)
		child, err := s.childFrom(ctx, it.Number, text, p.Parts)
		if err != nil {
			return err
		}
		if child == 0 {
			made, err := s.items.CreateLinked(ctx, it.Number, it.Kind, text)
			if err != nil {
				return err
			}
			child = made.Number
		}
		p, err = s.update(ctx, it, func(_ *event.Tx, p *Plan) error {
			for i := range p.Parts {
				if p.Parts[i].Name == part.Name {
					p.Parts[i].Item = child
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	rec, err := s.changes.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	if rec.Change == 0 {
		kept, err := s.Kept(ctx, it.Number)
		if err != nil {
			return err
		}
		if _, err := s.changes.OpenDraft(ctx, it.Number, it.Title, IntentOf(string(kept.Files[prdFile])), p.Session); err != nil {
			return err
		}
	}
	if p.Session == "" {
		return nil
	}
	// The change names the session: the plan needs it no longer.
	_, err = s.update(ctx, it, func(_ *event.Tx, p *Plan) error {
		p.Session = ""
		return nil
	})
	return err
}

// childFrom is the number of a child of the item n that was made from
// text and that none of parts holds, 0 when there is none.
func (s *Service) childFrom(ctx context.Context, n int64, text string, parts []Part) (int64, error) {
	parent, err := s.items.Get(ctx, n)
	if err != nil {
		return 0, err
	}
	for _, number := range parent.Children {
		if slices.ContainsFunc(parts, func(part Part) bool { return part.Item == number }) {
			continue
		}
		child, err := s.items.Get(ctx, number)
		if err != nil {
			return 0, err
		}
		if child.Source.Type == item.SourceItem && child.Source.Text == text {
			return number, nil
		}
	}
	return 0, nil
}

// textOf is the text the planner plans from: the text the item was
// created with, or, for an imported issue, its title, its body and each
// comment under its author, as one document.
func textOf(it item.Item) string {
	src := it.Source
	if src.Type != item.SourceIssue {
		return src.Text
	}
	parts := []string{"# " + src.Title}
	if strings.TrimSpace(src.Body) != "" {
		parts = append(parts, src.Body)
	}
	for _, c := range src.Comments {
		parts = append(parts, "## Comment by "+c.Author, c.Body)
	}
	return strings.Join(parts, "\n\n")
}

// cut is s cut to its first n code points.
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
