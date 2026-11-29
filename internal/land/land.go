// Package land lands an item's reviewed change under the hub's landing
// policy.
package land

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// The kinds of an Outcome.
const (
	KindLanded          = "landed"
	KindPendingApproval = "pending_approval"
	KindPending         = "pending"
	KindBlocked         = "blocked"
	KindConflict        = "conflict"
	KindVersionMismatch = "version_mismatch"
	KindFailed          = "failed"
)

// The defaults of the service's intervals and counts.
const (
	DefaultPollInterval  = 2 * time.Second
	DefaultPollLimit     = 10 * time.Minute
	DefaultRetryInterval = time.Minute
	DefaultRetryCount    = 5
	DefaultPassInterval  = 5 * time.Second
)

// landWait is how many seconds a land request asks the hub to wait for
// the attempt's end before it answers it as running.
const landWait = 30

// Scheduler is the part of the scheduler the service uses: whether an
// item or its workspace is paused, what is called at a pause, the
// decision of failures in a row, and the registration of a step.
type Scheduler interface {
	Paused(n int64) bool
	OnPause(fn func(ctx context.Context, it item.Item) error)
	OpenSessionFailed(ctx context.Context, n int64, step string, failures []sched.Failure) (inbox.Decision, error)
	RegisterStep(state string, fn sched.StepFunc)
}

// Changes gives an item's change: the workspace of its target branch and
// its number there.
type Changes interface {
	Get(ctx context.Context, n int64) (change.Record, error)
}

// Impl is what the service uses of the implementation: a rework, the
// report of a check on the current version of an item's change, the
// blocked decision, the restoring of an expired fork, the handlers of an
// item's decisions, which keep the answers of a paused item, and the
// carrying out of the answers kept.
type Impl interface {
	Rework(ctx context.Context, n int64, findings []impl.Finding) error
	ReportCheck(ctx context.Context, n int64, name, status, summary string) error
	OpenBlocked(ctx context.Context, n int64, reqs []impl.Requirement) (inbox.Decision, error)
	RestoreFork(ctx context.Context, n int64) error
	OnAnswer(kind, option string, fn inbox.Handler)
	CarryOutKept(ctx context.Context, n int64) (int, error)
}

// Workspaces reads and sets a registered workspace's state.
type Workspaces interface {
	Get(ctx context.Context, slug string) (workspace.Workspace, error)
	SetState(ctx context.Context, slug string, state workspace.State) error
}

// Config is what a Service is built from. A zero interval or count takes
// its default. LandChange needs Hub alone; the step and the conditions
// need the rest.
type Config struct {
	Hub        *hub.Client
	Store      *store.Store
	Items      *item.Service
	Inbox      *inbox.Inbox
	Workspaces Workspaces
	Sessions   Scheduler
	Changes    Changes
	Impl       Impl
	Notifier   inbox.Notifier
	// Logger is where a pass of Run that fails is written; nowhere when
	// nil.
	Logger io.Writer
	// Now is the clock of what the service stores; time.Now when nil.
	Now func() time.Time
	// PollInterval is how often a running land attempt is read, and
	// PollLimit how long it is read before the land is taken as failed.
	PollInterval time.Duration
	PollLimit    time.Duration
	// RetryInterval is how long after a failed land the next is asked
	// for, at most RetryCount times.
	RetryInterval time.Duration
	RetryCount    int
	// PassInterval is how often the conditions of the items whose release
	// check passed are evaluated again.
	PassInterval time.Duration
}

// Service lands items' changes.
type Service struct {
	cfg Config

	// mu guards the conditions registered, the function a sync's result
	// is given to, the workspaces' locks, the items' release locks and the
	// functions approvals are handed to, by owner.
	mu         sync.Mutex
	conditions []namedCondition
	onSync     func(ctx context.Context, res SyncResult) error
	locks      map[string]chan struct{}
	releases   map[int64]chan struct{}
	owners     map[string]func(context.Context, Approval) error

	// approving makes approval decisions be opened one at a time, so that
	// a request has one open decision at most.
	approving sync.Mutex

	// policyMu makes the hold of a workspace for its policy, and the
	// handling of a policy answer, one at a time, so that a workspace has
	// one open policy decision at most.
	policyMu sync.Mutex

	// releaseWait, when set, is called with the item whose release lock
	// a caller is about to wait for; tests set it.
	releaseWait func(n int64)
}

