// Package review has every version of an item's change that passed its
// gate reviewed by a reviewer session, which shares nothing with the
// implementer but the fork. The reviewer's verdict is reported to the
// hub as a check, never as an approval: an agreement moves the item to
// landing, an objection sends its findings back to the implementer, and
// where the two do not come to terms the person is asked whose side
// they take.
package review

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// CheckName is the name of the check a reviewer's verdict on a version is
// reported to the hub as.
const CheckName = "nightshift-review"

// StepName is the name of the step every reviewer session is asked for.
const StepName = "review"

// Rounds is how many reviews of an item may object, with none that
// agreed between them, before the person is asked: the objections before
// it go back to the implementer.
const Rounds = 3

// agreed is the summary of the check of a version the reviewer agreed
// with.
const agreed = "reviewer agrees"

// The errors of the accept function for an objection the implementer
// could not act on.
var (
	// errPlace refuses an objection one of whose findings says neither
	// where it is nor which criterion it is about.
	errPlace = errors.New("finding names no file and line and no criterion")
	// errText refuses an objection one of whose findings says nothing: the
	// implementation takes no finding without a text, so the objection
	// could never be sent back.
	errText = errors.New("finding has no text")
)

// notGated is the reason an item moves back to implementing for whose
// change has a current version no gate passed on.
const notGated = "version %d is not gated"

// Scheduler is what the service asks of the scheduler: the reviewer
// sessions, and a place for its step.
type Scheduler interface {
	RunSession(ctx context.Context, req sched.Request) (session.RunResult, error)
	RegisterStep(state string, fn sched.StepFunc)
}

// Config is what a Service works with.
type Config struct {
	Hub     *hub.Client
	Items   *item.Service
	Inbox   *inbox.Inbox
	Changes *change.Service
	// Impl holds the versions, their gates and their reviews, reports
	// the checks and takes the findings back.
	Impl *impl.Service
	// Sessions runs the reviewer sessions.
	Sessions Scheduler
	// Logger takes what an answer's handler could not do; nil discards
	// it.
	Logger io.Writer
}

// Service reviews the items that are reviewing. Its methods are safe for
// concurrent use.
type Service struct {
	hub      *hub.Client
	items    *item.Service
	inbox    *inbox.Inbox
	changes  *change.Service
	impl     *impl.Service
	sessions Scheduler
	logger   io.Writer

	// opening makes the disagreement decisions be opened one at a time.
	opening sync.Mutex
}

// New returns the service over c, and makes it what follows a report of
// the review's check once the hub took it: a verdict moves an item only
// when the hub holds it.
func New(c Config) *Service {
	s := &Service{hub: c.Hub, items: c.Items, inbox: c.Inbox, changes: c.Changes, impl: c.Impl, sessions: c.Sessions, logger: c.Logger}
	if s.logger == nil {
		s.logger = io.Discard
	}
	s.impl.OnReported(CheckName, s.reported)
	return s
}

// RegisterSteps registers the service's step of the state reviewing with
// the scheduler. Without it the service reviews nothing by itself.
func (s *Service) RegisterSteps() { s.sessions.RegisterStep(item.StateReviewing, s.Step) }

