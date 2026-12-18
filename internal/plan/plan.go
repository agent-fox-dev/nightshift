// Package plan turns a defect or a change request into a spec package
// before anything is implemented: it starts the planning of a new item,
// gives each planner the number of its package, and keeps for every item
// its plan, the package with what its reviews and the person said of it.
// It drives the states new, planning and awaiting_approval through steps
// registered with the scheduler.
package plan

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/keylock"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

func init() {
	// One plan per item. The lists are kept as their JSON, and an answer as
	// its JSON or empty for none. plan_texts holds the files of a package
	// as they were read from the fork at a commit, so that the package can
	// be shown and restored without the fork.
	store.Register("plan",
		`CREATE TABLE plans (
			item INTEGER PRIMARY KEY,
			workspace TEXT NOT NULL,
			requested INTEGER NOT NULL DEFAULT 0,
			no_plan_approval INTEGER NOT NULL DEFAULT 0,
			number INTEGER NOT NULL DEFAULT 0,
			package_dir TEXT NOT NULL DEFAULT '',
			head TEXT NOT NULL DEFAULT '',
			phase TEXT NOT NULL DEFAULT 'draft',
			round INTEGER NOT NULL DEFAULT 0,
			verdict TEXT NOT NULL DEFAULT '',
			findings TEXT NOT NULL DEFAULT '[]',
			pending TEXT NOT NULL DEFAULT '[]',
			parts TEXT NOT NULL DEFAULT '[]',
			decision INTEGER NOT NULL DEFAULT 0,
			answer TEXT NOT NULL DEFAULT '',
			evidence TEXT NOT NULL DEFAULT '[]'
		)`,
		`CREATE INDEX plans_workspace ON plans (workspace, number)`,
		`CREATE TABLE plan_texts (
			item INTEGER NOT NULL,
			head TEXT NOT NULL,
			path TEXT NOT NULL,
			content BLOB NOT NULL,
			PRIMARY KEY (item, head, path)
		)`,
		// The findings of the person are numbered per item, also once the
		// planner was given them and they are pending no longer.
		`ALTER TABLE plans ADD COLUMN person_findings INTEGER NOT NULL DEFAULT 0`,
		// A plan that came back to the person after it was approved says so
		// in its decision, with or without further evidence.
		`ALTER TABLE plans ADD COLUMN reopened INTEGER NOT NULL DEFAULT 0`,
		// Every finding since the rounds were last counted from zero, which
		// the next reviewer is shown; findings holds the last review's alone.
		`ALTER TABLE plans ADD COLUMN history TEXT NOT NULL DEFAULT '[]'`,
		// The planner's session, until the change it is named in is opened.
		`ALTER TABLE plans ADD COLUMN planner_session TEXT NOT NULL DEFAULT ''`,
		// The newest decision of the plan that is settled: an answer to it,
		// or to one before it, is not stored again.
		`ALTER TABLE plans ADD COLUMN carried INTEGER NOT NULL DEFAULT 0`,
		// The fork nightshift's own clone of an item was made of, so that
		// the clone can be removed when the fork is the item's no longer.
		`CREATE TABLE plan_clones (
			item INTEGER PRIMARY KEY,
			fork TEXT NOT NULL
		)`,
	)
}

var (
	// ErrNotFound is the error for a number that is no item.
	ErrNotFound = errors.New("not found")
	// ErrConflict is the error for a request the item's state or kind does
	// not allow.
	ErrConflict = errors.New("conflict")
	// ErrHubUnavailable is the error while the hub is unreachable or
	// refuses the worker token; nothing was sent, and the caller tries
	// again later. It is the change service's, which the plan service
	// passes on.
	ErrHubUnavailable = change.ErrHubUnavailable
)

// failure is an error of the plan service: its message, and ErrNotFound
// or ErrConflict as what it is.
type failure struct {
	is      error
	message string
}

func (e *failure) Error() string { return e.message }
func (e *failure) Unwrap() error { return e.is }

func notFound(n int64) error {
	return &failure{is: ErrNotFound, message: fmt.Sprintf("item %d not found", n)}
}

func conflict(format string, args ...any) error {
	return &failure{is: ErrConflict, message: fmt.Sprintf(format, args...)}
}

// The phases of a plan.
const (
	// PhaseDraft is a plan whose package is not written yet, or not
	// accepted.
	PhaseDraft = "draft"
	// PhaseReview is a plan whose accepted package waits for its review.
	PhaseReview = "review"
	// PhaseRevise is a plan whose planner has findings to answer.
	PhaseRevise = "revise"
	// PhaseEnded is a plan whose rounds are over: it goes on to the person
	// or, without an approval, to ready.
	PhaseEnded = "ended"
)

