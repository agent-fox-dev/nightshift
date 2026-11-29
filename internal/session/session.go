package session

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/config"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

// The roles of a session.
const (
	RolePlanner     = "planner"
	RoleImplementer = "implementer"
	RoleReviewer    = "reviewer"
)

// The outcomes of a session.
const (
	Completed   = "completed"
	Failed      = "failed"
	Interrupted = "interrupted"
)

// Scope is what a session that belongs to no item works for: the
// workspace it counts toward, the thread its entries go to and the key of
// its directory under sessions.dir. A Key of "" is no scope.
type Scope struct {
	Workspace string
	Thread    int64
	Key       string
}

// Spec is the session a step asks for.
type Spec struct {
	// Item is the number of the work item the session works for, 0 for a
	// session of a scope.
	Item int64
	// Scope is what a session of no item works for; a session has an item
	// or a scope, never both.
	Scope Scope
	// Role is RolePlanner, RoleImplementer or RoleReviewer.
	Role string
	// Step is the name of the item's step that asks for the session.
	Step string
	// Fork is the slug of the item's fork, which the session's token is
	// bound to and its clone follows.
	Fork string
	// Branch is the branch of the fork a planner or implementer works on.
	Branch string
	// Commit is the commit a reviewer reads.
	Commit string
	// Prompt is the session's prompt. In it, {result} stands for the path
	// of the result file and {input:<name>} for the path of the input file
	// name.
	Prompt string
	// Inputs are the session's input files, their content by name.
	Inputs map[string]string
	// Accept, when set, is called once the process has ended with a result
	// that would complete the session; an error fails it with the error's
	// first line.
	Accept func(ctx context.Context, res RunResult) error
}

// Finding is one finding of a reviewer's verdict.
type Finding struct {
	Text      string `json:"text"`
	File      string `json:"file,omitempty"`
	Line      int    `json:"line,omitempty"`
	Criterion string `json:"criterion,omitempty"`
}

// Verdict is a reviewer's verdict: agree, or object with its findings.
type Verdict struct {
	Verdict  string    `json:"verdict"`
	Findings []Finding `json:"findings"`
}

// Usage is the tokens a session used, by kind.
type Usage struct {
	InputTokens         int64
	OutputTokens        int64
	CacheCreationTokens int64
	CacheReadTokens     int64
}

// Tokens is the session's count: input, cache-creation and output tokens;
// cache reads are not counted.
func (u Usage) Tokens() int64 { return u.InputTokens + u.CacheCreationTokens + u.OutputTokens }

// RunResult is how a session ended. (Result is a command's, of the
// UserRunner.)
type RunResult struct {
	// ID is the session's UUID.
	ID string
	// Outcome is Completed, Failed or Interrupted, and Reason why a session
	// did not complete.
	Outcome string
	Reason  string
	// Tokens is Usage.Tokens().
	Tokens int64
	Usage  Usage
	// StreamPath is the file of the session's standard output.
	StreamPath string
	// ResultFile is the document a planner or implementer wrote to its
	// result file.
	ResultFile json.RawMessage
	// Verdict is a reviewer's verdict.
	Verdict *Verdict
}

// Items reads the work items sessions are run for.
type Items interface {
	Get(ctx context.Context, number int64) (item.Item, error)
}

// Deps is what a Service runs sessions with.
type Deps struct {
	Store *store.Store
	Log   *event.Log
	Hub   *hub.Client
	Items Items
	Inbox *inbox.Inbox
	// Users runs the sessions' processes and git as the session user.
	Users *UserRunner
	Roles config.RolesConfig
	// Dir is sessions.dir, which holds the items' clones and the
	// sessions' files.
	Dir string
	// Streams is the directory of the streams, beside the store.
	Streams string
	// Stall is how long a session may write nothing; zero is
	// config.DefaultStall.
	Stall time.Duration
	// MaxTokens is how many tokens a session may use; zero is
	// config.DefaultMaxTokens.
	MaxTokens int64
	// Git runs the git of a reviewer's clone as the session user.
	Git *command.Runner
	// Environ is the daemon's environment, whose provider variables a
	// reviewer gets; nil is os.Environ.
	Environ func() []string
	// Clock is the time of the sessions' start and end; nil is time.Now.
	Clock func() time.Time
	// Logger receives what the service cannot report otherwise; nil
	// discards it.
	Logger io.Writer
	// HubTimeout bounds each call that reports a session's end to the hub;
	// zero is DefaultHubTimeout.
	HubTimeout time.Duration
	// ReportWait is how long an interrupt waits, once a session's end is
	// recorded, for the session's reports to reach the hub; zero is
	// DefaultReportWait.
	ReportWait time.Duration
}

