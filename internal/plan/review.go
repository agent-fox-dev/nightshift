package plan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/spec/afspec"
)

var (
	// ErrInvalid is the error for an argument the plan service refuses.
	ErrInvalid = errors.New("invalid")
	// ErrNotPlanning is the error for an item whose plan takes no finding:
	// one that is not a defect or a change request, or whose plan is
	// neither due, at work nor before the person.
	ErrNotPlanning = errors.New("not planning")
)

const (
	// stepReview is the step name of the reviews of a plan.
	stepReview = "plan_review"
	// noReply is what a finding shows that the planner's revision did not
	// reply to.
	noReply = "no reply"
)

// review is the step of a plan whose accepted package waits for its
// review: a reviewer's session reads the package at the accepted head,
// and its verdict is counted as one round. An agreement ends planning,
// unless the person has a finding pending, which the planner follows
// first; an objection's findings go to the planner.
//
// A review that completed without a verdict the plan can act on, none,
// an unknown one or an objection that names no finding, is a review that
// did not complete: the round is not counted, the thread says what the
// reviewer left, and the package is reviewed again.
func (s *Service) review(ctx context.Context, it item.Item, p Plan) error {
	rec, err := s.changes.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	res, completed, err := s.run(ctx, sched.Request{Spec: session.Spec{
		Item: it.Number, Role: session.RoleReviewer, Step: stepReview, Fork: rec.Fork, Commit: p.Head, Prompt: brief(it, p),
	}})
	if err != nil || !completed {
		return err
	}
	unusable := ""
	switch {
	case res.Verdict == nil:
		unusable = "no verdict"
	case res.Verdict.Verdict != session.VerdictAgree && res.Verdict.Verdict != session.VerdictObject:
		unusable = fmt.Sprintf("the verdict %q", res.Verdict.Verdict)
	case res.Verdict.Verdict == session.VerdictObject && len(res.Verdict.Findings) == 0:
		unusable = "an objection without a finding"
	}
	if unusable != "" {
		_, err := s.inbox.Append(ctx, it.Thread, inbox.Entry{Kind: "plan_review_unusable",
			Text: "reviewer: " + unusable + "; the plan is reviewed again"})
		return err
	}
	verdict := *res.Verdict
	_, err = s.update(ctx, it, func(tx *event.Tx, p *Plan) error {
		p.Round++
		p.Verdict = verdict.Verdict
		text := "reviewer: agree"
		if verdict.Verdict == session.VerdictAgree {
			// What the reviewer said before is settled by its agreement.
			p.Findings, p.Phase = nil, PhaseEnded
			if len(p.Pending) > 0 {
				p.Phase = PhaseRevise
			}
		} else {
			p.Findings, p.Phase = make([]Finding, 0, len(verdict.Findings)), PhaseRevise
			for i, f := range verdict.Findings {
				p.Findings = append(p.Findings, Finding{ID: fmt.Sprintf("r%d.%d", p.Round, i+1), Source: SourceReview,
					Text: f.Text, File: f.File, Line: f.Line, Criterion: f.Criterion})
			}
			p.History = append(p.History, p.Findings...)
			text = fmt.Sprintf("reviewer: object, %d findings", len(verdict.Findings))
		}
		_, err := s.inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: stepReview, Text: text})
		return err
	})
	if err != nil {
		return fmt.Errorf("item %d: storing the review of its plan: %w", it.Number, err)
	}
	return nil
}

