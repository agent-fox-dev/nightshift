// Package sched calls the work items' steps and runs the sessions they ask
// for: once a second, and whenever an item, a decision or a session
// changed, it calls the step function registered for each item's state,
// and it starts the asked sessions in a fixed order while fewer than
// sessions.max_parallel run, the hub is available and no start guard
// refuses them. It counts each step's failures in a row and asks the
// person after the second.
package sched

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/config"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

// Runner runs a session until it ends; *session.Service is one.
type Runner interface {
	Run(ctx context.Context, spec session.Spec) (session.RunResult, error)
}

// Items reads the work items and abandons one; *item.Service is one.
type Items interface {
	List(ctx context.Context, f item.Filter) ([]item.Item, error)
	Get(ctx context.Context, number int64) (item.Item, error)
	Abandon(ctx context.Context, number int64, reason string) (item.Item, error)
}

// Hub says whether the hub can be used with a credential; *hub.Client is
// one.
type Hub interface {
	Available(cred hub.Credential) bool
}

// StepFunc carries out the step of an item's state. It is called in a
// goroutine of its own, never twice at once for one item, and again at
// the next pass after it returned, as long as the item's state has it, no
// decision of the item is open or answered and not carried out yet, and
// nothing holds the item. A step that abandons its own item, or moves it
// to done, does so with the context it was called with.
type StepFunc func(ctx context.Context, it item.Item) error

// Guard says whether a session may start for the item; a refusal's
// reason is what the item waits for. An error refuses, with its first
// line as the reason.
type Guard func(ctx context.Context, it item.Item) (allowed bool, reason string, err error)

// The reasons a request waits for, beside a guard's.
const (
	ReasonPlace = "a free session"
	ReasonHub   = "the hub"
)

// DefaultInterval is how often a pass runs when nothing changed.
const DefaultInterval = time.Second

// Config is what a Scheduler works with.
type Config struct {
	// Log is the event log: the failures are written in its transactions,
	// and its events wake the passes.
	Log *event.Log
	// Store is the store of the log, which the scheduler's reads go to.
	Store  *store.Store
	Items  Items
	Inbox  *inbox.Inbox
	Runner Runner
	// Hub, when set, holds every start while it is not available for the
	// worker credential.
	Hub Hub
	// History, when set, gives the sessions each item started, which the
	// limit per item counts.
	History History
	// MaxSessions is items.max_sessions; below 1 is
	// config.DefaultMaxSessions.
	MaxSessions int
	// Workspaces, when set, gives each workspace's daily limit, which
	// holds the sessions of its items once the day's count reached it.
	Workspaces Workspaces
	// MaxParallel is sessions.max_parallel; below 1 is 1.
	MaxParallel int
	// Interval is how often a pass runs when nothing woke one; zero is
	// DefaultInterval.
	Interval time.Duration
	// Flush, when set, is called at each pass while the hub is available,
	// one call at a time and without holding the pass up: the session
	// service's FlushReports.
	Flush func(ctx context.Context)
	// Clock is the time a request is asked at; nil is time.Now.
	Clock func() time.Time
	// Logger receives the errors and panics of the steps; nil discards
	// them.
	Logger io.Writer
}

// namedGuard is a guard registered with RegisterGuard.
type namedGuard struct {
	name  string
	guard Guard
}

// Scheduler calls the items' steps and runs their sessions. Its methods
// are safe for concurrent use.
type Scheduler struct {
	c  Config
	db *sql.DB
	// base is the context of the steps and the flush, ended by Stop.
	base context.Context
	stop context.CancelFunc
	// wake asks the loop for a pass; sub is the subscription to the log
	// that Run's watch starts with.
	wake chan struct{}
	sub  *event.Subscription
	// passing makes passes run one at a time; flushing is set while a
	// flush runs. heldErrors is, for each item, the error of the last
	// attempt to carry out its held answers, which a pass writes to the
	// log once; passing guards it.
	passing    sync.Mutex
	flushing   atomic.Bool
	heldErrors map[int64]string

	// mu guards what follows.
	mu      sync.Mutex
	stepFns map[string]StepFunc
	guards  []namedGuard
	// stopped is set by Stop: nothing begins from then on. work counts
	// what the scheduler has begun and that has not returned, the steps,
	// the flush and the started sessions, and idle is closed once it is
	// back at zero.
	stopped bool
	work    int
	idle    chan struct{}
	// stepping holds each item's running step.
	stepping map[int64]stepRun
	// stepEnds counts the steps that returned, and endedAt is the count at
	// the return of each item's last step, so that a pass does not call a
	// step again on an item it listed before that step changed it.
	stepEnds uint64
	endedAt  map[int64]uint64
	// pausedItems and pausedWorkspaces are the pause flags as the store
	// holds them; onPause and onResume are the hooks of a hold and a
	// release.
	pausedItems      map[int64]bool
	pausedWorkspaces map[string]bool
	onPause          []itemHook
	onResume         []itemHook
	// leaving holds the time each item's abandon began, and over the
	// items that became done or abandoned: no step of them is called and
	// no session of them starts.
	leaving map[int64]time.Time
	over    map[int64]bool
	// answers are the handlers of the answers to the scheduler's
	// decisions, by kind and option, for the answers a pause held.
	answers map[answerKey]inbox.Handler
	// queue is the requests that wait for their start, in the order they
	// were asked; running counts the sessions started and not ended, and
	// active holds their requests.
	queue   []*request
	running int
	active  map[*request]struct{}
	seq     int64
	// limiting makes the checks of the limit per item run one at a time,
	// so that one session_limit decision opens however often an item asks;
	// it guards reserved, the requests of each item that passed the check.
	limiting sync.Mutex
	reserved map[int64]*reservation
	// asking makes the failures that may open a session_failed decision
	// run one at a time, so that failures at once open one.
	asking sync.Mutex
	// pausing makes the pauses, the resumes and the holding of an answer
	// run one at a time, so that no answer is held after its item's
	// release read the held ones.
	pausing sync.Mutex
}

