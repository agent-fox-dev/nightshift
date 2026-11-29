// Package daemon runs nightshiftd: it parses the command line, runs the
// start checks and, once they pass, serves the API. internal/daemon/run.go
// is the composition root where every package wires its part.
package daemon

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/brief"
	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/config"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/forge"
	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/note"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/publish"
	"github.com/agent-fox-dev/nightshift/internal/review"
	"github.com/agent-fox-dev/nightshift/internal/rule"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/stats"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/takeover"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// pruneInterval is how often the event log drops the events older than
// its retention, after the prune at start, unless Env.PruneInterval says
// otherwise.
const pruneInterval = time.Hour

// streamPruneInterval is how often the streams of old sessions are
// removed, after the removal at start.
const streamPruneInterval = 24 * time.Hour

// Env is what Run takes from the process, so that tests run the daemon in
// the test process.
type Env struct {
	// Home is the home directory against which a leading "~/" expands and
	// under which the default --config is found.
	Home           string
	Stdout, Stderr io.Writer

	// HubTimeout bounds the hub start check; zero means 10 seconds.
	HubTimeout time.Duration
	// Signals delivers the signals: SIGTERM and SIGINT stop the daemon,
	// SIGHUP reloads its hub tokens. When nil, Run takes them from the
	// process.
	Signals <-chan os.Signal
	// Started, when set, is called once the API listens, with the running
	// daemon.
	Started func(*Daemon)
	// Clock gives the time of events and of the event log's prune; nil
	// means time.Now.
	Clock func() time.Time
	// ProbeInterval is how often /readyz is asked while the hub is
	// unreachable; zero means 30 seconds.
	ProbeInterval time.Duration
	// PruneInterval is how often the event log is pruned after the prune
	// at start; zero means an hour.
	PruneInterval time.Duration
	// StepDeadline is how long after a stop signal the shutdown steps'
	// context is cancelled; zero means 25 seconds.
	StepDeadline time.Duration
	// ExitDeadline is how long after a stop signal Run returns at the
	// latest; zero means 30 seconds.
	ExitDeadline time.Duration
	// OutageThreshold is how long the hub has to be unreachable before
	// the outage is written to the workspaces' threads and notified; zero
	// means 15 minutes.
	OutageThreshold time.Duration
	// HubWatchInterval is how often the hub watch checks the hub monitor;
	// zero means 30 seconds.
	HubWatchInterval time.Duration
	// PassInterval is how often the scheduler runs a pass when nothing
	// woke one; zero means sched.DefaultInterval.
	PassInterval time.Duration
	// RuleInterval is how often the rules are passed over when nothing
	// woke a pass; zero means rule.DefaultInterval.
	RuleInterval time.Duration
	// BriefInterval is how often the daily brief's runner looks whether
	// the brief is due; zero means brief.DefaultInterval.
	BriefInterval time.Duration
	// ForgeInterval is how often the writes to the issues items were
	// imported from are passed over when no move recorded one; zero means
	// PassInterval.
	ForgeInterval time.Duration
	// Wire, when set, is called at each start once every package is wired,
	// before the inbox carries out the answers a stopped daemon left and
	// before the API serves, so that a test registers what a later package
	// would, such as a decision kind and its handlers.
	Wire func(*Daemon)
	// NoPlanSteps starts the daemon without the steps that plan an item:
	// a new item stays new until something else moves it, so that a test
	// walks its items through their states by hand.
	NoPlanSteps bool
	// NoImplSteps starts the daemon without the steps that implement and
	// review an item, their start guard, the move to implementing of an
	// item whose implementer started, and what keeps an item's fork alive
	// and restores one that expired: a ready item stays ready until
	// something else moves it, so that a test walks its items through
	// their states by hand, with steps of its own.
	NoImplSteps bool
	// NoLandSteps starts the daemon without the step that lands an item:
	// an item in landing stays there until something else moves it, so
	// that a test that walks an item up to landing finds it there.
	NoLandSteps bool
	// NoPublishSteps starts the daemon without the steps that verify an
	// item and publish it: an item in verifying or publishing stays there
	// until something else moves it, so that a test that walks an item up
	// to verifying finds it there.
	NoPublishSteps bool
	// TakeOverOptions, when set, is given the decision kinds to which the
	// option take_over is added at each start, and returns those it is
	// added to, so that a test hides a kind the take-over needs.
	TakeOverOptions func(takeover.Options) takeover.Options

	// Stdin is what the session helper reads its command from; nil means
	// the process's standard input.
	Stdin io.Reader
	// RunAs gives the argument list that starts the session helper as the
	// session user; nil means session.HelperArgv, which starts it with
	// sudo. A test starts the helper directly.
	RunAs session.RunAs
	// HelperEnv is the environment the session helper is started with;
	// nil means the daemon's own.
	HelperEnv []string
	// LookupUser looks the session user up; nil means user.Lookup.
	LookupUser func(name string) (*user.User, error)
	// SessionGrace is how long the helper waits after SIGTERM before it
	// kills what remains of a command; zero means 10 seconds.
	SessionGrace time.Duration
	// ClaudeTimeout bounds claude --version in the sessions start check;
	// zero means 30 seconds.
	ClaudeTimeout time.Duration
	// HelperOptions are given to the session helper when Run runs as one,
	// so that a test runs its reviews on a scripted provider.
	HelperOptions []session.HelperOption
}