// Service runs the sessions of the work items.
type Service struct {
	d  Deps
	db *sql.DB
	// mu guards running, the sessions running for each item, observer,
	// and sending, the sessions whose reports are being sent to the hub,
	// each with a channel closed once its sender is done.
	mu       sync.Mutex
	running  map[int64]map[*run]struct{}
	observer func(UsageChange)
	sending  map[string]chan struct{}
}

// UsageChange is the growth of a running session's count of tokens, as
// its stream reported it.
type UsageChange struct {
	Session   string
	Item      int64
	Workspace string
	Role      string
	// Tokens is the session's count so far, Delta what it grew by since
	// the change before.
	Tokens int64
	Delta  int64
}

// ObserveUsage makes fn be called with every growth of a running
// session's count, in the order of the session's stream, replacing the
// observer set before; nil observes nothing.
func (s *Service) ObserveUsage(fn func(UsageChange)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observer = fn
}

// Record is a session as the store keeps it.
type Record struct {
	ID   string
	Role string
	Step string
	// Outcome is Completed, Failed or Interrupted, or "running" while it
	// runs.
	Outcome   string
	Reason    string
	Tokens    int64
	StartedAt time.Time
	// Item, Workspace and EndedAt are filled by Records: the item, 0 for
	// a session of a scope, the workspace, and the end, zero while it
	// runs.
	Item      int64
	Workspace string
	EndedAt   time.Time
}

// RecordFilter selects the records of Records; a member left zero
// selects nothing out.
type RecordFilter struct {
	Item      int64
	Workspace string
	// EndedFrom and EndedTo keep the sessions that ended at EndedFrom or
	// later and before EndedTo; either one set leaves out the sessions
	// that are running.
	EndedFrom, EndedTo time.Time
}

