package rule_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/rule"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// syncBuffer is the log the service writes to while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// clock is the service's time, which a test moves by hand; it starts at
// the wall clock's.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// fakeScopes records the scopes whose directory was removed.
type fakeScopes struct {
	mu      sync.Mutex
	removed []string
}

func (s *fakeScopes) RemoveScope(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removed = append(s.removed, key)
	return nil
}

func (s *fakeScopes) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.removed)
}

// outside stands for what the rule service is given of the packages that
// land, verify and publish: the workspaces' states and pause flags, the
// sync before a landing, the health command on a landed commit and the
// push to origin, each recording its calls. The land is the real one over
// the fake hub unless a test replaces it. With nothing set, demo is green
// and unpaused, and the sync, the health command and the push pass.
type outside struct {
	mu        sync.Mutex
	states    map[string]workspace.State
	paused    map[string]bool
	syncErr   error
	verifyErr error
	pushErr   error
	real      func(context.Context, land.Request) (land.Outcome, error)
	land      func(context.Context, land.Request) (land.Outcome, error)
	syncs     []string
	handOvers []string
}

func (o *outside) Get(_ context.Context, slug string) (workspace.Workspace, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	state, ok := o.states[slug]
	if !ok {
		state = workspace.Green
	}
	return workspace.Workspace{Slug: slug, State: state}, nil
}

func (o *outside) WorkspacePaused(slug string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.paused[slug]
}

func (o *outside) Sync(_ context.Context, slug string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.syncs = append(o.syncs, slug)
	return o.syncErr
}

func (o *outside) Land(ctx context.Context, req land.Request) (land.Outcome, error) {
	o.mu.Lock()
	fn := o.land
	if fn == nil {
		fn = o.real
	}
	o.mu.Unlock()
	return fn(ctx, req)
}

func (o *outside) VerifyTip(_ context.Context, slug, commit string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.handOvers = append(o.handOvers, "verify "+slug+" "+commit)
	return o.verifyErr
}

func (o *outside) PushTip(_ context.Context, slug string) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.handOvers = append(o.handOvers, "push "+slug)
	return o.pushErr == nil, o.pushErr
}

// set changes what o answers under its lock.
func (o *outside) set(fn func(o *outside)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	fn(o)
}

// calls is the calls of the health command and the push, in order.
func (o *outside) calls() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.handOvers)
}

// fixture is a rule service over a store file it can open again, a real
// inbox with the decision kind test (yes goes on, no needs a comment), the
// fake hub holding demo with its repository, the stub scheduler, whose
// scripted sessions stand for the rules' sessions, the service's clock,
// which starts at the wall clock's, a recorder of the scopes removed, and the stand-ins of what lands, verifies and publishes
// a rule, with the real land of package 07 over the fake hub.
type fixture struct {
	hub    *hubtest.Hub
	client *hub.Client
	repo   *hubtest.Repository
	path   string
	store  *store.Store
	log    *event.Log
	inbox  *inbox.Inbox
	sched  *impltest.Scheduler
	clock  *clock
	scopes *fakeScopes
	out    *outside
	logged *syncBuffer
	svc    *rule.Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := &fixture{
		hub: h, client: hub.New(h.URL(), worker, approver), repo: h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"}),
		path: storetest.Path(t), sched: &impltest.Scheduler{}, clock: &clock{now: time.Now()}, scopes: &fakeScopes{}, out: &outside{},
	}
	f.out.real = land.New(land.Config{Hub: f.client}).LandChange
	f.open(t)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the service's log: %q", f.logged.String())
		}
	})
	return f
}

