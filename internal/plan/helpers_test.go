package plan_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
	"github.com/agent-fox-dev/spec/afspec"
)

const clientToken = "client-token"

// registered is a workspace source holding the slugs it lists.
type registered []string

func (r registered) Get(_ context.Context, slug string) (workspace.Workspace, error) {
	if !slices.Contains(r, slug) {
		return workspace.Workspace{}, fmt.Errorf("workspace %s: %w", slug, workspace.ErrNotFound)
	}
	return workspace.Workspace{Slug: slug}, nil
}

func (r registered) List(context.Context) ([]workspace.Workspace, error) {
	out := make([]workspace.Workspace, len(r))
	for i, slug := range r {
		out[i] = workspace.Workspace{Slug: slug}
	}
	return out, nil
}

// fakeSessions stands in for the scheduler's RunSession: it records every
// request and answers each with the next scripted session, calling the
// request's Accept before a session completes, as the session service
// does.
type fakeSessions struct {
	mu       sync.Mutex
	requests []sched.Request
	script   []func(req sched.Request) (session.RunResult, error)
}

// then scripts the next session asked for.
func (s *fakeSessions) then(run func(req sched.Request) (session.RunResult, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script = append(s.script, run)
}

// thenResult scripts the next session to end as res.
func (s *fakeSessions) thenResult(res session.RunResult) {
	s.then(func(sched.Request) (session.RunResult, error) { return res, nil })
}

func (s *fakeSessions) RunSession(ctx context.Context, req sched.Request) (session.RunResult, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	var run func(sched.Request) (session.RunResult, error)
	if len(s.script) > 0 {
		run, s.script = s.script[0], s.script[1:]
	}
	s.mu.Unlock()
	if run == nil {
		return session.RunResult{}, errors.New("the test scripted no session for this request")
	}
	res, err := run(req)
	if err != nil || res.Outcome != session.Completed || req.Accept == nil {
		return res, err
	}
	if err := req.Accept(ctx, res); err != nil {
		res.Outcome, res.Reason = session.Failed, strings.SplitN(err.Error(), "\n", 2)[0]
	}
	return res, nil
}

// asked is the requests the service made, in order.
func (s *fakeSessions) asked() []sched.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// branchTree stands in for the read of a workspace's default branch: it
// yields the directory the test set and counts the reads.
type branchTree struct {
	mu    sync.Mutex
	dir   string
	reads int
	err   error
}

func (b *branchTree) read(context.Context, item.Item) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reads++
	return b.dir, b.err
}

// count is how many times the tree was read.
func (b *branchTree) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reads
}

// fixture is a plan service over a copy of the store template, with a
// real item service, inbox and change service, against a fake hub that
// holds the workspace demo; the workspaces demo and other are registered.
// Its sessions are the fake's, and the default branch's tree is the
// directory the test sets with setSpecs, without any, unless an option
// makes the service read the hub. The item, inbox and plan routes are
// mounted on srv.
type fixture struct {
	hub      *hubtest.Hub
	repo     *hubtest.Repository
	worker   string
	client   *hub.Client
	log      *event.Log
	inbox    *inbox.Inbox
	items    *item.Service
	changes  *change.Service
	sessions *fakeSessions
	tree     *branchTree
	svc      *plan.Service
	srv      *api.Server
}

// throughTheHub makes the fixture's service read the default branch as
// the daemon's does: through the item's clone under the clones directory
// clones, with git run by a real runner.
func throughTheHub(clones string) func(*plan.Config) {
	return func(c *plan.Config) { c.Tree, c.Runner, c.ClonesDir = nil, &command.Runner{}, clones }
}

