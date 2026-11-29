// Package rule writes an answer the person asked to keep into the
// repository of its workspace as a rule: an ADR, a line of the steering
// file or a file under docs/decisions/, written by a planner session of no
// item on a fork of its own, and proposed to the person as a change.
package rule

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// KindRule is the kind of the decision that asks the person to approve a
// rule's text.
const KindRule = "rule"

// The options of a rule decision.
const (
	OptionApprove = "approve"
	OptionRevise  = "revise"
	OptionDiscard = "discard"
)

// The states of a rule.
const (
	StateWriting   = "writing"
	StateProposed  = "proposed"
	StateApproved  = "approved"
	StateLanded    = "landed"
	StatePublished = "published"
	StateDiscarded = "discarded"
	StateFailed    = "failed"
)

// The targets of a rule: where in the repository it is written.
const (
	TargetADR       = "adr"
	TargetSteering  = "steering"
	TargetDecisions = "decisions"
)

// DefaultInterval is how often Run passes over the rules when nothing woke
// it, and DefaultRetry how long a rule whose handling failed is left
// before it is handled again.
const (
	DefaultInterval = time.Second
	DefaultRetry    = 30 * time.Second
)

// Sessions runs the sessions of the rules; *sched.Scheduler is one.
type Sessions interface {
	RunSession(ctx context.Context, req sched.Request) (session.RunResult, error)
}

// Scopes removes the directory of a scope's sessions; *session.Service is
// one.
type Scopes interface {
	RemoveScope(ctx context.Context, key string) error
}

// Hub is what the service reads of the hub and asks of it; *hub.Client is
// one.
type Hub interface {
	Available(cred hub.Credential) bool
	CreateFork(ctx context.Context, parent, name, purpose string) (hub.Fork, error)
	Workspace(ctx context.Context, slug string) (hub.Workspace, error)
	Tree(ctx context.Context, slug, ref, path string) ([]hub.TreeEntry, error)
	File(ctx context.Context, slug, ref, path string) ([]byte, error)
	Diff(ctx context.Context, slug, base, head string) (hub.Diff, error)
	OpenChange(ctx context.Context, slug string, n hub.NewChange) (hub.Change, error)
	Change(ctx context.Context, slug string, number int64, include ...string) (hub.Change, error)
	AbandonChange(ctx context.Context, slug string, number int64, reason string) (hub.Change, error)
	ReportCheck(ctx context.Context, slug string, number int64, name, status string, version int, summary string) error
}

// Workspaces gives a registered workspace's state; *workspace.Service is
// one.
type Workspaces interface {
	Get(ctx context.Context, slug string) (workspace.Workspace, error)
}

// Config is what New builds the service over.
type Config struct {
	Store    *store.Store
	Log      *event.Log
	Inbox    *inbox.Inbox
	Hub      Hub
	Sessions Sessions
	Scopes   Scopes
	// Workspaces gives the state of a rule's workspace, and Paused
	// whether its pause flag is set: an approved rule lands only in a
	// green workspace that is not paused.
	Workspaces Workspaces
	Paused     func(slug string) bool
	// Sync syncs the workspace from origin before a rule's landing and
	// does what its result starts, returning nil only when a landing may
	// go on; Land asks the hub to land a version of a change and returns
	// its outcome; Verify runs the workspace's health command on a commit
	// no item is to blame for; Push pushes the workspace's default branch
	// to origin once and reports whether origin has it.
	Sync   func(ctx context.Context, slug string) error
	Land   func(ctx context.Context, req land.Request) (land.Outcome, error)
	Verify func(ctx context.Context, slug, commit string) error
	Push   func(ctx context.Context, slug string) (bool, error)
	// Interval is how often Run passes over the rules when nothing woke
	// it; zero is DefaultInterval. Retry is how long after a handling of
	// a rule that failed the passes leave it, so that an error the hub
	// gives for good is asked and logged at most that often; zero is
	// DefaultRetry.
	Interval time.Duration
	Retry    time.Duration
	// Clock is the time of a rule's creation and of its retries; nil is
	// time.Now.
	Clock func() time.Time
	// Logger takes what a pass could not do; nil is io.Discard.
	Logger io.Writer
}

