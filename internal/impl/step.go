package impl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// The verdicts of the gate on a version, as they are stored with it.
const (
	gatePassed = "passed"
	gateFailed = "failed"
)

// advance does what the implementing item n needs next, and then what it
// needs after that, until there is nothing it can do: a session did not
// complete, a decision of the item is open, the item left implementing,
// or what was done changed nothing. What it does is decided each time
// from the hub's change, the package at its head and what the store holds
// of the item, never from where an earlier call stopped: a call after a
// restart, a resume or a version a person pushed does what a first call
// would. While the hub is not available nothing is done.
func (s *Service) advance(ctx context.Context, n int64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		it, err := s.items.Get(ctx, n)
		if err != nil {
			return err
		}
		if it.State != item.StateImplementing || it.WaitingOn != nil || !s.hub.Available(hub.Worker) {
			return nil
		}
		on, err := s.next(ctx, it)
		if err != nil || !on {
			return err
		}
	}
}

// next does the first thing the implementing item it needs, and reports
// whether the step goes on to the one after it. In this order: a fork the
// hub no longer has is restored; a check report the hub has not taken is
// sent, and what follows its verdict done; a change that is still a draft
// is set open, and the overlaps of a gated version the hub could not be
// read for are read; an item without a change, or
// whose package has a task to do at the change's head, gets the session
// that implements the package, and its findings wait for the rework
// after it, which a package with an open task would refuse; findings that
// wait start a rework; a version that is not evaluated is evaluated; a
// version without a verdict of the gate is gated; and an item whose
// current version passed the gate moves to reviewing. A version whose
// gate failed is not gated again: it waits for the rework its finding
// starts.
func (s *Service) next(ctx context.Context, it item.Item) (bool, error) {
	n := it.Number
	if err := s.RestoreFork(ctx, n); err != nil {
		return false, err
	}
	open, err := s.unsettled(ctx, n)
	if err != nil {
		return false, err
	}
	if open > 0 {
		if err := s.report(ctx, n); err != nil {
			return false, err
		}
		// A report the hub still has not taken is sent at the next call.
		left, err := s.unsettled(ctx, n)
		return left < open, err
	}
	dir, err := s.packageDir(ctx, it)
	if err != nil {
		return false, err
	}
	rec, err := s.changes.Get(ctx, n)
	if errors.Is(err, change.ErrNotFound) {
		rec, err = s.changes.EnsureFork(ctx, n)
	}
	if err != nil {
		return false, err
	}
	if rec.Change == 0 {
		return s.begin(ctx, it, rec, dir, 0)
	}
	ch, err := s.hub.Change(ctx, rec.Workspace, rec.Change)
	if err != nil {
		return false, err
	}
	// The change of an implementing item is meant to land. One the accept
	// function opened and could not set open is still a draft here, with
	// nothing left for a session to do.
	if ch.State == hub.ChangeDraft {
		if ch, err = s.hub.SetChangeState(ctx, rec.Workspace, rec.Change, hub.ChangeOpen); err != nil {
			return false, s.refusal(ctx, n, err)
		}
	}
	if v, err := s.version(ctx, n, ch.Number, ch.Version); err != nil {
		return false, err
	} else if v.gate != "" && !v.overlaps {
		// The hub did not answer when the gate of this version had run.
		if err := s.noteOverlaps(ctx, n, it.Thread, ch.Number, ch.Version); err != nil {
			return false, err
		}
	}
	// A package that does not load at the head has its tasks to do as one
	// that has them open: the session that is refused for it twice takes
	// it to the person.
	spec, err := s.LoadPackage(ctx, rec.Workspace, ch.HeadSHA, dir)
	if err != nil && !errors.Is(err, ErrPackage) {
		return false, err
	}
	if err != nil || !spec.IsFinished() {
		return s.implement(ctx, n, rec, dir, ch.Version)
	}
	waiting, err := s.Waiting(ctx, n)
	if err != nil {
		return false, err
	}
	if len(waiting) > 0 {
		return s.rework(ctx, it, rec, dir, ch, waiting)
	}
	v, err := s.version(ctx, n, ch.Number, ch.Version)
	if err != nil {
		return false, err
	}
	switch {
	case !v.evaluated:
		return s.evaluated(ctx, n, ch)
	case v.gate == "":
		if v.blocked != 0 {
			// A version a rule blocks can never land: it gets no gate, and
			// waits for the rework the person's answer starts.
			return false, nil
		}
		if err := s.gate(ctx, n, ch); err != nil {
			return false, err
		}
		// A gate that left no verdict is run at the next call.
		v, err = s.version(ctx, n, ch.Number, ch.Version)
		return v.gate != "", err
	case v.gate == gatePassed:
		_, err := s.items.Transition(ctx, n, item.StateReviewing, fmt.Sprintf("gate passed on version %d", ch.Version))
		return false, err
	}
	return false, nil
}

