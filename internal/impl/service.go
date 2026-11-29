// Package impl takes a work item from ready to a gated version of its
// change: it holds a ready item back while a package it depends on is not
// finished, starts its implementer in the item's task fork, and reads
// what the session did from the hub, not from the session's account. It
// evaluates every version of the change against the hub's policy, runs
// the package's gate on it and reports the verdict to the hub as a check.
package impl

import (
	"context"
	"database/sql"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/gate"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

// Scheduler is what the service asks of the scheduler: the sessions of
// its steps, a place for its steps and its start guard, and a pass when
// an item got work to do.
type Scheduler interface {
	RunSession(ctx context.Context, req sched.Request) (session.RunResult, error)
	RegisterStep(state string, fn sched.StepFunc)
	RegisterGuard(name string, g sched.Guard)
	Wake()
	// RecordFailure and OpenSessionFailed count a failure of an item's
	// step that no session of it showed, and take two in a row to the
	// person.
	RecordFailure(ctx context.Context, n int64, step, reason, streamPath string) error
	OpenSessionFailed(ctx context.Context, n int64, step string, failures []sched.Failure) (inbox.Decision, error)
	// Paused and OnResume say whether an item is held, and when it is let
	// go again.
	Paused(n int64) bool
	OnResume(fn func(ctx context.Context, it item.Item) error)
}

// Plans is what the service asks of the items' plans: the package text
// kept for an item, whose directory is the item's package, a call before
// the answer to a plan's decision is carried out, in which a fork that
// expired while the item waited is restored, and that the plan of an item
// is accepted at the head of the branch such a restore made of the kept
// text.
type Plans interface {
	Kept(ctx context.Context, n int64) (plan.Package, error)
	TakeRestored(ctx context.Context, n int64) error
	RegisterPrepare(name string, fn func(ctx context.Context, n int64) error)
}

// Config is what a Service works with.
type Config struct {
	Store   *store.Store
	Log     *event.Log
	Hub     *hub.Client
	Items   *item.Service
	Inbox   *inbox.Inbox
	Changes *change.Service
	Plans   Plans
	// Sessions runs the sessions the steps ask for.
	Sessions Scheduler
	// Runner runs git and the gate as the session user.
	Runner *command.Runner
	// SessionsDir is the directory of the session user's files; the clone
	// an item's gate runs in is items/<N>/gate under it.
	SessionsDir string
	// GateTimeout is how long each command of a package's gate may run.
	GateTimeout time.Duration
	// Clock gives the time by which the default branch's packages are read
	// again; nil means time.Now.
	Clock func() time.Time
	// Logger takes what the event follower could not do; nil discards it.
	Logger io.Writer
}

// Service implements the items that are ready. Its methods are safe for
// concurrent use.
type Service struct {
	db       *sql.DB
	log      *event.Log
	hub      *hub.Client
	items    *item.Service
	inbox    *inbox.Inbox
	changes  *change.Service
	plans    Plans
	sessions Scheduler
	runner   *command.Runner
	dir      string
	timeout  time.Duration
	clock    func() time.Time
	logger   io.Writer

	// cursor is the newest event when the service was made: the follower
	// reads the log from there, so that nothing appended before it runs
	// is missed.
	cursor int64
	// sub is the follower's first subscription, made with the service so
	// that the daemon's readers of the log are all subscribed once it
	// serves.
	sub *event.Subscription
	// moves is whether the follower moves an item whose implementer
	// started; it is set with the steps.
	moves atomic.Bool

	// evaluate evaluates the current version of an item's change. It is
	// the service's evaluation; a test replaces it to see what is
	// evaluated.
	evaluate func(ctx context.Context, n int64, ch hub.Change) error
	// gate runs the gate on the current version of an item's change and
	// stores its verdict with the version; a test replaces it likewise.
	gate func(ctx context.Context, n int64, ch hub.Change) error
	// report sends the check reports of an item the hub has not taken and
	// does what follows the verdict of each it took; a test replaces it
	// likewise.
	report func(ctx context.Context, n int64) error
	// stored is called by ReworkUnlessLanding once the findings of the
	// item are stored and before the item is moved; nil but in a test,
	// which moves the item in between.
	stored func(n int64)

	// registered guards handlers, followers and carries: the handlers of
	// the answers registered through OnAnswer, by kind and option, what
	// follows a check's report once the hub took it, by the check's name,
	// and the lock of each item's kept answers, which are carried out by
	// one caller at a time.
	registered sync.Mutex
	handlers   map[answerKey]inbox.Handler
	followers  map[string]Follower
	carries    map[int64]*sync.Mutex

	// sending makes the check reports of an item be sent one at a time,
	// and blocking the blocked decisions be opened one at a time. The
	// reports of one item never wait for the hub's answer to another's.
	sending  keyed[int64]
	blocking sync.Mutex

	// restoring guards restores, the lock of each item's restore of its
	// fork.
	restoring sync.Mutex
	restores  map[int64]*sync.Mutex

	// guarding makes the dependency guard read an item's dependencies
	// once, and reading makes it read a workspace's default branch one
	// caller at a time: the lock of a workspace guards its entry of
	// branches and what the entry holds, and guard the map itself. The
	// guard of one item never waits for the hub's answer to a read for
	// another item or workspace.
	guarding keyed[int64]
	reading  keyed[string]
	guard    sync.Mutex
	branches map[string]*branchState
}

// keyed is a lock for each key, an item or a workspace, so that work on
// one never waits for a call to the hub made for another.
type keyed[K comparable] struct {
	mu    sync.Mutex
	locks map[K]*sync.Mutex
}

// lock takes the lock of key and returns its release.
func (k *keyed[K]) lock(key K) func() {
	k.mu.Lock()
	l := k.locks[key]
	if l == nil {
		if k.locks == nil {
			k.locks = map[K]*sync.Mutex{}
		}
		l = &sync.Mutex{}
		k.locks[key] = l
	}
	k.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// New returns the service kept in c.Store.
func New(c Config) *Service {
	s := &Service{
		db: c.Store.DB(), log: c.Log, hub: c.Hub, items: c.Items, inbox: c.Inbox, changes: c.Changes,
		plans: c.Plans, sessions: c.Sessions, clock: c.Clock, logger: c.Logger,
		runner: c.Runner, dir: c.SessionsDir, timeout: c.GateTimeout,
		cursor: c.Log.Newest(), branches: map[string]*branchState{},
		handlers: map[answerKey]inbox.Handler{}, followers: map[string]Follower{}, carries: map[int64]*sync.Mutex{},
		restores: map[int64]*sync.Mutex{},
	}
	s.sub = c.Log.SubscribeNow()
	s.evaluate, s.gate, s.report = s.evaluation, s.gating, s.reporting
	s.followers[gate.CheckName] = s.gateReported
	if s.clock == nil {
		s.clock = time.Now
	}
	if s.logger == nil {
		s.logger = io.Discard
	}
	return s
}

// RegisterSteps registers the service's step of the states ready and
// implementing and its start guard with the scheduler and the restore of
// an item's fork with the plan service, and makes the follower move an
// item to implementing when its implementer starts and restore the fork
// of an item whose decision was answered. Without it the service does
// nothing by itself.
func (s *Service) RegisterSteps() {
	s.plans.RegisterPrepare(PrepareName, s.RestoreFork)
	s.sessions.RegisterGuard(GuardName, s.DependencyGuard)
	s.sessions.RegisterStep(item.StateReady, s.Step)
	s.sessions.RegisterStep(item.StateImplementing, s.Step)
	s.moves.Store(true)
}