// The sources of a finding.
const (
	SourceReview = "review"
	SourcePerson = "person"
)

// DefaultRounds is how many reviews a plan gets before the person is
// asked, unless Config says otherwise.
const DefaultRounds = 3

// Finding is one objection of the reviewer, or one instruction of the
// person, with the planner's reply once it has answered.
type Finding struct {
	// ID is r<round>.<n> for the reviewer's and p<n> for the person's.
	ID string `json:"id"`
	// Source is SourceReview or SourcePerson.
	Source string `json:"source"`
	Text   string `json:"text"`
	// File, Line and Criterion are where a reviewer's finding points, as
	// far as it said.
	File      string `json:"file,omitempty"`
	Line      int    `json:"line,omitempty"`
	Criterion string `json:"criterion,omitempty"`
	// Action is the planner's reply, changed or unchanged, empty while it
	// has not replied, and Reply its text.
	Action string `json:"action,omitempty"`
	Reply  string `json:"reply,omitempty"`
}

// Part is a part of the work the planner left out of the package, by the
// name of its scope, and the item made from it, 0 while none is.
type Part struct {
	Name    string `json:"name"`
	Summary string `json:"summary,omitempty"`
	Text    string `json:"text,omitempty"`
	Item    int64  `json:"item,omitempty"`
}

// Answer is the person's answer to a plan decision, stored until the step
// of awaiting_approval has carried it out.
type Answer struct {
	Decision int64  `json:"decision"`
	Option   string `json:"option"`
	Comment  string `json:"comment,omitempty"`
}

// Evidence is one piece of further evidence a re-opened plan decision
// shows, as the inbox takes it.
type Evidence struct {
	Label string `json:"label"`
	URL   string `json:"url,omitempty"`
	Text  string `json:"text,omitempty"`
}

// Plan is what is stored of an item's plan. An item nothing was stored
// for has the zero plan with its number and PhaseDraft.
type Plan struct {
	Item int64
	// Requested is whether the person asked for the plan with item plan,
	// and NoPlanApproval whether they gave the option then; once true it
	// stays.
	Requested      bool
	NoPlanApproval bool
	// Number is the package number given to the item, two digits or more,
	// empty while none is.
	Number string
	// PackageDir is the package's directory in the repository,
	// slash-separated, and Head the commit of the item's branch the
	// package was accepted at.
	PackageDir string
	Head       string
	// Phase is PhaseDraft, PhaseReview, PhaseRevise or PhaseEnded.
	Phase string
	// Round counts the reviews of the plan since it was last sent back,
	// and Verdict is the last review's.
	Round   int
	Verdict string
	// Findings are the findings of the last review that objected, with
	// the planner's replies once its revision answered them, none after an
	// agreement; Pending those of the person the planner has not been
	// given yet.
	Findings []Finding
	Pending  []Finding
	// History is every finding since the rounds were last counted from
	// zero, in the order they were answered or made: the reviewer's of
	// each round and the person's a revision carried, each with the
	// planner's reply. The next reviewer is shown it.
	History []Finding
	// PersonFindings is how many findings the person has added to the
	// plan, pending or not: the next one is p<PersonFindings+1>.
	PersonFindings int
	// Parts are the split parts the planner reported.
	Parts []Part
	// Decision is the id of the open plan decision, 0 for none; Answer the
	// answer not carried out yet; Evidence what a re-opened decision
	// shows besides.
	Decision int64
	Answer   *Answer
	Evidence []Evidence
	// Carried is the newest decision of the plan that is settled, carried
	// out or closed: an answer to it or to an older one is stored no more.
	Carried int64
	// Session is the id of the planner's session that wrote the package,
	// kept until the item's change, which names it, is opened.
	Session string
	// Reopened is whether the plan came back to the person after it was
	// approved, until they answer again.
	Reopened bool
}

// addPersonFinding adds text to the pending findings as the person's next
// finding, p<PersonFindings>.
func (p *Plan) addPersonFinding(text string) {
	p.PersonFindings++
	p.Pending = append(p.Pending, Finding{ID: fmt.Sprintf("p%d", p.PersonFindings), Source: SourcePerson, Text: text})
}

// SessionRunner asks for a session and waits for its end; the scheduler
// is one.
type SessionRunner interface {
	RunSession(ctx context.Context, req sched.Request) (session.RunResult, error)
}

