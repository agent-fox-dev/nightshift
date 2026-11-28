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

// The ranks of the start order, first to last.
const (
	rankRepair = iota
	rankWorking
	rankReady
	rankOther
)

// request is a Request while it waits, and how it was let go.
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
}

// before reports whether r starts before o.
func (r *request) before(o *request) bool {
	return cmp.Or(cmp.Compare(r.rank, o.rank), r.key.Compare(o.key), cmp.Compare(r.seq, o.seq)) < 0
}

// place sets r's rank and key from its class and its item it.
func (r *request) place(it item.Item, known bool) {
	switch {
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

// startCheck asks whether r may start now. A non-empty wait holds it with
// that reason; a non-nil fail ends it with that error instead.
type startCheck func(ctx context.Context, r *request, it item.Item) (wait string, fail error)

// RunSession asks for the session req, waits for its turn, runs it and
// returns how it ended; a failed or completed session counts for its
// item's step. A request whose ctx ends before it started returns ctx's
// error and takes no place. An implementer or reviewer session of an item
// at its limit of sessions is not started: RunSession returns
// ErrNotStarted, and a session_limit decision asks the person.
func (s *Scheduler) RunSession(ctx context.Context, req Request) (session.RunResult, error) {
	if err := ctx.Err(); err != nil {
		return session.RunResult{}, err
	}
	if err := s.checkSessionLimit(ctx, req.Spec); err != nil {
		return session.RunResult{}, err
	}
	s.mu.Lock()
	if s.base.Err() != nil {
		s.mu.Unlock()
		return session.RunResult{}, ErrStopped
	}
	s.seq++
	r := &request{Request: req, seq: s.seq, asked: s.c.Clock(), reason: ReasonPlace, start: make(chan struct{})}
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
		return session.RunResult{}, ctx.Err()
	}
	if r.err != nil {
		s.mu.Unlock()
		return session.RunResult{}, r.err
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.running--
		s.mu.Unlock()
		s.Wake()
	}()
	// A request let go as its context ended takes its place back at once.
	if err := ctx.Err(); err != nil {
		return session.RunResult{}, err
	}
	res, err := s.c.Runner.Run(ctx, req.Spec)
	if err != nil {
		return res, err
	}
	s.count(req.Spec, res)
	return res, nil
}

// dequeue removes r from the queue; s.mu is held.
func (s *Scheduler) dequeue(r *request) {
	s.queue = slices.DeleteFunc(s.queue, func(q *request) bool { return q == r })
}

// startRequests lets the waiting requests go in the start order while a
// place is free and every start check allows them; the others keep
// waiting, each with its reason. Every check is asked at each pass, also
// for a request that has no place.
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
	checks := s.checks()
	s.mu.Unlock()

	for _, r := range waiting {
		it, ok := items[r.Item]
		if !ok {
			it = item.Item{Number: r.Item}
		}
		wait, fail := ReasonHub, error(nil)
		if available {
			wait = ""
			for _, check := range checks {
				if wait, fail = check(ctx, r, it); wait != "" || fail != nil {
					break
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		if !slices.Contains(s.queue, r) {
			s.mu.Unlock()
			continue
		}
		switch {
		case fail != nil:
			s.dequeue(r)
			r.err = fail
			close(r.start)
		case wait != "":
			r.reason = wait
		case s.running < s.c.MaxParallel:
			s.dequeue(r)
			s.running++
			r.started = true
			close(r.start)
		default:
			r.reason = ReasonPlace
		}
		s.mu.Unlock()
	}
}

// checks are the start checks a request passes before it takes a place,
// in order: no pause holds its item, no open decision of its item, its
// workspace's daily limit, then the guards; s.mu is held.
func (s *Scheduler) checks() []startCheck {
	checks := []startCheck{s.pausedCheck, waitsOnDecision, s.dailyLimitCheck}
	for _, g := range s.guards {
		checks = append(checks, guardCheck(g))
	}
	return checks
}

// waitsOnDecision holds a session of an item while a decision of the
// item is open: what the person answers decides whether it goes on.
func waitsOnDecision(_ context.Context, _ *request, it item.Item) (string, error) {
	if it.WaitingOn != nil {
		return "the answer to decision " + strconv.FormatInt(it.WaitingOn.ID, 10), nil
	}
	return "", nil
}

// guardCheck is the start check of the guard g.
func guardCheck(g namedGuard) startCheck {
	return func(ctx context.Context, _ *request, it item.Item) (string, error) {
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