// Records returns the sessions f selects, oldest start first, each with
// its tokens counted as Usage.Tokens counts them.
func (s *Service) Records(ctx context.Context, f RecordFilter) ([]Record, error) {
	where, args := []string{"1"}, []any{}
	if f.Item != 0 {
		where, args = append(where, "item = ?"), append(args, f.Item)
	}
	if f.Workspace != "" {
		where, args = append(where, "workspace = ?"), append(args, f.Workspace)
	}
	if !f.EndedFrom.IsZero() {
		where, args = append(where, "ended_at >= ?"), append(args, f.EndedFrom.UnixNano())
	}
	if !f.EndedTo.IsZero() {
		where, args = append(where, "ended_at < ?"), append(args, f.EndedTo.UnixNano())
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, item, workspace, role, step, status, reason,
			input_tokens + cache_creation_tokens + output_tokens, started_at, ended_at
		FROM sessions WHERE `+strings.Join(where, " AND ")+` ORDER BY started_at, rowid`, args...)
	if err != nil {
		return nil, fmt.Errorf("the session records: %w", err)
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var rec Record
		var started int64
		var ended sql.NullInt64
		if err := rows.Scan(&rec.ID, &rec.Item, &rec.Workspace, &rec.Role, &rec.Step, &rec.Outcome, &rec.Reason, &rec.Tokens,
			&started, &ended); err != nil {
			return nil, fmt.Errorf("the session records: %w", err)
		}
		rec.StartedAt = time.Unix(0, started).UTC()
		if ended.Valid {
			rec.EndedAt = time.Unix(0, ended.Int64).UTC()
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("the session records: %w", err)
	}
	return out, nil
}

// RecordEnded stores rec as the record of a session that ended, as the
// store would keep it had the service run it, its tokens counted as
// input tokens; it is for a store seeded with sessions that were never
// run. A record with no id, an outcome that is not one of an end or no
// end is refused.
func (s *Service) RecordEnded(ctx context.Context, rec Record) error {
	switch {
	case rec.ID == "":
		return errors.New("a session record needs its id")
	case rec.Outcome != Completed && rec.Outcome != Failed && rec.Outcome != Interrupted:
		return fmt.Errorf("session %s: the outcome %q is not one of an ended session", rec.ID, rec.Outcome)
	case rec.EndedAt.IsZero():
		return fmt.Errorf("session %s: an ended session needs its end", rec.ID)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions (id, item, workspace, fork, role, model, step, status, reason,
			input_tokens, started_at, ended_at)
		VALUES (?, ?, ?, '', ?, '', ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.Item, rec.Workspace, rec.Role, rec.Step, rec.Outcome, rec.Reason, rec.Tokens,
		rec.StartedAt.UnixNano(), rec.EndedAt.UnixNano())
	if err != nil {
		return fmt.Errorf("session %s: %w", rec.ID, err)
	}
	return nil
}

// Started returns the sessions of the item n of one of roles that started
// at since or later, oldest first; no role is every role.
func (s *Service) Started(ctx context.Context, n int64, since time.Time, roles ...string) ([]Record, error) {
	query := `SELECT id, role, step, status, reason, input_tokens + cache_creation_tokens + output_tokens, started_at
		FROM sessions WHERE item = ? AND started_at >= ?`
	args := []any{n, since.UnixNano()}
	if len(roles) > 0 {
		query += ` AND role IN (?` + strings.Repeat(", ?", len(roles)-1) + `)`
		for _, role := range roles {
			args = append(args, role)
		}
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY started_at, rowid`, args...)
	if err != nil {
		return nil, fmt.Errorf("the sessions of item %d: %w", n, err)
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var rec Record
		var started int64
		if err := rows.Scan(&rec.ID, &rec.Role, &rec.Step, &rec.Outcome, &rec.Reason, &rec.Tokens, &started); err != nil {
			return nil, fmt.Errorf("the sessions of item %d: %w", n, err)
		}
		rec.StartedAt = time.Unix(0, started).UTC()
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("the sessions of item %d: %w", n, err)
	}
	return out, nil
}

// ItemTokens is what every session of the item n spent: the sum of their
// input, cache-creation and output tokens, cache reads not counted, as
// Usage.Tokens counts one session; 0 for an item with none.
func (s *Service) ItemTokens(ctx context.Context, n int64) (int64, error) {
	var sum int64
	err := s.db.QueryRowContext(ctx, `SELECT coalesce(sum(input_tokens + cache_creation_tokens + output_tokens), 0)
		FROM sessions WHERE item = ?`, n).Scan(&sum)
	if err != nil {
		return 0, fmt.Errorf("the tokens of item %d: %w", n, err)
	}
	return sum, nil
}

// NewService returns a service running sessions with d.
func NewService(d Deps) *Service {
	if d.Clock == nil {
		d.Clock = time.Now
	}
	if d.Logger == nil {
		d.Logger = io.Discard
	}
	if d.Stall <= 0 {
		d.Stall = config.DefaultStall
	}
	if d.MaxTokens <= 0 {
		d.MaxTokens = config.DefaultMaxTokens
	}
	if d.Environ == nil {
		d.Environ = os.Environ
	}
	if d.HubTimeout <= 0 {
		d.HubTimeout = DefaultHubTimeout
	}
	if d.ReportWait <= 0 {
		d.ReportWait = DefaultReportWait
	}
	return &Service{d: d, db: d.Store.DB(), running: map[int64]map[*run]struct{}{}, sending: map[string]chan struct{}{}}
}