// open builds the store, the inbox and the service over the fixture's
// store file, as a start of the daemon does.
func (f *fixture) open(t *testing.T) {
	t.Helper()
	st, err := store.Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log, err := event.Open(st, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	f.store, f.log = st, log
	f.inbox = inbox.New(st, log, time.Now, impltest.Registered{"demo"})
	if err := f.inbox.RegisterKind(inbox.Kind{Name: "test", Options: []inbox.Option{
		{Key: "yes", Does: "goes on"}, {Key: "no", Does: "sends it back", CommentRequired: true},
	}}); err != nil {
		t.Fatal(err)
	}
	f.logged = &syncBuffer{}
	f.svc = rule.New(rule.Config{
		Store: st, Log: log, Inbox: f.inbox, Hub: f.client, Sessions: f.sched, Scopes: f.scopes, Logger: f.logged,
		Workspaces: f.out, Paused: f.out.WorkspacePaused,
		Sync: f.out.Sync, Land: f.out.Land, Verify: f.out.VerifyTip, Push: f.out.PushTip, Clock: f.clock.Now,
	})
	if err := f.svc.RegisterDecision(); err != nil {
		t.Fatalf("RegisterDecision: %v", err)
	}
}

// restart closes the store and builds the services again over its file,
// as a stop and a start of the daemon do.
func (f *fixture) restart(t *testing.T) {
	t.Helper()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.open(t)
}

// thread is the thread of demo, where the fixture's decisions are opened.
func (f *fixture) thread(t *testing.T) inbox.Thread {
	t.Helper()
	th, err := f.inbox.WorkspaceThread(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	th, err = f.inbox.Thread(context.Background(), th.ID)
	if err != nil {
		t.Fatal(err)
	}
	return th
}

// answered opens a decision of the kind test on the thread th, answers it
// with option, comment and record, and returns it.
func (f *fixture) answered(t *testing.T, th int64, question, option, comment string, record bool) inbox.Decision {
	t.Helper()
	ctx := context.Background()
	d, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: "test", Thread: th, Question: question, Recommended: "yes"})
	if err != nil {
		t.Fatal(err)
	}
	if d, err = f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: option, Comment: comment, Record: record}); err != nil {
		t.Fatal(err)
	}
	return d
}

// recorded is a decision of demo's thread answered yes with record,
// whose rule the service stored.
func (f *fixture) recorded(t *testing.T) inbox.Decision {
	t.Helper()
	d := f.answered(t, f.thread(t).ID, "Should the cache be used?", "yes", "never cache the greeting", true)
	f.svc.HandleEvent(context.Background(), f.answeredEvent(t, d.ID))
	return d
}

// answeredEvent is the event decision.answered of the decision id.
func (f *fixture) answeredEvent(t *testing.T, id int64) event.Event {
	t.Helper()
	evs, err := f.log.After(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Type == "decision.answered" && bytes.Contains(ev.Data, []byte(fmt.Sprintf(`"decision":%d,`, id))) {
			return ev
		}
	}
	t.Fatalf("no decision.answered of decision %d", id)
	return event.Event{}
}

// rule is the rule of the decision id.
func (f *fixture) rule(t *testing.T, id int64) rule.Rule {
	t.Helper()
	rules, err := f.svc.Rules(context.Background())
	if err != nil {
		t.Fatalf("Rules: %v", err)
	}
	for _, r := range rules {
		if r.Decision == id {
			return r
		}
	}
	t.Fatalf("no rule of decision %d among %+v", id, rules)
	return rule.Rule{}
}

// fork is the slug of the fork of the rule of the decision id.
func fork(id int64) string { return fmt.Sprintf("demo--rule-%d", id) }

// branch is the n-th branch of the rule of the decision id.
func branch(id int64, n int) string { return fmt.Sprintf("rule-%d-%d", id, n) }

// writes is a scripted session that commits files, by path, on its branch
// of its fork and completes with a result file.
func (f *fixture) writes(t *testing.T, files map[string]string) func(sched.Request) (session.RunResult, error) {
	return func(req sched.Request) (session.RunResult, error) {
		repo := f.hub.Repository("acme", req.Fork)
		if repo == nil {
			t.Errorf("the session was asked for %q, which the hub holds no repository of", req.Fork)
			return session.RunResult{Outcome: session.Failed, Reason: "no fork"}, nil
		}
		if len(files) > 0 {
			repo.AddCommitTo(t, req.Branch, files, "Write the rule")
		}
		return session.RunResult{Outcome: session.Completed, ResultFile: []byte(`{}`)}, nil
	}
}