// Run runs the daemon with the command-line arguments args (without the
// program name) and returns the process's exit code: 0 after a clean stop,
// 1 when a start check fails or the daemon cannot serve, 2 for a usage
// error. Once serving, it runs until SIGTERM or SIGINT, reloading its hub
// tokens on SIGHUP, and rides out an outage of the hub.
func Run(args []string, env Env) int {
	if code, ran := runMode(args, env); ran {
		return code
	}
	fs := flag.NewFlagSet("nightshiftd", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	configPath := fs.String("config", "", "the configuration `file` (default ~/.nightshift/config.toml)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(env.Stderr, "nightshiftd: unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return 2
	}

	// The checks come before anything else is touched: a daemon that starts
	// half-configured fails later with a worse message.
	d := &Daemon{env: env, configPath: *configPath, stderr: &lockedWriter{w: env.Stderr}}
	if !d.runStartChecks(context.Background()) {
		return 1
	}
	if d.users.User() == "" {
		fmt.Fprintln(env.Stderr, "warning: sessions run as the daemon's user and can read its credentials")
	}

	// Listen for the signals before serving, so that none sent once the
	// daemon reports it listens is lost, and a SIGHUP does not end the
	// process as it does by default.
	signals := env.Signals
	if signals == nil {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		defer signal.Stop(ch)
		signals = ch
	}

	if err := d.open(); err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	if env.Wire != nil {
		env.Wire(d)
	}

	// The event log is pruned before the API serves, then hourly; the hub
	// monitor probes while the hub is unreachable. Both loops, and any
	// reload, run until the shutdown stops them, before the store closes.
	d.prune(context.Background())
	d.pruneStreams(context.Background())
	d.removeStrayClones(context.Background())
	d.recoverSessions(context.Background())
	d.recoverTips(context.Background())
	d.recoverTakeOvers(context.Background())
	d.recoverNotes(context.Background())
	d.startInbox()
	d.startHubWatch()
	d.startImplementation()
	d.startNotes()
	d.startForkPass()
	d.startLandPass()
	d.startSyncTries(context.Background())
	d.startRules()
	d.startBrief(context.Background())
	d.startForge(context.Background())
	d.stopSessionsAtShutdown()
	d.startScheduler()
	// Registered after the loops that notify, so that they have stopped
	// when it ends the commands still running.
	d.OnShutdown("notify", func(context.Context) error {
		d.notifier.Stop()
		return nil
	})
	loops, stopLoops := context.WithCancel(context.Background())
	var background sync.WaitGroup
	background.Go(func() { d.pruneLoop(loops, orDefault(env.PruneInterval, pruneInterval)) })
	background.Go(func() { d.streamPruneLoop(loops, streamPruneInterval) })
	background.Go(func() { d.hub.Monitor().Run(loops) })

	streams, stopStreams := context.WithCancel(context.Background())
	defer stopStreams()
	d.api.HandleEvents(streams, d.log)

	srv := &http.Server{Handler: d.api}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(d.ln) }()
	if env.Started != nil {
		env.Started(d)
	}

	d.awaitStop(loops, signals, &background)
	d.shutdown(time.Now(), srv, served, stopStreams, func() {
		stopLoops()
		background.Wait()
	})
	return 0
}

// runMode runs the program as what its first argument makes of it in
// place of the daemon, and reports whether it did, with the exit code.
// Neither mode takes a flag, reads the configuration or opens anything of
// the daemon's.
func runMode(args []string, env Env) (code int, ran bool) {
	if len(args) == 0 {
		return 0, false
	}
	switch args[0] {
	case session.HelperArg:
		// The helper reads its command from its standard input: sudo starts
		// it with this argument alone.
		stdin := env.Stdin
		if stdin == nil {
			stdin = os.Stdin
		}
		return session.HelperMain(stdin, env.Stdout, env.Stderr, env.HelperOptions...), true
	case plan.ActivateArg:
		// The activation of a package runs in a clone, as the user the
		// clone belongs to, started by the daemon through its runner.
		return plan.ActivateMain(args[1:], env.Stderr), true
	}
	return 0, false
}