// Rule is a recorded answer on its way into the repository.
type Rule struct {
	// Decision is the id of the decision whose answer the rule records,
	// Kind its kind, Workspace and Thread those of its thread.
	Decision  int64
	Kind      string
	Workspace string
	Thread    int64
	// Question, Option and Comment are the decision's question and its
	// answer.
	Question string
	Option   string
	Comment  string
	State    string
	// Revision is the comment of the person's last revise of the rule's
	// text, which its next session is given; empty for none.
	Revision string
	// Target is where the rule is written, empty until it is chosen.
	Target string
	// Fork is the slug of the rule's fork, empty until it is created.
	Fork string
	// Discarded is how many branches of the fork the rule gave up.
	Discarded int
	// Change and Version are the number of the rule's change and the
	// version it was proposed at, 0 while it has none.
	Change  int64
	Version int
	// Failures are the reasons of the sessions that failed in a row.
	Failures []string
	// File and Text are the file the rule was proposed in and the lines
	// it adds there, empty until it was proposed.
	File string
	Text string
	// RuleDecision is the id of the rule decision opened for it, 0 for
	// none.
	RuleDecision int64
	// LandedSHA is the commit the change landed as, and HandedOver
	// whether it was handed to the health command and the push.
	LandedSHA  string
	HandedOver bool

	// checking is whether the branch of a completed session awaits its
	// check.
	checking bool
	// reported is the version of the change the three checks were
	// reported on, 0 for none, and refusal the text of the entry
	// rule_failed of a land the hub refused, empty for none.
	reported int
	refusal  string
}

// key is the key of the rule's scope and the name of its fork.
func (r Rule) key() string { return fmt.Sprintf("rule-%d", r.Decision) }

// branch is the branch of the fork the rule's next session works on.
func (r Rule) branch() string { return fmt.Sprintf("rule-%d-%d", r.Decision, r.Discarded+1) }

// final reports whether the rule's state is one nothing follows.
func final(state string) bool {
	return state == StatePublished || state == StateDiscarded || state == StateFailed
}

// Service turns recorded answers into rules. Its methods are safe for
// concurrent use.
type Service struct {
	c  Config
	db *sql.DB

	// cursor and sub are where the follower of the event log starts: the
	// newest event when the service was made.
	cursor int64
	sub    *event.Subscription
	// wake asks Run for a pass.
	wake chan struct{}

	// mu guards busy, the rules being handled, each by one call at a
	// time, and retry, when the rules whose last handling failed are
	// handled again.
	mu    sync.Mutex
	busy  map[int64]bool
	retry map[int64]time.Time
}

// New returns the service kept in c.Store.
func New(c Config) *Service {
	if c.Interval <= 0 {
		c.Interval = DefaultInterval
	}
	if c.Retry <= 0 {
		c.Retry = DefaultRetry
	}
	if c.Clock == nil {
		c.Clock = time.Now
	}
	if c.Logger == nil {
		c.Logger = io.Discard
	}
	if c.Paused == nil {
		c.Paused = func(string) bool { return false }
	}
	s := &Service{c: c, db: c.Store.DB(), cursor: c.Log.Newest(), wake: make(chan struct{}, 1),
		busy: map[int64]bool{}, retry: map[int64]time.Time{}}
	// Subscribed here, so that the daemon's readers of the log are there
	// once it is built; Run's follower closes it when it ends, and Close
	// for a service that is never run.
	s.sub = c.Log.SubscribeNow()
	return s
}

// Close ends the subscription to the event log of a service that is not
// run, such as one built by a daemon whose start failed after it.
func (s *Service) Close() { s.sub.Close() }

// RegisterDecision declares the kind rule, with which the person approves,
// revises or discards a rule's text. It is detached: a rule decision in an
// item's thread holds nothing of the item (ADR 12).
func (s *Service) RegisterDecision() error {
	err := s.c.Inbox.RegisterKind(inbox.Kind{Name: KindRule, Detached: true, Options: []inbox.Option{
		{Key: OptionApprove, Does: "lands the rule's change"},
		{Key: OptionRevise, Does: "has the rule written again with the comment", CommentRequired: true},
		{Key: OptionDiscard, Does: "abandons the rule's change"},
	}})
	if err != nil {
		return err
	}
	for _, option := range []string{OptionApprove, OptionRevise, OptionDiscard} {
		s.c.Inbox.OnAnswer(KindRule, option, s.HandleAnswer)
	}
	return nil
}

// Start stores a rule for every answered decision whose answer asks to be
// recorded and that has none, so that an answer a stopped daemon did not
// see the event of is not lost.
func (s *Service) Start(ctx context.Context) error {
	cursor := ""
	for {
		page, err := s.c.Inbox.Decisions(ctx, inbox.DecisionQuery{All: true, Cursor: cursor})
		if err != nil {
			return fmt.Errorf("rules: the answered decisions: %w", err)
		}
		for _, d := range page.Decisions {
			if err := s.consider(ctx, d); err != nil {
				return err
			}
		}
		if page.Next == "" {
			return nil
		}
		cursor = page.Next
	}
}