// ends is a scripted session that ends with outcome and reason.
func ends(outcome, reason string) func(sched.Request) (session.RunResult, error) {
	return func(sched.Request) (session.RunResult, error) {
		return session.RunResult{Outcome: outcome, Reason: reason}, nil
	}
}

// ruleDecisions is every open decision of the kind rule.
func (f *fixture) ruleDecisions(t *testing.T) []inbox.Decision {
	t.Helper()
	page, err := f.inbox.Decisions(context.Background(), inbox.DecisionQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var out []inbox.Decision
	for _, d := range page.Decisions {
		if d.Kind == rule.KindRule {
			out = append(out, d)
		}
	}
	return out
}

// branches is the branch of each session asked for, in order.
func (f *fixture) branches() []string {
	var out []string
	for _, req := range f.sched.Asked() {
		out = append(out, req.Branch)
	}
	return out
}

// passUntil runs passes until cond holds, at most ten.
func (f *fixture) passUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for range 10 {
		f.svc.Pass(context.Background())
		if cond() {
			return
		}
	}
	t.Fatalf("ten passes did not reach %s", what)
}

// proposed is a recorded decision of demo, whose rule's session wrote an
// ADR, with the rule decision it is proposed with and the number of its
// change.
func (f *fixture) proposed(t *testing.T) (d, rd inbox.Decision, number int64) {
	t.Helper()
	f.repo.AddCommit(t, map[string]string{"docs/adr/01-x.md": "# 1. X\n"}, "Set the repository up")
	d = f.recorded(t)
	f.sched.Then(f.writes(t, map[string]string{"docs/adr/02-never-cache.md": "# 2. Never cache\n\nThe greeting is never cached.\n"}))
	f.passUntil(t, "the rule is proposed", func() bool { return f.rule(t, d.ID).State == rule.StateProposed })
	open := f.ruleDecisions(t)
	if len(open) != 1 {
		t.Fatalf("rule decisions = %+v, want one", open)
	}
	return d, open[0], f.rule(t, d.ID).Change
}

// answerRule answers the rule decision id with option and comment.
func (f *fixture) answerRule(t *testing.T, id int64, option, comment string) inbox.Decision {
	t.Helper()
	d, err := f.inbox.Answer(context.Background(), id, inbox.Answer{Option: option, Comment: comment})
	if err != nil {
		t.Fatalf("answering %s: %v", option, err)
	}
	return d
}

// lastEntry is the last entry of the thread th.
func (f *fixture) lastEntry(t *testing.T, th int64) inbox.Entry {
	t.Helper()
	entries, err := f.inbox.Entries(context.Background(), th)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatalf("thread %d has no entry", th)
	}
	return entries[len(entries)-1]
}

// entriesOf is the entries of kind in the thread th.
func (f *fixture) entriesOf(t *testing.T, th int64, kind string) []inbox.Entry {
	t.Helper()
	entries, err := f.inbox.Entries(context.Background(), th)
	if err != nil {
		t.Fatal(err)
	}
	var out []inbox.Entry
	for _, e := range entries {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// openDecisions is every open decision of the inbox.
func (f *fixture) openDecisions(t *testing.T) []inbox.Decision {
	t.Helper()
	page, err := f.inbox.Decisions(context.Background(), inbox.DecisionQuery{})
	if err != nil {
		t.Fatal(err)
	}
	return page.Decisions
}

// landing is the requests of the checks and the land of the change
// number, in order: "check <name>" and "land".
func (f *fixture) landing(number int64) []string {
	prefix := fmt.Sprintf("/api/v1/workspaces/demo/changes/%d/", number)
	var out []string
	for _, req := range f.hub.Requests() {
		switch {
		case req.Method == "PUT" && strings.HasPrefix(req.Path, prefix+"checks/"):
			out = append(out, "check "+strings.TrimPrefix(req.Path, prefix+"checks/"))
		case req.Method == "POST" && req.Path == prefix+"land":
			out = append(out, "land")
		}
	}
	return out
}