// stepRun is an item's running step: cancel ends its context, and done is
// closed once it returned.
type stepRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// New returns a scheduler working with c. It declares the decision kinds
// session_failed and session_limit in c.Inbox, with the handlers of their
// answers.
func New(c Config) (*Scheduler, error) {
	if c.Store == nil {
		return nil, errors.New("the scheduler needs a store")
	}
	if c.MaxParallel < 1 {
		c.MaxParallel = 1
	}
	if c.Interval <= 0 {
		c.Interval = DefaultInterval
	}
	if c.MaxSessions < 1 {
		c.MaxSessions = config.DefaultMaxSessions
	}
	if c.Clock == nil {
		c.Clock = time.Now
	}
	if c.Logger == nil {
		c.Logger = io.Discard
	}
	for _, k := range []inbox.Kind{sessionFailedKind, sessionLimitKind} {
		if err := c.Inbox.RegisterKind(k); err != nil {
			return nil, err
		}
	}
	base, stop := context.WithCancel(context.Background())
	s := &Scheduler{
		c: c, db: c.Store.DB(), base: base, stop: stop, wake: make(chan struct{}, 1),
		stepFns: map[string]StepFunc{}, stepping: map[int64]stepRun{}, endedAt: map[int64]uint64{}, answers: map[answerKey]inbox.Handler{},
		heldErrors: map[int64]string{}, leaving: map[int64]time.Time{}, over: map[int64]bool{},
		active: map[*request]struct{}{}, reserved: map[int64]*reservation{},
	}
	if err := s.loadPauses(context.Background()); err != nil {
		stop()
		return nil, err
	}
	s.registerAnswers()
	// The log is watched from here on, so that the daemon's readers of it
	// are all subscribed once it serves.
	s.sub = c.Log.SubscribeNow()
	return s, nil
}

// RegisterStep makes fn the step of the items in state, replacing the one
// registered before.
func (s *Scheduler) RegisterStep(state string, fn StepFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stepFns[state] = fn
}

// RegisterGuard adds the start guard g under name; before a session
// starts, the guards are asked in the order they were registered, and the
// first that refuses holds it.
func (s *Scheduler) RegisterGuard(name string, g Guard) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.guards = append(s.guards, namedGuard{name, g})
}

// Wake makes the loop run a pass at once, without waiting for the
// interval.
func (s *Scheduler) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Waiting returns what the item n's first waiting session in the start
// order waits for, "" when none waits.
func (s *Scheduler) Waiting(n int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var first *request
	for _, r := range s.queue {
		if r.Item == n && (first == nil || r.before(first)) {
			first = r
		}
	}
	if first == nil {
		return ""
	}
	return first.reason
}

// Run runs a pass at once, then every interval and on Wake and on every
// item.*, decision.* and session.* event of the log, until ctx ends. Then
// it stops, as Stop does, and waits for the steps and the sessions.
func (s *Scheduler) Run(ctx context.Context) {
	defer func() {
		s.Stop()
		s.Wait(context.Background())
	}()
	var watching sync.WaitGroup
	watching.Go(func() { s.watch(ctx) })
	defer watching.Wait()
	t := time.NewTicker(s.c.Interval)
	defer t.Stop()
	for {
		s.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.wake:
		}
	}
}

// watch wakes the loop on every event that changed an item, a decision or
// a session, until ctx ends. It only reads, so that a pass never makes the
// log drop it; were it dropped, it subscribes again, and the pass its
// wake runs catches up on what it missed.
func (s *Scheduler) watch(ctx context.Context) {
	sub := s.sub
	for ctx.Err() == nil {
		if sub == nil {
			sub = s.c.Log.SubscribeNow()
		}
		func() {
			defer sub.Close()
			for {
				select {
				case <-ctx.Done():
					return
				case ev, ok := <-sub.C:
					if !ok {
						sub = nil
						s.Wake()
						return
					}
					if wakes(ev) {
						s.Wake()
					}
				}
			}
		}()
	}
}

