package impltest

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// Scheduler stands in for the scheduler: it records the guards and the
// steps registered with it and every session asked for, and answers each
// request with the next scripted session, calling the request's Accept
// before a session completes, as the session service does, and recording
// what it answered. A request nothing is scripted for ends interrupted.
// It counts how often it was woken, records the failures it was given and
// the decisions it was to open for two of them, holds the items a test
// pauses, and keeps what is to be called at a resume. Its zero value is
// ready to use.
type Scheduler struct {
	mu       sync.Mutex
	requests []sched.Request
	answers  []error
	script   []func(req sched.Request) (session.RunResult, error)
	guards   map[string]sched.Guard
	steps    map[string]sched.StepFunc
	wakes    int
	seen     func(req sched.Request)

	failures []Failure
	opened   []Failure
	open     func(ctx context.Context, n int64, step string, failures []sched.Failure) (inbox.Decision, error)
	held     map[int64]bool
	// workspaces are the workspaces paused, and workspaceOf names an
	// item's workspace for them.
	workspaces  map[string]bool
	workspaceOf func(n int64) string
	resumes     []func(ctx context.Context, it item.Item) error
	pauses      []func(ctx context.Context, it item.Item) error
	asking      func(n int64)
}

// Failure is a failure of an item's step a service gave the scheduler:
// one with RecordFailure, or the ones in a row it opened a decision for.
type Failure struct {
	Item    int64
	Step    string
	Reasons []string
	Stream  string
}

// RecordFailure records the failure.
func (s *Scheduler) RecordFailure(_ context.Context, n int64, step, reason, streamPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = append(s.failures, Failure{Item: n, Step: step, Reasons: []string{reason}, Stream: streamPath})
	return nil
}

// OpenSessionFailed records the failures in a row, and opens their
// decision with what OpenWith gave, or no decision.
func (s *Scheduler) OpenSessionFailed(ctx context.Context, n int64, step string, failures []sched.Failure) (inbox.Decision, error) {
	f := Failure{Item: n, Step: step}
	for _, one := range failures {
		f.Reasons = append(f.Reasons, one.Reason)
	}
	s.mu.Lock()
	s.opened = append(s.opened, f)
	open := s.open
	s.mu.Unlock()
	if open == nil {
		return inbox.Decision{}, nil
	}
	return open(ctx, n, step, failures)
}

// OpenWith makes open open the decision of two failures in a row.
func (s *Scheduler) OpenWith(open func(ctx context.Context, n int64, step string, failures []sched.Failure) (inbox.Decision, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open = open
}

// Paused is whether the item n is held, by itself or by its workspace.
func (s *Scheduler) Paused(n int64) bool {
	s.mu.Lock()
	held, asking := s.held[n], s.asking
	workspaces, workspaceOf := maps.Clone(s.workspaces), s.workspaceOf
	s.mu.Unlock()
	if !held && len(workspaces) > 0 {
		held = workspaces[workspaceOf(n)]
	}
	if asking != nil {
		asking(n)
	}
	return held
}

// PauseWorkspace holds every item of the workspace slug, as the
// scheduler's pause of a workspace does; workspaceOf names an item's
// workspace, and must not ask whether an item is paused.
func (s *Scheduler) PauseWorkspace(slug string, workspaceOf func(n int64) string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.workspaces == nil {
		s.workspaces = map[string]bool{}
	}
	s.workspaces[slug] = true
	s.workspaceOf = workspaceOf
}

// OnPaused has fn told of each question whether an item is paused, once
// it is answered; nil ends that.
func (s *Scheduler) OnPaused(fn func(n int64)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asking = fn
}

// OnResume keeps fn to be called at a resume.
func (s *Scheduler) OnResume(fn func(ctx context.Context, it item.Item) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumes = append(s.resumes, fn)
}

// OnPause keeps fn to be called at a pause.
func (s *Scheduler) OnPause(fn func(ctx context.Context, it item.Item) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pauses = append(s.pauses, fn)
}

// ForgetResumes drops what was to be called at a resume, as a daemon that
// is started again has none registered yet.
func (s *Scheduler) ForgetResumes() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumes = nil
}