// Step is the step of an item that is reviewing; an item in another
// state, or one that waits on the person, is left as it is. What it does
// is decided from the hub's change and what is stored of its versions:
// a fork the hub no longer has is restored; a check report the hub has
// not taken is sent, and what follows its verdict done, before anything
// else; a current version no gate passed on, one a person pushed
// meanwhile or one of a change that replaced the item's, sends the item
// back to implementing, where it is evaluated and gated; a verdict that
// is stored and not reported is reported; and any other version gets a
// reviewer session. An answer that was kept while the item was paused,
// and that its resume did not carry out, is carried out before all of it.
// While the hub is not available nothing is done.
func (s *Service) Step(ctx context.Context, it item.Item) error {
	n := it.Number
	carried, err := s.impl.CarryOutKept(ctx, n)
	if err != nil {
		return err
	}
	if carried > 0 {
		// An answer may have moved the item, or ended it.
		if it, err = s.items.Get(ctx, n); err != nil {
			return err
		}
	}
	if it.State != item.StateReviewing || it.WaitingOn != nil || !s.hub.Available(hub.Worker) {
		return nil
	}
	if err := s.impl.RestoreFork(ctx, n); err != nil {
		return err
	}
	left, err := s.impl.SendReports(ctx, n)
	if err != nil || left > 0 {
		return err
	}
	// The restore, or what followed a report, may have moved the item or
	// asked the person.
	if it, err = s.items.Get(ctx, n); err != nil || it.State != item.StateReviewing || it.WaitingOn != nil {
		return err
	}
	v, err := s.impl.Version(ctx, n)
	if errors.Is(err, impl.ErrNoChange) || errors.Is(err, change.ErrNotFound) {
		_, err = s.items.Transition(ctx, n, item.StateImplementing, "the item has no change to review")
		return err
	}
	if err != nil {
		return err
	}
	gate, err := s.impl.GateOf(ctx, n, v.Change, v.Number)
	if err != nil {
		return err
	}
	if !gate.Passed {
		_, err := s.items.Transition(ctx, n, item.StateImplementing, fmt.Sprintf(notGated, v.Number))
		return err
	}
	rv, reviewed, err := s.reviewOf(ctx, n, v.Change, v.Number)
	if err != nil {
		return err
	}
	if reviewed {
		// A verdict the person was asked about is theirs to settle; any
		// other was stored by a step that could not report it.
		if rv.Decision != 0 {
			return nil
		}
		return s.report(ctx, n, rv)
	}
	return s.review(ctx, it, v, gate)
}

// review asks for the reviewer session of the version v of the item it's
// change, which passed the gate gate, and deals with its verdict. The
// session gets a clone of its own of the fork at the version's head, by
// naming the commit and no branch, and a token that only reads. A session
// that was not started or did not complete ends the step, which is
// called again. The verdict of one that completed is stored with the
// version before it is reported, so that a step after a restart reports
// it and asks for no second review; a verdict on a version that is not
// the current one any more is dropped, and the item left to its next
// step, which sends the newer version to its gate.
func (s *Service) review(ctx context.Context, it item.Item, v impl.Version, gate impl.Gate) error {
	n := it.Number
	rec, err := s.changes.Get(ctx, n)
	if err != nil {
		return err
	}
	prompt, err := s.prompt(ctx, n, v, gate)
	if err != nil {
		return err
	}
	class, err := s.impl.Class(ctx, n)
	if err != nil {
		return err
	}
	res, err := s.sessions.RunSession(ctx, sched.Request{Class: class, Spec: session.Spec{
		Item: n, Role: session.RoleReviewer, Step: StepName, Fork: rec.Fork, Commit: v.HeadSHA, Prompt: prompt, Accept: accept,
	}})
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, sched.ErrNotStarted):
		return nil
	case err != nil:
		return err
	}
	if res.Outcome != session.Completed || res.Verdict == nil {
		return nil
	}
	now, err := s.impl.Version(ctx, n)
	if err != nil {
		return err
	}
	if now.Change != v.Change || now.Number != v.Number {
		return nil
	}
	rv := impl.Review{Change: v.Change, Version: v.Number, Verdict: res.Verdict.Verdict}
	for _, f := range res.Verdict.Findings {
		rv.Findings = append(rv.Findings, impl.Finding{Source: impl.SourceReview, Text: f.Text, File: f.File, Line: f.Line, Criterion: f.Criterion})
	}
	if err := s.impl.StoreReview(ctx, n, rv.Change, rv.Version, rv.Verdict, rv.Findings); err != nil {
		return err
	}
	return s.report(ctx, n, rv)
}

