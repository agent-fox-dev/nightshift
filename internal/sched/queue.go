package sched

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// Class gives a request its place in the start order.
type Class int

const (
	// ClassItem, the zero Class, takes the place its item's state gives.
	ClassItem Class = iota
	// ClassRepair goes before every other request.
	ClassRepair
)

// Request is a session a step asks for, and its class.
type Request struct {
	session.Spec
	Class Class
}

// ErrNotStarted is the error of a request that was refused rather than
// held: one at its item's limit of sessions, or one a start check failed.
var ErrNotStarted = errors.New("the session was not started")

// ErrStopped is the error of a request asked, or still waiting, once the
// scheduler was stopped.
var ErrStopped = errors.New("the scheduler has stopped")

// The ranks of the start order, first to last. A session of a scope,
// which belongs to no item, comes after the ready items' in the order it
// was asked.
const (
	rankRepair = iota
	rankWorking
	rankReady
	rankScope
	rankOther
)

// request is a Request while it waits and while its session runs, and
// how it was let go.
type request struct {
	Request
	seq   int64
	asked time.Time
	// rank and key are its place in the start order, set at each pass
	// from its item as the pass read it.
	rank int
	key  time.Time
	// reason is what it waits for.
	reason string
	// start is closed once it took a place, or failed with err.
	start   chan struct{}
	started bool
	err     error
	// cancel ends the context its session runs with, and done is closed
	// once its session has returned: what ends an item's sessions ends
	// one that took its place a moment before, too.
	cancel context.CancelFunc
	done   chan struct{}
}

// before reports whether r starts before o.
func (r *request) before(o *request) bool {
	return cmp.Or(cmp.Compare(r.rank, o.rank), r.key.Compare(o.key), cmp.Compare(r.seq, o.seq)) < 0
}

// place sets r's rank and key from its class and its item it.
func (r *request) place(it item.Item, known bool) {
	switch {
	case r.scoped():
		r.rank, r.key = rankScope, r.asked
	case r.Class == ClassRepair:
		r.rank, r.key = rankRepair, r.asked
	case !known:
		r.rank, r.key = rankOther, time.Time{}
	case it.State == item.StateImplementing || it.State == item.StateReviewing:
		r.rank, r.key = rankWorking, r.asked
	case it.State == item.StateReady:
		r.rank, r.key = rankReady, it.StateSince
	default:
		r.rank, r.key = rankOther, it.CreatedAt
	}
}

// scoped reports whether r is a session of a scope, which belongs to no
// item.
func (r *request) scoped() bool { return r.Scope.Key != "" }

// startCheck asks whether r may start now. A non-empty wait holds it with
// that reason; a non-nil fail ends it with that error instead.
type startCheck func(ctx context.Context, r *request, it item.Item) (wait string, fail error)