// open opens the store, ensures the client token and listens, in that
// order, then builds the API with the routes of the packages built on the
// store. Its error is the line Run prints, named after the step that
// failed; on an error nothing stays open.
func (d *Daemon) open() (err error) {
	st, err := store.Open(d.cfg.Store.Path)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	log, err := event.Open(st, d.clock())
	if err != nil {
		st.Close()
		return fmt.Errorf("store: %w", err)
	}
	token, err := api.EnsureClientToken(d.cfg.TokenFile)
	if err != nil {
		st.Close()
		return fmt.Errorf("token: %w", err)
	}
	ln, err := net.Listen("tcp", d.cfg.Listen)
	if err != nil {
		st.Close()
		return fmt.Errorf("listen: %w", err)
	}
	d.store, d.log, d.ln = st, log, ln
	// A step that fails from here on leaves neither the store nor the
	// listen address open, nor the rules' subscription to the log.
	defer func() {
		if err != nil {
			if d.rules != nil {
				d.rules.Close()
			}
			ln.Close()
			st.Close()
		}
	}()
	d.api = api.New(token, api.HubReporterFunc(d.hubState), api.WithErrorLog(d.stderr))
	// One runner for every command the daemon runs, so that every one of
	// them runs through the helper as the session user.
	d.runner = &command.Runner{}
	d.runner.SetIdentity(d.users.Identity())
	d.api.SetStatusSource("isolation", func(context.Context) (any, error) {
		if d.users.User() == "" {
			return "unisolated", nil
		}
		return "user", nil
	})
	d.workspaces = workspace.New(st, d.hub, d.runner, d.cfg.ClonesDir)
	d.workspaces.DefaultDailyTokens = d.cfg.Limits.DailyTokens
	d.workspaces.Mount(d.api)
	d.notifier = notify.New(d.cfg.Notify.Command, d.stderr)
	d.inbox = inbox.New(st, log, d.clock(), d.workspaces, inbox.WithLog(d.stderr), inbox.WithNotifier(d.notifier))
	d.inbox.Mount(d.api)
	d.items = item.New(st, d.inbox, log, d.workspaces, d.clock(), d.stderr,
		item.WithHub(d.hub), item.WithCheckout(item.HubCheckout(d.hub, d.workspaces, d.runner, d.cfg.ClonesDir)))
	d.items.RegisterWith(d.workspaces)
	d.items.Mount(d.api)
	d.sessions = session.NewService(session.Deps{
		Store: st, Log: log, Hub: d.hub, Items: d.items, Inbox: d.inbox, Users: d.users,
		Roles: d.cfg.Roles, Dir: d.cfg.Sessions.Dir, Streams: filepath.Join(filepath.Dir(d.cfg.Store.Path), "streams"),
		Stall: d.cfg.Sessions.Stall, MaxTokens: d.cfg.Sessions.MaxTokens, Git: d.runner,
		Clock: d.clock(), Logger: d.stderr,
	})
	d.sessions.Mount(d.api)
	// The scheduler runs the sessions through the service, and resends at
	// each pass the reports the hub has not taken. It counts an item's
	// sessions in the service's history and each workspace's tokens of the
	// day as the service observes them, which the workspaces report as
	// their tokens used today.
	d.sched, err = sched.New(sched.Config{
		Log: log, Store: st, Items: d.items, Inbox: d.inbox, Runner: d.sessions, Hub: d.hub,
		History: d.sessions, MaxSessions: d.cfg.Items.MaxSessions, Workspaces: d.workspaces,
		MaxParallel: d.cfg.Sessions.MaxParallel, Interval: d.env.PassInterval,
		Flush: d.sessions.FlushReports, Clock: d.clock(), Logger: d.stderr,
	})
	if err != nil {
		return fmt.Errorf("scheduler: %w", err)
	}
	// The scheduler's hooks come before the session service's: when an
	// item is abandoned or done, its step and its waiting requests are
	// ended first, so that nothing asks for a session of it once its
	// sessions are ended and its directory is removed.
	d.sched.RegisterWith(d.items)
	d.sessions.RegisterWith(d.items)
	if err := d.wireWork(st, log); err != nil {
		return err
	}
	d.wireReports(st, log)
	d.sched.Mount(d.api)
	// A workspace added again after its removal is not paused.
	d.workspaces.OnRemoved(d.sched.WorkspaceRemoved)
	d.workspaces.Decorate(d.sched.DecorateWorkspace)
	d.sessions.ObserveUsage(d.sched.ObserveUsage)
	d.workspaces.SetTokensUsed(d.sched.TokensToday)
	return nil
}