// TreeReader yields a directory that holds the tree of the default branch
// of the item's workspace at its tip. The directory is the reader's until
// its next call for the item.
type TreeReader func(ctx context.Context, it item.Item) (dir string, err error)

// Config is what a Service works with.
type Config struct {
	Store   *store.Store
	Log     *event.Log
	Items   *item.Service
	Inbox   *inbox.Inbox
	Changes *change.Service
	Hub     *hub.Client
	// Sessions runs the planner and reviewer sessions.
	Sessions SessionRunner
	// Runner runs git on the clones under ClonesDir, where each item's own
	// clone of its fork is <fork slug>.plan.
	Runner    *command.Runner
	ClonesDir string
	// Rounds is how many reviews a plan gets; below 1 is DefaultRounds.
	Rounds int
	// Tree reads the default branch for a package number; nil reads it
	// from the hub through the item's clone.
	Tree TreeReader
	// Fork reads an item's fork at a commit; nil reads it from the hub
	// into the item's clone.
	Fork ForkReader
	// Executable is the program run as "<Executable> activate-package
	// <directory>" to activate a package in a clone; empty is the running
	// program, which is nightshiftd.
	Executable string
	// ActivationTimeout is how long that program may run; zero or less is
	// ten minutes.
	ActivationTimeout time.Duration
	// Activate activates an approved package on the item's branch; nil is
	// the service's own activation, through the clone and the hub.
	Activate Activator
}

// Service is the items' plans kept in a store. Its methods are safe for
// concurrent use.
type Service struct {
	db        *sql.DB
	log       *event.Log
	items     *item.Service
	inbox     *inbox.Inbox
	changes   *change.Service
	hub       *hub.Client
	sessions  SessionRunner
	runner    *command.Runner
	clonesDir string
	rounds    int
	tree      TreeReader
	fork      ForkReader
	// executable is the program that activates a package, empty for the
	// running one, and activate what activates an approved package.
	executable string
	activate   Activator
	// activation is how long the program that activates a package may run.
	activation time.Duration

	// mu guards prepares, the functions called before an approval or a
	// revision is carried out, in the order registered.
	mu       sync.Mutex
	prepares []prepare
	// numbering is the lock of each workspace under which its package
	// numbers are given.
	numbering keylock.Map[string]
	// awaiting is the lock of each item under which its plan is sent back,
	// and under which the step of awaiting_approval reads the plan's
	// decision and asks again.
	awaiting keylock.Map[int64]

	// sentBack is called by ReviseWith for the item once its plan
	// decisions are closed and before its plan changes, in the same
	// transaction; nil but in tests.
	sentBack func(n int64)
}

// New returns the service c describes.
func New(c Config) *Service {
	s := &Service{db: c.Store.DB(), log: c.Log, items: c.Items, inbox: c.Inbox, changes: c.Changes, hub: c.Hub,
		sessions: c.Sessions, runner: c.Runner, clonesDir: c.ClonesDir, rounds: c.Rounds, tree: c.Tree, fork: c.Fork,
		executable: c.Executable, activate: c.Activate, activation: c.ActivationTimeout}
	if s.activation <= 0 {
		s.activation = activateTimeout
	}
	if s.activate == nil {
		s.activate = s.activateOnBranch
	}
	if s.rounds < 1 {
		s.rounds = DefaultRounds
	}
	if s.tree == nil {
		s.tree = s.defaultBranch
	}
	if s.fork == nil {
		s.fork = s.cloneAt
	}
	return s
}

// Get returns the stored plan of the item n, the zero plan in PhaseDraft
// for an item nothing was stored for.
func (s *Service) Get(ctx context.Context, n int64) (Plan, error) {
	return read(ctx, s.db, n)
}