// wakes reports whether ev changed an item, a decision or a session.
func wakes(ev event.Event) bool {
	for _, prefix := range []string{"item.", "decision.", "session."} {
		if strings.HasPrefix(ev.Type, prefix) {
			return true
		}
	}
	return false
}

// begin counts one more thing the scheduler runs, unless it has stopped;
// s.mu is held.
func (s *Scheduler) begin() bool {
	if s.stopped {
		return false
	}
	if s.work == 0 {
		s.idle = make(chan struct{})
	}
	s.work++
	return true
}

// end counts one thing less; s.mu is held.
func (s *Scheduler) end() {
	s.work--
	if s.work == 0 {
		close(s.idle)
		s.idle = nil
	}
}

// pass carries out the held answers that are due, calls the steps that
// are due and starts the sessions that may start.
func (s *Scheduler) pass(ctx context.Context) {
	s.passing.Lock()
	defer s.passing.Unlock()
	if ctx.Err() != nil || s.base.Err() != nil {
		return
	}
	available := s.c.Hub == nil || s.c.Hub.Available(hub.Worker)
	if available {
		s.flush()
	}
	s.carryOutLeft(ctx)
	s.writeReached(ctx)
	s.mu.Lock()
	listed := s.stepEnds
	s.mu.Unlock()
	// An ended item has no step, and a request of one fails at its check
	// whatever its rank.
	items, err := s.c.Items.List(ctx, item.Filter{Open: true})
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(s.c.Logger, "scheduler: listing the items: %v\n", err)
		}
		return
	}
	// Read after the items: a decision answered since an item was listed
	// as waiting on it is found here.
	pending, err := s.pendingAnswers(ctx, 0)
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(s.c.Logger, "scheduler: reading the answers not carried out: %v\n", err)
		}
		return
	}
	byNumber := make(map[int64]item.Item, len(items))
	for _, it := range items {
		byNumber[it.Number] = it
	}
	s.callSteps(items, listed, pending)
	s.startRequests(ctx, byNumber, available)
}

// flush sends the hub the reports it has not taken yet, in a goroutine of
// its own so that a slow hub holds no pass up, one flush at a time, and
// none once the scheduler has stopped.
func (s *Scheduler) flush() {
	if s.c.Flush == nil || !s.flushing.CompareAndSwap(false, true) {
		return
	}
	s.mu.Lock()
	begun := s.begin()
	s.mu.Unlock()
	if !begun {
		s.flushing.Store(false)
		return
	}
	go func() {
		defer func() {
			s.flushing.Store(false)
			s.mu.Lock()
			s.end()
			s.mu.Unlock()
		}()
		s.c.Flush(s.base)
	}()
}

// stepKey is the key of the number of the item whose step a context is
// the context of.
type stepKey struct{}

// stepOf is the number of the item whose step runs with ctx, 0 for none.
func stepOf(ctx context.Context) int64 {
	n, _ := ctx.Value(stepKey{}).(int64)
	return n
}

// callSteps calls, each in a goroutine of its own, the step of every item
// whose state has one, that waits on no decision, has no answer in
// pending, that nothing holds and whose step does not run. An item whose
// step returned after the items were listed, when listed steps had
// returned, is left to the next pass: the step may have changed it, and
// the list shows it as it was before.
func (s *Scheduler) callSteps(items []item.Item, listed uint64, pending map[int64]int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range items {
		fn := s.stepFns[it.State]
		if fn == nil || it.WaitingOn != nil || ended(it) || s.heldLocked(it) || s.goneLocked(it.Number) {
			continue
		}
		if _, ok := pending[it.Number]; ok {
			continue
		}
		if _, ok := s.stepping[it.Number]; ok {
			continue
		}
		if s.endedAt[it.Number] > listed {
			continue
		}
		if !s.begin() {
			return
		}
		delete(s.endedAt, it.Number)
		ctx, cancel := context.WithCancel(context.WithValue(s.base, stepKey{}, it.Number))
		run := stepRun{cancel: cancel, done: make(chan struct{})}
		s.stepping[it.Number] = run
		go func() {
			defer func() {
				cancel()
				s.mu.Lock()
				delete(s.stepping, it.Number)
				s.stepEnds++
				s.endedAt[it.Number] = s.stepEnds
				s.end()
				s.mu.Unlock()
				close(run.done)
			}()
			s.callStep(ctx, fn, it)
		}()
	}
}

// callStep calls fn with it, and writes an error or a panic of fn to the
// log with the item's number; the next pass calls it again.
func (s *Scheduler) callStep(ctx context.Context, fn StepFunc, it item.Item) {
	defer func() {
		if v := recover(); v != nil {
			fmt.Fprintf(s.c.Logger, "item %d: the step of %s panicked: %v\n", it.Number, it.State, v)
		}
	}()
	if err := fn(ctx, it); err != nil && ctx.Err() == nil {
		fmt.Fprintf(s.c.Logger, "item %d: the step of %s: %v\n", it.Number, it.State, err)
	}
}

// firstLine is text up to its first line break.
func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	return line
}
