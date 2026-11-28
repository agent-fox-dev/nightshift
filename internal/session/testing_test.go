package session_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/config"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/session/sessiontest"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// t0 is the first time of the fixture's clock.
var t0 = time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)

// roles are the models of the fixture's configuration.
var roles = config.RolesConfig{
	Planner:     config.ModelRole{Model: "m-plan"},
	Implementer: config.ModelRole{Model: "m-impl"},
	Reviewer:    config.ReviewerRole{Provider: "anthropic", Model: "m-review"},
}

// clock is a time the test moves by hand.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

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

// fixture is a session service over a copy of the store template and a
// fake hub holding the workspace demo, an item of demo and the item's
// fork with a repository of its own. Sessions are unisolated, the helper
// being this test binary, the claude they run is a fake and their reviews
// run on a scripted provider.
type fixture struct {
	hub      *hubtest.Hub
	store    *store.Store
	storeDir string
	log      *event.Log
	inbox    *inbox.Inbox
	items    *item.Service
	item     item.Item
	fork     string
	forkRepo *hubtest.Repository
	claude   *sessiontest.Claude
	faux     *sessiontest.Faux
	svc      *session.Service
	dir      string
	clock    *clock
	logged   *syncBuffer
}

// newFixture is a fixture whose service is built from the dependencies
// after each of opts changed them.
func newFixture(t *testing.T, opts ...func(*session.Deps)) *fixture {
	t.Helper()
	ctx := context.Background()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})

	path := storetest.Path(t)
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c := &clock{now: t0}
	log, err := event.Open(st, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	ws := registered{"demo"}
	in := inbox.New(st, log, c.Now, ws)
	items := item.New(st, in, log, ws, c.Now, &syncBuffer{})
	it, err := items.Create(ctx, item.NewItem{Workspace: "demo", Text: "Greet the reader"})
	if err != nil {
		t.Fatal(err)
	}
	fork := fmt.Sprintf("demo--i%d", it.Number)
	forkRepo := h.AddWorkspace(t, hubtest.Workspace{Slug: fork, Kind: "fork"})

	claude := sessiontest.NewClaude(t)
	fx := sessiontest.NewFaux(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	users := session.NewUserRunner("", exe, session.WithGrace(grace),
		session.WithHelperEnv(append(sessiontest.Env(sessiontest.PathWith(claude.Bin())), fx.Env())))
	git := &command.Runner{}
	git.SetIdentity(users.Identity())
	f := &fixture{
		hub: h, store: st, storeDir: filepath.Dir(path), log: log, inbox: in, items: items, item: it,
		fork: fork, forkRepo: forkRepo, claude: claude, faux: fx, dir: t.TempDir(), clock: c, logged: &syncBuffer{},
	}
	deps := session.Deps{
		Store: st, Log: log, Hub: hub.New(h.URL(), worker, approver), Items: items, Inbox: in, Users: users,
		Roles: roles, Dir: f.dir, Streams: filepath.Join(f.storeDir, "streams"), Stall: 30 * time.Minute,
		Git: git, Environ: func() []string { return []string{"ANTHROPIC_API_KEY=test-key", "PATH=/nowhere"} },
		Clock: c.Now, Logger: f.logged,
	}
	for _, opt := range opts {
		opt(&deps)
	}
	f.svc = session.NewService(deps)
	return f
}

// newItem is another item of demo, with its fork.
func (f *fixture) newItem(t *testing.T) (item.Item, string) {
	t.Helper()
	it, err := f.items.Create(context.Background(), item.NewItem{Workspace: "demo", Text: "Another item"})
	if err != nil {
		t.Fatal(err)
	}
	fork := fmt.Sprintf("demo--i%d", it.Number)
	f.hub.AddWorkspace(t, hubtest.Workspace{Slug: fork, Kind: "fork"})
	return it, fork
}

// itemDir is the directory of the item n under sessions.dir.
func (f *fixture) itemDir(n int64) string { return filepath.Join(f.dir, "items", fmt.Sprint(n)) }

// gone waits until no process has the id pid, and reports whether that
// happened within two seconds.
func gone(pid int) bool {
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if syscall.Kill(pid, 0) != nil {
			return true
		}
	}
	return false
}

// recordedPID is the process id a fake claude's script wrote to
// "$rec/pid".
func recordedPID(t *testing.T, call sessiontest.Call) int {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(call.Record("pid")))
	if err != nil {
		t.Fatalf("the fake claude recorded no process id: %v", err)
	}
	return pid
}

// spec is a session of role for the fixture's item on the branch item-<N>,
// or for a reviewer at the fork's head, with a prompt naming the result
// file.
func (f *fixture) spec(t *testing.T, role string) session.Spec {
	t.Helper()
	return session.Spec{
		Item: f.item.Number, Role: role, Step: "implement", Fork: f.fork,
		Branch: f.branch(), Commit: f.forkRepo.Head(t),
		Prompt: "af-impl x --result {result}",
	}
}

// branch is the branch of the fixture's sessions.
func (f *fixture) branch() string { return fmt.Sprintf("item-%d", f.item.Number) }

// run runs spec and fails the test on an error.
func (f *fixture) run(t *testing.T, spec session.Spec) session.RunResult {
	t.Helper()
	res, err := f.svc.Run(context.Background(), spec)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return res
}

// clone is the item's clone.
func (f *fixture) clone() string {
	return filepath.Join(f.dir, "items", fmt.Sprint(f.item.Number), "clone")
}

// entries is the entries of the item's thread of kind.
func (f *fixture) entries(t *testing.T, kind string) []inbox.Entry {
	t.Helper()
	all, err := f.inbox.Entries(context.Background(), f.item.Thread)
	if err != nil {
		t.Fatal(err)
	}
	var out []inbox.Entry
	for _, e := range all {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// events is the types of every event the log holds, in order.
func (f *fixture) events(t *testing.T) []string {
	t.Helper()
	evs, err := f.log.After(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		out = append(out, ev.Type)
	}
	return out
}

// minted is the n-th token the hub minted, as it is now.
func (f *fixture) minted(t *testing.T, n int) hubtest.Token {
	t.Helper()
	toks := f.hub.MintedTokens()
	if len(toks) <= n {
		t.Fatalf("the hub minted %d tokens, want at least %d", len(toks), n+1)
	}
	return toks[n]
}

// secretForms are the texts a token could leak as: itself and the HTTP
// Basic credential git sends.
func secretForms(pat string) []string {
	return []string{pat, base64.StdEncoding.EncodeToString([]byte("x:" + pat))}
}

// filesHolding is every file under the roots that holds one of secrets.
func filesHolding(t *testing.T, secrets []string, roots ...string) []string {
	t.Helper()
	var out []string
	for _, root := range roots {
		filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			for _, s := range secrets {
				if bytes.Contains(data, []byte(s)) {
					out = append(out, path)
					break
				}
			}
			return nil
		})
	}
	return out
}

// git runs git in dir without the machine's configuration and returns
// its trimmed output.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// resultLine is a last result event of claude's stream.
func resultLine(isError bool, text string) string {
	return fmt.Sprintf(`{"type":"result","is_error":%t,"result":%q}`, isError, text)
}

// completes is a fake claude's script that writes the result file and a
// last result event that is no error.
const completes = `printf '%s' '{"outcome":"written"}' > "$(arg result)"
echo '{"type":"result","is_error":false,"result":"done"}'`