func init() {
	// A session's row never holds its token's value, only the token's id,
	// which is what its revocation needs. The reports the hub has not
	// taken yet wait in session_reports, in the order they are sent.
	store.Register("session",
		`CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			item INTEGER NOT NULL,
			workspace TEXT NOT NULL,
			fork TEXT NOT NULL,
			role TEXT NOT NULL,
			model TEXT NOT NULL,
			step TEXT NOT NULL,
			status TEXT NOT NULL CHECK (status IN ('running', 'completed', 'failed', 'interrupted')),
			reason TEXT NOT NULL DEFAULT '',
			input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens INTEGER NOT NULL DEFAULT 0,
			hub_token_id TEXT,
			started_at INTEGER NOT NULL,
			ended_at INTEGER,
			stream_removed INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX sessions_item ON sessions (item, started_at)`,
		`CREATE INDEX sessions_ended ON sessions (ended_at) WHERE stream_removed = 0`,
		`CREATE TABLE session_reports (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			session TEXT NOT NULL,
			kind TEXT NOT NULL CHECK (kind IN ('usage', 'complete', 'revoke')),
			body TEXT NOT NULL
		)`,
		// A session of a scope has no item to find its thread through
		// after a restart: its row keeps the thread and the scope's key,
		// 0 and empty for an item's.
		`ALTER TABLE sessions ADD COLUMN thread INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE sessions ADD COLUMN scope TEXT NOT NULL DEFAULT ''`,
	)
}

// maxReason is the longest reason, in characters.
const maxReason = 200

// run is one session while it runs.
type run struct {
	s       *Service
	spec    Spec
	id      string
	model   string
	started time.Time
	// item is the session's work item; its Thread is 0 when it could not
	// be read.
	item item.Item
	// hubSession is set once the hub holds the session, and token once it
	// minted the session's token.
	hubSession bool
	token      hub.MintedToken
	// rowWritten is set once the store holds the session as running.
	rowWritten bool
	runDir     string
	prompt     string
	usage      Usage
	// observed is the session's count so far, and listed is set once the
	// session is registered and runs; both are guarded by s.mu, since the
	// status reads them.
	observed int64
	listed   bool
	// delivered is the count the observer has taken; only the goroutine
	// that reads the session's stream uses it.
	delivered int64
	res       RunResult
	// cancel ends the session's context. done is closed once the session
	// has ended and its end is recorded, and sent once its reports were
	// sent to the hub, or left in the store for a later pass.
	cancel context.CancelFunc
	done   chan struct{}
	sent   chan struct{}
}