// brief is the reviewer's prompt for the plan p of it: the item's text,
// where the package lies, every finding made since the rounds were last
// counted from zero, the reviewer's of each round and the person's a
// revision carried, with what the planner replied, and the verdict the
// session service reads from the reviewer's last message.
func brief(it item.Item, p Plan) string {
	var b strings.Builder
	b.WriteString("Review the plan of a work item: the spec package in `" + p.PackageDir + "` of this repository, at the commit checked out.\n" +
		"You did not write it. Read it against the item's text: does the package specify what the text asks for, all of it and nothing else, " +
		"and could it be implemented and checked as it is written?\n\n" +
		"## The item's text\n\n" + textOf(it) + "\n\n" +
		"## The package\n\n`" + p.PackageDir + "`\n\n")
	if len(p.History) > 0 {
		b.WriteString("## The findings so far\n\nThe planner revised the package for them. Each is given with its id and the planner's reply; " +
			"`r<round>.<n>` is a finding of the review of that round, `p<n>` one of the person.\n\n")
		for _, f := range p.History {
			reply := f.Reply
			if strings.TrimSpace(reply) == "" {
				reply = noReply
			}
			b.WriteString("- " + f.ID + ": " + f.Text + "\n  Reply: " + reply + "\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("## Your verdict\n\nEnd your last message with one JSON object, and nothing after it:\n\n" +
		`{"verdict": "agree" | "object", "findings": [{"text": "...", "file": "...", "line": 1, "criterion": "..."}]}` + "\n\n" +
		"`agree` has no findings. `object` has one finding or more, each with its `text`; `file`, `line` and `criterion` " +
		"say where it points and are left out where it points nowhere.\n")
	return b.String()
}

// revise is the step of a plan whose planner has findings to answer: the
// reviewer's of the last review, then the person's that are pending, in
// one findings file. The revision's result is accepted as a first result
// is. Once it is, the package is kept, each finding holds the planner's
// reply, the findings of the person the file carried are pending no
// longer, and the package is reviewed again, unless the round that
// objected was the last: then planning has ended as objected, with the
// replies the person will read beside the findings.
//
// A branch that moved since the package was accepted and holds another
// draft of it is what a revision left that completed before the daemon
// stopped and was not stored: it is taken as the revision's result, with
// no reply, in place of a second planner, as the draft step takes a
// first package. A plan with nothing to answer is reviewed as it is.
func (s *Service) revise(ctx context.Context, it item.Item, p Plan) error {
	rec, err := s.changes.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	// file is one entry of the findings file as the planner reads it.
	type file struct {
		ID        string `json:"id"`
		Source    string `json:"source"`
		Text      string `json:"text"`
		Criterion string `json:"criterion,omitempty"`
	}
	list := make([]file, 0, len(p.Findings)+len(p.Pending))
	for _, f := range p.Findings {
		list = append(list, file{ID: f.ID, Source: SourceReview, Text: f.Text, Criterion: f.Criterion})
	}
	for _, f := range p.Pending {
		list = append(list, file{ID: f.ID, Source: SourcePerson, Text: f.Text})
	}
	if len(list) == 0 {
		// The planner refuses a findings file that holds none.
		_, err := s.update(ctx, it, func(_ *event.Tx, p *Plan) error {
			if p.Phase == PhaseRevise && len(p.Findings)+len(p.Pending) == 0 {
				p.Phase = PhaseReview
			}
			return nil
		})
		return err
	}
	left, err := s.leftOnFork(ctx, it, p)
	if err != nil {
		return err
	}
	if left != nil {
		// Which of the person's findings that revision carried is not
		// known: they stay pending, and the next one is given them.
		return s.planned(ctx, it, session.RunResult{}, left, func(p *Plan, _ *accepted) { s.replied(p, nil, nil) })
	}
	if err := s.redraft(ctx, it, p); err != nil {
		return err
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	carried := slices.Clone(p.Pending)
	var got *accepted
	res, completed, err := s.run(ctx, sched.Request{Spec: session.Spec{
		Item: it.Number, Role: session.RolePlanner, Step: stepPlan, Fork: rec.Fork, Branch: rec.Branch,
		Prompt: "/af-spec " + p.PackageDir + " --unattended --findings {input:findings} --no-activate --result {result}",
		Inputs: map[string]string{"findings": string(raw)},
		Accept: func(ctx context.Context, res session.RunResult) error {
			a, err := s.accept(ctx, it, p.Number, res)
			got = a
			return err
		},
	}})
	if err != nil || !completed {
		return err
	}
	return s.planned(ctx, it, res, got, func(p *Plan, got *accepted) { s.replied(p, got.replies, carried) })
}

// redraftSubject is how the subject of the commit that returns a package
// to its draft starts; the package's name follows.
const redraftSubject = "chore: return package "

// redraft returns the package of the plan p to the draft that was
// accepted, where the item's branch holds it as anything but a draft: the
// planner revises a draft alone, and the branch of a plan that was
// re-opened holds its package activated, and implemented. The package's
// directory is made what it was at the accepted head, committed as
// nightshift and pushed to the branch; every other file of the branch
// stays as it is (ADR 06). A branch at the accepted head, one without the
// package and one with a draft of it are left alone, so a daemon that
// stopped after the push finds a draft and commits nothing again.
func (s *Service) redraft(ctx context.Context, it item.Item, p Plan) error {
	head, err := s.changes.Head(ctx, it.Number)
	if errors.Is(err, change.ErrNoBranch) || err == nil && head == p.Head {
		return nil
	}
	if err != nil {
		return err
	}
	rec, err := s.changes.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	dir, err := s.fork(ctx, rec, head)
	if err != nil {
		return fmt.Errorf("%s of %s: %w", rec.Branch, rec.Fork, err)
	}
	spec, err := afspec.LoadSpec(filepath.Join(dir, filepath.FromSlash(p.PackageDir)))
	if err != nil || spec.Status == statusDraft {
		return nil
	}
	clone, err := s.cloneAt(ctx, rec, head)
	if err != nil {
		return fmt.Errorf("%s of %s: %w", rec.Branch, rec.Fork, err)
	}
	name, quoted := path.Base(p.PackageDir), command.Quote(p.PackageDir)
	line := "git rm -r -q --ignore-unmatch -- " + quoted + " && git checkout " + command.Quote(p.Head) + " -- " + quoted +
		" && git commit -q -m " + command.Quote(redraftSubject+name+" to draft")
	if err := s.git(ctx, clone, line, "", committer...); err != nil {
		return fmt.Errorf("item %d: returning the package %s to its draft: %w", it.Number, name, err)
	}
	err = s.hub.WithPushToken(ctx, rec.Fork, func(token string) error {
		return s.git(ctx, clone, "git push -q "+command.Quote(rec.GitURL)+" "+command.Quote("HEAD:refs/heads/"+rec.Branch), token)
	})
	if err != nil {
		return fmt.Errorf("cannot push the package %s returned to its draft to %s of %s: %w", name, rec.Branch, rec.Fork, err)
	}
	return nil
}

// leftOnFork is the package a revision left on the item's branch without
// the plan p knowing of it, nil when there is none: the branch is at
// another commit than the accepted one, and holds there a draft of the
// item's package that passes the acceptance and whose text is not the
// kept one. An activated package is no revision's, which never
// activates, and a branch that moved without the package changing holds
// nothing to take.
func (s *Service) leftOnFork(ctx context.Context, it item.Item, p Plan) (*accepted, error) {
	head, err := s.changes.Head(ctx, it.Number)
	if errors.Is(err, change.ErrNoBranch) || err == nil && head == p.Head {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	got, err := s.onFork(ctx, it, p.Number)
	var refused *refusal
	if errors.As(err, &refused) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	kept, err := s.Kept(ctx, it.Number)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if got.status != statusDraft || maps.EqualFunc(got.pkg.Files, kept.Files, bytes.Equal) {
		return nil, nil
	}
	return got, nil
}

// replied stores what a revision's accepted result says of the findings
// of p: each finding of the last review holds the reply of its id, or
// that there is none, in the plan's findings and in its history; each
// finding of the person in carried, which the revision was given, joins
// the history with its reply and is pending no longer; and planning ends
// as objected when the round that objected was the last.
func (s *Service) replied(p *Plan, replies []reply, carried []Finding) {
	answer := func(f *Finding) {
		f.Action, f.Reply = "", noReply
		for _, r := range replies {
			if r.ID == f.ID {
				f.Action, f.Reply = r.Action, r.Text
			}
		}
	}
	for i := range p.Findings {
		answer(&p.Findings[i])
		for j := range p.History {
			if p.History[j].ID == p.Findings[i].ID {
				p.History[j] = p.Findings[i]
			}
		}
	}
	for _, f := range carried {
		// A finding the person added while the planner was at work was not
		// in its file and stays pending.
		answer(&f)
		p.History = append(p.History, f)
		p.Pending = slices.DeleteFunc(p.Pending, func(pending Finding) bool { return pending.ID == f.ID })
	}
	if p.Verdict == session.VerdictObject && p.Round >= s.rounds {
		p.Phase = PhaseEnded
	}
}

// AddFinding stores text as a finding of the person for the plan of the
// item n, with the next id p<n> of the item. It interrupts no session:
// the finding is pending until the planner's next revision, which is
// given every pending finding after the reviewer's, in the order they
// were added, and which is asked for also when the reviewer agrees. An
// empty text is ErrInvalid; an item that is not a defect or a change
// request in new, planning or awaiting_approval is ErrNotPlanning; an
// unknown number is the item service's error.
func (s *Service) AddFinding(ctx context.Context, n int64, text string) error {
	if strings.TrimSpace(text) == "" {
		return &failure{is: ErrInvalid, message: "a finding needs a text"}
	}
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	planned := it.Kind == item.KindDefect || it.Kind == item.KindChangeRequest
	if !planned || !slices.Contains([]string{item.StateNew, item.StatePlanning, item.StateAwaitingApproval}, it.State) {
		return &failure{is: ErrNotPlanning, message: fmt.Sprintf("item %d is a %s in %s: its plan takes no finding", n, it.Kind, it.State)}
	}
	_, err = s.update(ctx, it, func(_ *event.Tx, p *Plan) error {
		p.PersonFindings++
		p.Pending = append(p.Pending, Finding{ID: fmt.Sprintf("p%d", p.PersonFindings), Source: SourcePerson, Text: text})
		return nil
	})
	return err
}

// PendingFindings is the number of the findings of the person of the
// item n that no revision of its plan was given yet: every pending
// finding is the person's. An item with no plan has none.
func (s *Service) PendingFindings(ctx context.Context, n int64) (int, error) {
	p, err := s.Get(ctx, n)
	return len(p.Pending), err
}