// RunSession asks for the session req, waits for its turn, runs it and
// returns how it ended; a failed or completed session counts for its
// item's step. A session of a scope, which belongs to no item, waits only
// for a place, the hub, its workspace's pause flag and daily limit; no
// start guard is asked about it, it counts no failure and opens no
// decision, and its tokens count toward its workspace's day. A request whose ctx ends before it started returns ctx's
// error and takes no place. An implementer or reviewer session of an item
// at its limit of sessions is not started: RunSession returns
// ErrNotStarted, and a session_limit decision asks the person. A request
// of an item that is done or abandoned, or being abandoned, returns
// ErrNotStarted, and one asked or waiting once the scheduler stopped
// ErrStopped.
func (s *Scheduler) RunSession(ctx context.Context, req Request) (session.RunResult, error) {
	if err := ctx.Err(); err != nil {
		return session.RunResult{}, err
	}
	if err := s.refused(req.Item); err != nil {
		return session.RunResult{}, err
	}
	reserved := false
	if req.Scope.Key == "" {
		var err error
		if reserved, err = s.checkSessionLimit(ctx, req.Spec); err != nil {
			return session.RunResult{}, err
		}
	}
	// The request's turn at its item's limit is given back once its
	// session is counted in the history, or will never be.
	settle := func(id string) {
		if reserved {
			s.unreserve(req.Item, id)
		}
	}
	running, cancel := context.WithCancel(ctx)
	defer cancel()
	s.mu.Lock()
	if err := s.refusedLocked(req.Item); err != nil {
		s.mu.Unlock()
		settle("")
		return session.RunResult{}, err
	}
	s.seq++
	r := &request{Request: req, seq: s.seq, asked: s.c.Clock(), reason: ReasonPlace, start: make(chan struct{}),
		cancel: cancel, done: make(chan struct{})}
	s.queue = append(s.queue, r)
	s.mu.Unlock()
	s.Wake()

	select {
	case <-r.start:
	case <-ctx.Done():
	}
	s.mu.Lock()
	if !r.started && r.err == nil {
		s.dequeue(r)
		s.mu.Unlock()
		settle("")
		return session.RunResult{}, ctx.Err()
	}
	if r.err != nil {
		s.mu.Unlock()
		settle("")
		return session.RunResult{}, r.err
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.running--
		delete(s.active, r)
		s.end()
		stopped := s.stopped
		s.mu.Unlock()
		close(r.done)
		if !stopped {
			s.Wake()
		}
	}()
	// A request let go as its context ended, or whose item was held or
	// the scheduler stopped as it took its place, gives the place back at
	// once.
	if err := running.Err(); err != nil {
		settle("")
		if ctx.Err() == nil && s.base.Err() != nil {
			err = ErrStopped
		}
		return session.RunResult{}, err
	}
	res, err := s.c.Runner.Run(running, req.Spec)
	settle(res.ID)
	if err != nil {
		return res, err
	}
	if req.Scope.Key == "" {
		s.count(req.Spec, res)
	}
	return res, nil
}

// refused is the error of a request of the item n that cannot be asked:
// ErrStopped once the scheduler stopped, ErrNotStarted for an item that
// is done or abandoned, or being abandoned.
func (s *Scheduler) refused(n int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refusedLocked(n)
}

// refusedLocked is refused with s.mu held.
func (s *Scheduler) refusedLocked(n int64) error {
	switch {
	case s.stopped:
		return ErrStopped
	case s.goneLocked(n):
		return ErrNotStarted
	}
	return nil
}

// dequeue removes r from the queue; s.mu is held.
func (s *Scheduler) dequeue(r *request) {
	s.queue = slices.DeleteFunc(s.queue, func(q *request) bool { return q == r })
}

// startRequests lets the waiting requests go in the start order while a
// place is free and every start check allows them; the others keep
// waiting, each with its reason. Every check is asked at each pass, also
// for a request that has no place. The places that are free are counted
// once, before the first check: one that becomes free during the pass is
// taken in the next, which the session's end wakes, so that it goes to
// the first in the order and not to the one the pass happens to look at.
func (s *Scheduler) startRequests(ctx context.Context, items map[int64]item.Item, available bool) {
	s.mu.Lock()
	waiting := slices.Clone(s.queue)
	for _, r := range waiting {
		it, ok := items[r.Item]
		r.place(it, ok)
	}
	slices.SortFunc(waiting, func(a, b *request) int {
		if a.before(b) {
			return -1
		}
		return 1
	})
	free := s.c.MaxParallel - s.running
	checks, scopeChecks := s.checks(), s.scopeChecks()
	s.mu.Unlock()

	for _, r := range waiting {
		var it item.Item
		wait, fail := ReasonHub, error(nil)
		switch {
		case available && r.scoped():
			it, wait, fail = s.checkScope(ctx, r, scopeChecks)
		case available:
			it, wait, fail = s.check(ctx, r, checks)
		}
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		if !slices.Contains(s.queue, r) {
			s.mu.Unlock()
			continue
		}
		// The item may have been abandoned or paused since its checks
		// were asked: both are looked at again as the request takes its
		// place, under the lock they are set with.
		switch {
		case fail == nil && wait == "" && s.goneLocked(r.Item):
			fail = ErrNotStarted
		case fail == nil && wait == "" && s.heldLocked(it):
			wait = ReasonPaused
		}
		switch {
		case fail != nil:
			s.dequeue(r)
			r.err = fail
			close(r.start)
		case wait != "":
			r.reason = wait
		case free > 0 && s.begin():
			free--
			s.dequeue(r)
			s.running++
			s.active[r] = struct{}{}
			r.started = true
			close(r.start)
		default:
			r.reason = ReasonPlace
		}
		s.mu.Unlock()
	}
}