// HandleEvent stores the rule of the decision a decision.answered names,
// when its answer asks to be recorded, and has Run pass over the rules
// after every decision.* and session.* event.
func (s *Service) HandleEvent(ctx context.Context, ev event.Event) {
	if ev.Type == "decision.answered" {
		var data struct {
			Decision int64 `json:"decision"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			fmt.Fprintf(s.c.Logger, "rules: reading event %d: %v\n", ev.Seq, err)
			return
		}
		d, err := s.c.Inbox.Decision(ctx, data.Decision)
		if err == nil {
			err = s.consider(ctx, d)
		}
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(s.c.Logger, "rules: decision %d: %v\n", data.Decision, err)
		}
	}
	if strings.HasPrefix(ev.Type, "decision.") || strings.HasPrefix(ev.Type, "session.") {
		s.Wake()
	}
}

// Wake has Run pass over the rules soon.
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// consider stores the rule of d, in writing, when d is answered with
// record, is no rule decision, whose answer the rule it approves records
// already, and is of a workspace's thread, which a rule is written to; a
// decision that has its rule keeps it.
func (s *Service) consider(ctx context.Context, d inbox.Decision) error {
	if d.State != inbox.StateAnswered || d.Answer == nil || !d.Answer.Record || d.Kind == KindRule || d.Workspace == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO rules (decision, kind, workspace, thread, question, answer, comment, state, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (decision) DO NOTHING`,
		d.ID, d.Kind, d.Workspace, d.Thread, d.Question, d.Answer.Option, d.Answer.Comment, StateWriting, s.c.Clock().UnixNano())
	if err != nil {
		return fmt.Errorf("storing the rule of decision %d: %w", d.ID, err)
	}
	return nil
}

// Run stores the rules of the answers a stopped daemon left (Start), then
// follows the event log and passes over the rules at once, every interval
// and after every decision.* and session.* event, until ctx ends; it
// returns once the passes it began have.
func (s *Service) Run(ctx context.Context) {
	if err := s.Start(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintln(s.c.Logger, err)
	}
	var running sync.WaitGroup
	defer running.Wait()
	running.Go(func() { s.follow(ctx) })
	ticker := time.NewTicker(s.c.Interval)
	defer ticker.Stop()
	for {
		// A pass skips the rules another pass handles, so that a session
		// that runs holds up no other rule.
		running.Go(func() { s.Pass(ctx) })
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

// follow reads the event log from where it stood when the service was
// made until ctx ends, and hands every event to HandleEvent. A reader the
// log dropped reads on from the last event it saw; events the log no
// longer keeps are covered by the next start's Start.
func (s *Service) follow(ctx context.Context) {
	last, sub := s.cursor, s.sub
	for ctx.Err() == nil {
		if sub == nil {
			var err error
			if sub, err = s.c.Log.Subscribe(ctx, last); err != nil {
				if ctx.Err() != nil {
					return
				}
				sub = s.c.Log.SubscribeNow()
			}
		}
		for _, ev := range sub.Replay {
			s.HandleEvent(ctx, ev)
			last = ev.Seq
		}
		func() {
			defer sub.Close()
			for {
				select {
				case <-ctx.Done():
					return
				case ev, ok := <-sub.C:
					if !ok {
						return
					}
					s.HandleEvent(ctx, ev)
					last = ev.Seq
				}
			}
		}()
		sub = nil
	}
}

// Pass handles every rule that is not in a final state, nor landed and
// handed over, which nothing follows but the next push of its branch, and
// that no other call handles and whose last handling did not fail less
// than the retry interval ago, each in a goroutine of its own, and returns
// once they have: a rule in writing gets its session (write.go). A
// handling that fails is logged, and its rule left for the retry
// interval.
func (s *Service) Pass(ctx context.Context) {
	rules, err := s.list(ctx, `state NOT IN ('published', 'discarded', 'failed') AND NOT (state = 'landed' AND handed_over = 1)`)
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(s.c.Logger, "rules: %v\n", err)
		}
		return
	}
	var handling sync.WaitGroup
	for _, r := range rules {
		if !s.due(r.Decision) || !s.claim(r.Decision) {
			continue
		}
		handling.Go(func() {
			defer s.release(r.Decision)
			err := s.handle(ctx, r.Decision)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				fmt.Fprintf(s.c.Logger, "rule of decision %d: %v\n", r.Decision, err)
			}
			s.failedAt(r.Decision, err)
		})
	}
	handling.Wait()
}

// due reports whether the rule of the decision id may be handled now: its
// last handling did not fail, or failed a retry interval ago or more.
func (s *Service) due(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, ok := s.retry[id]
	return !ok || !s.c.Clock().Before(next)
}