// wireReports builds what tells the person of the work: the outcome
// numbers, the daily brief and the write-back to an item's issue, with
// their routes and hooks.
func (d *Daemon) wireReports(st *store.Store, log *event.Log) {
	// The outcome numbers read the items, their threads and decisions and
	// the session records, and count back from the daemon's clock.
	d.stats = stats.New(stats.Config{Workspaces: d.workspaces, Items: d.items, Inbox: d.inbox, Sessions: d.sessions,
		Clock: d.clock()})
	d.stats.Mount(d.api)
	// The daily brief reads what the outcome numbers read, and the files
	// outside an item's plan that its implementation evaluated.
	d.brief = brief.New(brief.Config{
		Store: st, Log: log, Workspaces: d.workspaces, Items: d.items, Inbox: d.inbox, Sessions: d.sessions, Stats: d.stats,
		OutsidePlan: d.impl.OutsidePlan, Notifier: d.notifier, At: d.cfg.Brief.At, Clock: d.clock(),
		Interval: d.env.BriefInterval, Logger: d.stderr,
	})
	d.brief.Mount(d.api)
	// The write-back to an item's issue names the item's change and the
	// commit it landed as, which the planning and the landing keep.
	d.forge = forge.New(forge.Config{
		Store: st, Log: log, Items: d.items, Inbox: d.inbox, Hub: d.hub, Change: d.changes.Get, Landing: d.land.Landing,
		Endpoint: d.hub.Endpoint(), Clock: d.clock(), Interval: orDefault(d.env.ForgeInterval, d.env.PassInterval),
		Logger: d.stderr,
	})
	d.forge.RegisterWith(d.items)
	d.workspaces.OnRemoved(d.forge.RemoveWorkspace)
}

// wireWork builds, in order, the services that carry an item from its
// plan to its end over the scheduler, and those of a person's notes and
// take-over over them. Its error is named after the step that failed.
func (d *Daemon) wireWork(st *store.Store, log *event.Log) error {
	if err := d.wirePlanning(st, log); err != nil {
		return fmt.Errorf("plans: %w", err)
	}
	if err := d.wireImplementation(st, log); err != nil {
		return fmt.Errorf("implementation: %w", err)
	}
	if err := d.wireLanding(st); err != nil {
		return fmt.Errorf("landing: %w", err)
	}
	if err := d.wireHealth(st, log); err != nil {
		return fmt.Errorf("health: %w", err)
	}
	if err := d.wirePublishing(st, log); err != nil {
		return fmt.Errorf("publishing: %w", err)
	}
	d.wireNotes(st, log)
	if err := d.wireTakeOver(st, log); err != nil {
		return fmt.Errorf("takeover: %w", err)
	}
	if err := d.wireRules(st, log); err != nil {
		return fmt.Errorf("rules: %w", err)
	}
	return nil
}

// wireRules builds the service that writes a recorded answer into its
// workspace's repository as a rule, through sessions of no item the
// scheduler runs, and lands, verifies and publishes an approved rule with
// the landing, the health command and the push of the items, and
// declares the rule decision with its handlers. It is there with or
// without the steps: a recorded answer is kept whatever runs the items.
func (d *Daemon) wireRules(st *store.Store, log *event.Log) error {
	d.rules = rule.New(rule.Config{
		Store: st, Log: log, Inbox: d.inbox, Hub: d.hub, Sessions: d.sched, Scopes: d.sessions,
		Workspaces: d.workspaces, Paused: d.sched.WorkspacePaused,
		Sync: d.syncBeforeLanding, Land: d.land.LandChange, Verify: d.health.VerifyTip, Push: d.publish.PushTip,
		Interval: d.env.RuleInterval, Clock: d.clock(), Logger: d.stderr,
	})
	// A removed workspace's threads go with it, and its rules with them.
	d.workspaces.OnRemoved(d.rules.RemoveWorkspace)
	return d.rules.RegisterDecision()
}

// syncBeforeLanding syncs the workspace slug from origin, as the landing
// of an item does before it lands, and hands the result to publishing
// under its lock of the workspace, which does what the result starts and
// returns nil only when a landing may go on. publish.Service.Sync expects
// its caller to hold that lock, which the rules do not (ADR 12).
func (d *Daemon) syncBeforeLanding(ctx context.Context, slug string) error {
	res, err := d.land.SyncOrigin(ctx, slug)
	res.Workspace, res.Err = slug, err
	return d.publish.HandleSync(ctx, res)
}

// wirePlanning builds the services that give an item its fork, its change
// and its plan, over the item, session and scheduler services, and
// registers their hooks, the plan route, the plan decision and the steps
// that plan an item.
func (d *Daemon) wirePlanning(st *store.Store, log *event.Log) error {
	// After the session service's hook: an abandoned item's sessions are
	// ended before its change is abandoned, so that none pushes to a change
	// the hub has closed.
	d.changes = change.New(st, log, d.hub, d.items, d.inbox)
	d.changes.RegisterWith(d.items)
	// After the change service, whose forks a plan's package number is read
	// through. The steps are what plans an item by itself; the route and
	// the service are there without them.
	d.plans = plan.New(plan.Config{
		Store: st, Log: log, Items: d.items, Inbox: d.inbox, Changes: d.changes, Hub: d.hub,
		Sessions: d.sched, Runner: d.runner, ClonesDir: d.cfg.ClonesDir,
	})
	d.plans.Mount(d.api)
	// An item that ended keeps no package text and no clone of its fork.
	d.plans.RegisterWith(d.items)
	// The plan decision and its handlers are there with or without the
	// steps: an answer a stopped daemon left is stored at every start.
	if err := d.plans.RegisterDecision(); err != nil {
		return err
	}
	if !d.env.NoPlanSteps {
		d.sched.RegisterStep(item.StateNew, d.plans.StepNew)
		d.sched.RegisterStep(item.StatePlanning, d.plans.StepPlanning)
		d.sched.RegisterStep(item.StateAwaitingApproval, d.plans.StepAwaiting)
	}
	return nil
}