// New returns a service built from cfg.
func New(cfg Config) *Service {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.PollLimit <= 0 {
		cfg.PollLimit = DefaultPollLimit
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = DefaultRetryInterval
	}
	if cfg.RetryCount <= 0 {
		cfg.RetryCount = DefaultRetryCount
	}
	if cfg.PassInterval <= 0 {
		cfg.PassInterval = DefaultPassInterval
	}
	return &Service{cfg: cfg, locks: map[string]chan struct{}{}, releases: map[int64]chan struct{}{}}
}

// Request names the version of a change LandChange lands, and the agent
// session it comes from.
type Request struct {
	Workspace string
	Change    int64
	Version   int
	SessionID string
}

// Outcome is the hub's answer to a land: its Kind, the attempt it was
// answered with, and what the kind carries. LandedSHA is the landed
// commit of KindLanded; Requirements are the policy's of
// KindPendingApproval, KindPending and KindBlocked; Conflict is the report
// of KindConflict; Reason says why for KindFailed, and what is missing for
// KindPendingApproval, KindPending and KindBlocked.
type Outcome struct {
	Kind         string
	Attempt      hub.LandAttempt
	LandedSHA    string
	Requirements []hub.Requirement
	Conflict     *hub.ConflictReport
	Reason       string
}

// LandChange asks the hub, with the worker token, to land the version
// req.Version of the change req.Change of req.Workspace, and returns the
// hub's answer as an Outcome. It evaluates no landing condition, reports
// no check, changes no item and waits behind no other landing of the
// workspace: a caller that lands under other conditions than an item's
// own uses it. A running attempt is read until it ends, for at most the
// poll limit. The error is for a hub that could not be asked.
func (s *Service) LandChange(ctx context.Context, req Request) (Outcome, error) {
	start := time.Now()
	body := hub.LandBody{ExpectedVersion: req.Version, SessionID: req.SessionID}
	answer, err := s.cfg.Hub.Land(ctx, req.Workspace, req.Change, body, landWait)
	if err != nil {
		return Outcome{}, err
	}
	// A session the hub no longer links must not strand the land: the
	// session only names where the change came from.
	if answer.ErrorType == "unknown_session" && body.SessionID != "" {
		body.SessionID = ""
		if answer, err = s.cfg.Hub.Land(ctx, req.Workspace, req.Change, body, landWait); err != nil {
			return Outcome{}, err
		}
	}
	running := answer.Attempt.Status == hub.AttemptRunning && answer.Attempt.ID != "" &&
		(answer.Status < http.StatusBadRequest || answer.ErrorType == "land_in_progress")
	if running {
		attempt, err := s.follow(ctx, req.Workspace, answer.Attempt, start)
		if err != nil {
			return Outcome{}, err
		}
		if attempt.Status == hub.AttemptRunning {
			return Outcome{Kind: KindFailed, Attempt: attempt, Reason: "land attempt " + attempt.ID + " is still running"}, nil
		}
		answer = hub.LandAnswer{Status: http.StatusOK, Attempt: attempt, ErrorType: errorTypeOf(attempt)}
	}
	return s.outcome(ctx, req, answer), nil
}

// follow reads the running attempt a at the poll interval until its status
// is no longer running, or until the poll limit counted from start is
// reached, and returns it as last read. Time here is the real clock's: the
// poll waits in real time.
func (s *Service) follow(ctx context.Context, slug string, a hub.LandAttempt, start time.Time) (hub.LandAttempt, error) {
	timer := time.NewTimer(s.cfg.PollInterval)
	defer timer.Stop()
	for a.Status == hub.AttemptRunning && time.Since(start) < s.cfg.PollLimit {
		select {
		case <-ctx.Done():
			return hub.LandAttempt{}, ctx.Err()
		case <-timer.C:
		}
		read, err := s.cfg.Hub.LandAttempt(ctx, slug, a.ID)
		var he *hub.Error
		switch {
		case errors.As(err, &he):
			// The hub answered, and lost the attempt: a final answer.
			return hub.LandAttempt{ID: a.ID, Status: hub.AttemptFailed, Error: refusal(he.ErrorType, he.Code, he.Message)}, nil
		case err != nil:
			return hub.LandAttempt{}, err
		}
		a = read
		timer.Reset(s.cfg.PollInterval)
	}
	return a, nil
}