// querier is what a plan is read on: the store, or a transaction.
type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// read is the plan of the item n as q holds it.
func read(ctx context.Context, q querier, n int64) (Plan, error) {
	p := Plan{Item: n, Phase: PhaseDraft}
	var number int
	var findings, pending, parts, answer, evidence, history string
	err := q.QueryRowContext(ctx, `SELECT requested, no_plan_approval, number, package_dir, head, phase, round, verdict,
			findings, pending, parts, decision, answer, evidence, person_findings, reopened, history, planner_session, carried
			FROM plans WHERE item = ?`, n).
		Scan(&p.Requested, &p.NoPlanApproval, &number, &p.PackageDir, &p.Head, &p.Phase, &p.Round, &p.Verdict,
			&findings, &pending, &parts, &p.Decision, &answer, &evidence, &p.PersonFindings, &p.Reopened, &history, &p.Session, &p.Carried)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return Plan{}, fmt.Errorf("item %d: reading its plan: %w", n, err)
	}
	if number > 0 {
		p.Number = formatNumber(number)
	}
	for _, list := range []struct {
		raw string
		v   any
	}{{findings, &p.Findings}, {pending, &p.Pending}, {parts, &p.Parts}, {evidence, &p.Evidence}, {history, &p.History}} {
		if err := json.Unmarshal([]byte(list.raw), list.v); err != nil {
			return Plan{}, fmt.Errorf("item %d: reading its plan: %w", n, err)
		}
	}
	if answer != "" {
		p.Answer = &Answer{}
		if err := json.Unmarshal([]byte(answer), p.Answer); err != nil {
			return Plan{}, fmt.Errorf("item %d: reading its plan: %w", n, err)
		}
	}
	return p, nil
}

// update changes the stored plan of it in one transaction of the event
// log: it reads the plan, lets change alter it, and stores it, so that
// what change reads through tx and what it sets are kept together. An
// error of change stores nothing.
func (s *Service) update(ctx context.Context, it item.Item, change func(tx *event.Tx, p *Plan) error) (Plan, error) {
	var p Plan
	err := s.log.Tx(ctx, func(tx *event.Tx) error {
		var err error
		p, err = updateTx(ctx, tx, it, change)
		return err
	})
	if err != nil {
		return Plan{}, err
	}
	return p, nil
}

// updateTx is update in the caller's transaction tx.
func updateTx(ctx context.Context, tx *event.Tx, it item.Item, change func(tx *event.Tx, p *Plan) error) (Plan, error) {
	p, err := read(ctx, tx, it.Number)
	if err != nil {
		return Plan{}, err
	}
	if err := change(tx, &p); err != nil {
		return Plan{}, err
	}
	if err := write(ctx, tx, it.Workspace, p); err != nil {
		return Plan{}, err
	}
	return p, nil
}

// write stores p as the plan of its item, of workspace.
func write(ctx context.Context, tx *event.Tx, workspace string, p Plan) error {
	number := 0
	if p.Number != "" {
		var err error
		if number, err = strconv.Atoi(p.Number); err != nil {
			return fmt.Errorf("item %d: the package number %q: %w", p.Item, p.Number, err)
		}
	}
	lists := make([]string, 0, 5)
	for _, v := range []any{orEmpty(p.Findings), orEmpty(p.Pending), orEmpty(p.Parts), orEmpty(p.Evidence), orEmpty(p.History)} {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		lists = append(lists, string(raw))
	}
	answer := ""
	if p.Answer != nil {
		raw, err := json.Marshal(p.Answer)
		if err != nil {
			return err
		}
		answer = string(raw)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO plans (item, workspace, requested, no_plan_approval, number, package_dir, head, phase,
			round, verdict, findings, pending, parts, decision, answer, evidence, person_findings, reopened,
			history, planner_session, carried)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (item) DO UPDATE SET workspace = excluded.workspace, requested = excluded.requested,
			no_plan_approval = excluded.no_plan_approval, number = excluded.number, package_dir = excluded.package_dir,
			head = excluded.head, phase = excluded.phase, round = excluded.round, verdict = excluded.verdict,
			findings = excluded.findings, pending = excluded.pending, parts = excluded.parts, decision = excluded.decision,
			answer = excluded.answer, evidence = excluded.evidence, person_findings = excluded.person_findings,
			reopened = excluded.reopened, history = excluded.history, planner_session = excluded.planner_session,
			carried = excluded.carried`,
		p.Item, workspace, p.Requested, p.NoPlanApproval, number, p.PackageDir, p.Head, p.Phase, p.Round, p.Verdict,
		lists[0], lists[1], lists[2], p.Decision, answer, lists[3], p.PersonFindings, p.Reopened, lists[4], p.Session, p.Carried)
	if err != nil {
		return fmt.Errorf("item %d: storing its plan: %w", p.Item, err)
	}
	return nil
}

// settleDecision marks the decision the plan p holds, when it holds one, as
// settled, and leaves p without a decision and an answer.
func (p *Plan) settleDecision() {
	p.Carried = max(p.Carried, p.Decision)
	if p.Answer != nil {
		p.Carried = max(p.Carried, p.Answer.Decision)
	}
	p.Answer, p.Decision = nil, 0
}

// orEmpty is list, or an empty one for nil, so that its JSON is a list.
func orEmpty[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}
