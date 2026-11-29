// Package health runs a workspace's health command on every commit that
// lands on its default branch, and turns the workspace red when the
// command fails there.
package health

import (
	"context"
	"sync"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

func init() {
	store.Register("health",
		// One row per incident: the workspace, the item whose landed commit
		// failed (0 for one no item is to blame for), the commit, the
		// phase, the reason, every run of the health command for it with
		// its commit, its result and the output of a failed one, as a JSON
		// array, the repair item (0 for none) with the names of what was
		// already asked of it, as a JSON array, the reverting changes it
		// opened with their stage and landed commit, as a JSON array, the
		// open main_red decision (0 for none), whether the person was told
		// of it, and when it was opened and closed (RFC 3339 in UTC, empty
		// while open).
		`CREATE TABLE health_incidents (
			id INTEGER PRIMARY KEY,
			workspace TEXT NOT NULL,
			item INTEGER NOT NULL DEFAULT 0,
			commit_sha TEXT NOT NULL,
			phase TEXT NOT NULL,
			reason TEXT NOT NULL DEFAULT '',
			runs TEXT NOT NULL DEFAULT '[]',
			repair_item INTEGER NOT NULL DEFAULT 0,
			repair_done TEXT NOT NULL DEFAULT '[]',
			reverts TEXT NOT NULL DEFAULT '[]',
			main_red_decision INTEGER NOT NULL DEFAULT 0,
			notified INTEGER NOT NULL DEFAULT 0,
			opened_at TEXT NOT NULL,
			closed_at TEXT NOT NULL DEFAULT ''
		)`,
		// A workspace has one open incident at most.
		`CREATE UNIQUE INDEX health_incidents_open ON health_incidents (workspace) WHERE phase <> 'closed'`,
		// Per workspace: the tip a sync moved its default branch to, which
		// awaits a health command, and since when.
		`CREATE TABLE health_tips (
			workspace TEXT PRIMARY KEY,
			commit_sha TEXT NOT NULL,
			since TEXT NOT NULL
		)`,
		// Per item in verifying: that it waited while its workspace was
		// red, for the incident (0 for none), and since when.
		`CREATE TABLE health_waited (
			item INTEGER PRIMARY KEY,
			workspace TEXT NOT NULL,
			incident INTEGER NOT NULL DEFAULT 0,
			since TEXT NOT NULL
		)`,
		// Per answered main_red decision: its item, 0 for one on the
		// workspace's thread, and whether its answer was carried out; a
		// row not carried out is the answer of a paused item, kept for its
		// resume.
		`CREATE TABLE health_answers (
			decision INTEGER PRIMARY KEY,
			item INTEGER NOT NULL DEFAULT 0,
			carried INTEGER NOT NULL DEFAULT 0
		)`,
		// Every commit of a workspace the health command passed on, with
		// the item in verifying whose step ran it (0 for the commit of a
		// tip, a repair, a revert or a resume) and when: a push publishes
		// only a head named here (ADR 10), and an item named here has its
		// health entry written.
		`CREATE TABLE health_passes (
			workspace TEXT NOT NULL,
			commit_sha TEXT NOT NULL,
			item INTEGER NOT NULL DEFAULT 0,
			at TEXT NOT NULL,
			PRIMARY KEY (workspace, commit_sha, item)
		)`,
		`CREATE INDEX health_passes_item ON health_passes (item) WHERE item <> 0`,
	)
}

// The phases of an incident.
const (
	PhaseRepairing = "repairing"
	PhaseReverting = "reverting"
	PhaseMainRed   = "main_red"
	PhaseClosed    = "closed"
)

// EventWorkspaceRed is the event the notifier is told when a workspace
// turns red.
const EventWorkspaceRed = "workspace_red"

// TailLines is how many of the last lines of a health command's output
// are kept.
const TailLines = 200

// Workspaces reads a registered workspace, runs its health command on a
// commit of its clone and sets its state.
type Workspaces interface {
	Get(ctx context.Context, slug string) (workspace.Workspace, error)
	RunHealth(ctx context.Context, slug, commit string, tailLines int) (command.Result, error)
	SetState(ctx context.Context, slug string, state workspace.State) error
}

// Changes gives an item's change: the workspace it lands in and its
// number there.
type Changes interface {
	Get(ctx context.Context, n int64) (change.Record, error)
}

// Plans opens an item's plan decision again.
type Plans interface {
	Reopen(ctx context.Context, n int64, reason string, extra []plan.Evidence) error
}

// Impl is what the service asks of the implementation for a repair: its
// package, its finding and its class.
type Impl interface {
	UsePackageOf(ctx context.Context, n, of int64) error
	Rework(ctx context.Context, n int64, findings []impl.Finding) error
	SetClass(ctx context.Context, n int64, class sched.Class) error
}

// Land is what the service asks of the landing: the mark of a repair,
// the land of a change and the approval of one.
type Land interface {
	SetRepair(ctx context.Context, n int64, on bool) error
	LandChange(ctx context.Context, req land.Request) (land.Outcome, error)
	OpenApproval(ctx context.Context, req land.ApprovalRequest) (inbox.Decision, error)
	OnApprovalAnswered(owner string, fn func(ctx context.Context, a land.Approval) error)
}

// Hub is what the service reads of the hub and asks of it: a change, a
// workspace object, a check and the revert of a change.
type Hub interface {
	Change(ctx context.Context, slug string, number int64, include ...string) (hub.Change, error)
	Workspace(ctx context.Context, slug string) (hub.Workspace, error)
	ReportCheck(ctx context.Context, slug string, number int64, name, status string, version int, summary string) error
	Revert(ctx context.Context, slug string, number int64) (hub.Change, error)
}

// Notifier tells the person of an event, without waiting for them.
type Notifier interface {
	Notify(e notify.Event)
}

// Scheduler says whether an item is paused, and calls the functions
// registered with OnResume with an item a resume lets go.
type Scheduler interface {
	Paused(n int64) bool
	OnResume(fn func(ctx context.Context, it item.Item) error)
}

// Config is what a Service is built from.
type Config struct {
	Store      *store.Store
	Log        *event.Log
	Items      *item.Service
	Inbox      *inbox.Inbox
	Workspaces Workspaces
	Changes    Changes
	Plans      Plans
	Impl       Impl
	Land       Land
	Hub        Hub
	Notifier   Notifier
	// Sched holds the answers of a paused item until its resume; nil for
	// a scheduler that pauses nothing.
	Sched Scheduler
	// Wake has the scheduler call the steps again soon, after an answer
	// the steps wait for; nil for none.
	Wake func()
	// Now is the clock of what the service stores and notifies; time.Now
	// when nil.
	Now func() time.Time
}

// Service verifies what lands on the workspaces' default branches.
type Service struct {
	cfg Config

	// mu guards locks, one per workspace.
	mu    sync.Mutex
	locks map[string]chan struct{}
}

// New returns a service built from cfg.
func New(cfg Config) *Service {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{cfg: cfg, locks: map[string]chan struct{}{}}
}

// Incident is one failed health command of a workspace and what the
// service did about it, until the workspace is green again: the item
// whose landed commit failed, 0 for none, the commit, the phase, the
// reason, the output of the failed command that opened it, every run of
// the health command for it, and its repair item, 0 for none.
type Incident struct {
	ID         int64
	Workspace  string
	Item       int64
	Commit     string
	Phase      string
	Reason     string
	Output     []string
	Runs       []Run
	RepairItem int64
	// Reverts are the reverting changes the incident asks for, in the
	// order they are asked, and Decision the main_red decision opened for
	// it, 0 for none.
	Reverts  []Revert
	Decision int64
	OpenedAt time.Time
}

// Run is one run of the health command for an incident: the commit it
// ran on, its result ("passed", "exited <N>" or "timed out"), for a run
// that failed the last lines of its output, and whether it ran for the
// answer resume of a main_red decision, after every refusal the incident
// records.
type Run struct {
	Commit   string   `json:"commit"`
	Result   string   `json:"result"`
	Output   []string `json:"output,omitempty"`
	Answered bool     `json:"answered,omitempty"`
}