// wireImplementation builds the service that implements a ready item and
// gates every version of its change, over the services that plan one, and
// the one that has every gated version reviewed, and registers their
// steps and the start guard with the scheduler. The gate runs as the
// session user, through the daemon's runner, which reads its answer from
// its standard output.
func (d *Daemon) wireImplementation(st *store.Store, log *event.Log) error {
	d.impl = impl.New(impl.Config{
		Store: st, Log: log, Hub: d.hub, Items: d.items, Inbox: d.inbox, Changes: d.changes, Plans: d.plans,
		Sessions: d.sched, Runner: d.runner, SessionsDir: d.cfg.Sessions.Dir,
		GateTimeout: d.cfg.Gate.Timeout, Clock: d.clock(), Logger: d.stderr,
	})
	// The blocked decision and its handlers are there with or without the
	// steps: an answer a stopped daemon left is carried out at every start.
	if err := d.impl.RegisterDecisions(); err != nil {
		return err
	}
	// The review of every gated version, over the implementation; its
	// decision and its handlers are there with or without the steps too.
	d.review = review.New(review.Config{
		Hub: d.hub, Items: d.items, Inbox: d.inbox, Changes: d.changes, Impl: d.impl, Sessions: d.sched, Logger: d.stderr,
	})
	if err := d.review.RegisterDecisions(); err != nil {
		return err
	}
	if !d.env.NoImplSteps {
		d.impl.RegisterSteps()
		d.review.RegisterSteps()
	}
	return nil
}

// wireLanding builds the service that lands an item's reviewed change,
// over the services that implement and review it, registers the markers
// that name what an item in landing waits for, its decisions and its
// step.
func (d *Daemon) wireLanding(st *store.Store) error {
	d.land = land.New(land.Config{
		Hub: d.hub, Store: st, Items: d.items, Inbox: d.inbox, Workspaces: d.workspaces, Sessions: d.sched,
		Changes: d.changes, Impl: d.impl, Notifier: d.notifier, Now: d.clock(), Logger: d.stderr,
	})
	d.land.RegisterMarkers()
	// The decisions and their handlers are there with or without the
	// step: an answer a stopped daemon left is carried out at every start.
	if err := d.land.RegisterDecisions(); err != nil {
		return err
	}
	if !d.env.NoLandSteps {
		d.land.RegisterSteps()
	}
	return nil
}

// wireHealth builds the service that runs the health command on every
// landed commit, over the services that plan, implement and land an
// item, and registers its decisions, its step and the start guard of the
// repair items.
func (d *Daemon) wireHealth(st *store.Store, log *event.Log) error {
	d.health = health.New(health.Config{
		Store: st, Log: log, Items: d.items, Inbox: d.inbox, Workspaces: d.workspaces, Changes: d.changes,
		Plans: d.plans, Impl: d.impl, Land: d.land, Hub: d.hub, Notifier: d.notifier, Sched: d.sched, Wake: d.sched.Wake, Now: d.clock(),
	})
	// The decision main_red with the handler of resume, and the function
	// the landing hands the answers to the approvals of reverting changes
	// to, are there with or without the step: the landing opens no approval
	// for an owner without one, and an answer a stopped daemon left is
	// carried out at every start.
	if err := d.health.RegisterDecisions(); err != nil {
		return err
	}
	// A repair item is ready before it has its finding (ADR 10); the guard
	// holds its sessions until then, with or without the steps.
	d.sched.RegisterGuard(health.GuardName, d.health.RepairGuard)
	if !d.env.NoPublishSteps {
		d.sched.RegisterStep(item.StateVerifying, d.health.VerifyStep)
	}
	return nil
}

// wirePublishing builds the service that pushes a workspace's default
// branch to origin once what landed on it is verified, over the services
// that verify and land an item, and registers its decision with its
// handler, the function the landing hands the result of every sync to, and
// its step.
func (d *Daemon) wirePublishing(st *store.Store, log *event.Log) error {
	d.publish = publish.New(publish.Config{
		Store: st, Log: log, Items: d.items, Inbox: d.inbox, Workspaces: d.workspaces, Changes: d.changes, Sessions: d.sessions,
		Health: d.health, Land: d.land, Hub: d.hub, Notifier: d.notifier, Sched: d.sched, Now: d.clock(), Logger: d.stderr,
	})
	// The decision origin with the handler of retry is there with or
	// without the step: the inbox serves and carries out one a stopped
	// daemon left.
	if err := d.publish.RegisterDecisions(); err != nil {
		return err
	}
	// Every sync before a landing is handed to the service, which decides
	// whether the landing goes on, with or without the steps.
	d.land.OnSyncResult(d.publish.HandleSync)
	if !d.env.NoPublishSteps {
		d.sched.RegisterStep(item.StatePublishing, d.publish.PublishStep)
	}
	return nil
}