// Pause holds the item n.
func (s *Scheduler) Pause(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held == nil {
		s.held = map[int64]bool{}
	}
	s.held[n] = true
}

// Suspend holds the item it and calls what was registered for a pause,
// as the scheduler does once the item's step has ended.
func (s *Scheduler) Suspend(ctx context.Context, it item.Item) error {
	s.Pause(it.Number)
	s.mu.Lock()
	fns := slices.Clone(s.pauses)
	s.mu.Unlock()
	for _, fn := range fns {
		if err := fn(ctx, it); err != nil {
			return err
		}
	}
	return nil
}

// Let lets the item n go and calls nothing, as a daemon does that stops
// once it cleared the pause.
func (s *Scheduler) Let(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.held, n)
}

// Resume lets the item it go and calls what was registered for a resume.
func (s *Scheduler) Resume(ctx context.Context, it item.Item) error {
	s.Let(it.Number)
	s.mu.Lock()
	fns := slices.Clone(s.resumes)
	s.mu.Unlock()
	for _, fn := range fns {
		if err := fn(ctx, it); err != nil {
			return err
		}
	}
	return nil
}

// Recorded is the failures a service recorded, and the decisions it
// opened for failures in a row.
func (s *Scheduler) Recorded() (failures, opened []Failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.failures), slices.Clone(s.opened)
}

// Then scripts the next session asked for.
func (s *Scheduler) Then(run func(req sched.Request) (session.RunResult, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script = append(s.script, run)
}

// OnRequest has fn told of each request as it is asked.
func (s *Scheduler) OnRequest(fn func(req sched.Request)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = fn
}

// RunSession answers req with the next scripted session.
func (s *Scheduler) RunSession(ctx context.Context, req sched.Request) (session.RunResult, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	var run func(sched.Request) (session.RunResult, error)
	if len(s.script) > 0 {
		run, s.script = s.script[0], s.script[1:]
	}
	seen := s.seen
	s.mu.Unlock()
	if seen != nil {
		seen(req)
	}
	if run == nil {
		return session.RunResult{Outcome: session.Interrupted}, nil
	}
	res, err := run(req)
	if err == nil && res.Outcome == session.Completed && req.Accept != nil {
		err := req.Accept(ctx, res)
		s.mu.Lock()
		s.answers = append(s.answers, err)
		s.mu.Unlock()
		if err != nil {
			res.Outcome, res.Reason = session.Failed, strings.SplitN(err.Error(), "\n", 2)[0]
		}
	}
	return res, err
}

// RegisterStep keeps fn as the step of the state state.
func (s *Scheduler) RegisterStep(state string, fn sched.StepFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.steps == nil {
		s.steps = map[string]sched.StepFunc{}
	}
	s.steps[state] = fn
}

// RegisterGuard keeps g as the guard named name.
func (s *Scheduler) RegisterGuard(name string, g sched.Guard) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.guards == nil {
		s.guards = map[string]sched.Guard{}
	}
	s.guards[name] = g
}

// Wake counts the call.
func (s *Scheduler) Wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wakes++
}

// Step is the step registered for the state state, nil for none.
func (s *Scheduler) Step(state string) sched.StepFunc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steps[state]
}

// Guard is the guard registered under name, nil for none.
func (s *Scheduler) Guard(name string) sched.Guard {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.guards[name]
}

// Woken is how often the scheduler was woken.
func (s *Scheduler) Woken() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wakes
}

// Asked is the sessions asked for, in order.
func (s *Scheduler) Asked() []sched.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// AskedAs is the sessions asked for with the role role, in order.
func (s *Scheduler) AskedAs(role string) []sched.Request {
	var out []sched.Request
	for _, req := range s.Asked() {
		if req.Role == role {
			out = append(out, req)
		}
	}
	return out
}

// Accepted is what the accept function of each completed session
// answered, in order: nil for a session it took.
func (s *Scheduler) Accepted() []error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.answers)
}