// errorTypeOf is the name the hub gives the refusal of a land whose
// attempt ended as a did, for an attempt answered without a refusal.
func errorTypeOf(a hub.LandAttempt) string {
	switch a.Status {
	case hub.AttemptConflict:
		return "land_conflict"
	case hub.AttemptBlocked:
		return "policy_blocked"
	case hub.AttemptFailed:
		return "land_failed"
	}
	return ""
}

// refusal is "<name>: <message>" for an error the hub named either way.
func refusal(errorType, code, message string) string {
	name := errorType
	if name == "" {
		name = code
	}
	return name + ": " + message
}

// outcome maps the hub's answer to a land of req to an Outcome.
func (s *Service) outcome(ctx context.Context, req Request, answer hub.LandAnswer) Outcome {
	a := answer.Attempt
	out := Outcome{Attempt: a}
	switch {
	case answer.Status < http.StatusBadRequest && a.Status == hub.AttemptLanded:
		out.Kind, out.LandedSHA = KindLanded, a.LandedSHA
	case answer.ErrorType == "version_mismatch":
		out.Kind = KindVersionMismatch
	case answer.ErrorType == "land_conflict" && a.Conflict != nil:
		out.Kind, out.Conflict = KindConflict, a.Conflict
	case answer.ErrorType == "policy_blocked" && a.Blocked != nil:
		out = s.blocked(ctx, req, answer)
	default:
		out.Kind = KindFailed
		detail := a.Error
		if detail == "" {
			detail = answer.Message
		}
		name := answer.ErrorType
		if name == "" {
			name = fmt.Sprintf("status %d", answer.Status)
		}
		out.Reason = name + ": " + detail
	}
	return out
}

// blocked maps an answer the policy refused: blocked by a rule or by the
// change itself, pending on an approval, or pending on something else.
func (s *Service) blocked(ctx context.Context, req Request, answer hub.LandAnswer) Outcome {
	b := answer.Attempt.Blocked
	out := Outcome{Attempt: answer.Attempt, Requirements: b.Requirements}
	if b.Status == "blocked" {
		out.Kind = KindBlocked
		if blocks := blocking(b.Requirements); len(blocks) > 0 {
			out.Reason = "policy_blocked: blocked under rule " + blocks[0].Rule
			return out
		}
		out.Reason = "policy_blocked: blocked: " + s.landingReason(ctx, req, answer.Message)
		return out
	}
	if lacking := lackingApproval(b.Requirements); len(lacking) > 0 {
		r := lacking[0]
		out.Kind = KindPendingApproval
		out.Reason = fmt.Sprintf("policy_blocked: %d of %d approvals count under rule %s", r.Approvals.Counted, r.Approvals.Required, r.Rule)
		return out
	}
	out.Kind = KindPending
	for _, r := range b.Requirements {
		if r.Satisfied {
			continue
		}
		for _, c := range r.Checks {
			if c.Status != hub.CheckPassed {
				out.Reason = fmt.Sprintf("policy_blocked: check %s is %s under rule %s", c.Name, c.Status, r.Rule)
				return out
			}
		}
	}
	out.Reason = "policy_blocked: " + answer.Message
	return out
}

// landingReason is the reason the hub gives the landing of the change of
// req, for a block no rule makes: the land's answer does not carry it, the
// change's landing does. The answer's message stands in when the change
// cannot be read or gives none.
func (s *Service) landingReason(ctx context.Context, req Request, message string) string {
	ch, err := s.cfg.Hub.Change(ctx, req.Workspace, req.Change)
	if err != nil || ch.Landing.Reason == "" {
		return message
	}
	return ch.Landing.Reason
}