// failedAt keeps, for a handling of the rule of the decision id that
// ended with err, when the rule is handled again: a retry interval from
// now after an error, at once after none.
func (s *Service) failedAt(id int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.retry, id)
		return
	}
	s.retry[id] = s.c.Clock().Add(s.c.Retry)
}

// claim makes the caller the one handler of the rule of the decision id,
// and reports whether it is.
func (s *Service) claim(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[id] {
		return false
	}
	s.busy[id] = true
	return true
}

// RemoveWorkspace drops the rules of the workspace slug, whose threads
// went with it, and removes the directories of the scopes of those not
// ended; a failure is written to the logger. It is registered with the
// workspaces' removal.
func (s *Service) RemoveWorkspace(ctx context.Context, slug string) {
	rules, err := s.list(ctx, `workspace = ?`, slug)
	if err == nil {
		_, err = s.db.ExecContext(ctx, `DELETE FROM rules WHERE workspace = ?`, slug)
	}
	if err != nil {
		fmt.Fprintf(s.c.Logger, "rules: removing the rules of %s: %v\n", slug, err)
		return
	}
	for _, r := range rules {
		if final(r.State) {
			continue
		}
		s.mu.Lock()
		delete(s.retry, r.Decision)
		s.mu.Unlock()
		if err := s.c.Scopes.RemoveScope(ctx, r.key()); err != nil {
			fmt.Fprintf(s.c.Logger, "rule of decision %d: removing its directory: %v\n", r.Decision, err)
		}
	}
}

// release ends the caller's handling of the rule of the decision id.
func (s *Service) release(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.busy, id)
}

// handle does what the state of the rule of the decision id, read anew,
// asks for: a rule in writing gets its session, a proposed one its
// decision or what the person's answer to it says, an approved one its
// landing and a landed one the health command and the push (land.go).
func (s *Service) handle(ctx context.Context, id int64) error {
	for ctx.Err() == nil {
		r, err := s.get(ctx, id)
		if err != nil {
			return err
		}
		switch {
		case r.State == StateWriting:
			return s.write(ctx, r)
		case r.State == StateProposed && r.RuleDecision == 0:
			return s.ask(ctx, r)
		case r.State == StateProposed:
			// An answer the inbox has not handed over yet is carried out
			// here, and the rule's next state handled at once.
			moved, err := s.decided(ctx, r)
			if err != nil || !moved {
				return err
			}
		case r.State == StateApproved:
			return s.land(ctx, r)
		case r.State == StateLanded:
			return s.handOver(ctx, r)
		default:
			return nil
		}
	}
	return nil
}

// Rules is every rule, by the decision's id.
func (s *Service) Rules(ctx context.Context) ([]Rule, error) {
	return s.list(ctx, `1`)
}

// ruleColumns are the columns scanRule reads, in order.
const ruleColumns = `decision, kind, workspace, thread, question, answer, comment, state, target, fork, discarded,
	change_number, change_version, failures, checking, file, text, rule_decision, landed_sha, handed_over,
	revision, reported_version, refusal`

// list is the rules where selects, by the decision's id.
func (s *Service) list(ctx context.Context, where string, args ...any) ([]Rule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+ruleColumns+` FROM rules WHERE `+where+` ORDER BY decision`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading the rules: %w", err)
	}
	defer rows.Close()
	var out []Rule
	for rows.Next() {
		r, err := scanRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// get is the rule of the decision id.
func (s *Service) get(ctx context.Context, id int64) (Rule, error) {
	r, err := scanRule(s.db.QueryRowContext(ctx, `SELECT `+ruleColumns+` FROM rules WHERE decision = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Rule{}, fmt.Errorf("decision %d has no rule", id)
	}
	return r, err
}

// scanner is a row or rows.
type scanner interface{ Scan(dest ...any) error }

func scanRule(row scanner) (Rule, error) {
	var r Rule
	var failures string
	if err := row.Scan(&r.Decision, &r.Kind, &r.Workspace, &r.Thread, &r.Question, &r.Option, &r.Comment, &r.State,
		&r.Target, &r.Fork, &r.Discarded, &r.Change, &r.Version, &failures, &r.checking, &r.File, &r.Text,
		&r.RuleDecision, &r.LandedSHA, &r.HandedOver, &r.Revision, &r.reported, &r.refusal); err != nil {
		return Rule{}, err
	}
	if err := json.Unmarshal([]byte(failures), &r.Failures); err != nil {
		return Rule{}, fmt.Errorf("the rule of decision %d: its failures: %w", r.Decision, err)
	}
	return r, nil
}