// begin asks for the session of the item it that has the version of the
// change of rec, 0 for none, to work on: an item with no change that uses
// the package of another item, whose package is implemented already, is
// given the findings that wait for it as a rework; any other is asked to
// implement its package.
func (s *Service) begin(ctx context.Context, it item.Item, rec change.Record, dir string, version int) (bool, error) {
	if rec.Change == 0 {
		used, err := s.usedPackage(ctx, it.Number)
		if err != nil {
			return false, err
		}
		waiting, err := s.Waiting(ctx, it.Number)
		if err != nil {
			return false, err
		}
		if used != "" && len(waiting) > 0 {
			return s.rework(ctx, it, rec, dir, hub.Change{}, waiting)
		}
	}
	return s.implement(ctx, it.Number, rec, dir, version)
}

// implement asks for the implementer session that implements the package
// in dir of the item n on the branch of its fork, which rec names, and
// reports whether the step goes on. version is the version the item's
// change has, 0 for an item without a change. The findings of the person
// that wait, such as a note, are given to it beside the package in the
// input notes, one file as a rework's findings are, which it must follow;
// its accept takes them out of the waiting ones. The other findings wait
// for the rework after it (ADR 11).
func (s *Service) implement(ctx context.Context, n int64, rec change.Record, dir string, version int) (bool, error) {
	waiting, err := s.Waiting(ctx, n)
	if err != nil {
		return false, err
	}
	var notes []Finding
	var ids []string
	for _, f := range waiting {
		if f.Source == SourcePerson {
			notes = append(notes, f)
			ids = append(ids, f.ID)
		}
	}
	spec := session.Spec{
		Item: n, Role: session.RoleImplementer, Step: StepName, Fork: rec.Fork, Branch: rec.Branch,
		Prompt: "/af-impl " + dir + " --unattended --no-merge --result {result}",
		Accept: func(ctx context.Context, res session.RunResult) error { return s.accept(ctx, n, res, ids) },
	}
	if len(notes) > 0 {
		file, err := json.Marshal(notes)
		if err != nil {
			return false, err
		}
		spec.Prompt += "\nFindings of the person, each of which must be followed: {input:notes}"
		spec.Inputs = map[string]string{"notes": string(file)}
	}
	return s.session(ctx, n, dir, rec.Change, version, spec)
}

// accepted does what follows the accept of an implementer session of the
// item n, while the result document the accept function kept is still
// there: the open items it names become linked items, and the document is
// forgotten. It is called by the step that asked for the session, and
// first of all by the next step where a daemon stopped before that: the
// session is recorded as completed by then, and nothing else would read
// its result again. An item whose session was accepted has had a session
// start, so one that is still ready is moved as the start of its session
// moves it. A document whose open items cannot be read is forgotten with
// the error: what a session wrote of itself holds no item up.
func (s *Service) accepted(ctx context.Context, n int64) error {
	result, kept, err := s.keptResult(ctx, n)
	if err != nil || !kept {
		return err
	}
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	if it.State == item.StateReady {
		// A move that is refused was made by the event's reader meanwhile.
		if _, err := s.items.Transition(ctx, n, item.StateImplementing, startReason); err != nil && !errors.Is(err, item.ErrTransition) {
			return err
		}
	}
	if err := s.HandleResult(ctx, n, result); err != nil {
		if errors.Is(err, errOpenItems) {
			return errors.Join(err, s.forgetResult(ctx, n))
		}
		return err
	}
	return s.forgetResult(ctx, n)
}

// implemented is what follows an implementer session of the item n that
// completed, and so was accepted: the open items its result names become
// linked items, and the version it pushed is evaluated. It reports whether
// the step goes on; the step that follows is the one of an implementing
// item.
func (s *Service) implemented(ctx context.Context, n int64) (bool, error) {
	if err := s.accepted(ctx, n); err != nil {
		return false, err
	}
	rec, err := s.changes.Get(ctx, n)
	if err != nil {
		return false, err
	}
	ch, err := s.hub.Change(ctx, rec.Workspace, rec.Change)
	if err != nil {
		return false, err
	}
	return s.evaluated(ctx, n, ch)
}

// evaluated evaluates the current version of the change ch of the item n
// and reports whether the step goes on: an evaluation that did not note
// the version as evaluated is made again at the next call.
func (s *Service) evaluated(ctx context.Context, n int64, ch hub.Change) (bool, error) {
	if err := s.evaluate(ctx, n, ch); err != nil {
		return false, err
	}
	v, err := s.version(ctx, n, ch.Number, ch.Version)
	return v.evaluated, err
}
