package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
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
	if res.Verdict == nil {
		return fmt.Errorf("item %d: the review %s of its plan completed without a verdict", it.Number, res.ID)
	}
	verdict := *res.Verdict
	if verdict.Verdict != session.VerdictAgree && verdict.Verdict != session.VerdictObject {
		return fmt.Errorf("item %d: the review %s of its plan has the verdict %q", it.Number, res.ID, verdict.Verdict)
	}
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
// where the package lies, the findings of the review before with what
// the planner replied, and the verdict the session service reads from the
// reviewer's last message.
func brief(it item.Item, p Plan) string {
	var b strings.Builder
	b.WriteString("Review the plan of a work item: the spec package in `" + p.PackageDir + "` of this repository, at the commit checked out.\n" +
		"You did not write it. Read it against the item's text: does the package specify what the text asks for, all of it and nothing else, " +
		"and could it be implemented and checked as it is written?\n\n" +
		"## The item's text\n\n" + textOf(it) + "\n\n" +
		"## The package\n\n`" + p.PackageDir + "`\n\n")
	if len(p.Findings) > 0 {
		b.WriteString("## The findings of the review before\n\nThe planner revised the package for them. Each is given with its id and the planner's reply.\n\n")
		for _, f := range p.Findings {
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
// is. Once it is, the package is kept, each finding of the review holds
// the planner's reply, the findings of the person the file carried are
// pending no longer, and the package is reviewed again, unless the round
// that objected was the last: then planning has ended as objected, with
// the replies the person will read beside the findings.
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
	var carried []string
	for _, f := range p.Pending {
		list = append(list, file{ID: f.ID, Source: SourcePerson, Text: f.Text})
		carried = append(carried, f.ID)
	}
	if len(list) == 0 {
		// The planner refuses a findings file that holds none.
		return fmt.Errorf("item %d: its plan is to be revised and has no finding", it.Number)
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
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
	return s.planned(ctx, it, res, got, func(p *Plan, got *accepted) {
		for i := range p.Findings {
			f := &p.Findings[i]
			f.Action, f.Reply = "", noReply
			for _, r := range got.replies {
				if r.ID == f.ID {
					f.Action, f.Reply = r.Action, r.Text
				}
			}
		}
		// A finding the person added while the planner was at work was not
		// in its file and stays pending.
		p.Pending = slices.DeleteFunc(p.Pending, func(f Finding) bool { return slices.Contains(carried, f.ID) })
		if p.Verdict == session.VerdictObject && p.Round >= s.rounds {
			p.Phase = PhaseEnded
		}
	})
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