func newFixture(t *testing.T, opts ...func(*plan.Config)) *fixture {
	t.Helper()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := &fixture{hub: h, worker: worker, client: hub.New(h.URL(), worker, approver), sessions: &fakeSessions{}, tree: &branchTree{}}
	f.repo = h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	f.tree.dir = t.TempDir()
	st := storetest.Open(t)
	log, err := event.Open(st, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	f.log = log
	ws := registered{"demo", "other"}
	f.inbox = inbox.New(st, log, time.Now, ws)
	f.items = item.New(st, f.inbox, log, ws, time.Now, io.Discard, item.WithHub(f.client),
		item.WithCheckout(func(context.Context, string) (string, error) { return packageTree(t), nil }))
	f.changes = change.New(st, log, f.client, f.items, f.inbox)
	f.changes.RegisterWith(f.items)
	cfg := plan.Config{Store: st, Log: log, Items: f.items, Inbox: f.inbox, Changes: f.changes, Hub: f.client,
		Sessions: f.sessions, Runner: &command.Runner{}, ClonesDir: filepath.Join(t.TempDir(), "clones"), Tree: f.tree.read}
	for _, opt := range opts {
		opt(&cfg)
	}
	f.svc = plan.New(cfg)
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.inbox.Mount(f.srv)
	f.items.Mount(f.srv)
	f.svc.Mount(f.srv)
	return f
}

// text creates an item of kind from a text in the workspace ws.
func (f *fixture) text(t *testing.T, ws, kind string) item.Item {
	t.Helper()
	it, err := f.items.Create(context.Background(), item.NewItem{Workspace: ws, Kind: kind, Text: "Sort the list"})
	if err != nil {
		t.Fatalf("Create(%s, %s): %v", ws, kind, err)
	}
	return it
}

// issue imports an issue of demo labelled bug, which makes a defect.
func (f *fixture) issue(t *testing.T) item.Item {
	t.Helper()
	f.hub.AddIssue("demo", hubtest.Issue{Number: 7, Title: "Crash on start", Labels: []string{"bug"}})
	it, err := f.items.ImportIssue(context.Background(), item.IssueImport{Workspace: "demo", Issue: 7})
	if err != nil {
		t.Fatalf("ImportIssue: %v", err)
	}
	return it
}

// linked creates an item of kind from a new text item of demo, as a
// planner's split part is made.
func (f *fixture) linked(t *testing.T, kind string) item.Item {
	t.Helper()
	parent := f.text(t, "demo", item.KindChangeRequest)
	it, err := f.items.CreateLinked(context.Background(), parent.Number, kind, "The part left out")
	if err != nil {
		t.Fatalf("CreateLinked(%d, %s): %v", parent.Number, kind, err)
	}
	return it
}

// spec imports the active package 04 of the package tree into demo.
func (f *fixture) spec(t *testing.T) item.Item {
	t.Helper()
	it, err := f.items.ImportSpec(context.Background(), "demo", "04")
	if err != nil {
		t.Fatalf("ImportSpec: %v", err)
	}
	return it
}

// walk moves the item n through states, one allowed transition each.
func (f *fixture) walk(t *testing.T, n int64, states ...string) {
	t.Helper()
	for _, to := range states {
		if _, err := f.items.Transition(context.Background(), n, to, ""); err != nil {
			t.Fatalf("moving item %d to %s: %v", n, to, err)
		}
	}
}

// The moves that take an item in planning to done.
var toDone = []string{item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding, item.StateVerifying,
	item.StatePublishing, item.StateDone}

// get is the item n as the item service reads it.
func (f *fixture) get(t *testing.T, n int64) item.Item {
	t.Helper()
	it, err := f.items.Get(context.Background(), n)
	if err != nil {
		t.Fatalf("Get(%d): %v", n, err)
	}
	return it
}

// stored is the plan of item n as the service reads it.
func (f *fixture) stored(t *testing.T, n int64) plan.Plan {
	t.Helper()
	p, err := f.svc.Get(context.Background(), n)
	if err != nil {
		t.Fatalf("plan.Get(%d): %v", n, err)
	}
	return p
}

// needsApproval is NeedsApproval of item n.
func (f *fixture) needsApproval(t *testing.T, n int64) bool {
	t.Helper()
	needs, err := f.svc.NeedsApproval(context.Background(), n)
	if err != nil {
		t.Fatalf("NeedsApproval(%d): %v", n, err)
	}
	return needs
}

// lastEntry is the kind and the text of the newest entry of item n's
// thread.
func (f *fixture) lastEntry(t *testing.T, n int64) (kind, text string) {
	t.Helper()
	entries, err := f.inbox.Entries(context.Background(), f.get(t, n).Thread)
	if err != nil || len(entries) == 0 {
		t.Fatalf("the entries of item %d's thread: %d, %v", n, len(entries), err)
	}
	e := entries[len(entries)-1]
	return e.Kind, e.Text
}

// setSpecs makes the default branch's tree one that holds the directories
// names under .specs, each with a prd.md; a name that ends in "/" is a
// bare directory, and one that starts with "archive/" lies under
// .specs/archive. Without names the tree has no .specs.
func (f *fixture) setSpecs(t *testing.T, names ...string) {
	t.Helper()
	root := t.TempDir()
	for _, name := range names {
		dir := filepath.Join(root, ".specs", filepath.FromSlash(strings.TrimSuffix(name, "/")))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, "/") {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, "prd.md"), []byte("# A package\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.tree.mu.Lock()
	defer f.tree.mu.Unlock()
	f.tree.dir = root
}

// number is Number of item n.
func (f *fixture) number(t *testing.T, n int64) string {
	t.Helper()
	number, err := f.svc.Number(context.Background(), n)
	if err != nil {
		t.Fatalf("Number(%d): %v", n, err)
	}
	return number
}

// answer is the API's answer: its status and its JSON body.
type answer struct {
	status int
	body   map[string]any
	raw    string
}

// post sends a POST for path with body, bearing the client token.
func (f *fixture) post(path, body string) answer {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	var m map[string]any
	json.Unmarshal(rec.Body.Bytes(), &m)
	return answer{status: rec.Code, body: m, raw: rec.Body.String()}
}

// planPath is the path of the plan route of item n.
func planPath(n int64) string { return fmt.Sprintf("/api/v1/items/%d/plan", n) }

// packageFiles is the files of a tree whose .specs holds the active
// package 04_greeting with its one task open, built through afspec once
// per test process, by slash-separated path.
var packageFiles = sync.OnceValues(func() (map[string]string, error) {
	root, err := os.MkdirTemp("", "plan-specs-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	dir := filepath.Join(root, ".specs", "04_greeting")
	spec, err := writePackage(dir, "04", "greeting", "Greeting")
	if err != nil {
		return nil, err
	}
	if _, err := spec.Transition("active", dir); err != nil {
		return nil, err
	}
	files := map[string]string{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		files[filepath.ToSlash(rel)] = string(content)
		return err
	})
	return files, err
})

// packageTree writes the package tree into a directory of the test's and
// returns it.
func packageTree(t *testing.T) string {
	t.Helper()
	files, err := packageFiles()
	if err != nil {
		t.Fatalf("building the package tree: %v", err)
	}
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// writePackage saves in dir a draft package with one requirement, one
// path and one task that touches greet.go, which validates.
func writePackage(dir, id, name, title string) (*afspec.Spec, error) {
	spec := afspec.CreateSpec(id, name)
	spec.Title, spec.CreatedAt, spec.Source = title, "2026-11-28T00:00:00Z", "docs/prd/greeting.md"
	spec.PRDBody = "# " + title + "\n\n## Intent\n\nGreet the person.\n\n## Goals\n\n- Say hello.\n\n## Non-goals\n\n- Say more.\n"
	rationale := "a person likes to be greeted"
	req, err := afspec.AddRequirement(*spec.Requirements, afspec.Requirement{Id: "REQ-1", Title: "Greeting", Rationale: &rationale,
		Criteria: []afspec.Criterion{afspec.EventDrivenCriterion("REQ-1.1", "a person asks", "greeter", "say hello").
			WithContract("the text hello").WithCheck(afspec.CheckKindUnit, nil, "assert greet() == 'hello'")}})
	if err != nil {
		return nil, err
	}
	req, err = afspec.AddExecutionPath(req, afspec.ExecutionPath{Id: "PATH-1", Title: "A greeting",
		Steps: []afspec.PathStep{{Actor: "person", Action: "asks"}, {Actor: "greeter", Action: "says hello"}},
		Smoke: afspec.Smoke{RealComponents: []string{"greeter"}, EndState: []string{"hello is printed"}}})
	if err != nil {
		return nil, err
	}
	tasks, err := afspec.AddTask(*spec.Tasks, afspec.Task{Id: 1, Title: "Greet", Criteria: []string{"REQ-1"},
		Steps: []string{"write greet"}, Touches: []string{"greet.go"}})
	if err != nil {
		return nil, err
	}
	tasks.TestCommands = afspec.TestCommands{AllTests: "go test ./...", Linter: "go vet ./..."}
	spec.Requirements, spec.Tasks = &req, &tasks
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return spec, spec.Save(dir)
}