// check reads the item of r as it is now and asks checks about it, in
// order, up to the first that holds or refuses r.
func (s *Scheduler) check(ctx context.Context, r *request, checks []startCheck) (it item.Item, wait string, fail error) {
	it, err := s.c.Items.Get(ctx, r.Item)
	switch {
	case errors.Is(err, item.ErrNotFound):
		it = item.Item{Number: r.Item}
	case err != nil:
		return it, firstLine(err.Error()), nil
	}
	for _, check := range checks {
		if wait, fail = check(ctx, r, it); wait != "" || fail != nil {
			break
		}
	}
	return it, wait, fail
}

// checkScope asks checks about the scoped request r, in order, up to the
// first that holds or refuses it, with an item of no number in the
// scope's workspace in the stead of the item it does not have.
func (s *Scheduler) checkScope(ctx context.Context, r *request, checks []startCheck) (it item.Item, wait string, fail error) {
	it = item.Item{Workspace: r.Scope.Workspace}
	for _, check := range checks {
		if wait, fail = check(ctx, r, it); wait != "" || fail != nil {
			break
		}
	}
	return it, wait, fail
}

// scopeChecks are the start checks of a session of a scope: its
// workspace's pause flag and daily limit.
func (s *Scheduler) scopeChecks() []startCheck {
	return []startCheck{s.pausedCheck, s.dailyLimitCheck}
}

// checks are the start checks a request passes before it takes a place,
// in order: its item is not done or abandoned, no pause holds it, no
// decision of it is open, none is answered and not carried out yet, its
// workspace's daily limit, then the guards; s.mu is held.
func (s *Scheduler) checks() []startCheck {
	checks := []startCheck{endedCheck, s.pausedCheck, waitsOnDecision, s.pendingCheck, s.dailyLimitCheck}
	for _, g := range s.guards {
		checks = append(checks, s.guardCheck(g))
	}
	return checks
}

// endedCheck refuses a session of an item that is done or abandoned.
func endedCheck(_ context.Context, _ *request, it item.Item) (string, error) {
	if ended(it) {
		return "", fmt.Errorf("%w: item %d is %s", ErrNotStarted, it.Number, it.State)
	}
	return "", nil
}

// waitsOnDecision holds a session of an item while a decision of the
// item is open: what the person answers decides whether it goes on.
func waitsOnDecision(_ context.Context, _ *request, it item.Item) (string, error) {
	if it.WaitingOn != nil {
		return "the answer to decision " + strconv.FormatInt(it.WaitingOn.ID, 10), nil
	}
	return "", nil
}

// pendingCheck holds a session of an item while an answer to one of the
// scheduler's decisions of it is not carried out yet: the answer may
// abandon the item, or start its step's count again. Answers that cannot
// be read hold it too, with the error's first line.
func (s *Scheduler) pendingCheck(ctx context.Context, _ *request, it item.Item) (string, error) {
	pending, err := s.pendingAnswers(ctx, it.Number)
	if err != nil {
		return firstLine(err.Error()), nil
	}
	if id, ok := pending[it.Number]; ok {
		return "the carrying out of decision " + strconv.FormatInt(id, 10), nil
	}
	return "", nil
}

// guardCheck is the start check of the guard g. A guard that panics
// refuses, as one that fails does, and the panic is written to the log.
func (s *Scheduler) guardCheck(g namedGuard) startCheck {
	return func(ctx context.Context, _ *request, it item.Item) (wait string, _ error) {
		defer func() {
			if v := recover(); v != nil {
				wait = firstLine(fmt.Sprintf("the start guard %s panicked: %v", g.name, v))
				fmt.Fprintf(s.c.Logger, "item %d: %s\n", it.Number, wait)
			}
		}()
		allowed, reason, err := g.guard(ctx, it)
		switch {
		case err != nil:
			return firstLine(err.Error()), nil
		case allowed:
			return "", nil
		case reason == "":
			return fmt.Sprintf("the start guard %s", g.name), nil
		default:
			return reason, nil
		}
	}
}