// wireNotes builds the service that keeps the notes a person gives an
// item and hands each to the planner or the implementer, over the
// services that plan, implement and land an item, and registers its
// route. It is there with or without the steps: a note is kept and
// handed over whatever runs the item's next session.
func (d *Daemon) wireNotes(st *store.Store, log *event.Log) {
	d.notes = note.New(note.Config{
		Store: st, Log: log, Items: d.items, Inbox: d.inbox, Hub: d.hub,
		Planner: d.plans, Implementer: d.impl, Lander: d.land, Clock: d.clock(), Logger: d.stderr,
	})
	d.notes.Mount(d.api)
}

// wireTakeOver builds the service that hands an item to the person, over
// the scheduler, whose pause flag holds a taken-over item, and the
// services that plan, implement and land an item, and registers its
// route, the marker of a taken-over item, after the landing's, the
// landing condition that keeps it from landing, and the function that
// gives the item back at its resume. It is there with or
// without the steps: a take-over holds the item whatever runs its steps.
func (d *Daemon) wireTakeOver(st *store.Store, log *event.Log) error {
	d.takeover = takeover.New(takeover.Config{
		Store: st, Log: log, Items: d.items, Inbox: d.inbox, Changes: d.changes, Versions: d.impl, Hub: d.hub,
		Holder: d.sched, Clock: d.clock(), Logger: d.stderr,
	})
	d.takeover.RegisterMarker()
	if err := d.takeover.RegisterCondition(d.land); err != nil {
		return err
	}
	d.takeover.Mount(d.api)
	// The resume of a taken-over item gives it back.
	d.sched.OnResume(d.takeover.GiveBack)
	// The option take_over goes to kinds the scheduler, the implementation,
	// the review and the landing declared, with or without their steps.
	var opts takeover.Options = d.inbox
	if d.env.TakeOverOptions != nil {
		opts = d.env.TakeOverOptions(opts)
	}
	return d.takeover.RegisterOption(opts)
}

// startNotes runs the reader of the event log through which the notes
// learn which session they reached, until the shutdown step "notes" stops
// it, before the store closes. It reads from the newest event of the
// daemon's start.
func (d *Daemon) startNotes() { d.runUntilShutdown("notes", d.notes.Follow) }

// startImplementation runs the reader of the event log through which the
// implementation learns that an item's implementer started, until the
// shutdown step "implementation" stops it, before the store closes. It
// reads from the newest event of the daemon's start, so that none the
// scheduler's first pass leads to is missed.
func (d *Daemon) startImplementation() { d.runUntilShutdown("implementation", d.impl.Follow) }

// startForkPass sets the lifetime of the running items' forks at once
// and then every impl.ForkInterval, so that the hub removes no fork under
// running work, until the shutdown step "forks" stops it. A daemon that
// implements no item by itself keeps no fork alive either.
func (d *Daemon) startForkPass() {
	if d.env.NoImplSteps {
		return
	}
	d.runUntilShutdown("forks", func(ctx context.Context) {
		ticker := time.NewTicker(impl.ForkInterval)
		defer ticker.Stop()
		d.impl.KeepForks(ctx, ticker.C)
	})
}

// startLandPass evaluates the conditions of the items whose release
// check passed at once and then every pass interval, so that the check is
// withdrawn on the hub when one stops holding, until the shutdown step
// "landing" stops it. A daemon that lands no item by itself releases
// none either.
func (d *Daemon) startLandPass() {
	if d.env.NoLandSteps {
		return
	}
	d.runUntilShutdown("landing", d.land.Run)
}

// startInbox runs the inbox's loop: at once the answers a stopped daemon
// left are carried out and the reminders due written, then it goes on
// until the shutdown step inbox stops it, before the store closes. The
// packages have registered their decision kinds and handlers by then.
func (d *Daemon) startInbox() { d.runUntilShutdown("inbox", d.inbox.Run) }

// recoverSessions records the sessions a daemon that died left running as
// interrupted, before the scheduler starts, so that each item's step asks
// for a new session at its first pass; a failure is reported and the
// daemon goes on, since the next start tries again.
func (d *Daemon) recoverSessions(ctx context.Context) {
	if err := d.sessions.Recover(ctx); err != nil {
		fmt.Fprintf(d.stderr, "sessions: %v\n", err)
	}
}

// recoverTakeOvers holds, before the scheduler starts, the item of every
// take-over a daemon that stopped before its hold left; a failure is
// reported and the daemon goes on, since the next start tries again.
func (d *Daemon) recoverTakeOvers(ctx context.Context) {
	if err := d.takeover.Recover(ctx); err != nil {
		fmt.Fprintf(d.stderr, "takeover: %v\n", err)
	}
}