// accept is the accept function of a reviewer session. An agreement is
// taken with findings of any form: they are remarks. An objection is
// refused when one of its findings has no text, or names neither a file
// with a line nor a criterion, and the session fails with that as its
// reason; so is a session without a verdict, or with one that is neither.
func accept(_ context.Context, res session.RunResult) error {
	if res.Verdict == nil {
		return errors.New("no verdict")
	}
	switch res.Verdict.Verdict {
	case session.VerdictAgree:
		return nil
	case session.VerdictObject:
	default:
		return fmt.Errorf("the verdict is %q, want %s or %s", res.Verdict.Verdict, session.VerdictAgree, session.VerdictObject)
	}
	for _, f := range res.Verdict.Findings {
		if strings.TrimSpace(f.Text) == "" {
			return errText
		}
		if (f.File == "" || f.Line <= 0) && strings.TrimSpace(f.Criterion) == "" {
			return errPlace
		}
	}
	return nil
}

// reviewOf is the review stored for the version of the change of the
// item n, and whether there is one.
func (s *Service) reviewOf(ctx context.Context, n, change int64, version int) (impl.Review, bool, error) {
	all, err := s.impl.Reviews(ctx, n)
	if err != nil {
		return impl.Review{}, false, err
	}
	for _, r := range all {
		if r.Change == change && r.Version == version {
			return r, true, nil
		}
	}
	return impl.Review{}, false, nil
}

// report reports the stored review rv of the item n to the hub as the
// check of its version: passed for an agreement, failed for an objection,
// with how many findings it has and their texts. What follows the
// verdict is done once the hub took the report; a report the hub does
// not take is the error, and is sent again at the item's next step. A
// review of a version that is not the current one any more is not
// reported: the item's next step finds a version no gate passed on.
func (s *Service) report(ctx context.Context, n int64, rv impl.Review) error {
	status, summary := hub.CheckPassed, agreed
	if rv.Verdict != session.VerdictAgree {
		lines := []string{fmt.Sprintf("reviewer objects: %d findings", len(rv.Findings))}
		for _, f := range rv.Findings {
			lines = append(lines, f.Text)
		}
		status, summary = hub.CheckFailed, strings.Join(lines, "\n")
	}
	err := s.impl.ReportCheckOn(ctx, n, rv.Change, rv.Version, CheckName, status, summary)
	if errors.Is(err, impl.ErrStale) {
		return nil
	}
	return err
}

// reported is what follows the review's check of the item n once the hub
// took its report r. A check that passed, by the reviewer's agreement or
// by the person's word, moves the item to landing. One that failed sends
// the findings of the version's review back to the implementer, named
// after the version so that a call repeated after a restart stores them
// once; from the objection that makes Rounds without an agreement on,
// nothing is sent back and the person is asked. An item that is not
// reviewing any more was moved by an earlier call.
func (s *Service) reported(ctx context.Context, n int64, r impl.Report) error {
	it, err := s.items.Get(ctx, n)
	if err != nil || it.State != item.StateReviewing {
		return err
	}
	switch r.Status {
	case hub.CheckPassed:
		_, err := s.items.Transition(ctx, n, item.StateLanding, fmt.Sprintf("review passed on version %d", r.Version))
		return err
	case hub.CheckFailed:
	default:
		return nil
	}
	rv, reviewed, err := s.reviewOf(ctx, n, r.Change, r.Version)
	if err != nil || !reviewed || rv.Decision != 0 {
		return err
	}
	count, err := s.impl.Objections(ctx, n)
	if err != nil {
		return err
	}
	if count >= Rounds {
		return s.disagree(ctx, it, rv, count)
	}
	findings := make([]impl.Finding, len(rv.Findings))
	for i, f := range rv.Findings {
		f.ID = fmt.Sprintf("review-%d-%d-%d", rv.Change, rv.Version, i+1)
		findings[i] = f
	}
	if err := s.impl.Rework(ctx, n, findings); err != nil && !errors.Is(err, impl.ErrState) {
		return err
	}
	return nil
}