// Run runs the session spec asks for until it ends, and returns how it
// ended; the error is nil whatever the outcome. A session that cannot be
// started fails with the first line of the error that prevented it. A
// spec with neither an item nor a scope, or with both, or whose scope's
// key is no name of a directory, is refused with an error before anything
// is asked of the hub, recorded or written.
func (s *Service) Run(ctx context.Context, spec Spec) (RunResult, error) {
	if (spec.Item == 0) == (spec.Scope.Key == "") {
		return RunResult{}, errors.New("a session needs an item or a scope")
	}
	if spec.Scope.Key != "" && !scopeKey.MatchString(spec.Scope.Key) {
		return RunResult{}, fmt.Errorf("invalid scope key %q", spec.Scope.Key)
	}
	id, err := newID()
	if err != nil {
		return RunResult{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r := &run{s: s, spec: spec, id: id, started: s.now(), cancel: cancel, done: make(chan struct{}), sent: make(chan struct{})}
	r.res = RunResult{ID: id, StreamPath: s.streamPath(id)}
	s.track(r)
	defer close(r.sent)
	outcome, reason := Failed, ""
	if err := r.start(ctx); err != nil {
		reason = r.reasonOf(err)
	} else {
		s.mu.Lock()
		r.listed = true
		s.mu.Unlock()
		outcome, reason = r.work(ctx)
	}
	// A session ended by an interrupt, or by its caller, did not fail,
	// wherever it was when that came.
	if outcome != Completed && ctx.Err() != nil {
		outcome, reason = Interrupted, "interrupted"
	}
	r.end(ctx, outcome, reason)
	return r.res, nil
}

// track records r as a running session of its item.
func (s *Service) track(r *run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[r.spec.Item] == nil {
		s.running[r.spec.Item] = map[*run]struct{}{}
	}
	s.running[r.spec.Item][r] = struct{}{}
}

// untrack records that r has ended.
func (s *Service) untrack(r *run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running[r.spec.Item], r)
	if len(s.running[r.spec.Item]) == 0 {
		delete(s.running, r.spec.Item)
	}
	close(r.done)
}

// Interrupt ends the running sessions of the item n, each recorded as
// interrupted and reported to the hub as failed with "interrupted", and
// waits until their ends are recorded or ctx ends. It does not wait for
// the hub: see await.
func (s *Service) Interrupt(ctx context.Context, n int64) error {
	s.mu.Lock()
	var runs []*run
	for r := range s.running[n] {
		r.cancel()
		runs = append(runs, r)
	}
	s.mu.Unlock()
	return s.await(ctx, runs)
}

// await waits until the ends of runs are recorded, or ctx ends. The
// reports of a recorded end are in the store, and a hub that does not
// answer must hold neither a pause nor the daemon's shutdown; since the
// reports usually go out within a moment, and after a shutdown nothing
// sends them before the next start, they are given the report wait to do
// so, and no longer.
func (s *Service) await(ctx context.Context, runs []*run) error {
	for _, r := range runs {
		select {
		case <-r.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	wait := time.NewTimer(s.d.ReportWait)
	defer wait.Stop()
	for _, r := range runs {
		select {
		case <-r.sent:
		case <-wait.C:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

// EndItem ends the item n's running sessions, as Interrupt does, then
// removes the item's directory, its clone and its sessions' files, as the
// session user. The streams of its sessions are kept.
func (s *Service) EndItem(ctx context.Context, n int64) error {
	if err := s.Interrupt(ctx, n); err != nil {
		return err
	}
	if s.d.Dir == "" || n <= 0 {
		return nil
	}
	return s.d.Users.RemoveAll(ctx, s.itemDir(n))
}

// RemoveScope ends the running sessions of the scope key, as Interrupt
// does, then removes the scope's directory, its clone and its sessions'
// files, as the session user. The streams of its sessions are kept.
func (s *Service) RemoveScope(ctx context.Context, key string) error {
	if !scopeKey.MatchString(key) {
		return fmt.Errorf("invalid scope key %q", key)
	}
	s.mu.Lock()
	var runs []*run
	for r := range s.running[0] {
		if r.spec.Scope.Key == key {
			r.cancel()
			runs = append(runs, r)
		}
	}
	s.mu.Unlock()
	if err := s.await(ctx, runs); err != nil {
		return err
	}
	if s.d.Dir == "" {
		return nil
	}
	return s.d.Users.RemoveAll(ctx, s.scopeDir(key))
}

// RegisterWith makes items end an item's sessions and remove its
// directory when the item is abandoned, before the abandon goes on, or
// once it is done.
func (s *Service) RegisterWith(items *item.Service) {
	items.OnAbandon("sessions", func(ctx context.Context, it item.Item) error {
		return s.EndItem(ctx, it.Number)
	})
	items.OnChange(func(ctx context.Context, before, after item.Item) error {
		if after.State != item.StateDone || before.State == item.StateDone {
			return nil
		}
		return s.EndItem(ctx, after.Number)
	})
}

// start reads the item, makes the prompt, registers the session on the
// hub and mints its token, then records it as running. A session of a
// scope works for the scope's workspace and writes to its thread as an
// item's does to the item's.
func (r *run) start(ctx context.Context) error {
	s, spec := r.s, r.spec
	model, err := s.model(spec.Role)
	if err != nil {
		return err
	}
	r.model = model
	var metadata any = map[string]int64{"item": spec.Item}
	if spec.Scope.Key != "" {
		r.item = item.Item{Workspace: spec.Scope.Workspace, Thread: spec.Scope.Thread}
		metadata = map[string]string{"scope": spec.Scope.Key}
	} else if r.item, err = s.d.Items.Get(ctx, spec.Item); err != nil {
		return err
	}
	if spec.Fork == "" {
		return errors.New("the session names no fork")
	}
	if s.d.Dir == "" {
		return errors.New("sessions.dir is not set")
	}
	r.runDir = filepath.Join(r.dir(), "run", r.id)
	// A reviewer is given no inputs and ends with its verdict, not a result
	// file, so its prompt, which holds the hub's diff, is sent as it is.
	r.prompt = spec.Prompt
	if spec.Role != RoleReviewer {
		if r.prompt, err = expandPrompt(spec.Prompt, r.runDir, spec.Inputs); err != nil {
			return err
		}
	}
	if _, err := s.d.Hub.CreateSession(ctx, hub.NewSession{
		ID: r.id, WorkspaceSlug: r.item.Workspace, Archetype: spec.Role, Model: model,
		Metadata: metadata,
	}); err != nil {
		return err
	}
	r.hubSession = true
	scope := "git:write"
	if spec.Role == RoleReviewer {
		scope = "git:read"
	}
	// The hub's shortest lifetime; the token is revoked when the session
	// ends in any case.
	tok, err := s.d.Hub.MintWorkspaceToken(ctx, spec.Fork, hub.NewToken{
		Name: "nightshift session " + r.id, Permissions: []string{scope}, Expires: 30,
	})
	if err != nil {
		return err
	}
	r.token = tok
	return s.d.Log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(tx.Context(), `INSERT INTO sessions
			(id, item, workspace, fork, role, model, step, status, hub_token_id, started_at, thread, scope)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'running', ?, ?, ?, ?)`,
			r.id, spec.Item, r.item.Workspace, spec.Fork, spec.Role, model, spec.Step, tok.TokenID,
			r.started.UnixNano(), r.storedThread(), spec.Scope.Key); err != nil {
			return err
		}
		if _, err := s.d.Inbox.AppendTx(tx, r.item.Thread, inbox.Entry{
			Kind: "session_started", Text: fmt.Sprintf("%s session %s started on %s", spec.Role, r.id, model),
		}); err != nil {
			return err
		}
		if err := tx.Append("session.started", r.event("", "")); err != nil {
			return err
		}
		r.rowWritten = true
		return nil
	})
}

// observe hands the observer the growth of the session's count to u. It
// is called from the one goroutine that reads the session's stream. The
// count the observer has taken advances only once it returned: an observer
// that panicked is logged and gets that growth again with the next, so
// that what it counts does not fall behind the session unnoticed.
func (r *run) observe(u Usage) {
	tokens := u.Tokens()
	r.s.mu.Lock()
	r.observed = max(r.observed, tokens)
	fn := r.s.observer
	r.s.mu.Unlock()
	if fn == nil || tokens <= r.delivered {
		return
	}
	defer func() {
		if p := recover(); p != nil {
			fmt.Fprintf(r.s.d.Logger, "session %s: the usage observer panicked: %v\n", r.id, p)
		}
	}()
	fn(UsageChange{Session: r.id, Item: r.spec.Item, Workspace: r.item.Workspace, Role: r.spec.Role,
		Tokens: tokens, Delta: tokens - r.delivered})
	r.delivered = tokens
}

// work runs the session's process and decides its outcome.
func (r *run) work(ctx context.Context) (outcome, reason string) {
	if r.spec.Role == RoleReviewer {
		return r.review(ctx)
	}
	return r.runClaude(ctx)
}

// sessionEvent is the data of session.started and session.ended.
type sessionEvent struct {
	Session   string `json:"session"`
	Item      int64  `json:"item"`
	Workspace string `json:"workspace"`
	Role      string `json:"role"`
	Model     string `json:"model"`
	Step      string `json:"step"`
	Outcome   string `json:"outcome,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Tokens    *int64 `json:"tokens,omitempty"`
}

func (r *run) event(outcome, reason string) sessionEvent {
	ev := sessionEvent{Session: r.id, Item: r.spec.Item, Workspace: r.item.Workspace, Role: r.spec.Role,
		Model: r.model, Step: r.spec.Step, Outcome: outcome, Reason: reason}
	if outcome != "" {
		tokens := r.usage.Tokens()
		ev.Tokens = &tokens
	}
	return ev
}

// reasonOf is the reason an error gives: the hub's message for an error
// the hub answered, else the error's text, its first line, cut, and
// without the session's token.
func (r *run) reasonOf(err error) string {
	text := err.Error()
	var he *hub.Error
	if errors.As(err, &he) && he.Message != "" {
		text = he.Message
	}
	return r.reason(text)
}

// reason is the first line of text, at most maxReason characters, with
// the session's token taken out.
func (r *run) reason(text string) string {
	if r.token.Secret != "" {
		for _, secret := range secretForms(r.token.Secret) {
			text = strings.ReplaceAll(text, secret, "<redacted>")
		}
	}
	return reasonLine(text)
}

// reasonLine is the first line of text, cut at maxReason characters.
func reasonLine(text string) string {
	line := firstLine(text)
	if utf8.RuneCountInString(line) > maxReason {
		line = string([]rune(line)[:maxReason])
	}
	return line
}

// model is the configured model of role.
func (s *Service) model(role string) (string, error) {
	switch role {
	case RolePlanner:
		return s.d.Roles.Planner.Model, nil
	case RoleImplementer:
		return s.d.Roles.Implementer.Model, nil
	case RoleReviewer:
		return s.d.Roles.Reviewer.Model, nil
	}
	return "", fmt.Errorf("unknown role %q", role)
}

// itemDir is the directory of the item's clone and its sessions' files.
func (s *Service) itemDir(n int64) string {
	return filepath.Join(s.d.Dir, "items", fmt.Sprint(n))
}

// scopeKey is the form of a scope's key, the name of its directory.
var scopeKey = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// scopeDir is the directory of the scope key's clone and its sessions'
// files.
func (s *Service) scopeDir(key string) string {
	return filepath.Join(s.d.Dir, "scopes", key)
}

// dir is the directory of the session's clone and files: its scope's, or
// its item's.
func (r *run) dir() string {
	if r.spec.Scope.Key != "" {
		return r.s.scopeDir(r.spec.Scope.Key)
	}
	return r.s.itemDir(r.spec.Item)
}

// storedThread is the thread the session's row keeps: its scope's, 0 for
// an item's, whose thread is the item's.
func (r *run) storedThread() int64 {
	if r.spec.Scope.Key != "" {
		return r.spec.Scope.Thread
	}
	return 0
}

func (s *Service) now() time.Time { return time.Unix(0, s.d.Clock().UnixNano()).UTC() }

// newID is a random UUID, version 4.
func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("session: %w", err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

var idPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// validID reports whether id is a session id as newID makes them.
func validID(id string) bool { return idPattern.MatchString(id) }

// The verdicts of a reviewer.
const (
	VerdictAgree  = "agree"
	VerdictObject = "object"
)

// ParseVerdict reads the verdict of a reviewer's last message: the JSON
// object from its first "{" to its last "}", so that text around it does
// not matter. It reports false when there is none, when the verdict is
// neither agree nor object, or when an objection has no finding with a
// text.
func ParseVerdict(text string) (Verdict, bool) {
	first, last := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if first < 0 || last < first {
		return Verdict{}, false
	}
	var v Verdict
	if err := json.Unmarshal([]byte(text[first:last+1]), &v); err != nil {
		return Verdict{}, false
	}
	if v.Findings == nil {
		v.Findings = []Finding{}
	}
	switch v.Verdict {
	case VerdictAgree:
		return v, true
	case VerdictObject:
		for _, f := range v.Findings {
			if strings.TrimSpace(f.Text) != "" {
				return v, true
			}
		}
	}
	return Verdict{}, false
}