// recoverNotes hands to their implementer, before the scheduler starts,
// the notes a daemon that stopped, or a hand-over that failed, left with
// no session to carry them; a failure is reported and the daemon goes on,
// since the item's next update and the next start try again.
func (d *Daemon) recoverNotes(ctx context.Context) {
	if err := d.notes.Recover(ctx); err != nil {
		fmt.Fprintf(d.stderr, "notes: %v\n", err)
	}
}

// recoverTips runs the health command, before the landing and the
// scheduler start, on every tip a sync brought in that a stopped daemon
// left awaiting it; a failure is reported and the daemon goes on, since
// the tip stays pending, which holds the pushes, and the next sync of its
// workspace runs it again.
func (d *Daemon) recoverTips(ctx context.Context) {
	if err := d.health.Recover(ctx); err != nil {
		fmt.Fprintf(d.stderr, "health: %v\n", err)
	}
}

// startSyncTries begins the tries of the syncs a stopped daemon left
// counted, and registers the shutdown step "syncs", which stops every try
// before the store closes; the counts stay in the store for the next
// start. A failure to read them is reported and the daemon goes on.
func (d *Daemon) startSyncTries(ctx context.Context) {
	if err := d.publish.ResumeSyncs(ctx); err != nil {
		fmt.Fprintf(d.stderr, "publishing: %v\n", err)
	}
	d.OnShutdown("syncs", d.publish.StopSyncs)
}

// stopSessionsAtShutdown registers the shutdown step "sessions", before
// the step "scheduler": it stops the passes and the waiting requests and
// ends the steps' context, ends every running session, a step's or not, as
// interrupted, and returns once their ends are recorded and the steps
// have returned, while the store is open.
func (d *Daemon) stopSessionsAtShutdown() {
	d.OnShutdown("sessions", func(ctx context.Context) error {
		d.sched.Stop()
		ended := d.sessions.InterruptAll(ctx)
		return errors.Join(ended, d.sched.Wait(ctx))
	})
}

// startRules runs the passes over the rules, which store the rules of the
// answers a stopped daemon left and follow the event log from the newest
// event of the daemon's start, until the shutdown step "rules" stops them,
// before the step "sessions": a rule's session waiting for its start
// returns, and one that runs ends as interrupted, which counts nothing.
func (d *Daemon) startRules() { d.runUntilShutdown("rules", d.rules.Run) }

// startBrief makes today's brief when its time of the day passed while the
// daemon was stopped, before the API serves, so that it covers what the
// store held at the start; then it makes each day's once its time passed,
// until the shutdown step "brief" stops it, before the notifier stops.
func (d *Daemon) startBrief(ctx context.Context) {
	d.brief.Start(ctx)
	d.runUntilShutdown("brief", d.brief.Run)
}

// startForge records, before the API serves, the write of every item
// imported from an issue that a stopped daemon left done or abandoned
// without one, and then sends the writes until the shutdown step "forge"
// stops it, before the notifier stops; a failure to record is reported and
// the daemon goes on, since the next start records them.
func (d *Daemon) startForge(ctx context.Context) {
	if err := d.forge.Start(ctx); err != nil {
		fmt.Fprintln(d.stderr, err)
	}
	d.runUntilShutdown("forge", d.forge.Run)
}

// startScheduler runs the scheduler's passes, which the API's listener is
// open for, until the shutdown step "scheduler" stops them; the steps
// still running are ended and waited for, before the notifier and the
// store stop.
func (d *Daemon) startScheduler() { d.runUntilShutdown("scheduler", d.sched.Run) }

// startHubWatch runs the hub watch, which writes the hub's outage and a
// refused token to the workspaces' threads, until the shutdown step
// "hub watch" stops it.
func (d *Daemon) startHubWatch() {
	w := inbox.NewHubWatch(d.hub.Monitor(), d.workspaces, d.inbox, d.notifier, d.clock(),
		inbox.WithOutageThreshold(d.env.OutageThreshold), inbox.WithWatchInterval(d.env.HubWatchInterval))
	d.runUntilShutdown("hub watch", w.Run)
}

// runUntilShutdown runs loop in a goroutine until the shutdown step name
// cancels its context and waits for it to return.
func (d *Daemon) runUntilShutdown(name string, loop func(context.Context)) {
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		loop(ctx)
	}()
	d.OnShutdown(name, func(stepCtx context.Context) error {
		stop()
		select {
		case <-done:
			return nil
		case <-stepCtx.Done():
			return stepCtx.Err()
		}
	})
}

// removeStrayClones removes the clones a registration cut off by a crash
// left; a failure is reported and the daemon goes on, since such a clone
// is only left in place.
func (d *Daemon) removeStrayClones(ctx context.Context) {
	if err := d.workspaces.RemoveStrayClones(ctx); err != nil {
		fmt.Fprintf(d.stderr, "workspaces: %v\n", err)
	}
}

// clock is the time source of the events and of the hub's first failure.
func (d *Daemon) clock() func() time.Time {
	if d.env.Clock == nil {
		return time.Now
	}
	return d.env.Clock
}

// hubState is what the status reports about the hub, from the monitor.
func (d *Daemon) hubState() api.HubState {
	s := d.hub.Monitor().State()
	return api.HubState{
		Endpoint:         d.hub.Endpoint(),
		Reachable:        s.Reachable,
		UnreachableSince: s.UnreachableSince,
		CredentialError:  s.CredentialError,
	}
}

// prune drops the event log's expired events; a failure is reported and
// the daemon goes on, since the events are only kept longer.
func (d *Daemon) prune(ctx context.Context) {
	if err := d.log.Prune(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintln(d.stderr, err)
	}
}

// pruneStreams removes the streams of the sessions that ended more than 30
// days ago; a failure is reported and the daemon goes on, since the
// streams are only kept longer.
func (d *Daemon) pruneStreams(ctx context.Context) {
	if err := d.sessions.PruneStreams(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintf(d.stderr, "sessions: %v\n", err)
	}
}

// streamPruneLoop prunes the streams every interval until ctx is done.
func (d *Daemon) streamPruneLoop(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.pruneStreams(ctx)
		}
	}
}

// pruneLoop prunes the event log every interval until ctx is done.
func (d *Daemon) pruneLoop(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.prune(ctx)
		}
	}
}

// Daemon is the state of one run of nightshiftd.
type Daemon struct {
	env        Env
	configPath string
	cfg        config.Config
	hub        *hub.Client
	store      *store.Store
	log        *event.Log
	ln         net.Listener
	api        *api.Server
	runner     *command.Runner
	users      *session.UserRunner
	workspaces *workspace.Service
	inbox      *inbox.Inbox
	items      *item.Service
	sessions   *session.Service
	sched      *sched.Scheduler
	changes    *change.Service
	plans      *plan.Service
	impl       *impl.Service
	review     *review.Service
	land       *land.Service
	notes      *note.Service
	takeover   *takeover.Service
	health     *health.Service
	publish    *publish.Service
	rules      *rule.Service
	stats      *stats.Service
	brief      *brief.Service
	forge      *forge.Service
	notifier   *notify.Notifier
	// stderr is env.Stderr, safe for the daemon's goroutines to share.
	stderr io.Writer

	// reloading makes reloads run one at a time.
	reloading sync.Mutex
	// mu guards steps.
	mu    sync.Mutex
	steps []shutdownStep
}

// Addr is the host:port the API listens on.
func (d *Daemon) Addr() string { return d.ln.Addr().String() }

// Hub is the daemon's client of the hub.
func (d *Daemon) Hub() *hub.Client { return d.hub }

// Log is the daemon's event log, which other packages append to.
func (d *Daemon) Log() *event.Log { return d.log }

// Runner runs every shell command of the daemon: the health commands and
// git of the workspaces, and the commands of the packages built after
// them, all through the helper as the session user.
func (d *Daemon) Runner() *command.Runner { return d.runner }

// Users runs commands and reads, writes and removes files as the session
// user, or as the daemon's user when sessions are unisolated.
func (d *Daemon) Users() *session.UserRunner { return d.users }

// Workspaces is the service of the registered workspaces.
func (d *Daemon) Workspaces() *workspace.Service { return d.workspaces }

// Inbox is the daemon's threads, which other packages write to.
func (d *Daemon) Inbox() *inbox.Inbox { return d.inbox }

// Items is the daemon's work items, which other packages move through
// their states.
func (d *Daemon) Items() *item.Service { return d.items }

// Sessions runs the agent sessions of the work items.
func (d *Daemon) Sessions() *session.Service { return d.sessions }

// Scheduler calls the items' steps and runs the sessions they ask for;
// the packages that drive the items register their steps and start
// guards with it.
func (d *Daemon) Scheduler() *sched.Scheduler { return d.sched }

// Changes holds each item's task fork and change on the hub; the packages
// that plan, implement and land an item create and read them through it.
func (d *Daemon) Changes() *change.Service { return d.changes }

// Plans holds each item's plan: its package number, its package and what
// its reviews and the person said of it.
func (d *Daemon) Plans() *plan.Service { return d.plans }

// Impl implements the items that are ready: it starts their implementer
// sessions and holds an item back for the packages its package depends
// on.
func (d *Daemon) Impl() *impl.Service { return d.impl }

// Review reviews every gated version of an item's change and takes a
// disagreement to the person.
func (d *Daemon) Review() *review.Service { return d.review }

// Land lands the items whose change was reviewed, under the hub's
// landing policy; the packages built after it add their conditions and
// land changes of their own through it.
func (d *Daemon) Land() *land.Service { return d.land }

// Notes is the service that keeps the notes a person gives an item.
func (d *Daemon) Notes() *note.Service { return d.notes }

// Notifier runs the notification command, which other packages call with
// their events.
func (d *Daemon) Notifier() *notify.Notifier { return d.notifier }
