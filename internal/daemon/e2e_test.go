package daemon_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/buildinfo"
	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/cli"
	"github.com/agent-fox-dev/nightshift/internal/daemon"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/forge"
	"github.com/agent-fox-dev/nightshift/internal/gate"
	"github.com/agent-fox-dev/nightshift/internal/gate/gatetest"
	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/policy"
	"github.com/agent-fox-dev/nightshift/internal/publish"
	"github.com/agent-fox-dev/nightshift/internal/review"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/session/sessiontest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
	"github.com/agent-fox-dev/spec/afspec"
)

// startTimeout bounds how long startDaemon waits for the daemon to listen
// and how long stop waits for it to return.
const startTimeout = 5 * time.Second

// syncBuffer is a buffer the daemon writes to while the test reads it.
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

// runningDaemon is a daemon started by startDaemon, running in the test
// process.
type runningDaemon struct {
	files
	// addr is the host:port the API listens on.
	addr string
	// d is the daemon, as Env.Started reported it.
	d       *daemon.Daemon
	stdout  *syncBuffer
	stderr  *syncBuffer
	signals chan os.Signal
	// done is closed once Run returned, with its exit code in code.
	done chan struct{}
	code int
}

// startDaemon runs daemon.Run on f's configuration in a goroutine, with a
// signal channel of the test's own in env.Signals, and returns once the API
// listens. The daemon is stopped with SIGTERM when the test ends, unless the
// test stopped it already.
func startDaemon(t *testing.T, f files, env daemon.Env) *runningDaemon {
	t.Helper()
	r := &runningDaemon{
		files:   f,
		stdout:  &syncBuffer{},
		stderr:  &syncBuffer{},
		signals: make(chan os.Signal, 1),
		done:    make(chan struct{}),
	}
	started := make(chan *daemon.Daemon, 1)
	env.Home, env.Stdout, env.Stderr, env.Signals = f.dir, r.stdout, r.stderr, r.signals
	env.Started = func(d *daemon.Daemon) { started <- d }
	if env.HelperEnv == nil {
		env.HelperEnv = helperEnv
	}
	go func() {
		defer close(r.done)
		r.code = daemon.Run([]string{"--config", f.config}, env)
	}()

	select {
	case r.d = <-started:
	case <-r.done:
		t.Fatalf("the daemon returned %d before it listened; stderr %q", r.code, r.stderr.String())
	case <-time.After(startTimeout):
		t.Fatalf("the daemon did not listen within %v; stderr %q", startTimeout, r.stderr.String())
	}
	r.addr = r.d.Addr()
	t.Cleanup(func() {
		if !r.exited() {
			r.stop(t)
		}
	})
	return r
}

// signal sends sig to the daemon.
func (r *runningDaemon) signal(sig os.Signal) { r.signals <- sig }

// exited reports whether Run has returned.
func (r *runningDaemon) exited() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// wait waits for the daemon to return and gives its exit code.
func (r *runningDaemon) wait(t *testing.T) int {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(startTimeout):
		t.Fatalf("the daemon did not return within %v; stderr %q", startTimeout, r.stderr.String())
	}
	return r.code
}

// stop sends SIGTERM and waits for the daemon to return.
func (r *runningDaemon) stop(t *testing.T) int {
	t.Helper()
	r.signal(syscall.SIGTERM)
	return r.wait(t)
}

// status runs `nightshift status` against the daemon with its token file.
func (r *runningDaemon) status(args ...string) (int, string, string) {
	return r.nightshift(append([]string{"status"}, args...)...)
}

// nightshift runs the client with args against the daemon, with its address
// and token file given after args, and returns the exit code, stdout and
// stderr.
func (r *runningDaemon) nightshift(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := cli.Run(append(slices.Clone(args), "--addr", r.addr, "--token-file", r.token), cli.Env{
		Home:   r.dir,
		Getenv: func(string) string { return "" },
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return code, stdout.String(), stderr.String()
}

// hubWorkspace is a fake hub holding one workspace with a repository, and
// the files of a daemon configured against that hub.
type hubWorkspace struct {
	files
	hub  *hubtest.Hub
	repo *hubtest.Repository
	slug string
	// approver is the approver token of the daemon's configuration.
	approver string
}

// withWorkspace starts a fake hub holding the workspace slug, owned by the
// worker token's user, with sync_enabled on, a repository whose default
// branch main follows origin, and no policy set (revision 0), and writes a
// daemon configuration against it.
func withWorkspace(t *testing.T, slug string) hubWorkspace {
	t.Helper()
	return withWorkspaceConfig(t, slug, "")
}

// withWorkspaceConfig is withWorkspace with the configuration's lines
// extra, such as a table of their own, after the [hub] table.
func withWorkspaceConfig(t *testing.T, slug, extra string) hubWorkspace {
	t.Helper()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	repo := h.AddWorkspace(t, hubtest.Workspace{Slug: slug})
	return hubWorkspace{files: writeConfig(t, hubLines(h.URL(), worker, approver)+extra), hub: h, repo: repo, slug: slug, approver: approver}
}

// cloneDir is the clone of the workspace in the default clones_dir, which
// the daemon's home puts in the test's directory.
func (w hubWorkspace) cloneDir() string {
	return filepath.Join(w.dir, ".nightshift", "clones", w.slug)
}

// hubLine is the line of `nightshift status` that reports the hub.
func (r *runningDaemon) hubLine(t *testing.T) string {
	t.Helper()
	code, stdout, stderr := r.status()
	if code != 0 {
		t.Fatalf("nightshift status exit code = %d (stderr %q)", code, stderr)
	}
	lines := strings.Split(stdout, "\n")
	if len(lines) < 2 {
		t.Fatalf("nightshift status printed %q, want a hub line", stdout)
	}
	return lines[1]
}

// hubRequest sends a request with the token of cred through the daemon's
// hub client, as any part of the daemon would, and returns its error.
func (r *runningDaemon) hubRequest(t *testing.T, cred hub.Credential) error {
	t.Helper()
	c := r.d.Hub()
	req, err := c.NewRequest(t.Context(), http.MethodGet, "/api/v1/elsewhere", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(t.Context(), cred, req)
	if err == nil {
		resp.Body.Close()
	}
	return err
}

// appendEvents appends n events to the daemon's event log, as the packages
// that produce events do.
func (r *runningDaemon) appendEvents(t *testing.T, n int) {
	t.Helper()
	for range n {
		if _, err := r.d.Log().Append(t.Context(), "test.event", map[string]string{"k": "v"}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
}

// request sends method path to the daemon's API with its client token and
// returns the status and the JSON body.
func (r *runningDaemon) request(t *testing.T, method, path string) (int, map[string]any) {
	t.Helper()
	return r.send(t, method, path, "")
}

// send is request with payload as the request's body.
func (r *runningDaemon) send(t *testing.T, method, path, payload string) (int, map[string]any) {
	t.Helper()
	token, err := os.ReadFile(r.token)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, "http://"+r.addr+path, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var body map[string]any
	json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
}

// eventStream is an open response of GET /api/v1/events, whose event ids
// are read in the background.
type eventStream struct {
	ids chan string
}

// openStream requests the daemon's event stream, with Last-Event-ID set to
// cursor unless it is empty, and fails the test unless it answers 200.
func (r *runningDaemon) openStream(t *testing.T, cursor string) *eventStream {
	t.Helper()
	token, err := os.ReadFile(r.token)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+r.addr+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if cursor != "" {
		req.Header.Set("Last-Event-ID", cursor)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/events answered %d, want 200", resp.StatusCode)
	}
	s := &eventStream{ids: make(chan string, 1024)}
	go func() {
		defer close(s.ids)
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if id, ok := strings.CutPrefix(sc.Text(), "id: "); ok {
				s.ids <- id
			}
		}
	}()
	return s
}

// next returns the ids of the stream's next n events.
func (s *eventStream) next(t *testing.T, n int) []string {
	t.Helper()
	var ids []string
	for range n {
		select {
		case id, ok := <-s.ids:
			if !ok {
				t.Fatalf("the stream ended after ids %v, want %d", ids, n)
			}
			ids = append(ids, id)
		case <-time.After(startTimeout):
			t.Fatalf("no event within %v after ids %v", startTimeout, ids)
		}
	}
	return ids
}

// ended reports whether the stream ends, with no further event, within
// startTimeout.
func (s *eventStream) ended() bool {
	select {
	case _, ok := <-s.ids:
		return !ok
	case <-time.After(startTimeout):
		return false
	}
}

func TestDaemon_FirstStartAnswersTheStatus(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := writeConfig(t, hubLines(h.URL(), worker, approver))

	r := startDaemon(t, f, daemon.Env{})
	code, stdout, stderr := r.status()

	if code != 0 {
		t.Errorf("nightshift status exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	// The daemons of these tests run their sessions unisolated.
	if want := "nightshiftd " + buildinfo.Version + "\nhub: " + h.URL() + " reachable\nsessions: unisolated\n"; stdout != want {
		t.Errorf("nightshift status printed %q, want %q", stdout, want)
	}
	info, err := os.Stat(f.token)
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("token file mode = %o, want 600", mode)
	}
	if _, err := os.Stat(f.store); err != nil {
		t.Errorf("store file: %v", err)
	}
	resp, err := http.Get("http://" + r.addr + "/api/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		ErrorType string `json:"error_type"`
	}
	json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != http.StatusUnauthorized || body.ErrorType != "unauthorized" {
		t.Errorf("a status request without the token answered %d %q, want 401 unauthorized", resp.StatusCode, body.ErrorType)
	}
	if code := r.stop(t); code != 0 {
		t.Errorf("the daemon returned %d after SIGTERM, want 0", code)
	}
}

func TestDaemon_StreamResumesAfterARestart(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := writeConfig(t, hubLines(h.URL(), worker, approver))

	first := startDaemon(t, f, daemon.Env{})
	s := first.openStream(t, "")
	first.appendEvents(t, 3)
	if ids := s.next(t, 3); !slices.Equal(ids, []string{"1", "2", "3"}) {
		t.Errorf("the stream delivered ids %v, want 1 2 3", ids)
	}
	if code := first.stop(t); code != 0 {
		t.Errorf("the first daemon returned %d after SIGTERM, want 0", code)
	}
	if !s.ended() {
		t.Error("the stream did not end when the daemon stopped")
	}

	second := startDaemon(t, f, daemon.Env{})
	second.appendEvents(t, 2)
	resumed := second.openStream(t, "3")
	if ids := resumed.next(t, 2); !slices.Equal(ids, []string{"4", "5"}) {
		t.Errorf("the resumed stream delivered ids %v, want 4 5", ids)
	}
	if code := second.stop(t); code != 0 {
		t.Errorf("the second daemon returned %d after SIGTERM, want 0", code)
	}

	// A start eight days later prunes every event, so the successor of the
	// client's cursor is gone.
	later := time.Now().Add(8 * 24 * time.Hour)
	third := startDaemon(t, f, daemon.Env{Clock: func() time.Time { return later }})
	status, body := third.getEvents(t, "3")
	if status != http.StatusGone || body.ErrorType != "cursor_expired" || body.OldestSeq != 6 {
		t.Errorf("a reconnect after the prune answered %d %q oldest_seq %d, want 410 cursor_expired oldest_seq 6",
			status, body.ErrorType, body.OldestSeq)
	}
}

func TestDaemon_PrunesTheEventLogWhileItRuns(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := writeConfig(t, hubLines(h.URL(), worker, approver))
	start := time.Now()
	var elapsed atomic.Int64
	clock := func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	r := startDaemon(t, f, daemon.Env{Clock: clock, PruneInterval: 20 * time.Millisecond})

	r.appendEvents(t, 2)
	if status, _ := r.getEvents(t, "1"); status != http.StatusOK {
		t.Fatalf("before any event expired, a reconnect after id 1 answered %d, want 200", status)
	}

	// Eight days on, events 1 and 2 are past the retention and event 3,
	// appended now, is not: the running daemon drops the first two only.
	elapsed.Store(int64(8 * 24 * time.Hour))
	r.appendEvents(t, 1)
	deadline := time.Now().Add(startTimeout)
	for {
		status, body := r.getEvents(t, "1")
		if status == http.StatusGone && body.ErrorType == "cursor_expired" && body.OldestSeq == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%v after the events expired, a reconnect after id 1 answers %d %q oldest_seq %d, want 410 cursor_expired oldest_seq 3",
				startTimeout, status, body.ErrorType, body.OldestSeq)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if r.exited() {
		t.Errorf("the daemon returned %d while it pruned", r.code)
	}
}

// eventsRefusal is the error body of a refused GET /api/v1/events.
type eventsRefusal struct {
	ErrorType string `json:"error_type"`
	OldestSeq int64  `json:"oldest_seq"`
}

// getEvents requests the daemon's event stream with Last-Event-ID cursor and
// returns the status and, for a refusal, its error body; a stream that is
// accepted is closed at once.
func (r *runningDaemon) getEvents(t *testing.T, cursor string) (int, eventsRefusal) {
	t.Helper()
	token, err := os.ReadFile(r.token)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+r.addr+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Last-Event-ID", cursor)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", err)
	}
	defer resp.Body.Close()
	var body eventsRefusal
	if resp.StatusCode != http.StatusOK {
		json.NewDecoder(resp.Body).Decode(&body)
	}
	return resp.StatusCode, body
}

func TestDaemon_RidesOutAHubOutage(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := writeConfig(t, hubLines(h.URL(), worker, approver))
	r := startDaemon(t, f, daemon.Env{ProbeInterval: 20 * time.Millisecond})

	h.Stop()
	if err := r.hubRequest(t, hub.Worker); err == nil {
		t.Fatal("a request to the stopped hub succeeded")
	}
	if line := r.hubLine(t); !strings.HasPrefix(line, "hub: unreachable since ") {
		t.Errorf("while the hub is down, nightshift status reports %q, want \"hub: unreachable since <time>\"", line)
	}

	h.Start(t)
	want := "hub: " + h.URL() + " reachable"
	deadline := time.Now().Add(startTimeout)
	for line := r.hubLine(t); line != want; line = r.hubLine(t) {
		if time.Now().After(deadline) {
			t.Fatalf("after the hub came back, nightshift status reports %q, want %q", line, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if r.exited() {
		t.Errorf("the daemon returned %d during the outage", r.code)
	}
}

func TestDaemon_RegistersAWorkspaceAndAdoptsItsPolicy(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	r := startDaemon(t, w.files, daemon.Env{})

	code, stdout, stderr := r.nightshift("workspace", "add", "demo", "--health", "test -f README.md", "--adopt-policy")

	if code != 0 {
		t.Fatalf("workspace add exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	if want := "registered demo\npolicy adopted at revision 1\n"; stdout != want {
		t.Errorf("workspace add printed %q, want %q", stdout, want)
	}
	if want := "no path of demo is marked sensitive; every change lands without you\n"; stderr != want {
		t.Errorf("workspace add wrote %q on stderr, want %q", stderr, want)
	}
	p := w.hub.Policy("demo")
	if p.Revision != 1 || !slices.Equal(p.Default.Checks, policy.Checks) || !p.Default.FreshChecks {
		t.Errorf("the hub's policy is at revision %d with default %+v, want revision 1 requiring the three checks with fresh_checks",
			p.Revision, p.Default)
	}
	code, stdout, stderr = r.status()
	if code != 0 || !strings.HasSuffix(stdout, "\nworkspace demo: green, 0 tokens today\n") {
		t.Errorf("nightshift status = %d %q (stderr %q), want it to end with the line of demo", code, stdout, stderr)
	}

	if code := r.stop(t); code != 0 {
		t.Fatalf("the daemon returned %d after SIGTERM, want 0", code)
	}
	again := startDaemon(t, w.files, daemon.Env{})
	code, stdout, stderr = again.nightshift("workspace", "list")
	if code != 0 || !strings.HasPrefix(stdout, "demo  green") {
		t.Errorf("after a restart, workspace list = %d %q (stderr %q), want a line of demo, green", code, stdout, stderr)
	}
}

func TestDaemon_RefusesARegistrationThenRegistersAndRemovesTheWorkspace(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	r := startDaemon(t, w.files, daemon.Env{})
	list := func() string {
		t.Helper()
		code, stdout, stderr := r.nightshift("workspace", "list")
		if code != 0 {
			t.Fatalf("workspace list exit code = %d, want 0 (stderr %q)", code, stderr)
		}
		return stdout
	}

	code, stdout, stderr := r.nightshift("workspace", "add", "demo", "--health", "echo broken; exit 3", "--adopt-policy")

	if code != 1 || stdout != "" || stderr != "health command exited 3\nbroken\n" {
		t.Errorf("the failing workspace add = %d, stdout %q, stderr %q; want 1, nothing, \"health command exited 3\\nbroken\\n\"",
			code, stdout, stderr)
	}
	if got := list(); got != "no workspaces\n" {
		t.Errorf("after the refusal, workspace list printed %q, want \"no workspaces\\n\"", got)
	}
	if rev := w.hub.Policy("demo").Revision; rev != 0 {
		t.Errorf("after the refusal, the hub's policy is at revision %d, want 0", rev)
	}

	if code, _, stderr := r.nightshift("workspace", "add", "demo", "--health", "true", "--adopt-policy"); code != 0 {
		t.Fatalf("the second workspace add exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	if code, stdout, stderr := r.nightshift("workspace", "set", "demo", "--daily-tokens", "1000"); code != 0 || stdout != "updated demo\n" {
		t.Fatalf("workspace set = %d %q (stderr %q), want 0 \"updated demo\\n\"", code, stdout, stderr)
	}
	if got, want := list(), "demo  green  0/1000 tokens  health: true (30m0s)  0 open\n"; got != want {
		t.Errorf("after the set, workspace list printed %q, want %q", got, want)
	}
	adopted := w.hub.Policy("demo")
	requests := w.hub.APIRequests()

	if code, stdout, stderr := r.nightshift("workspace", "remove", "demo"); code != 0 || stdout != "removed demo\n" {
		t.Fatalf("workspace remove = %d %q (stderr %q), want 0 \"removed demo\\n\"", code, stdout, stderr)
	}

	if got := list(); got != "no workspaces\n" {
		t.Errorf("after the removal, workspace list printed %q, want \"no workspaces\\n\"", got)
	}
	if _, err := os.Stat(w.cloneDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the clone of demo is left (stat error %v), want it removed", err)
	}
	if n := w.hub.APIRequests() - requests; n != 0 {
		t.Errorf("the removal sent %d requests to the hub, want none", n)
	}
	if p := w.hub.Policy("demo"); p.Revision == 0 || !reflect.DeepEqual(p, adopted) {
		t.Errorf("after the removal the hub's policy is %+v, want the adopted one %+v kept", p, adopted)
	}
}

func TestDaemon_ProtectsAPathShowsItAndUnprotectsIt(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	r := startDaemon(t, w.files, daemon.Env{})
	if code, _, stderr := r.nightshift("workspace", "add", "demo", "--health", "true", "--adopt-policy"); code != 0 {
		t.Fatalf("workspace add exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	if rev := w.hub.Policy("demo").Revision; rev != 1 {
		t.Fatalf("after the registration the hub's policy is at revision %d, want 1", rev)
	}
	show := func() string {
		t.Helper()
		code, stdout, stderr := r.nightshift("workspace", "show", "demo")
		if code != 0 {
			t.Fatalf("workspace show exit code = %d, want 0 (stderr %q)", code, stderr)
		}
		return stdout
	}

	code, stdout, stderr := r.nightshift("workspace", "protect", "demo", "deploy/**")

	if want := "rule nightshift-1 (approval): deploy/**\npolicy revision 2\n"; code != 0 || stdout != want {
		t.Fatalf("workspace protect = %d %q (stderr %q), want 0 %q", code, stdout, stderr, want)
	}
	p := w.hub.Policy("demo")
	if p.Revision != 2 || len(p.Rules) == 0 || p.Rules[0].Name != "nightshift-1" ||
		p.Rules[0].Require.Approvals != 1 || !slices.Equal(p.Rules[0].Require.Approvers, []string{"owner"}) ||
		!slices.Equal(p.Rules[0].Require.Checks, policy.Checks) {
		t.Errorf("after protect the hub's policy is %+v, want revision 2 with nightshift-1 first, requiring the owner's approval and the three checks", p)
	}
	if got := show(); !strings.Contains(got, "\n  nightshift-1 approval: deploy/**\n") {
		t.Errorf("workspace show printed %q, want the line of nightshift-1", got)
	}

	code, stdout, stderr = r.nightshift("workspace", "unprotect", "demo", "nightshift-1")

	if want := "removed rule nightshift-1\npolicy revision 3\n"; code != 0 || stdout != want {
		t.Fatalf("workspace unprotect = %d %q (stderr %q), want 0 %q", code, stdout, stderr, want)
	}
	if p := w.hub.Policy("demo"); p.Revision != 3 || len(p.Rules) != 0 {
		t.Errorf("after unprotect the hub's policy is %+v, want revision 3 with no rule", p)
	}
	if got := show(); !strings.HasSuffix(got, "\nsensitive paths: none\n") {
		t.Errorf("workspace show printed %q, want it to end with \"sensitive paths: none\"", got)
	}
	code, stdout, stderr = r.nightshift("workspace", "unprotect", "demo", "nightshift-1")
	if code != 1 || stdout != "" || stderr != "not a rule nightshift wrote\n" {
		t.Errorf("a second unprotect = %d, stdout %q, stderr %q; want 1, nothing, \"not a rule nightshift wrote\\n\"", code, stdout, stderr)
	}
}

func TestDaemon_KeepsAnUnreadThreadAcrossARestart(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := writeConfig(t, hubLines(h.URL(), worker, approver))
	first := startDaemon(t, f, daemon.Env{})
	brief, err := first.d.Inbox().BriefThread(t.Context())
	if err != nil {
		t.Fatalf("BriefThread: %v", err)
	}
	if _, err := first.d.Inbox().Append(t.Context(), brief.ID, inbox.Entry{Kind: "brief", Text: "nothing landed", Unread: true}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if code := first.stop(t); code != 0 {
		t.Fatalf("the first daemon returned %d after SIGTERM, want 0", code)
	}

	second := startDaemon(t, f, daemon.Env{})
	path := "/api/v1/threads/" + strconv.FormatInt(brief.ID, 10)
	status, body := second.request(t, http.MethodGet, path)

	entries, _ := body["entries"].([]any)
	if status != http.StatusOK || body["unread"] != true || len(entries) != 1 || entries[0].(map[string]any)["text"] != "nothing landed" {
		t.Errorf("after a restart GET %s answered %d %v, want the brief thread unread with its entry", path, status, body)
	}
	if status, body := second.request(t, http.MethodGet, "/api/v1/threads?view=unread"); status != http.StatusOK || len(body["items"].([]any)) != 0 {
		t.Errorf("after the thread was opened, view=unread answered %d %v, want no thread", status, body)
	}
}

func TestDaemon_CreatesAnItemAndKeepsItAcrossARestart(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	first := startDaemon(t, w.files, daemon.Env{NoPlanSteps: true, NoImplSteps: true})
	if code, _, stderr := first.nightshift("workspace", "add", "demo", "--health", "true", "--adopt-policy"); code != 0 {
		t.Fatalf("workspace add exit code = %d, want 0 (stderr %q)", code, stderr)
	}

	status, created := first.send(t, http.MethodPost, "/api/v1/items", `{"workspace": "demo", "text": "Add a greeting"}`)

	if status != http.StatusCreated || created["number"] != 1.0 || created["state"] != "new" {
		t.Fatalf("POST /api/v1/items answered %d %v, want item 1 in new", status, created)
	}
	if _, err := first.d.Items().Transition(t.Context(), 1, "ready", "planned by hand"); err != nil {
		t.Fatalf("Transition: %v", err)
	}
	if code := first.stop(t); code != 0 {
		t.Fatalf("the first daemon returned %d after SIGTERM, want 0", code)
	}

	second := startDaemon(t, w.files, daemon.Env{})
	status, got := second.request(t, http.MethodGet, "/api/v1/items/1")
	if status != http.StatusOK || got["state"] != "ready" || got["title"] != "Add a greeting" || got["thread"] != created["thread"] {
		t.Errorf("after a restart GET /api/v1/items/1 answered %d %v, want the item in ready with its thread", status, got)
	}
}

func TestDaemon_RunsTheNotifyCommandAndEndsItAtShutdown(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	dir := t.TempDir()
	doc, pids := filepath.Join(dir, "doc.json"), filepath.Join(dir, "pids")
	// The command reads its event, then leaves a process of its own running
	// and waits for it, so that only the shutdown can end it.
	command := "cat > '" + doc + "'; sleep 60 & echo $! > '" + pids + "'; wait"
	f := writeConfig(t, hubLines(h.URL(), worker, approver)+"[notify]\ncommand = "+strconv.Quote(command)+"\n")
	r := startDaemon(t, f, daemon.Env{})
	in := r.d.Inbox()
	if err := in.RegisterKind(inbox.Kind{Name: "test", Options: []inbox.Option{{Key: "yes", Does: "goes on"}}}); err != nil {
		t.Fatal(err)
	}
	brief, err := in.BriefThread(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	d, err := in.Open(t.Context(), inbox.OpenRequest{Kind: "test", Thread: brief.ID, Question: "Go on?", Recommended: "yes"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var pid int
	waitFor(t, "the notify command leaves its process running", func() bool {
		data, err := os.ReadFile(pids)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil
	})
	var got map[string]any
	if data, err := os.ReadFile(doc); err != nil || json.Unmarshal(data, &got) != nil {
		t.Fatalf("the command read %q (%v), want the event's document", data, err)
	}
	if got["event"] != "decision_opened" || got["decision"].(map[string]any)["id"] != float64(d.ID) {
		t.Errorf("the command was told %v, want decision_opened of decision %d", got, d.ID)
	}
	begin := time.Now()
	if code := r.stop(t); code != 0 {
		t.Fatalf("the daemon exited %d; stderr %q", code, r.stderr.String())
	}
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("the stop took %v with a notify command running", took)
	}
	waitFor(t, "the notify command's process ends", func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
}

// registerWorkspace registers the workspace slug of the daemon's fake hub
// through the client, with a health command that passes.
func registerWorkspace(t *testing.T, r *runningDaemon, slug string) {
	t.Helper()
	if code, _, stderr := r.nightshift("workspace", "add", slug, "--health", "true", "--adopt-policy"); code != 0 {
		t.Fatalf("workspace add exit code = %d, want 0 (stderr %q)", code, stderr)
	}
}

// notifyScript is a [notify] table whose command appends the document of
// each event to the file docs, in a directory of the test's own.
func notifyScript(t *testing.T) (table, docs string) {
	t.Helper()
	docs = filepath.Join(t.TempDir(), "notified")
	return "[notify]\ncommand = " + strconv.Quote("cat >> '"+docs+"'") + "\n", docs
}

// notified is the documents the command of notifyScript appended to docs,
// in order; a document it is still writing is left out.
func notified(t *testing.T, docs string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(docs)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var doc map[string]any
		if dec.Decode(&doc) != nil {
			return out
		}
		out = append(out, doc)
	}
}

// wireTestKind declares at each start, as a later package declares its
// kinds, the decision kind test with the options approve and abandon, and
// a handler for approve that moves the decision's item to ready.
func wireTestKind(t *testing.T) func(*daemon.Daemon) {
	return func(d *daemon.Daemon) {
		in := d.Inbox()
		err := in.RegisterKind(inbox.Kind{Name: "test", Options: []inbox.Option{
			{Key: "approve", Does: "moves the item to ready"},
			{Key: "abandon", Does: "abandons the item"},
		}})
		if err != nil {
			t.Errorf("RegisterKind: %v", err)
		}
		in.OnAnswer("test", "approve", func(ctx context.Context, dec inbox.Decision) error {
			_, err := d.Items().Transition(ctx, dec.Item, "ready", "approved")
			return err
		})
	}
}

// watchRun is `nightshift watch` running against a daemon.
type watchRun struct {
	stdout, stderr *syncBuffer
	interrupt      chan struct{}
	done           chan int
}

// watch runs `nightshift watch` against the daemon in the background and
// returns once its stream is open.
func (r *runningDaemon) watch(t *testing.T) *watchRun {
	t.Helper()
	before := r.d.Log().Subscribers()
	w := &watchRun{stdout: &syncBuffer{}, stderr: &syncBuffer{}, interrupt: make(chan struct{}), done: make(chan int, 1)}
	go func() {
		w.done <- cli.Run([]string{"watch", "--addr", r.addr, "--token-file", r.token}, cli.Env{
			Home:      r.dir,
			Getenv:    func(string) string { return "" },
			Stdout:    w.stdout,
			Stderr:    w.stderr,
			Interrupt: w.interrupt,
		})
	}()
	waitFor(t, "nightshift watch opens its stream", func() bool { return r.d.Log().Subscribers() > before })
	return w
}

// stop interrupts the watch and gives its exit code.
func (w *watchRun) stop(t *testing.T) int {
	t.Helper()
	close(w.interrupt)
	select {
	case code := <-w.done:
		return code
	case <-time.After(startTimeout):
		t.Fatalf("nightshift watch did not return within %v of the interrupt", startTimeout)
		return 0
	}
}

// threadOf is the thread path and id that `item new` and `item import`
// print after the line "item <number>".
func threadOf(t *testing.T, stdout, number string) (path, id string) {
	t.Helper()
	path, ok := strings.CutPrefix(stdout, "item "+number+"\nthread ")
	if !ok || !strings.HasSuffix(path, "\n") {
		t.Fatalf("the command printed %q, want \"item %s\" and \"thread <path>\"", stdout, number)
	}
	path = strings.TrimSuffix(path, "\n")
	return path, strings.TrimPrefix(path, "/api/v1/threads/")
}

func TestDaemon_AnswersADecisionAboutATextItemAcrossARestart(t *testing.T) {
	t.Parallel()
	table, docs := notifyScript(t)
	w := withWorkspaceConfig(t, "demo", table)
	env := daemon.Env{Wire: wireTestKind(t), NoPlanSteps: true, NoImplSteps: true}
	first := startDaemon(t, w.files, env)
	registerWorkspace(t, first, "demo")

	code, stdout, stderr := first.nightshift("item", "new", "demo", "--text", "Add a greeting endpoint")

	if code != 0 {
		t.Fatalf("item new exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	_, threadID := threadOf(t, stdout, "1")
	thread, err := strconv.ParseInt(threadID, 10, 64)
	if err != nil {
		t.Fatalf("the thread's path ends in %q, not an id", threadID)
	}
	dec, err := first.d.Inbox().Open(t.Context(), inbox.OpenRequest{Kind: "test", Thread: thread, Question: "Approve?", Recommended: "approve"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var sent []map[string]any
	waitFor(t, "the notify command is told of the decision", func() bool {
		sent = notified(t, docs)
		return len(sent) > 0
	})
	ref, _ := sent[0]["decision"].(map[string]any)
	if len(sent) != 1 || sent[0]["event"] != "decision_opened" || sent[0]["item"] != 1.0 ||
		!reflect.DeepEqual(ref["options"], []any{"approve", "abandon"}) {
		t.Errorf("the notify command was told %v, want one decision_opened of item 1 with the options approve and abandon", sent)
	}
	if code := first.stop(t); code != 0 {
		t.Fatalf("the first daemon returned %d after SIGTERM, want 0", code)
	}

	second := startDaemon(t, w.files, env)
	id := strconv.FormatInt(dec.ID, 10)
	code, stdout, stderr = second.nightshift("inbox", "--action")
	if want := "Action\n" + id + " test demo item 1 Approve?\n"; code != 0 || stdout != want {
		t.Errorf("after the restart inbox --action = %d %q (stderr %q), want 0 %q", code, stdout, stderr, want)
	}
	watch := second.watch(t)

	code, stdout, stderr = second.nightshift("decide", id, "--option", "approve")

	if want := "decision " + id + " answered: approve\n"; code != 0 || stdout != want {
		t.Fatalf("decide = %d %q (stderr %q), want 0 %q", code, stdout, stderr, want)
	}
	answered := time.Now()
	waitFor(t, "item 1 is ready", func() bool {
		_, stdout, _ := second.nightshift("item", "show", "1")
		return strings.Contains(stdout, "\nstate: ready since ") && strings.Contains(stdout, "\nwaiting on: nothing\n")
	})
	if took := time.Since(answered); took > 5*time.Second {
		t.Errorf("the answer took %v to take effect, want 5 s at most", took)
	}
	code, stdout, stderr = second.nightshift("thread", "show", threadID)
	if code != 0 {
		t.Fatalf("thread show exit code = %d (stderr %q)", code, stderr)
	}
	var kinds []string
	for _, line := range strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")[1:] {
		if fields := strings.Fields(strings.TrimPrefix(line, "* ")); len(fields) > 1 {
			kinds = append(kinds, fields[1])
		}
	}
	if want := []string{"created", "decision_opened", "decision_answered", "state"}; !slices.Equal(kinds, want) {
		t.Errorf("thread show printed the entries %q (%q), want %q", kinds, stdout, want)
	}
	waitFor(t, "nightshift watch prints the answer and the item's move", func() bool {
		out := watch.stdout.String()
		return strings.Contains(out, " decision.answered ") && strings.Contains(out, " item.updated ")
	})
	if code := watch.stop(t); code != 0 {
		t.Errorf("nightshift watch exited %d after the interrupt, want 0 (stderr %q)", code, watch.stderr)
	}
}

func TestDaemon_ImportsAnIssueAbandonsItAndRemovesItsWorkspace(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	w.hub.AddIssue("demo", hubtest.Issue{Number: 7, Title: "Crash on start", Labels: []string{"bug", "ui"}, CommentCount: 150})
	var abandoned atomic.Int32
	r := startDaemon(t, w.files, daemon.Env{NoPlanSteps: true, NoImplSteps: true, Wire: func(d *daemon.Daemon) {
		d.Items().OnAbandon("test", func(context.Context, item.Item) error {
			abandoned.Add(1)
			return nil
		})
	}})
	registerWorkspace(t, r, "demo")

	code, stdout, stderr := r.nightshift("item", "import", "demo", "--issue", "7")

	if code != 0 {
		t.Fatalf("item import exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	_, threadID := threadOf(t, stdout, "1")
	code, stdout, stderr = r.nightshift("item", "show", "1")
	if code != 0 || !strings.HasPrefix(stdout, "item 1 (defect) Crash on start\n") || !strings.Contains(stdout, "\nsource: issue #7 ") {
		t.Errorf("item show = %d %q (stderr %q), want item 1 (defect) with the source issue #7", code, stdout, stderr)
	}
	if status, got := r.request(t, http.MethodGet, "/api/v1/items/1"); status != http.StatusOK {
		t.Errorf("GET /api/v1/items/1 answered %d %v", status, got)
	} else if comments, _ := got["source"].(map[string]any)["comments"].([]any); len(comments) != 150 {
		t.Errorf("the item's source holds %d comments, want 150", len(comments))
	}
	if _, stdout, _ := r.nightshift("workspace", "list"); !strings.Contains(stdout, "demo  green") || !strings.HasSuffix(stdout, "  1 open (1 new)\n") {
		t.Errorf("workspace list printed %q, want demo with 1 open (1 new)", stdout)
	}
	code, stdout, stderr = r.nightshift("item", "import", "demo", "--issue", "7")
	if code != 1 || stdout != "" || stderr != "issue #7 is already item 1\n" {
		t.Errorf("the second import = %d, stdout %q, stderr %q; want 1, nothing, \"issue #7 is already item 1\\n\"", code, stdout, stderr)
	}
	code, _, stderr = r.nightshift("workspace", "remove", "demo")
	if code != 1 || stderr != "workspace demo has open work items: 1 (new)\n" {
		t.Errorf("the first workspace remove = %d, stderr %q; want 1 naming item 1", code, stderr)
	}

	code, stdout, stderr = r.nightshift("item", "abandon", "1")

	if code != 0 || stdout != "item 1 abandoned\n" {
		t.Fatalf("item abandon = %d %q (stderr %q), want 0 \"item 1 abandoned\\n\"", code, stdout, stderr)
	}
	if n := abandoned.Load(); n != 1 {
		t.Errorf("the abandon hook was called %d times, want once", n)
	}
	if _, stdout, _ := r.nightshift("inbox", "--unread"); !strings.Contains(stdout, "\n"+threadID+" demo item 1 Crash on start ") {
		t.Errorf("inbox --unread printed %q, want the line of thread %s", stdout, threadID)
	}
	if code, stdout, stderr := r.nightshift("workspace", "remove", "demo"); code != 0 || stdout != "removed demo\n" {
		t.Fatalf("the second workspace remove = %d %q (stderr %q), want 0 \"removed demo\\n\"", code, stdout, stderr)
	}
	if code, _, _ := r.nightshift("item", "show", "1"); code != 1 {
		t.Errorf("after the removal item show 1 exit code = %d, want 1", code)
	}
	status, threads := r.request(t, http.MethodGet, "/api/v1/threads")
	if status != http.StatusOK {
		t.Fatalf("after the removal GET /api/v1/threads answered %d %v, want 200", status, threads)
	}
	list, _ := threads["items"].([]any)
	for _, th := range list {
		if th.(map[string]any)["workspace"] == "demo" {
			t.Errorf("after the removal GET /api/v1/threads answered %d with a thread of demo: %v", status, th)
		}
	}
}

func TestDaemon_NotesEachHubOutageOnceItHasLastedTheThreshold(t *testing.T) {
	t.Parallel()
	const threshold = 200 * time.Millisecond
	table, docs := notifyScript(t)
	w := withWorkspaceConfig(t, "demo", table)
	r := startDaemon(t, w.files, daemon.Env{
		ProbeInterval: 20 * time.Millisecond, HubWatchInterval: 20 * time.Millisecond, OutageThreshold: threshold,
	})
	registerWorkspace(t, r, "demo")
	outages := func(id string) int {
		t.Helper()
		code, stdout, stderr := r.nightshift("thread", "show", id)
		if code != 0 {
			t.Fatalf("thread show exit code = %d (stderr %q)", code, stderr)
		}
		return strings.Count(stdout, " hub_outage hub unreachable since ")
	}
	unreachable := func() int {
		n := 0
		for _, doc := range notified(t, docs) {
			if doc["event"] == "hub_unreachable" {
				n++
			}
		}
		return n
	}

	w.hub.Stop()
	if err := r.hubRequest(t, hub.Worker); err == nil {
		t.Fatal("a request to the stopped hub succeeded")
	}

	var id string
	waitFor(t, "inbox --unread lists the thread of demo", func() bool {
		_, stdout, _ := r.nightshift("inbox", "--unread")
		for _, line := range strings.Split(stdout, "\n") {
			if strings.Contains(line, " demo workspace demo ") {
				id = strings.Fields(line)[0]
				return true
			}
		}
		return false
	})
	if n := outages(id); n != 1 {
		t.Errorf("thread show printed %d hub_outage entries, want 1", n)
	}
	time.Sleep(3 * threshold)
	if n := outages(id); n != 1 {
		t.Errorf("three thresholds later thread show printed %d hub_outage entries, want 1", n)
	}
	if n := unreachable(); n != 1 {
		t.Errorf("three thresholds later the notify command was told of %d outages, want 1", n)
	}

	w.hub.Start(t)
	want := "hub: " + w.hub.URL() + " reachable"
	waitFor(t, "the hub is reachable again", func() bool { return r.hubLine(t) == want })
	w.hub.Stop()
	if err := r.hubRequest(t, hub.Worker); err == nil {
		t.Fatal("a request to the hub stopped again succeeded")
	}

	waitFor(t, "a second outage entry and notification", func() bool { return outages(id) == 2 && unreachable() == 2 })
	if r.exited() {
		t.Errorf("the daemon returned %d during the outages", r.code)
	}
}

func TestDaemon_CallsTheStepOfAnItemsState(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	called := make(chan int64, 10)
	r := startDaemon(t, w.files, daemon.Env{Wire: func(d *daemon.Daemon) {
		d.Scheduler().RegisterStep(item.StateNew, func(_ context.Context, it item.Item) error {
			select {
			case called <- it.Number:
			default:
			}
			return nil
		})
	}})
	registerWorkspace(t, r, "demo")

	if code, _, stderr := r.nightshift("item", "new", "demo", "--text", "Add a greeting endpoint"); code != 0 {
		t.Fatalf("item new exit code = %d, want 0 (stderr %q)", code, stderr)
	}

	select {
	case n := <-called:
		if n != 1 {
			t.Errorf("the step was called for item %d, want 1", n)
		}
	case <-time.After(startTimeout):
		t.Fatalf("the step of the state new was not called for the new item within %v", startTimeout)
	}
}

func TestDaemon_StartsThePlanningOfANewItem(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	// The step of planning is the test's, so that the item stays there.
	r := startDaemon(t, w.files, daemon.Env{PassInterval: passInterval, Wire: func(d *daemon.Daemon) {
		d.Scheduler().RegisterStep(item.StatePlanning, func(context.Context, item.Item) error { return nil })
	}})
	registerWorkspace(t, r, "demo")

	if code, _, stderr := r.nightshift("item", "new", "demo", "--text", "Add a greeting endpoint"); code != 0 {
		t.Fatalf("item new exit code = %d, want 0 (stderr %q)", code, stderr)
	}

	eventually(t, r, "item 1 in planning", func() bool {
		it, err := r.d.Items().Get(t.Context(), 1)
		return err == nil && it.State == item.StatePlanning
	})
	code, stdout, stderr := r.nightshift("item", "plan", "1")
	if code != 1 || stdout != "" || stderr != "item 1 is planning, not new\n" {
		t.Errorf("item plan of the item in planning = %d, stdout %q, stderr %q; want 1 and \"item 1 is planning, not new\\n\"", code, stdout, stderr)
	}
}

func TestDaemon_ReportsTheTokensAWorkspaceUsedToday(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	r := startDaemon(t, w.files, daemon.Env{})
	registerWorkspace(t, r, "demo")

	r.d.Scheduler().ObserveUsage(session.UsageChange{Item: 1, Workspace: "demo", Role: session.RoleImplementer, Tokens: 1234, Delta: 1234})

	if code, stdout, stderr := r.status(); code != 0 || !strings.HasSuffix(stdout, "\nworkspace demo: green, 1234 tokens today\n") {
		t.Errorf("nightshift status = %d %q (stderr %q), want demo's line with 1234 tokens today", code, stdout, stderr)
	}
}

// sessionWait bounds how long a flow of sessions waits for what its
// sessions do: each one starts the helper and a fake claude as processes.
const sessionWait = 30 * time.Second

// eventually fails the test unless cond becomes true within sessionWait.
func eventually(t *testing.T, r *runningDaemon, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(sessionWait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s; stderr %q", sessionWait, what, r.stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// sessionFlow is a fake hub holding the workspace demo and its forks
// demo--i<N>, a fake claude and a scripted reviewer's provider, and the
// files of a daemon whose sessions run them unisolated.
type sessionFlow struct {
	hubWorkspace
	claude *sessiontest.Claude
	faux   *sessiontest.Faux
	forks  map[int64]*hubtest.Repository
	// approver is the approver token of the daemon's configuration.
	approver string
}

// newSessionFlow makes a flow with forks forks, and sessions lines added to
// the configuration's [sessions] table.
func newSessionFlow(t *testing.T, forks int, sessions string) sessionFlow {
	t.Helper()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	repo := h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	f := sessionFlow{
		hubWorkspace: hubWorkspace{files: writeConfigTables(t, hubLines(h.URL(), worker, approver), sessionTables+sessions),
			hub: h, repo: repo, slug: "demo"},
		claude:   sessiontest.NewClaude(t),
		faux:     sessiontest.NewFaux(t),
		forks:    map[int64]*hubtest.Repository{},
		approver: approver,
	}
	for n := int64(1); n <= int64(forks); n++ {
		f.forks[n] = h.AddWorkspace(t, hubtest.Workspace{Slug: forkOf(n), Kind: "fork"})
	}
	return f
}

// forkOf is the fork of item n.
func forkOf(n int64) string { return fmt.Sprintf("demo--i%d", n) }

// passInterval is how often the scheduler of a flow's daemon runs a pass
// when nothing woke one: short, so that a test that waits for passes waits
// for a few of them.
const passInterval = 50 * time.Millisecond

// start starts a daemon on the flow's files whose helper finds the fake
// claude and the scripted provider, with wire registering the steps the
// later packages would. It plans, implements and lands no item: the test
// walks its items through their states.
func (f sessionFlow) start(t *testing.T, wire func(*daemon.Daemon)) *runningDaemon {
	t.Helper()
	return f.startWith(t, daemon.Env{Wire: wire, NoPlanSteps: true, NoImplSteps: true, NoLandSteps: true})
}

// startWith is start with the rest of env as the test sets it.
func (f sessionFlow) startWith(t *testing.T, env daemon.Env) *runningDaemon {
	t.Helper()
	env.HelperEnv = append(sessiontest.Env(sessiontest.PathWith(f.claude.Bin())), f.faux.Env())
	env.SessionGrace = 200 * time.Millisecond
	env.PassInterval = passInterval
	return startDaemon(t, f.files, env)
}

// newItems registers demo with the extra arguments of workspace add and
// creates n items in it, moving each through walk.
func newItems(t *testing.T, r *runningDaemon, n int, addArgs []string, walk ...string) {
	t.Helper()
	args := append([]string{"workspace", "add", "demo", "--health", "true", "--adopt-policy"}, addArgs...)
	if code, _, stderr := r.nightshift(args...); code != 0 {
		t.Fatalf("workspace add exit code = %d (stderr %q)", code, stderr)
	}
	for i := 1; i <= n; i++ {
		if code, _, stderr := r.nightshift("item", "new", "demo", "--text", fmt.Sprintf("Item %d", i)); code != 0 {
			t.Fatalf("item new exit code = %d (stderr %q)", code, stderr)
		}
		for _, state := range walk {
			if _, err := r.d.Items().Transition(t.Context(), int64(i), state, ""); err != nil {
				t.Fatalf("Transition of item %d to %s: %v", i, state, err)
			}
		}
	}
}

// implementer is the request of an implementer session for item n.
func implementer(n int64) sched.Request {
	return sched.Request{Spec: session.Spec{Item: n, Role: session.RoleImplementer, Step: "implement",
		Fork: forkOf(n), Branch: fmt.Sprintf("item-%d", n), Prompt: "af-impl --result {result}"}}
}

// implementStep is a step for implementing that asks for an implementer
// session and, once it completed, hands its result to done and moves the
// item to reviewing.
func implementStep(d *daemon.Daemon, done chan<- session.RunResult) sched.StepFunc {
	return func(ctx context.Context, it item.Item) error {
		res, err := d.Scheduler().RunSession(ctx, implementer(it.Number))
		if err != nil || res.Outcome != session.Completed {
			return err
		}
		done <- res
		_, err = d.Items().Transition(ctx, it.Number, item.StateReviewing, "")
		return err
	}
}

// claudeLines is what a fake claude that completes writes: a message with
// its usage, then the result event.
const claudeLines = `{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":100,"output_tokens":50,"cache_creation_input_tokens":20,"cache_read_input_tokens":900}}}
{"type":"result","is_error":false,"result":"done"}
`

// completes is the fake claude's script that writes claudeLines and a
// result file naming the clone's head.
const completes = `echo '{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":100,"output_tokens":50,"cache_creation_input_tokens":20,"cache_read_input_tokens":900}}}'
printf '{"commit":"%s"}' "$(git rev-parse HEAD)" > "$(arg result)"
echo '{"type":"result","is_error":false,"result":"done"}'`

// hubStatuses is the status of every session the hub holds, sorted.
func hubStatuses(h *hubtest.Hub) []string {
	var out []string
	for _, s := range h.Sessions() {
		out = append(out, s.Status)
	}
	slices.Sort(out)
	return out
}

// openDecisions is the decisions of the daemon that are open.
func openDecisions(t *testing.T, r *runningDaemon) []inbox.Decision {
	t.Helper()
	page, err := r.d.Inbox().Decisions(t.Context(), inbox.DecisionQuery{})
	if err != nil {
		t.Fatal(err)
	}
	return page.Decisions
}

func TestDaemon_RunsAnImplementerAndAReviewToTheirRecord(t *testing.T) {
	t.Parallel()
	f := newSessionFlow(t, 1, "")
	f.claude.Script(t, `echo x > x.txt && git add x.txt && git commit -q -m work
git push -q origin HEAD:refs/heads/item-1 2> "$rec/push.err"
`+completes)
	f.faux.Script(t,
		sessiontest.Turn{ToolCall: &sessiontest.ToolCall{ID: "1", Name: "read_file", Args: `{"path":"x.txt"}`}},
		sessiontest.Turn{Text: `{"verdict":"agree","findings":[]}`})
	implemented := make(chan session.RunResult, 1)
	reviewed := make(chan session.RunResult, 1)
	r := f.start(t, func(d *daemon.Daemon) {
		d.Scheduler().RegisterStep(item.StateImplementing, implementStep(d, implemented))
		d.Scheduler().RegisterStep(item.StateReviewing, func(ctx context.Context, it item.Item) error {
			var result struct{ Commit string }
			impl := <-implemented
			if err := json.Unmarshal(impl.ResultFile, &result); err != nil {
				return err
			}
			implemented <- impl
			res, err := d.Scheduler().RunSession(ctx, sched.Request{Spec: session.Spec{Item: it.Number,
				Role: session.RoleReviewer, Step: "review", Fork: forkOf(it.Number), Commit: result.Commit,
				Prompt: "review the change"}})
			if err != nil || res.Outcome != session.Completed {
				return err
			}
			reviewed <- res
			_, err = d.Items().Transition(ctx, it.Number, item.StateLanding, "")
			return err
		})
	})
	newItems(t, r, 1, nil, item.StateReady, item.StateImplementing)

	var review session.RunResult
	select {
	case review = <-reviewed:
	case <-time.After(sessionWait):
		t.Fatalf("the review step received no completed review within %v; stderr %q", sessionWait, r.stderr.String())
	}
	impl := <-implemented
	if review.Verdict == nil || review.Verdict.Verdict != "agree" {
		t.Errorf("the review's verdict = %+v, want agree", review.Verdict)
	}

	eventually(t, r, "two completed sessions on the hub", func() bool {
		return slices.Equal(hubStatuses(f.hub), []string{"completed", "completed"})
	})
	archetypes := map[string]bool{}
	for _, s := range f.hub.Sessions() {
		archetypes[s.Archetype] = true
		if n := len(f.hub.Usage(s.ID)); n != 1 {
			t.Errorf("session %s (%s) has %d usage records, want 1", s.ID, s.Archetype, n)
		}
		var meta struct{ Item int64 }
		if err := json.Unmarshal(s.Metadata, &meta); err != nil || meta.Item != 1 {
			t.Errorf("session %s metadata = %s, want item 1", s.ID, s.Metadata)
		}
	}
	if !archetypes[session.RoleImplementer] || !archetypes[session.RoleReviewer] {
		t.Errorf("the hub's sessions have archetypes %v, want implementer and reviewer", archetypes)
	}

	var push *hubtest.Push
	for _, p := range f.hub.Pushes() {
		if p.Repository == f.forks[1].Path() {
			push = &p
		}
	}
	if push == nil {
		t.Fatalf("no push reached the fork; pushes %+v", f.hub.Pushes())
	}
	if !slices.Contains(push.Options, "parley.session="+impl.ID) {
		t.Errorf("the push's options = %v, want parley.session=%s", push.Options, impl.ID)
	}
	var implResult struct{ Commit string }
	if err := json.Unmarshal(impl.ResultFile, &implResult); err != nil {
		t.Fatal(err)
	}
	if got := f.forks[1].BranchHead(t, "item-1"); got == "" || got != implResult.Commit {
		t.Errorf("the branch item-1 of the fork is at %q, want the commit %q the implementer pushed", got, implResult.Commit)
	}
	revoked := false
	for _, tok := range f.hub.MintedTokens() {
		if tok.PAT() == push.Credential {
			revoked = tok.Revoked
		}
	}
	if !revoked {
		t.Error("the token the push was sent with is not a revoked session token")
	}

	code, stdout, stderr := r.nightshift("session", "log", impl.ID)
	if code != 0 || stdout != claudeLines {
		t.Errorf("session log = %d, %q (stderr %q); want 0 and the lines the fake claude wrote %q", code, stdout, stderr, claudeLines)
	}
	it, err := r.d.Items().Get(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := r.d.Inbox().Entries(t.Context(), it.Thread)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, e := range entries {
		kinds[e.Kind]++
	}
	if kinds["session_started"] != 2 || kinds["session_ended"] != 2 {
		t.Errorf("the item's thread has %d session_started and %d session_ended entries, want 2 and 2", kinds["session_started"], kinds["session_ended"])
	}
	if _, stdout, _ := r.status(); !strings.Contains(stdout, "sessions: unisolated\n") {
		t.Errorf("nightshift status printed %q, want the line sessions: unisolated", stdout)
	}
}

func TestDaemon_AsksAfterTwoFailuresAndARetryCompletes(t *testing.T) {
	t.Parallel()
	f := newSessionFlow(t, 1, "")
	marker := filepath.Join(t.TempDir(), "marker")
	f.claude.Script(t, `if [ ! -e '`+marker+`' ]; then echo boom >&2; exit 1; fi
`+completes)
	implemented := make(chan session.RunResult, 1)
	r := f.start(t, func(d *daemon.Daemon) {
		d.Scheduler().RegisterStep(item.StateImplementing, implementStep(d, implemented))
	})
	newItems(t, r, 1, nil, item.StateReady, item.StateImplementing)

	var action string
	eventually(t, r, "a session_failed decision in inbox --action", func() bool {
		_, action, _ = r.nightshift("inbox", "--action")
		return strings.Contains(action, "session_failed")
	})
	open := openDecisions(t, r)
	if len(open) != 1 || open[0].Kind != "session_failed" {
		t.Fatalf("open decisions = %+v, want one session_failed", open)
	}
	id := strconv.FormatInt(open[0].ID, 10)
	var keys []string
	for _, o := range open[0].Options {
		keys = append(keys, o.Key)
	}
	if !slices.Equal(keys, []string{"retry", "abandon", "take_over"}) {
		t.Errorf("the decision's options = %+v, want retry, abandon and take_over", open[0].Options)
	}
	_, shown, _ := r.nightshift("decision", "show", id)
	if strings.Count(shown, "boom") != 2 || strings.Count(shown, ".jsonl") != 2 {
		t.Errorf("decision show printed %q, want both reasons boom and both stream paths", shown)
	}
	if it, err := r.d.Items().Get(t.Context(), 1); err != nil || it.State != item.StateImplementing {
		t.Errorf("while it waits the item is %+v (%v), want implementing", it.State, err)
	}

	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := r.nightshift("decide", id, "--option", "retry"); code != 0 {
		t.Fatalf("decide exit code = %d (stderr %q)", code, stderr)
	}
	select {
	case <-implemented:
	case <-time.After(sessionWait):
		t.Fatalf("the step received no completed session after the retry; stderr %q", r.stderr.String())
	}
	eventually(t, r, "three ended sessions on the hub", func() bool {
		return slices.Equal(hubStatuses(f.hub), []string{"completed", "failed", "failed"})
	})
	for _, s := range f.hub.Sessions() {
		if s.Status == "failed" && s.ErrorMessage != "boom" {
			t.Errorf("a failed session's error_message = %q, want boom", s.ErrorMessage)
		}
	}
	page, err := r.d.Inbox().Decisions(t.Context(), inbox.DecisionQuery{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Decisions) != 1 || page.Decisions[0].Answer == nil || page.Decisions[0].Answer.Option != "retry" {
		t.Errorf("decisions = %+v, want the one session_failed answered retry", page.Decisions)
	}
}

func TestDaemon_HoldsAWorkspaceAtItsDailyLimitUntilItIsRaised(t *testing.T) {
	t.Parallel()
	f := newSessionFlow(t, 3, "max_parallel = 1\n")
	f.claude.Script(t, `echo '{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":700,"output_tokens":500,"cache_read_input_tokens":5000}}}'
printf '{}' > "$(arg result)"
echo '{"type":"result","is_error":false,"result":"done"}'`)
	var started sync.Mutex
	var order []int64
	// The daemon's time is the test's: the time an item became ready is
	// set apart from the time its session was asked for.
	morning := time.Date(2026, 11, 28, 9, 0, 0, 0, time.Local)
	var now atomic.Int64
	now.Store(morning.UnixNano())
	r := f.startWith(t, daemon.Env{NoPlanSteps: true, NoImplSteps: true, Clock: func() time.Time { return time.Unix(0, now.Load()) }, Wire: func(d *daemon.Daemon) {
		d.Scheduler().RegisterStep(item.StateReady, func(ctx context.Context, it item.Item) error {
			res, err := d.Scheduler().RunSession(ctx, implementer(it.Number))
			if err != nil || res.Outcome != session.Completed {
				return err
			}
			started.Lock()
			order = append(order, it.Number)
			started.Unlock()
			_, err = d.Items().Transition(ctx, it.Number, item.StateImplementing, "")
			return err
		})
	}})
	// Item 1 uses the day's tokens up. Item 2 then asks for its session
	// before item 3 does, and became ready after it: the order the
	// sessions start in is that of the ready times, not of the requests.
	newItems(t, r, 3, []string{"--daily-tokens", "1000"})
	for _, ready := range []struct {
		n     int64
		after time.Duration
	}{{1, 0}, {2, 2 * time.Hour}, {3, time.Hour}} {
		now.Store(morning.Add(ready.after).UnixNano())
		if _, err := r.d.Items().Transition(t.Context(), ready.n, item.StateReady, ""); err != nil {
			t.Fatal(err)
		}
		if ready.n == 1 {
			eventually(t, r, "the session of item 1 on the hub", func() bool { return len(f.hub.Sessions()) == 1 })
			continue
		}
		eventually(t, r, fmt.Sprintf("item %d held by the daily limit", ready.n), func() bool {
			return r.d.Scheduler().Waiting(ready.n) == "the daily limit"
		})
	}

	if n := len(f.hub.Sessions()); n != 1 {
		t.Errorf("the hub holds %d sessions at the limit, want 1", n)
	}
	for n := int64(2); n <= 3; n++ {
		if it, _ := r.d.Items().Get(t.Context(), n); it.State != item.StateReady {
			t.Errorf("item %d is %s at the limit, want ready", n, it.State)
		}
	}
	if _, shown, _ := r.nightshift("item", "show", "2"); !strings.Contains(shown, "\nwaiting on: nothing\nwaits for: the daily limit\n") {
		t.Errorf("item show 2 printed %q, want it to wait for the daily limit", shown)
	}
	if _, shown, _ := r.nightshift("workspace", "show", "demo"); !strings.Contains(shown, "1200 used today") {
		t.Errorf("workspace show printed %q, want 1200 used today", shown)
	}
	limitEntries := func() int {
		th, err := r.d.Inbox().WorkspaceThread(t.Context(), "demo")
		if err != nil {
			t.Fatal(err)
		}
		entries, err := r.d.Inbox().Entries(t.Context(), th.ID)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, e := range entries {
			if e.Text == "daily limit reached: 1200 of 1000 tokens" {
				n++
			}
		}
		return n
	}
	if n := limitEntries(); n != 1 {
		t.Errorf("the thread of demo has %d daily limit entries, want 1", n)
	}
	if _, unread, _ := r.nightshift("inbox", "--unread"); !strings.Contains(unread, "workspace demo") {
		t.Errorf("inbox --unread printed %q, want the thread of demo", unread)
	}

	if code, _, stderr := r.nightshift("workspace", "set", "demo", "--daily-tokens", "100000"); code != 0 {
		t.Fatalf("workspace set exit code = %d (stderr %q)", code, stderr)
	}
	eventually(t, r, "three sessions on the hub", func() bool {
		started.Lock()
		defer started.Unlock()
		return len(order) == 3
	})
	if !slices.Equal(order, []int64{1, 3, 2}) {
		t.Errorf("the sessions ran for items %v, want 1, 3, 2: item 3 became ready before item 2; stderr %q", order, r.stderr.String())
	}
	if n := limitEntries(); n != 1 {
		t.Errorf("the thread of demo has %d daily limit entries after the raise, want still 1", n)
	}
}

// sleepsUntil is the fake claude's script that records its process id and
// works until marker exists, then completes.
func sleepsUntil(marker string) string {
	return `echo $$ > "$rec/pid"
echo '{"type":"system"}'
while [ ! -e '` + marker + `' ]; do sleep 0.05; done
` + completes
}

// claudePIDs is the process id of every fake claude call so far.
func claudePIDs(t *testing.T, c *sessiontest.Claude) []int {
	t.Helper()
	var pids []int
	for _, call := range c.Calls(t) {
		if pid, err := strconv.Atoi(strings.TrimSpace(call.Record("pid"))); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

func TestDaemon_PausesAnItemInItsSessionAndResumesIt(t *testing.T) {
	t.Parallel()
	f := newSessionFlow(t, 1, "")
	marker := filepath.Join(t.TempDir(), "marker")
	f.claude.Script(t, sleepsUntil(marker))
	implemented := make(chan session.RunResult, 1)
	r := f.start(t, func(d *daemon.Daemon) {
		d.Scheduler().RegisterStep(item.StateImplementing, implementStep(d, implemented))
	})
	newItems(t, r, 1, nil, item.StateReady, item.StateImplementing)
	eventually(t, r, "the session's claude running", func() bool { return len(claudePIDs(t, f.claude)) == 1 })
	pid := claudePIDs(t, f.claude)[0]

	if code, _, stderr := r.nightshift("item", "pause", "1"); code != 0 {
		t.Fatalf("item pause exit code = %d (stderr %q)", code, stderr)
	}
	if syscall.Kill(pid, 0) == nil {
		t.Errorf("the claude process %d remains after the pause", pid)
	}
	_, shown, _ := r.nightshift("item", "show", "1")
	if !strings.Contains(shown, "paused") || !strings.Contains(shown, item.StateImplementing) {
		t.Errorf("item show printed %q, want the state implementing and the marker paused", shown)
	}
	// A few passes run while the item is held.
	time.Sleep(4 * passInterval)
	if n := len(f.hub.Sessions()); n != 1 {
		t.Errorf("the hub holds %d sessions while the item is paused, want 1", n)
	}

	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := r.nightshift("item", "resume", "1"); code != 0 {
		t.Fatalf("item resume exit code = %d (stderr %q)", code, stderr)
	}
	select {
	case <-implemented:
	case <-time.After(sessionWait):
		t.Fatalf("no session completed after the resume; stderr %q", r.stderr.String())
	}
	eventually(t, r, "the two sessions ended on the hub", func() bool {
		return slices.Equal(hubStatuses(f.hub), []string{"completed", "failed"})
	})
	for _, s := range f.hub.Sessions() {
		if s.Status == "failed" && s.ErrorMessage != "interrupted" {
			t.Errorf("the paused session's error_message = %q, want interrupted", s.ErrorMessage)
		}
	}
	if open := openDecisions(t, r); len(open) != 0 {
		t.Errorf("open decisions = %+v, want none", open)
	}
}

func TestDaemon_InterruptsItsSessionsAtAStopAndStartsThemAgain(t *testing.T) {
	t.Parallel()
	f := newSessionFlow(t, 2, "")
	marker := filepath.Join(t.TempDir(), "marker")
	f.claude.Script(t, sleepsUntil(marker))
	implemented := make(chan session.RunResult, 2)
	wire := func(d *daemon.Daemon) {
		d.Scheduler().RegisterStep(item.StateImplementing, implementStep(d, implemented))
	}
	first := f.start(t, wire)
	newItems(t, first, 2, nil, item.StateReady, item.StateImplementing)
	eventually(t, first, "two sessions' claude running", func() bool { return len(claudePIDs(t, f.claude)) == 2 })
	pids := claudePIDs(t, f.claude)

	if code := first.stop(t); code != 0 {
		t.Errorf("the first daemon's exit code = %d, want 0; stderr %q", code, first.stderr.String())
	}
	for _, pid := range pids {
		if syscall.Kill(pid, 0) == nil {
			t.Errorf("the claude process %d of the first daemon remains", pid)
		}
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	second := f.start(t, wire)
	for range 2 {
		select {
		case <-implemented:
		case <-time.After(sessionWait):
			t.Fatalf("the items' steps did not both complete after the restart; stderr %q", second.stderr.String())
		}
	}
	eventually(t, second, "four ended sessions on the hub", func() bool {
		return slices.Equal(hubStatuses(f.hub), []string{"completed", "completed", "failed", "failed"})
	})
	for _, s := range f.hub.Sessions() {
		if s.Status == "failed" && s.ErrorMessage != "interrupted" {
			t.Errorf("an interrupted session's error_message = %q, want interrupted", s.ErrorMessage)
		}
	}
	// The sessions' tokens, without the one of the registration's fetch.
	minted := slices.DeleteFunc(f.hub.MintedTokens(), func(tok hubtest.Token) bool {
		return !strings.HasPrefix(tok.Name, "nightshift session ")
	})
	if len(minted) != 4 || !minted[0].Revoked || !minted[1].Revoked {
		t.Errorf("the sessions' tokens = %+v, want four with the first two revoked", minted)
	}
	if open := openDecisions(t, second); len(open) != 0 {
		t.Errorf("open decisions = %+v, want none", open)
	}
	eventually(t, second, "both items moved on by their step", func() bool {
		for n := int64(1); n <= 2; n++ {
			if it, _ := second.d.Items().Get(t.Context(), n); it.State != item.StateReviewing {
				return false
			}
		}
		return true
	})
}

func TestDaemon_AbandonsAnItemInItsSession(t *testing.T) {
	t.Parallel()
	f := newSessionFlow(t, 1, "")
	f.claude.Script(t, sleepsUntil(filepath.Join(t.TempDir(), "marker")))
	implemented := make(chan session.RunResult, 1)
	r := f.start(t, func(d *daemon.Daemon) {
		d.Scheduler().RegisterStep(item.StateImplementing, implementStep(d, implemented))
	})
	newItems(t, r, 1, nil, item.StateReady, item.StateImplementing)
	eventually(t, r, "the session's claude running", func() bool { return len(claudePIDs(t, f.claude)) == 1 })
	pid := claudePIDs(t, f.claude)[0]

	if code, stdout, stderr := r.nightshift("item", "abandon", "1"); code != 0 {
		t.Fatalf("item abandon = %d %q (stderr %q), want 0", code, stdout, stderr)
	}

	if syscall.Kill(pid, 0) == nil {
		t.Errorf("the claude process %d remains after the abandon", pid)
	}
	// A few passes run on the abandoned item.
	time.Sleep(4 * passInterval)
	if got := hubStatuses(f.hub); !slices.Equal(got, []string{"failed"}) {
		t.Errorf("the hub's sessions are %v after the abandon, want the one that was interrupted and none started since", got)
	}
	if n := len(claudePIDs(t, f.claude)); n != 1 {
		t.Errorf("claude was started %d times, want once: no session starts for an abandoned item", n)
	}
}

func TestDaemon_AbandoningAnItemAbandonsItsChangeOnTheHub(t *testing.T) {
	t.Parallel()
	f := newSessionFlow(t, 0, "")
	r := f.start(t, nil)
	newItems(t, r, 1, nil)
	rec, err := r.d.Changes().EnsureFork(t.Context(), 1)
	if err != nil {
		t.Fatalf("EnsureFork: %v", err)
	}
	f.hub.Repository("acme", rec.Fork).AddCommitTo(t, rec.Branch, map[string]string{"plan.md": "a plan\n"}, "Plan the item")
	if rec, err = r.d.Changes().OpenDraft(t.Context(), 1, "Item 1", "Because it is asked for", ""); err != nil {
		t.Fatalf("OpenDraft: %v", err)
	}

	if status, got := r.send(t, http.MethodPost, "/api/v1/items/1/abandon", `{"reason": "not wanted"}`); status != http.StatusOK {
		t.Fatalf("the abandon answered %d %v, want 200", status, got)
	}

	if c, ok := f.hub.Change("demo", rec.Change); !ok || c.State != "abandoned" || c.AbandonReason != "not wanted" {
		t.Errorf("the hub's change is %+v (%v), want abandoned for the reason \"not wanted\"", c, ok)
	}
}

func TestDaemon_AddsARemovedWorkspaceAgainUnpaused(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	r := startDaemon(t, w.files, daemon.Env{})
	registerWorkspace(t, r, "demo")
	if code, _, stderr := r.nightshift("workspace", "pause", "demo"); code != 0 {
		t.Fatalf("workspace pause exit code = %d (stderr %q)", code, stderr)
	}
	if code, _, stderr := r.nightshift("workspace", "remove", "demo"); code != 0 {
		t.Fatalf("workspace remove exit code = %d (stderr %q)", code, stderr)
	}

	registerWorkspace(t, r, "demo")

	if status, got := r.request(t, http.MethodGet, "/api/v1/workspaces/demo"); status != http.StatusOK || got["paused"] != false {
		t.Errorf("GET /api/v1/workspaces/demo answered %d %v, want 200 with paused false", status, got)
	}
}

// planIntent is the intent of the packages the planner of a planning flow
// writes.
const planIntent = "Greet the person by name."

// planRevisions is how many revisions of one package a planning flow's
// planner can write.
const planRevisions = 4

// planPackage builds through afspec the draft package <id>_<name>, which
// validates and whose tasks touch deploy/config.yaml and api/greet.go, and
// returns its files by their path in a repository. A revision above 0
// names itself in the package's PRD, so that every revision differs from
// the one before in its prd.md and is a package that validates as the
// first is.
func planPackage(id, name string, revision int) (map[string]string, error) {
	root, err := os.MkdirTemp("", "nightshift-plan-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	spec := afspec.CreateSpec(id, name)
	spec.Title, spec.CreatedAt, spec.Source = "Greeting", "2026-11-28T00:00:00Z", "docs/prd/greeting.md"
	spec.PRDBody = "# Greeting\n\n## Intent\n\n" + planIntent + "\n\n## Goals\n\n- Say hello.\n"
	if revision > 0 {
		spec.PRDBody += fmt.Sprintf("- Follow the findings of revision %d.\n", revision)
	}
	spec.PRDBody += "\n## Non-goals\n\n- Say more.\n"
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
		Steps: []string{"write greet"}, Touches: []string{"deploy/config.yaml", "api/greet.go"}})
	if err != nil {
		return nil, err
	}
	tasks.TestCommands = afspec.TestCommands{AllTests: "go test ./...", Linter: "go vet ./..."}
	spec.Requirements, spec.Tasks = &req, &tasks
	dir := filepath.Join(root, ".specs", id+"_"+name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := spec.Save(dir); err != nil {
		return nil, err
	}
	files := map[string]string{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		content, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		files[path.Join(".specs", id+"_"+name, e.Name())] = string(content)
	}
	return files, nil
}

// planPackages are the packages of the planning flows, built once per
// test process: 01_a, which the default branch of demo holds, the package
// 02_greeting as its planner writes it first, under "02/0", and as each
// revision leaves it, under "02/<revision>", and 03_greeting as its
// planner writes it, under "03/0": no flow revises the plan of a second
// item. Every flow waits for them before its daemon starts, so they are
// built at the same time.
var planPackages = sync.OnceValues(func() (map[string]map[string]string, error) {
	type build struct {
		key, id, name string
		revision      int
	}
	builds := []build{{"01", "01", "a", 0}, {"03/0", "03", "greeting", 0}}
	for revision := 0; revision <= planRevisions; revision++ {
		builds = append(builds, build{fmt.Sprintf("02/%d", revision), "02", "greeting", revision})
	}
	files, errs := make([]map[string]string, len(builds)), make([]error, len(builds))
	var wg sync.WaitGroup
	for i, b := range builds {
		wg.Go(func() { files[i], errs[i] = planPackage(b.id, b.name, b.revision) })
	}
	wg.Wait()
	out := map[string]map[string]string{}
	for i, b := range builds {
		if errs[i] != nil {
			return nil, errs[i]
		}
		out[b.key] = files[i]
	}
	return out, nil
})

// plannerScript is the fake claude of a planning flow, which does what
// af-spec does under a controller, with the packages under @plan@/fix.
// For a prompt with --number it writes the package of that number into
// .specs; for one with --findings it leaves the findings file in its
// record as "findings" and writes the next revision of the package the
// prompt names. It commits, pushes the branch checked out and writes the
// result file the prompt names, with the outcome written and what the
// test left for this call in @plan@/extra-<call>, such as its replies to
// the findings. Before it pushes it runs @plan@/before-<call>.sh where the
// test left one. Last, it gives the reviews that follow this call the
// answer the test left for them in @plan@/reviews-<call>.json.
const plannerScript = `set -e
plan=@plan@
echo '{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":100,"output_tokens":50,"cache_creation_input_tokens":20,"cache_read_input_tokens":900}}}'
result=$(arg result)
number=$(arg number || true)
findings=$(arg findings || true)
extra=
if [ -n "$number" ]; then
	cp -R "$plan/fix/$number/0/.specs" .
elif [ -n "$findings" ]; then
	cp "$findings" "$rec/findings"
	package=$(set -- $prompt; echo "$2")
	name=${package##*/}
	number=${name%%_*}
	revision=$(( $(cat "$plan/revisions-$number" 2>/dev/null || echo 0) + 1 ))
	echo "$revision" > "$plan/revisions-$number"
	cp -R "$plan/fix/$number/$revision/.specs" .
fi
if [ -f "$plan/extra-$n" ]; then extra="$extra$(cat "$plan/extra-$n")"; fi
if [ -f "$plan/before-$n.sh" ]; then . "$plan/before-$n.sh"; fi
git add -A .specs
git commit -q -m "Plan the item"
git push -q origin HEAD 2> "$rec/push.err"
if [ -f "$plan/reviews-$n.json" ]; then cp "$plan/reviews-$n.json" @faux@/script.json; fi
printf '{"skill":"af-spec","mode":"unattended","outcome":"written"%s}' "$extra" > "$result"
echo '{"type":"result","is_error":false,"result":"done"}'`

// planFlow is a session flow whose daemon plans its items: the default
// branch of demo holds the package 01_a, the hub has no fork yet, the fake
// claude is plannerScript, and the reviewer answers what the test
// scripts.
type planFlow struct {
	sessionFlow
	// dir holds the planner's packages and what the test leaves for its
	// calls.
	dir string
}

// agrees and objects are the reviewer's answers.
var (
	agrees  = sessiontest.Turn{Text: `{"verdict":"agree","findings":[]}`}
	objects = sessiontest.Turn{Text: `{"verdict":"object","findings":[{"text":"Name the person"}]}`}
)

// newPlanFlow makes a planning flow whose reviewer answers every review
// with first, until reviewsAfter says otherwise.
func newPlanFlow(t *testing.T, first sessiontest.Turn) planFlow {
	t.Helper()
	f := planFlow{sessionFlow: newSessionFlow(t, 0, ""), dir: t.TempDir()}
	packages, err := planPackages()
	if err != nil {
		t.Fatalf("building the planner's packages: %v", err)
	}
	f.repo.AddCommit(t, packages["01"], "Add the package 01_a")
	for key, files := range packages {
		if key == "01" {
			continue
		}
		for name, content := range files {
			file := filepath.Join(f.dir, "fix", filepath.FromSlash(key), filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	faux := strings.TrimPrefix(f.faux.Env(), sessiontest.FauxEnv+"=")
	f.claude.Script(t, strings.NewReplacer("@plan@", "'"+f.dir+"'", "@faux@", "'"+faux+"'").Replace(plannerScript))
	f.faux.Script(t, first)
	return f
}

// reviewsAfter makes the reviews that start after the planner's call
// number call, counted from 1 over the flow, answer with turn.
func (f planFlow) reviewsAfter(t *testing.T, call int, turn sessiontest.Turn) {
	t.Helper()
	data, err := json.Marshal([]sessiontest.Turn{turn})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, fmt.Sprintf("reviews-%d.json", call)), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// resultOf adds members, the text of JSON members with the comma before
// each, to the result file of the planner's call number call.
func (f planFlow) resultOf(t *testing.T, call int, members string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, fmt.Sprintf("extra-%d", call)), []byte(members), 0o644); err != nil {
		t.Fatal(err)
	}
}

// plans starts the flow's daemon, which plans its items and implements
// none, with demo registered.
func (f planFlow) plans(t *testing.T) *runningDaemon {
	t.Helper()
	r := f.startWith(t, daemon.Env{NoImplSteps: true})
	registerWorkspace(t, r, "demo")
	return r
}

// prompts is the prompt of each call of the flow's fake claude, in order.
func (f planFlow) prompts(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, call := range f.claude.Calls(t) {
		prompt := ""
		if len(call.Args) > 1 {
			prompt = call.Args[1]
		}
		out = append(out, prompt)
	}
	return out
}

// planned waits until the flow's planner was started calls times, one
// wait for each start, so that a flow of many sessions is given the time
// of each and not that of one.
func (f planFlow) planned(t *testing.T, r *runningDaemon, calls int) {
	t.Helper()
	for n := 1; n <= calls; n++ {
		eventually(t, r, fmt.Sprintf("the planner's start number %d", n), func() bool { return len(f.claude.Calls(t)) >= n })
	}
}

// packageOn is the package in dir at the head of branch of the fork as
// the hub's repository holds it.
func (f planFlow) packageOn(t *testing.T, fork, branch, dir string) *afspec.Spec {
	t.Helper()
	repo := f.hub.Repository("acme", fork).Dir()
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %s in the repository of %s: %v", strings.Join(args, " "), fork, err)
		}
		return string(out)
	}
	root := filepath.Join(t.TempDir(), path.Base(dir))
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range strings.Fields(git("ls-tree", "-r", "--name-only", "refs/heads/"+branch, dir)) {
		if err := os.WriteFile(filepath.Join(root, path.Base(name)), []byte(git("show", "refs/heads/"+branch+":"+name)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	spec, err := afspec.LoadSpec(root)
	if err != nil {
		t.Fatalf("loading %s at the head of %s of %s: %v", dir, branch, fork, err)
	}
	return spec
}

// planDecision waits for an open plan decision of item n that is not the
// decision not, and returns its id, which `nightshift inbox --action`
// lists as a plan decision of the item.
func planDecision(t *testing.T, r *runningDaemon, n int64, not string) string {
	t.Helper()
	id := ""
	eventually(t, r, fmt.Sprintf("a plan decision of item %d", n), func() bool {
		open, err := r.d.Inbox().OpenDecisions(t.Context(), n)
		if err != nil {
			t.Fatalf("the open decisions of item %d: %v", n, err)
		}
		for _, d := range open {
			if d.Kind == plan.DecisionKind && strconv.FormatInt(d.ID, 10) != not {
				id = strconv.FormatInt(d.ID, 10)
				return true
			}
		}
		return false
	})
	_, stdout, _ := r.nightshift("inbox", "--action")
	listed := false
	for line := range strings.Lines(stdout) {
		fields := strings.Fields(line)
		listed = listed || len(fields) > 4 && fields[0] == id && fields[1] == plan.DecisionKind && strings.Contains(line, fmt.Sprintf(" demo item %d ", n))
	}
	if !listed {
		t.Errorf("inbox --action printed\n%s\nwant it to list the plan decision %s of item %d", stdout, id, n)
	}
	return id
}

// itemReaches waits until item n is in state, and fails the test unless
// `nightshift item show` then prints it so.
func itemReaches(t *testing.T, r *runningDaemon, n int64, state string) {
	t.Helper()
	eventually(t, r, fmt.Sprintf("item %d to be %s", n, state), func() bool {
		it, err := r.d.Items().Get(t.Context(), n)
		if err != nil {
			t.Fatalf("item %d: %v", n, err)
		}
		return it.State == state
	})
	if _, stdout, _ := r.nightshift("item", "show", strconv.FormatInt(n, 10)); !strings.Contains(stdout, "state: "+state) {
		t.Errorf("item show %d printed\n%s\nwant it to hold %q", n, stdout, "state: "+state)
	}
}

// sessionsBy counts the hub's sessions by their archetype.
func sessionsBy(h *hubtest.Hub) map[string]int {
	out := map[string]int{}
	for _, s := range h.Sessions() {
		out[s.Archetype]++
	}
	return out
}

func TestDaemon_PlansAChangeRequestHasItReviewedAndActivatesItOnApproval(t *testing.T) {
	t.Parallel()
	f := newPlanFlow(t, agrees)
	// Of the two paths the package's task touches, the rule selects one.
	f.hub.SetPolicy("demo", hubtest.Policy{Rules: []hubtest.Rule{{Name: "deploy", Paths: []string{"deploy/**"}, Require: hubtest.Requirement{Approvals: 1}}}})
	r := f.plans(t)

	if code, _, stderr := r.nightshift("item", "new", "demo", "--text", "Add a greeting endpoint"); code != 0 {
		t.Fatalf("item new exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	f.planned(t, r, 1)
	id := planDecision(t, r, 1, "")

	if _, ok := f.hub.Fork(forkOf(1)); !ok {
		t.Errorf("the hub holds no fork %s", forkOf(1))
	}
	changes := f.hub.Changes("demo")
	if len(changes) != 1 {
		t.Fatalf("the hub holds the changes %+v of demo, want the item's one", changes)
	}
	c := changes[0]
	if c.Source != (hubtest.ChangeSource{WorkspaceSlug: forkOf(1), Branch: "item-1"}) || c.State != "draft" ||
		c.Title != "Add a greeting endpoint" || c.Intent != planIntent {
		t.Errorf("the hub's change is %+v, want a draft from item-1 of %s with the item's title and the package's intent", c, forkOf(1))
	}
	if prompts := f.prompts(t); len(prompts) != 1 || !strings.Contains(prompts[0], "--number 02 ") {
		t.Errorf("the planner was started with the prompts %q, want one with --number 02", prompts)
	}
	code, shown, stderr := r.nightshift("decision", "show", id)
	if code != 0 {
		t.Fatalf("decision show exit code = %d (stderr %q)", code, stderr)
	}
	for _, want := range []string{
		"decision " + id + " (plan) open\n",
		"option approve: ", "option revise: ", "option abandon: ",
		// The package as one document, with its intent and its task.
		"evidence: plan: ", planIntent, "write greet",
		"evidence: draft change: " + f.hub.URL() + "/api/v1/workspaces/demo/changes/1\n",
		"evidence: files the tasks expect to touch: deploy/config.yaml\napi/greet.go\n",
		"evidence: policy: likely to need your approval under rule deploy\n",
		"evidence: reviewer's verdict: agree\n",
	} {
		if !strings.Contains(shown, want) {
			t.Errorf("decision show printed\n%s\nwant it to hold %q", shown, want)
		}
	}
	if spec := f.packageOn(t, forkOf(1), "item-1", ".specs/02_greeting"); spec.Status != "draft" || !strings.Contains(shown, "evidence: plan: "+spec.RenderCombined()) {
		t.Errorf("the package on the fork has the status %q before the approval, want a draft, and decision show to print it rendered:\n%s", spec.Status, shown)
	}

	if code, _, stderr := r.nightshift("decide", id, "--option", "approve"); code != 0 {
		t.Fatalf("decide exit code = %d, want 0 (stderr %q)", code, stderr)
	}

	itemReaches(t, r, 1, item.StateReady)
	if spec := f.packageOn(t, forkOf(1), "item-1", ".specs/02_greeting"); spec.Status != "active" || spec.IntentHash == nil {
		t.Errorf("the package at the head of item-1 has the status %q and the intent hash %v, want it active with one", spec.Status, spec.IntentHash)
	}
	it, err := r.d.Items().Get(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := r.d.Inbox().Entries(t.Context(), it.Thread)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, e := range entries {
		kinds[e.Kind]++
	}
	for _, kind := range []string{"fork_created", "plan_written", "change_opened", "plan_review", "plan_approved"} {
		if kinds[kind] != 1 {
			t.Errorf("the item's thread has %d entries of the kind %s, want one (the kinds %v)", kinds[kind], kind, kinds)
		}
	}
	if got := sessionsBy(f.hub); got[session.RolePlanner] != 1 || got[session.RoleReviewer] != 1 {
		t.Errorf("the hub holds the sessions %v, want one planner and one reviewer", got)
	}
}

func TestDaemon_ActivatesAnApprovedPlanOnTheForkThatReplacedAnExpiredOne(t *testing.T) {
	t.Parallel()
	f := newPlanFlow(t, agrees)
	// The daemon implements no item, so that the item stays ready, and
	// restores an expired fork before a plan's answer as one that does.
	r := f.startWith(t, daemon.Env{NoImplSteps: true, Wire: func(d *daemon.Daemon) {
		d.Plans().RegisterPrepare(impl.PrepareName, d.Impl().RestoreFork)
	}})
	registerWorkspace(t, r, "demo")
	if code, _, stderr := r.nightshift("item", "new", "demo", "--text", "Add a greeting endpoint"); code != 0 {
		t.Fatalf("item new exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	f.planned(t, r, 1)
	id := planDecision(t, r, 1, "")
	first, err := r.d.Changes().Get(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	read := f.packageOn(t, first.Fork, first.Branch, ".specs/02_greeting").PRDBody

	// The fork expires while the person reads the plan.
	f.hub.ExpireFork(t, first.Fork)
	if code, _, stderr := r.nightshift("decide", id, "--option", "approve"); code != 0 {
		t.Fatalf("decide exit code = %d, want 0 (stderr %q)", code, stderr)
	}

	itemReaches(t, r, 1, item.StateReady)
	now, err := r.d.Changes().Get(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if now.Fork != forkOf(1)+"-2" || now.Change == first.Change {
		t.Fatalf("the item has the fork %s and the change %d, want the fork %s-2 and a change that is not %d", now.Fork, now.Change, forkOf(1), first.Change)
	}
	spec := f.packageOn(t, now.Fork, now.Branch, ".specs/02_greeting")
	if spec.Status != "active" || spec.IntentHash == nil {
		t.Errorf("the package at the head of %s of %s has the status %q and the intent hash %v, want it active with one", now.Branch, now.Fork, spec.Status, spec.IntentHash)
	}
	if spec.PRDBody != read {
		t.Errorf("the package activated on %s has the PRD\n%s\nwant the one the person read:\n%s", now.Fork, spec.PRDBody, read)
	}
	if open, err := r.d.Inbox().OpenDecisions(t.Context(), 1); err != nil || len(open) != 0 {
		t.Errorf("the item has the open decisions %+v (%v), want none: the approval was carried out", open, err)
	}
}

func TestDaemon_PlansADefectWithoutAnApprovalAndWaitsWithItsSplitPart(t *testing.T) {
	t.Parallel()
	f := newPlanFlow(t, objects)
	f.resultOf(t, 1, `,"remaining_scopes":[{"name":"audit_log","summary":"the log","text":"Log every greeting"}]`)
	// The reviewer objects to the first package and agrees to the revision,
	// which is the planner's second call.
	f.reviewsAfter(t, 2, agrees)
	r := f.plans(t)

	code, stdout, stderr := r.nightshift("item", "new", "demo", "--kind", "defect", "--text", "Greeting drops the name", "--no-plan-approval")
	if code != 0 {
		t.Fatalf("item new exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	_, thread := threadOf(t, stdout, "1")
	f.planned(t, r, 2)
	itemReaches(t, r, 1, item.StateReady)

	prompts := f.prompts(t)
	if len(prompts) != 2 || !strings.Contains(prompts[0], "--number 02 ") || !strings.HasSuffix(prompts[0], " --defect") ||
		!strings.Contains(prompts[1], ".specs/02_greeting ") || !strings.Contains(prompts[1], " --findings ") {
		t.Fatalf("the planner was started with the prompts %q, want one with --number 02 that ends --defect and one with --findings for .specs/02_greeting", prompts)
	}
	var findings []map[string]any
	if raw := f.claude.Calls(t)[1].Record("findings"); json.Unmarshal([]byte(raw), &findings) != nil ||
		!reflect.DeepEqual(findings, []map[string]any{{"id": "r1.1", "source": "review", "text": "Name the person"}}) {
		t.Errorf("the revision's findings file is %q, want the reviewer's one finding as r1.1", raw)
	}
	if _, stdout, _ := r.nightshift("inbox", "--action"); stdout != "Action: nothing waits for you\n" {
		t.Errorf("inbox --action printed %q, want nothing waiting", stdout)
	}
	all, err := r.d.Inbox().Decisions(t.Context(), inbox.DecisionQuery{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Decisions) != 0 {
		t.Errorf("the daemon holds the decisions %+v, want none ever opened", all.Decisions)
	}
	wantEntry := " plan_approved plan approved at creation: " + f.hub.URL() + "/api/v1/workspaces/demo/changes/1\n"
	if _, stdout, _ := r.nightshift("thread", "show", thread); !strings.Contains(stdout, wantEntry) || strings.Contains(stdout, "awaiting_approval") {
		t.Errorf("thread show printed\n%s\nwant the entry %q and no move to awaiting_approval", stdout, wantEntry)
	}
	if spec := f.packageOn(t, forkOf(1), "item-1", ".specs/02_greeting"); spec.Status != "active" ||
		!strings.Contains(spec.PRDBody, "revision 1") {
		t.Errorf("the package at the head of item-1 has the status %q and the PRD\n%s\nwant the revised package, active", spec.Status, spec.PRDBody)
	}

	// The part the planner left out is an item of its own, which waits
	// for the person to ask for its plan.
	_, shown, _ := r.nightshift("item", "show", "2")
	for _, want := range []string{"item 2 (defect) Log every greeting\n", "state: new ", "parent: item 1\n"} {
		if !strings.Contains(shown, want) {
			t.Errorf("item show 2 printed\n%s\nwant it to hold %q", shown, want)
		}
	}
	if _, ok := f.hub.Fork(forkOf(2)); ok {
		t.Errorf("the hub holds the fork %s before the plan of item 2 was asked for", forkOf(2))
	}

	if code, stdout, stderr := r.nightshift("item", "plan", "2"); code != 0 || stdout != "planning item 2\n" {
		t.Fatalf("item plan 2 = %d, stdout %q, stderr %q; want 0 and \"planning item 2\\n\"", code, stdout, stderr)
	}

	eventually(t, r, "the planner of item 2 started with the next package number", func() bool {
		prompts := f.prompts(t)
		return len(prompts) > 2 && strings.Contains(prompts[2], "--number 03 ")
	})
	if _, ok := f.hub.Fork(forkOf(2)); !ok {
		t.Errorf("the hub holds no fork %s after the planner of item 2 started", forkOf(2))
	}
}

func TestDaemon_SendsAPlanBackForThePersonAndAbandonsItWithItsChange(t *testing.T) {
	t.Parallel()
	f := newPlanFlow(t, objects)
	// The reviewer objects in each of its three rounds; the planner's
	// fourth call is the revision that replies to the third objection, and
	// its fifth the revision the person asks for, which the reviewer
	// agrees to.
	f.resultOf(t, 4, `,"replies":[{"id":"r3.1","action":"changed","text":"revised as asked"}]`)
	f.reviewsAfter(t, 5, agrees)
	r := f.plans(t)

	if code, _, stderr := r.nightshift("item", "new", "demo", "--text", "Rework the greeting"); code != 0 {
		t.Fatalf("item new exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	f.planned(t, r, 4)
	first := planDecision(t, r, 1, "")

	if got := sessionsBy(f.hub); got[session.RolePlanner] != 4 || got[session.RoleReviewer] != 3 {
		t.Errorf("the hub holds the sessions %v when the person is asked, want 4 of the planner and 3 of the reviewer", got)
	}
	_, shown, _ := r.nightshift("decision", "show", first)
	if !strings.Contains(shown, "evidence: reviewer's verdict: object\n") ||
		strings.Count(shown, "evidence: open finding: ") != 1 ||
		!strings.Contains(shown, "evidence: open finding: Name the person\nplanner's reply: revised as asked\n") ||
		!strings.Contains(shown, "option revise: sends the plan back to the planner with your comment (recommended) (comment required)\n") {
		t.Errorf("decision show printed\n%s\nwant the verdict object, one open finding with the planner's reply and revise recommended", shown)
	}
	if code, _, stderr := r.nightshift("decide", first, "--option", "revise"); code != 1 || !strings.Contains(stderr, "the option revise requires a comment") {
		t.Errorf("decide revise without a comment = %d, stderr %q; want 1 and the daemon's refusal for the missing comment", code, stderr)
	}
	if code, _, stderr := r.nightshift("decide", first, "--option", "revise", "--comment", "Use the existing router"); code != 0 {
		t.Fatalf("decide revise exit code = %d, want 0 (stderr %q)", code, stderr)
	}

	f.planned(t, r, 5)
	second := planDecision(t, r, 1, first)
	calls := f.claude.Calls(t)
	if len(calls) != 5 {
		t.Fatalf("the planner was started %d times, want 5", len(calls))
	}
	var findings []map[string]any
	if raw := calls[4].Record("findings"); json.Unmarshal([]byte(raw), &findings) != nil ||
		!reflect.DeepEqual(findings, []map[string]any{{"id": "p1", "source": "person", "text": "Use the existing router"}}) {
		t.Errorf("the findings file of the revision the person asked for is %q, want their comment as p1 and nothing else", raw)
	}
	if got := sessionsBy(f.hub); got[session.RolePlanner] != 5 || got[session.RoleReviewer] != 4 {
		t.Errorf("the hub holds the sessions %v when the person is asked again, want 5 of the planner and 4 of the reviewer", got)
	}
	if _, shown, _ := r.nightshift("decision", "show", second); !strings.Contains(shown, "evidence: reviewer's verdict: agree\n") ||
		strings.Contains(shown, "open finding") {
		t.Errorf("decision show of the second decision printed\n%s\nwant the verdict agree and no open finding", shown)
	}

	if code, _, stderr := r.nightshift("decide", second, "--option", "abandon"); code != 0 {
		t.Fatalf("decide abandon exit code = %d, want 0 (stderr %q)", code, stderr)
	}

	itemReaches(t, r, 1, item.StateAbandoned)
	if changes := f.hub.Changes("demo"); len(changes) != 1 || changes[0].State != "abandoned" {
		t.Errorf("the hub holds the changes %+v, want the item's one, abandoned", changes)
	}
	if _, err := r.d.Plans().Kept(t.Context(), 1); !errors.Is(err, plan.ErrNotFound) {
		t.Errorf("Kept(1) after the abandon = %v, want ErrNotFound: the kept package texts are removed", err)
	}
	if spec := f.packageOn(t, forkOf(1), "item-1", ".specs/02_greeting"); spec.Status != "draft" {
		t.Errorf("the package on the fork has the status %q, want it left a draft", spec.Status)
	}
}

// implDir is the directory of the package the items of an implementing
// flow implement.
const implDir = ".specs/12_greeting"

// The packages of the implementing flows: implBase is the package 03_base
// with every task done, implPlan the package 12_greeting, which depends on
// it and whose task touches api/, as its plan left it, and implDone the
// same package with every task done, as its implementer leaves it.
var (
	implBase = impltest.Package{ID: "03", Name: "base", Intent: planIntent}.Touching("base.go").Finished()
	implPlan = impltest.Package{ID: "12", Name: "greeting", Intent: planIntent}.Touching("api/").Needing("03")
	implDone = implPlan.Finished()
)

// implementerScript is the fake claude of an implementing flow, which
// does what af-impl does under a controller, with the files under
// @impl@. For a prompt without --rework it copies @impl@/tree, the
// implemented package with every task done, into its clone, runs
// @impl@/first.sh where the test left one, and takes @impl@/result.json
// as its result. For a prompt with --rework it leaves the findings file
// in its record as "findings" and runs @impl@/rework.sh, which changes
// the clone and writes the result with its replies to "$rec/result"; the
// script is given the findings file as $findings and the number of the
// rework, counted from 1, as $k. Either way it commits, pushes the branch
// checked out and writes the result file the prompt names.
const implementerScript = `set -e
impl=@impl@
echo '{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":100,"output_tokens":50,"cache_creation_input_tokens":20,"cache_read_input_tokens":900}}}'
result=$(arg result)
findings=$(arg rework || true)
if [ -n "$findings" ]; then
	cp "$findings" "$rec/findings"
	k=$(( $(cat "$impl/reworks" 2>/dev/null || echo 0) + 1 ))
	echo "$k" > "$impl/reworks"
	. "$impl/rework.sh"
else
	cp -R "$impl/tree/." .
	if [ -f "$impl/first.sh" ]; then . "$impl/first.sh"; fi
	cp "$impl/result.json" "$rec/result"
fi
git add -A
git commit -q -m "Implement the package"
git push -q origin HEAD 2> "$rec/push.err"
cp "$rec/result" "$result"
echo '{"type":"result","is_error":false,"result":"done"}'`

// gateSummary is the summary of the gates the fake speca of an
// implementing flow passes.
const gateSummary = "speca: 12_greeting full gate pass"

// implFlow is a session flow whose daemon implements, gates and reviews
// its items: the default branch of demo holds the finished package
// 03_base and the package 12_greeting, the fake claude is
// implementerScript, a fake speca passes every gate, and the reviewer
// answers what the test scripts.
type implFlow struct {
	sessionFlow
	speca *gatetest.Speca
	// dir holds what the fake claude implements with and what the test
	// leaves for its calls.
	dir string
}

// newImplFlow makes an implementing flow whose implementer writes
// api/greet.go and docs/api.md beside the finished package, and reports
// result, the members of its result document after the outcome, with the
// comma before each.
func newImplFlow(t *testing.T, result string) implFlow {
	t.Helper()
	f := implFlow{sessionFlow: newSessionFlow(t, 0, ""), speca: gatetest.WriteSpeca(t, t.TempDir()), dir: t.TempDir()}
	f.repo.AddCommit(t, impltest.Tree(t, implBase, implPlan), "Add the packages 03_base and 12_greeting")
	for name, content := range implDone.Files(t) {
		f.leave(t, "tree/"+name, content)
	}
	f.leave(t, "tree/api/greet.go", "package api\n\n// Greet greets the person.\nfunc Greet() string { return \"hello\" }\n")
	f.leave(t, "tree/docs/api.md", "# API\n\nGreet says hello.\n")
	f.leave(t, "result.json", `{"skill":"af-impl","mode":"no_merge","outcome":"complete"`+result+`}`)
	faux := strings.TrimPrefix(f.faux.Env(), sessiontest.FauxEnv+"=")
	f.claude.Script(t, f.quoted(implementerScript, faux))
	f.speca.Print(t, gatetest.Pass(gateSummary))
	return f
}

// quoted is script with @impl@ and @faux@ replaced by the flow's
// directory and the directory faux of its reviewer's provider, each
// quoted for the shell.
func (f implFlow) quoted(script, faux string) string {
	return strings.NewReplacer("@impl@", "'"+f.dir+"'", "@faux@", "'"+faux+"'").Replace(script)
}

// leave writes content to the file name of the flow's directory, for the
// fake claude.
func (f implFlow) leave(t *testing.T, name, content string) {
	t.Helper()
	file := filepath.Join(f.dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// reworks makes script what the fake claude does in a rework.
func (f implFlow) reworks(t *testing.T, script string) {
	t.Helper()
	f.leave(t, "rework.sh", f.quoted(script, strings.TrimPrefix(f.faux.Env(), sessiontest.FauxEnv+"=")))
}

// implements starts the flow's daemon, which implements and reviews its
// items and plans none, with demo registered. Its helper finds the fake
// speca, the fake claude and the scripted provider.
func (f implFlow) implements(t *testing.T) *runningDaemon {
	t.Helper()
	// The flow ends where the item is landing: nothing lands it.
	return f.startImpl(t, true)
}

// implementsAndLands starts the flow's daemon as implements does, with
// the steps of landing: an item that reaches landing is landed.
func (f implFlow) implementsAndLands(t *testing.T) *runningDaemon {
	t.Helper()
	return f.startImpl(t, false)
}

// startImpl starts the flow's daemon, without the steps of landing where
// noLand says so.
func (f implFlow) startImpl(t *testing.T, noLand bool) *runningDaemon {
	t.Helper()
	r := startDaemon(t, f.files, daemon.Env{
		NoPlanSteps:  true,
		NoLandSteps:  noLand,
		HelperEnv:    append(sessiontest.Env(sessiontest.PathWith(f.speca.Dir(), f.claude.Bin())), f.faux.Env()),
		SessionGrace: 200 * time.Millisecond,
		PassInterval: passInterval,
	})
	registerWorkspace(t, r, "demo")
	return r
}

// ready imports the package 12_greeting as an item, gives it what a plan
// leaves, a fork whose branch holds the package and a draft change, and
// moves it to ready, from where the daemon takes it. It returns the
// item's number, the id of its thread and its fork and change.
func (f implFlow) ready(t *testing.T, r *runningDaemon) (int64, string, change.Record) {
	t.Helper()
	code, stdout, stderr := r.nightshift("item", "import", "demo", "--spec", "12")
	if code != 0 {
		t.Fatalf("item import exit code = %d (stderr %q)", code, stderr)
	}
	_, thread := threadOf(t, stdout, "1")
	rec, err := r.d.Changes().EnsureFork(t.Context(), 1)
	if err != nil {
		t.Fatalf("EnsureFork: %v", err)
	}
	f.hub.Repository("acme", rec.Fork).AddCommitTo(t, rec.Branch, map[string]string{implDir + "/notes.md": "Planned.\n"}, "Plan the item")
	if rec, err = r.d.Changes().OpenDraft(t.Context(), 1, "Greeting", planIntent, ""); err != nil {
		t.Fatalf("OpenDraft: %v", err)
	}
	if _, err := r.d.Items().Transition(t.Context(), 1, item.StateReady, "plan approved"); err != nil {
		t.Fatalf("moving the item to ready: %v", err)
	}
	return 1, thread, rec
}

// threadLines is the entries `nightshift thread show` prints of the
// thread id, each as "<kind> <text>", in order.
func threadLines(t *testing.T, r *runningDaemon, id string) []string {
	t.Helper()
	code, stdout, stderr := r.nightshift("thread", "show", id)
	if code != 0 {
		t.Fatalf("thread show exit code = %d (stderr %q)", code, stderr)
	}
	var out []string
	for line := range strings.Lines(stdout) {
		// An entry is its mark, two characters, its time, its kind and
		// its text; a line of another form goes on with the text of the
		// entry before it.
		rest, marked := strings.CutPrefix(line, "  ")
		if !marked {
			rest, marked = strings.CutPrefix(line, "* ")
		}
		if fields := strings.SplitN(strings.TrimSuffix(rest, "\n"), " ", 2); marked && len(fields) == 2 {
			out = append(out, fields[1])
		}
	}
	return out
}

// inOrder reports whether lines holds every one of want, in that order.
func inOrder(lines, want []string) bool {
	at := 0
	for _, line := range lines {
		if at < len(want) && line == want[at] {
			at++
		}
	}
	return at == len(want)
}

// checksOf is the status of the check name the hub holds for each version
// of the change number of demo, with its summary.
func checksOf(h *hubtest.Hub, number int64, name string) map[int]string {
	out := map[int]string{}
	for _, c := range h.Checks("demo", number) {
		if c.Name == name {
			out[c.Version] = c.Status + ": " + c.Summary
		}
	}
	return out
}

// waitingOn waits until item n waits on a decision of the kind kind and
// returns the decision's id, which `nightshift inbox --action` then
// lists as one of the item.
func waitingOn(t *testing.T, r *runningDaemon, n int64, kind string) string {
	t.Helper()
	id := ""
	eventually(t, r, fmt.Sprintf("a %s decision of item %d", kind, n), func() bool {
		open, err := r.d.Inbox().OpenDecisions(t.Context(), n)
		if err != nil {
			t.Fatalf("the open decisions of item %d: %v", n, err)
		}
		for _, d := range open {
			if d.Kind == kind {
				id = strconv.FormatInt(d.ID, 10)
			}
		}
		return id != ""
	})
	_, stdout, _ := r.nightshift("inbox", "--action")
	if !strings.Contains(stdout, fmt.Sprintf("\n%s %s demo item %d ", id, kind, n)) {
		t.Errorf("inbox --action printed\n%s\nwant it to list the %s decision %s of item %d", stdout, kind, id, n)
	}
	return id
}

// noApproval fails the test when the hub was sent an approval or a land
// request, or when a request bore the approver token since before
// requests of it were counted.
func (f implFlow) noApproval(t *testing.T, before int) {
	t.Helper()
	if sent := append(f.hub.Sent(http.MethodPost, "/approvals"), f.hub.Sent(http.MethodPost, "/land")...); len(sent) != 0 {
		t.Errorf("the hub was sent %+v, want no approval and no land request", sent)
	}
	if after := f.hub.Bearing(f.approver); len(after) != before {
		t.Errorf("%d requests bore the approver token since the flow began, want none: %+v", len(after)-before, after[before:])
	}
}

func TestDaemon_ImplementsGatesAndReviewsAReadyItemUpToLanding(t *testing.T) {
	t.Parallel()
	f := newImplFlow(t, `,"open_items":[{"kind":"untested","severity":"minor","title":"Greeting in French","missing":"a test of the French greeting","why":"no fixture has one","closes":"when a fixture has one"}]`)
	f.faux.Script(t,
		sessiontest.Turn{ToolCall: &sessiontest.ToolCall{ID: "1", Name: "read_file", Args: `{"path":"` + implDir + `/prd.md"}`}},
		agrees)
	r := f.implements(t)
	approver := len(f.hub.Bearing(f.approver))
	n, thread, rec := f.ready(t, r)

	itemReaches(t, r, n, item.StateLanding)

	c, _ := f.hub.Change("demo", rec.Change)
	if c.State != "open" || c.Version != 2 {
		t.Errorf("the hub's change is %s at version %d, want open at version 2", c.State, c.Version)
	}
	for name, want := range map[string]string{gate.CheckName: "passed: " + gateSummary, review.CheckName: "passed: reviewer agrees"} {
		if got := checksOf(f.hub, rec.Change, name); !reflect.DeepEqual(got, map[int]string{2: want}) {
			t.Errorf("the hub holds the results %v of the check %s, want %q on version 2 alone", got, name, want)
		}
	}
	// The gate ran once, on a clone at the version's head.
	if runs := f.speca.Runs(t); len(runs) != 1 || runs[0].Head != c.HeadSHA || !slices.Contains(runs[0].Args, implDir) {
		t.Errorf("the fake speca ran as %+v, want one run for %s at the head %s of version 2", runs, implDir, c.HeadSHA)
	}
	want := []string{
		"state ready -> implementing: implementer session started",
		"outside_plan outside the plan: docs/api.md",
		"check " + gate.CheckName + " passed on version 2: " + gateSummary,
		"check " + review.CheckName + " passed on version 2: reviewer agrees",
		"state reviewing -> landing: review passed on version 2",
	}
	if lines := threadLines(t, r, thread); !inOrder(lines, want) {
		t.Errorf("thread show printed the entries\n%s\nwant them to hold, in this order,\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	// The open item of the implementer's result is a defect linked to the
	// item, which nothing plans yet.
	_, listed, _ := r.nightshift("item", "list", "demo", "--state", "new")
	if lines := strings.Split(strings.TrimSpace(listed), "\n"); len(lines) != 1 || !strings.HasPrefix(lines[0], "#2 demo new") || !strings.HasSuffix(lines[0], "Greeting in French") {
		t.Errorf("item list --state new printed %q, want the one item 2 titled after the open item", listed)
	}
	child, err := r.d.Items().Get(t.Context(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if child.Kind != item.KindDefect || child.Parent != n {
		t.Errorf("item 2 is a %s with the parent %v, want a defect linked to item %d", child.Kind, child.Parent, n)
	}
	if got := sessionsBy(f.hub); got[session.RoleImplementer] != 1 || got[session.RoleReviewer] != 1 {
		t.Errorf("the hub holds the sessions %v, want one implementer and one reviewer", got)
	}
	f.noApproval(t, approver)
}

func TestDaemon_TakesAThirdObjectionToThePersonWhoSidesWithTheImplementer(t *testing.T) {
	t.Parallel()
	f := newImplFlow(t, "")
	// objection is the reviewer's answer number k: a finding at a line of
	// a file.
	objection := func(k int) sessiontest.Turn {
		return sessiontest.Turn{Text: fmt.Sprintf(`{"verdict":"object","findings":[{"text":"Objection %d","file":"api/greet.go","line":%d}]}`, k, k)}
	}
	f.faux.Script(t, objection(1))
	for k := 2; k <= 3; k++ {
		data, err := json.Marshal([]sessiontest.Turn{objection(k)})
		if err != nil {
			t.Fatal(err)
		}
		f.leave(t, fmt.Sprintf("reviews-%d.json", k), string(data))
	}
	// A rework fixes the finding it was given, says so, and the review of
	// the version it pushes objects to something else.
	f.reworks(t, `echo "// fix $k" >> api/greet.go
id=$(sed -n 's/.*"id":"\([^"]*\)".*/\1/p' "$findings")
printf '{"skill":"af-impl","mode":"rework","outcome":"reworked","replies":[{"id":"%s","action":"fixed","text":"Fixed objection %s"}],"open_items":[]}' "$id" "$k" > "$rec/result"
cp "$impl/reviews-$((k + 1)).json" @faux@/script.json`)
	r := f.implements(t)
	approver := len(f.hub.Bearing(f.approver))
	n, thread, rec := f.ready(t, r)

	id := waitingOn(t, r, n, review.KindDisagreement)
	failed := "failed: reviewer objects: 1 findings\nObjection "
	if got, want := checksOf(f.hub, rec.Change, review.CheckName), (map[int]string{2: failed + "1", 3: failed + "2", 4: failed + "3"}); !reflect.DeepEqual(got, want) {
		t.Errorf("before the answer the hub holds the results %v of the check %s, want %v", got, review.CheckName, want)
	}
	code, shown, stderr := r.nightshift("decision", "show", id)
	if code != 0 {
		t.Fatalf("decision show exit code = %d (stderr %q)", code, stderr)
	}
	for _, want := range []string{
		"decision " + id + " (" + review.KindDisagreement + ") open\n",
		fmt.Sprintf("The reviewer objected to item %d 3 times.", n),
		"api/greet.go:3: Objection 3\n",
		"api/greet.go:1: Objection 1\n  fixed: Fixed objection 1\n",
		"api/greet.go:2: Objection 2\n  fixed: Fixed objection 2\n",
	} {
		if !strings.Contains(shown, want) {
			t.Errorf("decision show printed\n%s\nwant it to hold %q", shown, want)
		}
	}
	// Each rework was given the finding of the review before it.
	var given []string
	for _, call := range f.claude.Calls(t) {
		if findings := call.Record("findings"); findings != "" {
			given = append(given, findings)
		}
	}
	if len(given) != 2 || !strings.Contains(given[0], `"source":"review","text":"Objection 1","file":"api/greet.go","line":1`) ||
		!strings.Contains(given[1], `"source":"review","text":"Objection 2","file":"api/greet.go","line":2`) {
		t.Errorf("the reworks were given the findings files %q, want one with the first objection and one with the second", given)
	}

	if code, _, stderr := r.nightshift("decide", id, "--option", review.OptionImplementer); code != 0 {
		t.Fatalf("decide exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	itemReaches(t, r, n, item.StateLanding)

	owned := "passed: passed by the owner's decision: side_with_implementer"
	if got, want := checksOf(f.hub, rec.Change, review.CheckName), (map[int]string{2: failed + "1", 3: failed + "2", 4: owned}); !reflect.DeepEqual(got, want) {
		t.Errorf("the hub holds the results %v of the check %s, want %v", got, review.CheckName, want)
	}
	if c, _ := f.hub.Change("demo", rec.Change); c.State != "open" || c.Version != 4 {
		t.Errorf("the hub's change is %s at version %d, want open at version 4", c.State, c.Version)
	}
	if _, shown, _ := r.nightshift("decision", "show", id); !strings.Contains(shown, "decision "+id+" ("+review.KindDisagreement+") answered\n") ||
		!strings.Contains(shown, ": "+review.OptionImplementer+"\n") {
		t.Errorf("decision show printed\n%s\nwant the decision answered with %s", shown, review.OptionImplementer)
	}
	lines := threadLines(t, r, thread)
	var replies, answers []string
	for _, line := range lines {
		switch kind, text, _ := strings.Cut(line, " "); kind {
		case "reply":
			replies = append(replies, text)
		case "decision_answered":
			answers = append(answers, text)
		}
	}
	wantReplies := []string{
		fmt.Sprintf("review-%d-2-1 fixed: Fixed objection 1", rec.Change),
		fmt.Sprintf("review-%d-3-1 fixed: Fixed objection 2", rec.Change),
	}
	if !slices.Equal(replies, wantReplies) {
		t.Errorf("the thread's replies are %q, want %q", replies, wantReplies)
	}
	if len(answers) != 1 || !strings.Contains(answers[0], review.OptionImplementer) {
		t.Errorf("the thread's answers are %q, want the one that sides with the implementer", answers)
	}
	if got := sessionsBy(f.hub); got[session.RoleImplementer] != 3 || got[session.RoleReviewer] != 3 {
		t.Errorf("the hub holds the sessions %v, want three implementers and three reviewers", got)
	}
	f.noApproval(t, approver)
}

func TestDaemon_RestoresTheExpiredForkOfABlockedItemAndReworksIt(t *testing.T) {
	t.Parallel()
	f := newImplFlow(t, "")
	f.hub.SetPolicy("demo", hubtest.Policy{Rules: []hubtest.Rule{
		{Name: "nightshift-1", Paths: []string{"secrets/**"}, Require: hubtest.Requirement{Block: true}}}})
	// The implementer adds a file on a blocked path, and removes it when
	// it is sent back. No review of the flow comes to a verdict: the
	// reviewer's provider has nothing to answer with, so the item stays
	// where the gate left it.
	f.leave(t, "first.sh", "mkdir -p secrets\necho key > secrets/key.pem\n")
	f.reworks(t, `git rm -q secrets/key.pem
id=$(sed -n 's/.*"id":"\([^"]*\)".*/\1/p' "$findings")
printf '{"skill":"af-impl","mode":"rework","outcome":"reworked","replies":[{"id":"%s","action":"fixed","text":"Dropped the key file"}],"open_items":[]}' "$id" > "$rec/result"`)
	r := f.implements(t)
	n, thread, first := f.ready(t, r)

	id := waitingOn(t, r, n, impl.KindBlocked)
	_, shown, _ := r.nightshift("decision", "show", id)
	for _, want := range []string{"rule nightshift-1 blocks", "evidence: rule nightshift-1: secrets/key.pem\n"} {
		if !strings.Contains(shown, want) {
			t.Errorf("decision show printed\n%s\nwant it to hold %q", shown, want)
		}
	}
	if checks, runs := f.hub.Checks("demo", first.Change), f.speca.Runs(t); len(checks) != 0 || len(runs) != 0 {
		t.Errorf("the blocked version has the check results %+v and the gate ran %d times, want neither", checks, len(runs))
	}

	f.hub.ExpireFork(t, first.Fork)
	if code, _, stderr := r.nightshift("decide", id, "--option", impl.OptionRevise, "--comment", "drop the key file"); code != 0 {
		t.Fatalf("decide exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	itemReaches(t, r, n, item.StateReviewing)

	now, err := r.d.Changes().Get(t.Context(), n)
	if err != nil {
		t.Fatal(err)
	}
	if now.Fork != forkOf(n)+"-2" || now.Change == first.Change || now.Change == 0 {
		t.Fatalf("the item has the fork %s and the change %d, want the fork %s-2 and a change that is not %d", now.Fork, now.Change, forkOf(n), first.Change)
	}
	if old, _ := f.hub.Change("demo", first.Change); old.State != "abandoned" || len(f.hub.Checks("demo", first.Change)) != 0 {
		t.Errorf("the first change is %s with the check results %+v, want it abandoned with none", old.State, f.hub.Checks("demo", first.Change))
	}
	c, _ := f.hub.Change("demo", now.Change)
	if c.State != "open" || c.Source.WorkspaceSlug != now.Fork {
		t.Errorf("the new change is %s from %s, want it open from %s", c.State, c.Source.WorkspaceSlug, now.Fork)
	}
	if got, want := checksOf(f.hub, now.Change, gate.CheckName), (map[int]string{c.Version: "passed: " + gateSummary}); !reflect.DeepEqual(got, want) || c.Version != 2 {
		t.Errorf("the new change is at version %d with the results %v of the check %s, want %v on its version 2", c.Version, got, gate.CheckName, want)
	}
	if runs := f.speca.Runs(t); len(runs) != 1 || runs[0].Head != c.HeadSHA {
		t.Errorf("the fake speca ran as %+v, want one run at the head %s of the reworked version", runs, c.HeadSHA)
	}
	lines := threadLines(t, r, thread)
	restored := fmt.Sprintf("fork_restored fork expired: change demo#%d continues as demo#%d", first.Change, now.Change)
	answered := false
	for _, line := range lines {
		answered = answered || strings.HasPrefix(line, "decision_answered ") && strings.Contains(line, impl.OptionRevise) && strings.Contains(line, "drop the key file")
	}
	if !slices.Contains(lines, restored) || !answered {
		t.Errorf("thread show printed the entries\n%s\nwant the answer revise with its comment and %q", strings.Join(lines, "\n"), restored)
	}
	if _, shown, _ := r.nightshift("decision", "show", id); !strings.Contains(shown, "decision "+id+" ("+impl.KindBlocked+") answered\n") {
		t.Errorf("decision show printed\n%s\nwant the blocked decision answered", shown)
	}
	// The rework was given the person's comment as a binding finding.
	var given []string
	for _, call := range f.claude.Calls(t) {
		if findings := call.Record("findings"); findings != "" {
			given = append(given, findings)
		}
	}
	want := `[{"id":"blocked-` + id + `","source":"person","text":"drop the key file","binding":true}]`
	if len(given) != 1 || given[0] != want {
		t.Errorf("the reworks were given the findings files %q, want the one %s", given, want)
	}
	// The key file is gone from the version that was gated.
	if _, err := r.d.Hub().File(t.Context(), "demo", c.HeadSHA, "secrets/key.pem"); err == nil {
		t.Error("the reworked version still holds secrets/key.pem")
	}
	if it, err := r.d.Items().Get(t.Context(), n); err != nil || it.State != item.StateReviewing {
		t.Errorf("the item is %s (%v), want it to stay reviewing", it.State, err)
	}
}

// landsItems starts a daemon on w's files that lands its items and plans,
// implements and verifies none, with demo registered: the test walks its
// items up to landing, and finds them in verifying once landed.
func landsItems(t *testing.T, w hubWorkspace) *runningDaemon {
	t.Helper()
	r := startDaemon(t, w.files, daemon.Env{NoPlanSteps: true, NoImplSteps: true, NoPublishSteps: true, PassInterval: passInterval})
	registerWorkspace(t, r, "demo")
	return r
}

// landingItem creates an item of demo through the client and gives it a
// change recorded as the planning records one: a fork made by
// EnsureFork, whose branch holds the files of the first of versions, and
// a draft change opened by OpenDraft with the session session, then
// opened as the implementation opens it, on the fake hub h. Each further map of versions is
// one more commit, a version of the change. nightshift-gate and
// nightshift-review are reported passed on the last version, and the
// item is walked to landing. It returns the item's number, its thread's
// id and its change.
func landingItem(t *testing.T, r *runningDaemon, h *hubtest.Hub, session string, versions ...map[string]string) (int64, string, change.Record) {
	t.Helper()
	code, stdout, stderr := r.nightshift("item", "new", "demo", "--text", "Greet the person")
	if code != 0 {
		t.Fatalf("item new exit code = %d (stderr %q)", code, stderr)
	}
	number, _, _ := strings.Cut(strings.TrimPrefix(stdout, "item "), "\n")
	n, err := strconv.ParseInt(number, 10, 64)
	if err != nil {
		t.Fatalf("item new printed %q, want the item's number", stdout)
	}
	_, thread := threadOf(t, stdout, number)
	return n, thread, changeToLanding(t, r, h, n, session, versions...)
}

// changeToLanding gives the item n a change as landingItem does and walks
// it to landing, and returns the change.
func changeToLanding(t *testing.T, r *runningDaemon, h *hubtest.Hub, n int64, session string, versions ...map[string]string) change.Record {
	t.Helper()
	ctx := t.Context()
	rec, err := r.d.Changes().EnsureFork(ctx, n)
	if err != nil {
		t.Fatalf("EnsureFork: %v", err)
	}
	client := r.d.Hub()
	repo := h.Repository("acme", rec.Fork)
	repo.AddCommitTo(t, rec.Branch, versions[0], "Greet")
	if rec, err = r.d.Changes().OpenDraft(ctx, n, "Greet the person", "Because the person asked", session); err != nil {
		t.Fatalf("OpenDraft: %v", err)
	}
	if _, err := client.SetChangeState(ctx, "demo", rec.Change, hub.ChangeOpen); err != nil {
		t.Fatalf("opening the change: %v", err)
	}
	for _, files := range versions[1:] {
		repo.AddCommitTo(t, rec.Branch, files, "Greet more")
	}
	ch, err := client.Change(ctx, "demo", rec.Change)
	if err != nil || ch.Version != len(versions) {
		t.Fatalf("the change is %+v (%v), want it at version %d", ch, err, len(versions))
	}
	for _, check := range []string{gate.CheckName, review.CheckName} {
		if err := client.ReportCheck(ctx, "demo", rec.Change, check, hub.CheckPassed, ch.Version, ""); err != nil {
			t.Fatalf("reporting %s: %v", check, err)
		}
	}
	for _, state := range []string{item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding} {
		if _, err := r.d.Items().Transition(ctx, n, state, ""); err != nil {
			t.Fatalf("moving item %d to %s: %v", n, state, err)
		}
	}
	return rec
}

// verifyingItem is landingItem with the change landed on demo's main, as
// a land does, and the item walked on to verifying, for a daemon started
// with NoLandSteps, whose step would otherwise land the change itself. It
// returns the item's number, its thread's id, its change and the landed
// commit.
func verifyingItem(t *testing.T, r *runningDaemon, h *hubtest.Hub, versions ...map[string]string) (int64, string, change.Record, string) {
	t.Helper()
	n, thread, rec := landingItem(t, r, h, "", versions...)
	return n, thread, rec, landedItem(t, r, h, n, rec)
}

// landedItem lands the change rec of the item n, in landing, on demo's
// main, as a land does, and walks the item on to verifying; it returns the
// landed commit.
func landedItem(t *testing.T, r *runningDaemon, h *hubtest.Hub, n int64, rec change.Record) string {
	t.Helper()
	landed := h.LandOnDefault(t, "demo", rec.Change)
	if _, err := r.d.Items().Transition(t.Context(), n, item.StateVerifying, ""); err != nil {
		t.Fatalf("moving item %d to verifying: %v", n, err)
	}
	return landed
}

// spent records a completed implementer session of the item n of demo
// that counted tokens input, cache-creation and output tokens, with cache
// reads beside them, as the session service records one.
func spent(t *testing.T, r *runningDaemon, n, tokens int64) {
	t.Helper()
	err := r.d.Log().Tx(t.Context(), func(tx *event.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO sessions (id, item, workspace, fork, role, model, step, status,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, started_at)
			VALUES (?, ?, 'demo', ?, 'implementer', 'sonnet', 'implement', 'completed', ?, ?, ?, ?, ?)`,
			fmt.Sprintf("s-%d", n), n, forkOf(n), tokens-2*(tokens/10), tokens/10, tokens/10, 10*tokens, time.Now().UnixNano())
		return err
	})
	if err != nil {
		t.Fatalf("recording a session of item %d: %v", n, err)
	}
}

// itemShows waits until `nightshift item show <n>` prints every one of
// want, and returns what it printed.
func itemShows(t *testing.T, r *runningDaemon, n int64, want ...string) string {
	t.Helper()
	var shown string
	eventually(t, r, fmt.Sprintf("item show %d to print %q", n, want), func() bool {
		_, shown, _ = r.nightshift("item", "show", strconv.FormatInt(n, 10))
		for _, w := range want {
			if !strings.Contains(shown, w) {
				return false
			}
		}
		return true
	})
	return shown
}

// landBodies is the body of each land request the hub saw for the change
// number of demo, in order.
func landBodies(t *testing.T, h *hubtest.Hub, number int64) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, req := range h.LandRequests("demo", number) {
		out = append(out, req.JSON(t))
	}
	return out
}

func TestDaemon_LandsAReviewedChangeAndHoldsTheNextInARedWorkspace(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	r := landsItems(t, w)
	mark := len(w.hub.Requests())
	first, thread, rec := landingItem(t, r, w.hub, "s-1",
		map[string]string{"api/greet.go": "package api\n"}, map[string]string{"api/greet.go": "package api // hello\n"})

	itemShows(t, r, first, "state: "+item.StateVerifying)
	if got, want := checksOf(w.hub, rec.Change, "nightshift-release"), (map[int]string{2: "passed: conditions hold"}); !reflect.DeepEqual(got, want) {
		t.Errorf("the hub holds nightshift-release as %v, want %v", got, want)
	}
	var order []string
	for _, req := range w.hub.Requests()[mark:] {
		switch {
		case req.Method == http.MethodPost && req.Path == "/api/v1/workspaces/demo/sync":
			order = append(order, "sync")
		case req.Method == http.MethodPut && strings.HasSuffix(req.Path, fmt.Sprintf("/changes/%d/checks/nightshift-release", rec.Change)):
			order = append(order, "check")
		case req.Method == http.MethodPost && strings.HasSuffix(req.Path, fmt.Sprintf("/changes/%d/land", rec.Change)):
			order = append(order, "land")
		}
	}
	if !slices.Equal(order, []string{"sync", "check", "land"}) {
		t.Errorf("the hub saw %v for the item, want sync, check, land", order)
	}
	if got, want := landBodies(t, w.hub, rec.Change), []map[string]any{{"expected_version": float64(2), "session_id": "s-1"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("the land requests' bodies are %v, want %v", got, want)
	}
	landed, _ := w.hub.Change("demo", rec.Change)
	if want := "land land of version 2: landed as " + landed.HeadSHA; !slices.Contains(threadLines(t, r, thread), want) {
		t.Errorf("thread show printed\n%s\nwant the entry %q", strings.Join(threadLines(t, r, thread), "\n"), want)
	}

	if err := r.d.Workspaces().SetState(t.Context(), "demo", workspace.Red); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	second, _, next := landingItem(t, r, w.hub, "s-2", map[string]string{"api/hello.go": "package api\n"})
	itemShows(t, r, second, "state: "+item.StateLanding, "workspace red")
	// The step of the item runs at every pass, and lands nothing.
	time.Sleep(5 * passInterval)
	if got := w.hub.LandRequests("demo", next.Change); len(got) != 0 {
		t.Errorf("the hub saw %d land requests for the item of the red workspace, want none", len(got))
	}
	itemShows(t, r, second, "state: "+item.StateLanding, "workspace red")
}

func TestDaemon_LandsAChangeOnASensitivePathOnceThePersonApprovesIt(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	w.hub.SetPolicy("demo", hubtest.Policy{
		Default: hubtest.Requirement{Checks: policy.Checks, FreshChecks: true},
		Rules: []hubtest.Rule{{Name: "nightshift-1", Paths: []string{"deploy/**"},
			Require: hubtest.Requirement{Approvals: 1, Checks: policy.Checks, FreshChecks: true}}},
	})
	r := landsItems(t, w)
	n, _, rec := landingItem(t, r, w.hub, "",
		map[string]string{"api/greet.go": "package api\n"}, map[string]string{"deploy/config.yaml": "port: 8080\n"})

	id := waitingOn(t, r, n, land.KindApproval)
	_, shown, _ := r.nightshift("decision", "show", id)
	for _, want := range []string{
		"evidence: rule nightshift-1: deploy/config.yaml\n", "option approve: ", "option reject: ", "(comment required)\n", "option abandon: ",
	} {
		if !strings.Contains(shown, want) {
			t.Errorf("decision show printed\n%s\nwant it to hold %q", shown, want)
		}
	}
	if code, _, stderr := r.nightshift("decide", id, "--option", land.OptionApprove); code != 0 {
		t.Fatalf("decide exit code = %d, want 0 (stderr %q)", code, stderr)
	}

	itemShows(t, r, n, "state: "+item.StateVerifying, "waiting on: nothing")
	if got, want := w.hub.Approvals("demo", rec.Change), []hubtest.Approval{{Credential: w.approver, Verdict: "approve", Version: 2}}; !reflect.DeepEqual(got, want) {
		t.Errorf("the hub holds the verdicts %+v, want %+v", got, want)
	}
	want := map[string]any{"expected_version": float64(2)}
	if got := landBodies(t, w.hub, rec.Change); len(got) != 2 || !reflect.DeepEqual(got[0], want) || !reflect.DeepEqual(got[1], want) {
		t.Errorf("the land requests' bodies are %v, want two of %v", got, want)
	}
	// The release check passed on version 2 is not reported again for
	// the second land of that version.
	if got := w.hub.Sent(http.MethodPut, "/checks/nightshift-release"); len(got) != 1 {
		t.Errorf("the hub saw %d reports of nightshift-release, want 1", len(got))
	}
}

func TestDaemon_HoldsAWorkspaceWhosePolicyLostTheChecksUntilThePersonAdoptsThem(t *testing.T) {
	t.Parallel()
	table, docs := notifyScript(t)
	w := withWorkspaceConfig(t, "demo", table)
	r := landsItems(t, w)
	replaced := w.hub.ReplacePolicy("demo", hubtest.Policy{})
	n, _, rec := landingItem(t, r, w.hub, "", map[string]string{"api/greet.go": "package api\n"})

	eventually(t, r, "demo to be held", func() bool {
		_, shown, _ := r.nightshift("workspace", "show", "demo")
		return strings.HasPrefix(shown, "demo: held\n")
	})
	itemShows(t, r, n, "state: "+item.StateLanding, "workspace held")
	var held []map[string]any
	eventually(t, r, "the notify command to be told workspace_held", func() bool {
		held = nil
		for _, doc := range notified(t, docs) {
			if doc["event"] == land.EventWorkspaceHeld {
				held = append(held, doc)
			}
		}
		return len(held) > 0
	})
	if len(held) != 1 || held[0]["workspace"] != "demo" {
		t.Errorf("the notify command was told %v, want one workspace_held of demo", held)
	}
	var id string
	for _, d := range openDecisions(t, r) {
		if d.Kind == land.KindPolicy && d.Item == 0 {
			id = strconv.FormatInt(d.ID, 10)
		}
	}
	if _, stdout, _ := r.nightshift("inbox", "--action"); id == "" || !strings.Contains(stdout, "\n"+id+" policy demo The policy of demo ") {
		t.Fatalf("inbox --action printed\n%s\nwant the policy decision of demo", stdout)
	}
	if got := w.hub.LandRequests("demo", rec.Change); len(got) != 0 {
		t.Errorf("the hub saw %d land requests before the policy was written, want none", len(got))
	}

	if code, _, stderr := r.nightshift("decide", id, "--option", land.OptionAdopt); code != 0 {
		t.Fatalf("decide exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	itemShows(t, r, n, "state: "+item.StateVerifying)
	p := w.hub.Policy("demo")
	doc := policy.Document{Revision: p.Revision, Default: policy.Requirement{Checks: p.Default.Checks, FreshChecks: p.Default.FreshChecks}}
	if p.Revision != replaced+1 || len(policy.Missing(doc)) != 0 {
		t.Errorf("the hub's policy is at revision %d with default %+v, want revision %d requiring the three checks", p.Revision, p.Default, replaced+1)
	}
	if _, shown, _ := r.nightshift("workspace", "show", "demo"); !strings.HasPrefix(shown, "demo: green\n") {
		t.Errorf("workspace show printed %q, want demo: green", shown)
	}
}

func TestDaemon_VerifiesALandedChangeAndPublishesItToOrigin(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	r := startDaemon(t, w.files, daemon.Env{NoPlanSteps: true, NoImplSteps: true, NoLandSteps: true, PassInterval: passInterval})
	registerWorkspace(t, r, "demo")
	// The health command writes down the commit its clone is at.
	out := filepath.Join(t.TempDir(), "out")
	health := "git rev-parse HEAD > '" + out + "'"
	if _, err := r.d.Workspaces().Set(t.Context(), "demo", workspace.Settings{HealthCommand: &health}); err != nil {
		t.Fatalf("setting the health command: %v", err)
	}
	n, thread, rec := landingItem(t, r, w.hub, "", map[string]string{"api/greet.go": "package api\n"})
	spent(t, r, n, 1500)
	landed := landedItem(t, r, w.hub, n, rec)

	itemShows(t, r, n, "state: "+item.StateDone)
	if got, err := os.ReadFile(out); err != nil || strings.TrimSpace(string(got)) != landed {
		t.Errorf("the health command wrote %q (%v), want the landed commit %s", got, err, landed)
	}
	if got := w.hub.OriginHead("demo"); got != landed {
		t.Errorf("origin's head of demo is %s, want the landed commit %s", got, landed)
	}
	if got := w.hub.Sent(http.MethodPost, "/api/v1/workspaces/demo/branches/main/push"); len(got) != 1 {
		t.Errorf("the hub saw %d pushes, want 1", len(got))
	}
	if _, stdout, _ := r.nightshift("inbox", "--unread"); !strings.Contains(stdout, fmt.Sprintf("\n%s demo item %d ", thread, n)) {
		t.Errorf("inbox --unread printed %q, want the line of thread %s", stdout, thread)
	}
	want := []string{
		"health health command passed on " + landed,
		"push push of main to origin: pushed",
		fmt.Sprintf("published change %d is on origin as %s; 1500 tokens spent", rec.Change, landed),
	}
	// The entry published follows the move to done.
	eventually(t, r, "the entries health, push and published", func() bool { return inOrder(threadLines(t, r, thread), want) })
	if _, shown, _ := r.nightshift("workspace", "show", "demo"); !strings.HasPrefix(shown, "demo: green\n") {
		t.Errorf("workspace show printed %q, want demo: green", shown)
	}
}

// originRequests is "push" or "sync" for each push and sync of demo the
// hub h saw, in order.
func originRequests(h *hubtest.Hub) []string {
	var out []string
	for _, req := range h.Requests() {
		switch {
		case req.Method == http.MethodPost && req.Path == "/api/v1/workspaces/demo/branches/main/push":
			out = append(out, "push")
		case req.Method == http.MethodPost && req.Path == "/api/v1/workspaces/demo/sync":
			out = append(out, "sync")
		}
	}
	return out
}

func TestDaemon_HoldsAWorkspaceWhoseOriginRefusesThePushUntilThePersonRetries(t *testing.T) {
	t.Parallel()
	table, docs := notifyScript(t)
	w := withWorkspaceConfig(t, "demo", table)
	// Origin refuses every push by a branch rule until the person lifts it.
	w.hub.SetError(hubtest.RoutePush, &hubtest.ErrorAnswer{
		Status: http.StatusUnprocessableEntity, Name: "origin_rejected", Message: "protected branch hook declined"})
	r := startDaemon(t, w.files, daemon.Env{NoPlanSteps: true, NoImplSteps: true, NoLandSteps: true, PassInterval: passInterval})
	registerWorkspace(t, r, "demo")
	// The registration syncs the workspace once.
	mark := len(originRequests(w.hub))
	n, thread, _, _ := verifyingItem(t, r, w.hub, map[string]string{"api/greet.go": "package api\n"})

	eventually(t, r, "demo to be held", func() bool {
		_, shown, _ := r.nightshift("workspace", "show", "demo")
		return strings.HasPrefix(shown, "demo: held\n")
	})
	id := waitingOn(t, r, n, publish.KindOrigin)
	if _, stdout, _ := r.nightshift("inbox", "--action"); strings.Count(stdout, " "+publish.KindOrigin+" demo ") != 1 {
		t.Errorf("inbox --action printed\n%s\nwant one origin decision", stdout)
	}
	_, shown, _ := r.nightshift("decision", "show", id)
	for _, want := range []string{"protected branch hook declined", "option retry: "} {
		if !strings.Contains(shown, want) {
			t.Errorf("decision show printed\n%s\nwant it to hold %q", shown, want)
		}
	}
	if strings.Count(shown, "option ") != 1 {
		t.Errorf("decision show printed\n%s\nwant the one option retry", shown)
	}
	var held []map[string]any
	eventually(t, r, "the notify command to be told workspace_held", func() bool {
		held = nil
		for _, doc := range notified(t, docs) {
			if doc["event"] == land.EventWorkspaceHeld {
				held = append(held, doc)
			}
		}
		return len(held) > 0
	})
	if len(held) != 1 || held[0]["workspace"] != "demo" {
		t.Errorf("the notify command was told %v, want one workspace_held of demo", held)
	}

	// The person lifts the rule, and origin is ahead of nothing the hub
	// lacks.
	w.hub.SetError(hubtest.RoutePush, nil)
	w.hub.UpdateWorkspace("demo", func(ws *hubtest.Workspace) { ws.Branches = []hubtest.SyncBranch{{Name: "main", Result: "ahead"}} })
	if code, _, stderr := r.nightshift("decide", id, "--option", publish.OptionRetry); code != 0 {
		t.Fatalf("decide exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	decided := time.Now()

	itemShows(t, r, n, "state: "+item.StateDone)
	if _, shown, _ := r.nightshift("workspace", "show", "demo"); !strings.HasPrefix(shown, "demo: green\n") {
		t.Errorf("workspace show printed %q, want demo: green", shown)
	}
	if took := time.Since(decided); took > 5*time.Second {
		t.Errorf("the item was done %s after the answer, want within 5s", took)
	}
	if got, want := originRequests(w.hub)[mark:], []string{"push", "sync", "push", "push"}; !slices.Equal(got, want) {
		t.Errorf("the hub saw %v, want %v", got, want)
	}
	var pushes []string
	for _, line := range threadLines(t, r, thread) {
		if strings.HasPrefix(line, "push ") {
			pushes = append(pushes, line)
		}
	}
	if len(pushes) == 0 || pushes[len(pushes)-1] != "push push of main to origin: up_to_date" {
		t.Errorf("the item's thread holds the push entries %q, want the last up_to_date", pushes)
	}
	for _, d := range openDecisions(t, r) {
		if d.Kind == publish.KindOrigin {
			t.Errorf("the origin decision %d is open, want none", d.ID)
		}
	}
}

// repairScript is the fake claude of the repairing flow, with the files
// under @dir@. For a prompt with --number it plans, writing the package
// under @dir@/plan into .specs; for one with --rework it repairs, leaving
// the findings file in its record as "findings", adding FIXED.md, which
// does not remove what breaks main, and replying to the first finding;
// for any other it implements, copying @dir@/tree into its clone. Each
// time it commits, pushes the branch checked out and writes the result
// file the prompt names.
const repairScript = `set -e
dir=@dir@
echo '{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":100,"output_tokens":50,"cache_creation_input_tokens":20,"cache_read_input_tokens":900}}}'
result=$(arg result)
number=$(arg number || true)
findings=$(arg rework || true)
if [ -n "$number" ]; then
	cp -R "$dir/plan/." .
	out='{"skill":"af-spec","mode":"unattended","outcome":"written"}'
elif [ -n "$findings" ]; then
	cp "$findings" "$rec/findings"
	echo "fixed" > FIXED.md
	id=$(sed -n 's/.*"id":"\([^"]*\)".*/\1/p' "$findings")
	out=$(printf '{"skill":"af-impl","mode":"rework","outcome":"reworked","replies":[{"id":"%s","action":"fixed","text":"Repaired main"}],"open_items":[]}' "$id")
else
	cp -R "$dir/tree/." .
	out='{"skill":"af-impl","mode":"no_merge","outcome":"complete"}'
fi
git add -A
git commit -q -m "Work on the item"
git push -q origin HEAD 2> "$rec/push.err"
printf '%s' "$out" > "$result"
echo '{"type":"result","is_error":false,"result":"done"}'`

func TestDaemon_RepairsAMainBranchALandingBrokeOnceAndThenRevertsTheLanding(t *testing.T) {
	t.Parallel()
	table, docs := notifyScript(t)
	f := newSessionFlow(t, 0, table)
	speca := gatetest.WriteSpeca(t, t.TempDir())
	speca.Print(t, gatetest.Pass(gateSummary))
	packages, err := planPackages()
	if err != nil {
		t.Fatalf("building the planner's packages: %v", err)
	}
	f.repo.AddCommit(t, packages["01"], "Add the package 01_a")
	// demo lands every change on main, so that a repair lands on top of
	// what broke it.
	f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) { w.LandsOnDefault = true })
	dir := t.TempDir()
	leave := func(name, content string) {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range packages["02/0"] {
		leave("plan/"+name, content)
	}
	// The package as the plan made it, with its task done, and the change
	// that breaks main: the file the health command refuses.
	done := impltest.Package{ID: "02", Name: "greeting", Intent: planIntent, Paths: "deploy/config.yaml api/greet.go"}.Finished()
	for name, content := range done.Files(t) {
		leave("tree/"+name, content)
	}
	leave("tree/api/greet.go", "package api\n")
	leave("tree/BROKEN", "broken\n")
	f.claude.Script(t, strings.ReplaceAll(repairScript, "@dir@", "'"+dir+"'"))
	f.faux.Script(t, agrees)
	r := startDaemon(t, f.files, daemon.Env{
		HelperEnv:    append(sessiontest.Env(sessiontest.PathWith(speca.Dir(), f.claude.Bin())), f.faux.Env()),
		SessionGrace: 200 * time.Millisecond,
		PassInterval: passInterval,
	})
	if code, _, stderr := r.nightshift("workspace", "add", "demo", "--health", "test ! -f BROKEN", "--adopt-policy"); code != 0 {
		t.Fatalf("workspace add exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	code, stdout, stderr := r.nightshift("item", "new", "demo", "--kind", "defect", "--text", "Greet the person", "--no-plan-approval")
	if code != 0 {
		t.Fatalf("item new exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	_, thread := threadOf(t, stdout, "1")
	const n, repair = int64(1), int64(2)

	// The item's land waits until the daily limit is down to one token, so
	// that the repair's sessions start under it.
	var rec change.Record
	eventually(t, r, "the item's change", func() bool {
		rec, err = r.d.Changes().Get(t.Context(), n)
		return err == nil && rec.Change != 0
	})
	release := make(chan struct{})
	f.hub.ScriptLand("demo", rec.Change, hubtest.LandAnswer{Status: http.StatusOK, Attempt: &hubtest.Attempt{Status: "landed"}, Hold: release})
	itemReaches(t, r, n, item.StateLanding)
	if code, _, stderr := r.nightshift("workspace", "set", "demo", "--daily-tokens", "1"); code != 0 {
		t.Fatalf("workspace set exit code = %d (stderr %q)", code, stderr)
	}
	limited := time.Now()
	close(release)

	shown := itemShows(t, r, n, "state: "+item.StateAwaitingApproval, "waiting on: "+plan.DecisionKind+" decision ")
	landed, _ := f.hub.Change("demo", rec.Change)
	repairRec, err := r.d.Changes().Get(t.Context(), repair)
	if err != nil {
		t.Fatalf("the repair item's change: %v", err)
	}
	changes := map[int64]hubtest.Change{}
	var reverting []hubtest.Change
	for _, c := range f.hub.Changes("demo") {
		changes[c.Number] = c
		if c.Reverts != 0 {
			reverting = append(reverting, c)
		}
	}
	if c := changes[repairRec.Change]; c.State != "landed" {
		t.Errorf("the repair's change %d is %q, want landed", repairRec.Change, c.State)
	}
	if len(reverting) != 2 || reverting[0].Reverts != repairRec.Change || reverting[1].Reverts != rec.Change {
		t.Errorf("the hub holds the reverting changes %+v, want one of the repair's change %d and then one of the item's %d",
			reverting, repairRec.Change, rec.Change)
	}
	for _, c := range reverting {
		if c.State != "landed" {
			t.Errorf("the reverting change %d is %q, want landed", c.Number, c.State)
		}
		for _, name := range []string{gate.CheckName, review.CheckName, land.ReleaseCheck} {
			if got, want := checksOf(f.hub, c.Number, name), (map[int]string{1: "passed: revert after failed health command on " + landed.LandedSHA}); !reflect.DeepEqual(got, want) {
				t.Errorf("the reverting change %d has the results %v of %s, want %v", c.Number, got, name, want)
			}
		}
	}
	if _, shown, _ := r.nightshift("workspace", "show", "demo"); !strings.HasPrefix(shown, "demo: green\n") {
		t.Errorf("workspace show printed %q, want demo: green", shown)
	}
	itemShows(t, r, repair, "state: "+item.StateAbandoned, "parent: item 1\n")
	id := waitingOn(t, r, n, plan.DecisionKind)
	if !strings.Contains(shown, "waiting on: "+plan.DecisionKind+" decision "+id+":") {
		t.Errorf("item show printed\n%s\nwant it to wait on the plan decision %s", shown, id)
	}
	if _, shown, _ := r.nightshift("decision", "show", id); !strings.Contains(shown, "evidence: health command output") {
		t.Errorf("decision show printed\n%s\nwant the evidence health command output", shown)
	}
	kinds := map[string]int{}
	for _, line := range threadLines(t, r, thread) {
		kind, _, _ := strings.Cut(line, " ")
		kinds[kind]++
	}
	if kinds["repair"] != 1 || kinds["revert"] != 1 {
		t.Errorf("the item's thread holds %d repair and %d revert entries, want one of each", kinds["repair"], kinds["revert"])
	}
	var red []map[string]any
	for _, doc := range notified(t, docs) {
		if doc["event"] == health.EventWorkspaceRed {
			red = append(red, doc)
		}
	}
	if len(red) != 1 || red[0]["item"] != float64(n) {
		t.Errorf("the notify command was told the workspace_red events %v, want one of item %d", red, n)
	}
	if got := f.hub.Sent(http.MethodPost, "/branches/main/push"); len(got) != 0 {
		t.Errorf("the hub saw %d pushes, want none: demo was red, and then nothing was left to publish", len(got))
	}
	started, err := r.d.Sessions().Started(t.Context(), repair, limited, session.RoleImplementer)
	if err != nil || len(started) != 1 {
		t.Errorf("the repair item started the implementer sessions %+v (%v) under the daily limit, want one", started, err)
	}
}

// noteOf gives item n the note text through the client, and fails the
// test unless the client prints the note's id id.
func noteOf(t *testing.T, r *runningDaemon, n int64, id int, text string) {
	t.Helper()
	code, stdout, stderr := r.nightshift("item", "note", strconv.FormatInt(n, 10), text)
	if want := fmt.Sprintf("note %d added to item %d\n", id, n); code != 0 || stdout != want {
		t.Fatalf("item note exit code = %d with %q (stderr %q), want 0 with %q", code, stdout, stderr, want)
	}
}

// waitsFor is the fake claude's script text that waits until marker
// exists.
func waitsFor(marker string) string {
	return "while [ ! -e '" + marker + "' ]; do sleep 0.05; done\n"
}

// closedAs fails the test unless the decision id is closed with reason.
func closedAs(t *testing.T, r *runningDaemon, id, reason string) {
	t.Helper()
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if d, err := r.d.Inbox().Decision(t.Context(), n); err != nil || d.State != inbox.StateClosed || d.ClosedReason != reason {
		t.Errorf("the decision %s is %s closed as %q (%v), want it closed as %q", id, d.State, d.ClosedReason, err, reason)
	}
}

func TestDaemon_ReworksANoteGivenWhileTheImplementerRunsAndOneThatWithdrawsALanding(t *testing.T) {
	t.Parallel()
	f := newImplFlow(t, "")
	marker := filepath.Join(t.TempDir(), "go")
	// The first session works until the test gave its note, and the
	// version it pushes touches a path whose land waits for an approval.
	f.leave(t, "first.sh", waitsFor(marker))
	f.leave(t, "tree/deploy/config.yaml", "port: 8080\n")
	f.reworks(t, `echo "// rework $k" >> api/greet.go
printf '{"skill":"af-impl","mode":"rework","outcome":"reworked","replies":[],"open_items":[]}' > "$rec/result"`)
	f.faux.Script(t, agrees)
	f.hub.SetPolicy("demo", hubtest.Policy{
		Default: hubtest.Requirement{Checks: policy.Checks, FreshChecks: true},
		Rules: []hubtest.Rule{{Name: "nightshift-1", Paths: []string{"deploy/**"},
			Require: hubtest.Requirement{Approvals: 1, Checks: policy.Checks, FreshChecks: true}}},
	})
	r := f.implementsAndLands(t)
	n, thread, rec := f.ready(t, r)

	eventually(t, r, "the implementer's first session", func() bool { return len(f.claude.Calls(t)) == 1 })
	noteOf(t, r, n, 1, "Keep the old log line")
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	approval := waitingOn(t, r, n, land.KindApproval)

	// The note reached a rework that started before the gate ran on the
	// first session's version, which nothing gated or reviewed.
	calls := f.claude.Calls(t)
	if len(calls) != 2 || !strings.Contains(calls[1].Record("findings"), `"source":"person","text":"Keep the old log line"`) {
		t.Fatalf("the implementer ran %d times, want twice, the second a rework given the note", len(calls))
	}
	var implementers []hubtest.Session
	for _, s := range f.hub.Sessions() {
		if s.Archetype == session.RoleImplementer {
			implementers = append(implementers, s)
		}
	}
	if len(implementers) != 2 || implementers[0].Status != "completed" {
		t.Fatalf("the hub holds the implementer sessions %+v, want two, the first completed", implementers)
	}
	for name, want := range map[string]string{gate.CheckName: "passed: " + gateSummary, review.CheckName: "passed: reviewer agrees"} {
		if got := checksOf(f.hub, rec.Change, name); !reflect.DeepEqual(got, map[int]string{3: want}) {
			t.Errorf("the hub holds the results %v of the check %s, want %q on the rework's version 3 alone", got, name, want)
		}
	}
	lines := threadLines(t, r, thread)
	want := []string{
		"note Keep the old log line",
		"note_delivered note 1 given to session " + implementers[1].ID,
		"state reviewing -> landing: review passed on version 3",
	}
	if !inOrder(lines, want) {
		t.Errorf("thread show printed the entries\n%s\nwant them to hold, in this order,\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}

	// A note to the landing that waits for the approval withdraws it.
	noteOf(t, r, n, 2, "Do not touch deploy/")

	if got := checksOf(f.hub, rec.Change, land.ReleaseCheck); got[3] != "failed: note from the owner" {
		t.Errorf("the hub holds the results %v of the check %s, want failed with the note's summary on version 3", got, land.ReleaseCheck)
	}
	closedAs(t, r, approval, "superseded by a note")
	eventually(t, r, "the review of the rework's version 4", func() bool {
		return checksOf(f.hub, rec.Change, review.CheckName)[4] == "passed: reviewer agrees"
	})
	if got := checksOf(f.hub, rec.Change, gate.CheckName); got[4] != "passed: "+gateSummary {
		t.Errorf("the hub holds the results %v of the check %s, want passed on version 4", got, gate.CheckName)
	}
	calls = f.claude.Calls(t)
	if len(calls) != 3 || !strings.Contains(calls[2].Record("findings"), `"source":"person","text":"Do not touch deploy/"`) {
		t.Errorf("the implementer ran %d times, want a third time, a rework given the second note", len(calls))
	}
	if c, _ := f.hub.Change("demo", rec.Change); c.State == "landed" {
		t.Errorf("the hub's change is %+v, want the version that waited never landed", c)
	}
}

func TestDaemon_GivesThePlannerTheNotesOfARunningPlanAndOfOneBeforeThePerson(t *testing.T) {
	t.Parallel()
	f := newPlanFlow(t, agrees)
	marker := filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(filepath.Join(f.dir, "before-1.sh"), []byte(waitsFor(marker)), 0o644); err != nil {
		t.Fatal(err)
	}
	r := f.plans(t)
	if code, _, stderr := r.nightshift("item", "new", "demo", "--text", "Add a greeting endpoint"); code != 0 {
		t.Fatalf("item new exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	f.planned(t, r, 1)

	noteOf(t, r, 1, 1, "Use the existing router")
	if open, err := r.d.Inbox().OpenDecisions(t.Context(), 1); err != nil || len(open) != 0 {
		t.Errorf("item 1 has the open decisions %+v (%v) while its planner runs, want none", open, err)
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	first := planDecision(t, r, 1, "")

	calls := f.claude.Calls(t)
	if len(calls) != 2 || !strings.Contains(calls[1].Record("findings"), `"source":"person","text":"Use the existing router"`) {
		t.Fatalf("the planner ran %d times before the plan decision, want twice, the second given the note", len(calls))
	}

	noteOf(t, r, 1, 2, "Name the route /hello")
	closedAs(t, r, first, "superseded by a note")
	planDecision(t, r, 1, first)

	calls = f.claude.Calls(t)
	if len(calls) != 3 || !strings.Contains(calls[2].Record("findings"), `"source":"person","text":"Name the route /hello"`) ||
		strings.Contains(calls[2].Record("findings"), "Use the existing router") {
		t.Errorf("the planner ran %d times, want a third time given the second note alone", len(calls))
	}
	itemReaches(t, r, 1, item.StateAwaitingApproval)
	eventually(t, r, "both notes delivered", func() bool {
		pending, err := r.d.Notes().Pending(t.Context(), 1)
		return err == nil && len(pending) == 0
	})
}

// pushAs clones branch of the git remote url with the token pat, as the
// person does with a credential of their own, commits files on it and
// pushes it.
func pushAs(t *testing.T, pat, url, branch string, files map[string]string) {
	t.Helper()
	dir := t.TempDir()
	auth := "http.extraHeader=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+pat))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_AUTHOR_NAME=person", "GIT_AUTHOR_EMAIL=person@example.com",
			"GIT_COMMITTER_NAME=person", "GIT_COMMITTER_EMAIL=person@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	git("-c", auth, "clone", "-q", "--branch", branch, url, ".")
	for name, content := range files {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-A")
	git("commit", "-q", "-m", "Finish the package by hand")
	git("-c", auth, "push", "-q", "origin", branch)
}

func TestDaemon_LandsTheVersionThePersonPushedToAnItemTheyTookOver(t *testing.T) {
	t.Parallel()
	f := newImplFlow(t, "")
	f.leave(t, "first.sh", "echo boom >&2\nexit 1\n")
	f.faux.Script(t, agrees)
	r := f.implementsAndLands(t)
	n, thread, rec := f.ready(t, r)

	id := waitingOn(t, r, n, sched.KindSessionFailed)
	number, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	d, err := r.d.Inbox().Decision(t.Context(), number)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(d.Options, func(o inbox.Option) bool { return o.Key == "take_over" }) {
		t.Fatalf("the session_failed decision offers %+v, want take_over among its options", d.Options)
	}
	if code, _, stderr := r.nightshift("decide", id, "--option", "take_over"); code != 0 {
		t.Fatalf("decide exit code = %d (stderr %q)", code, stderr)
	}
	itemShows(t, r, n, "taken over")

	// The thread says where to push, once the take-over has held the item:
	// the marker shows from its record on.
	var url, branch string
	eventually(t, r, "the taken_over entry", func() bool {
		for _, line := range threadLines(t, r, thread) {
			if rest, ok := strings.CutPrefix(line, "taken_over "); ok {
				_, where, _ := strings.Cut(rest, "; push to branch ")
				where, _, _ = strings.Cut(where, ", then run")
				branch, url, _ = strings.Cut(where, " of ")
				return true
			}
		}
		return false
	})
	if url != rec.GitURL || branch != rec.Branch {
		t.Fatalf("the taken_over entry names the branch %q of %q, want %q of %q", branch, url, rec.Branch, rec.GitURL)
	}
	before, _ := f.hub.Change("demo", rec.Change)
	sessions, checks := len(f.hub.Sessions()), len(f.hub.Checks("demo", rec.Change))
	person := f.hub.AddToken(hubtest.Token{Name: "person", Permissions: []string{"git:read", "git:write"}})
	// The person finishes the package, as the implementer would have.
	files := implDone.Files(t)
	files["api/greet.go"] = "package api\n\n// Greet greets the person.\nfunc Greet() string { return \"hello\" }\n"
	pushAs(t, person, url, branch, files)

	pushed := before.Version + 1
	if c, _ := f.hub.Change("demo", rec.Change); c.Version != pushed {
		t.Fatalf("the hub's change is at version %d after the push, want %d", c.Version, pushed)
	}
	if pushes := f.hub.Pushes(); pushes[len(pushes)-1].Credential != person {
		t.Errorf("the last push bore %q, want the person's token", pushes[len(pushes)-1].Credential)
	}
	time.Sleep(5 * passInterval)
	if got := len(f.hub.Sessions()); got != sessions {
		t.Errorf("the hub registered %d sessions while the item was taken over, want none", got-sessions)
	}
	if got := len(f.hub.Checks("demo", rec.Change)); got != checks {
		t.Errorf("the hub received %d check reports while the item was taken over, want none", got-checks)
	}

	if code, stdout, stderr := r.nightshift("item", "resume", strconv.FormatInt(n, 10)); code != 0 || stdout != fmt.Sprintf("resumed item %d\n", n) {
		t.Fatalf("item resume exit code = %d with %q (stderr %q), want 0 with resumed item %d", code, stdout, stderr, n)
	}
	eventually(t, r, "the person's version landed", func() bool {
		c, _ := f.hub.Change("demo", rec.Change)
		return c.State == "landed"
	})

	if got := landBodies(t, f.hub, rec.Change); len(got) == 0 || got[len(got)-1]["expected_version"] != float64(pushed) {
		t.Errorf("the land requests' bodies are %v, want the last for version %d", got, pushed)
	}
	for _, name := range []string{gate.CheckName, review.CheckName, land.ReleaseCheck} {
		if got := checksOf(f.hub, rec.Change, name); !strings.HasPrefix(got[pushed], "passed") {
			t.Errorf("the hub holds the results %v of the check %s, want passed on version %d", got, name, pushed)
		}
	}
	for _, s := range f.hub.Sessions()[sessions:] {
		if s.Archetype == session.RoleImplementer {
			t.Errorf("an implementer session %s started after the resume, want none", s.ID)
		}
	}
	eventually(t, r, "the item to leave landing", func() bool {
		it, err := r.d.Items().Get(t.Context(), n)
		return err == nil && slices.Contains([]string{item.StateVerifying, item.StatePublishing, item.StateDone}, it.State)
	})
	if _, obj := r.request(t, http.MethodGet, fmt.Sprintf("/api/v1/items/%d", n)); fmt.Sprint(obj["markers"]) != "[]" {
		t.Errorf("the item's markers are %v, want none", obj["markers"])
	}
}

// writesTheADR is the fake claude's script of a rule's session: it adds
// docs/adr/02-never-cache-greetings.md holding its input file rule,
// commits it, pushes the branch and writes the result file.
const writesTheADR = `input=
for w in $prompt; do case $w in */rule) input=$w;; esac; done
mkdir -p docs/adr
{ echo '# 2. Never cache greetings'; echo; cat "$input"; echo; } > docs/adr/02-never-cache-greetings.md
git add docs/adr
git commit -qm 'Add the rule'
git push -q origin "HEAD:refs/heads/$(git rev-parse --abbrev-ref HEAD)"
printf '{"file":"docs/adr/02-never-cache-greetings.md"}' > "$(dirname "$input")/result.json"
echo '{"type":"result","is_error":false,"result":"done"}'`

func TestDaemon_WritesARecordedAnswerAsARuleThatReachesOrigin(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newSessionFlow(t, 0, "")
	before := f.repo.AddCommit(t, map[string]string{"docs/adr/01-first.md": "# 1. First\n"}, "Add the first ADR")
	f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) { w.LandsOnDefault = true })
	f.claude.Script(t, writesTheADR)
	r := f.startWith(t, daemon.Env{NoPlanSteps: true, NoImplSteps: true, NoLandSteps: true, RuleInterval: passInterval,
		Wire: func(d *daemon.Daemon) {
			if err := d.Inbox().RegisterKind(inbox.Kind{Name: "test", Options: []inbox.Option{{Key: "yes", Does: "goes on"}}}); err != nil {
				t.Errorf("RegisterKind: %v", err)
			}
		}})
	newItems(t, r, 1, nil)
	it, err := r.d.Items().Get(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	d, err := r.d.Inbox().Open(ctx, inbox.OpenRequest{Kind: "test", Thread: it.Thread, Question: "Cache the greetings?", Recommended: "yes"})
	if err != nil {
		t.Fatal(err)
	}
	id := strconv.FormatInt(d.ID, 10)

	if code, _, stderr := r.nightshift("decide", id, "--option", "yes", "--comment", "Never cache greetings", "--record"); code != 0 {
		t.Fatalf("decide --record exit code = %d (stderr %q)", code, stderr)
	}
	var rd inbox.Decision
	eventually(t, r, "the rule decision", func() bool {
		for _, o := range openDecisions(t, r) {
			if o.Kind == "rule" {
				rd = o
				return true
			}
		}
		return false
	})
	ruleID := strconv.FormatInt(rd.ID, 10)
	code, shown, stderr := r.nightshift("decision", "show", ruleID)
	if code != 0 {
		t.Fatalf("decision show exit code = %d (stderr %q)", code, stderr)
	}
	if header, _, _ := strings.Cut(shown, "\n"); header != fmt.Sprintf("decision %d (rule) open", rd.ID) {
		t.Errorf("decision show began %q, want the header of the open decision %d of the kind rule", header, rd.ID)
	}
	for _, want := range []string{"Never cache greetings", "approve", "revise", "discard"} {
		if !strings.Contains(shown, want) {
			t.Errorf("decision show printed %q, want %q in it", shown, want)
		}
	}
	if code, _, stderr := r.nightshift("decide", ruleID, "--option", "revise"); code == 0 || !strings.Contains(stderr, "comment") {
		t.Errorf("decide --option revise without a comment = %d (stderr %q), want a refusal that asks for the comment", code, stderr)
	}
	if code, _, stderr := r.nightshift("decide", ruleID, "--option", "approve"); code != 0 {
		t.Fatalf("decide approve exit code = %d (stderr %q)", code, stderr)
	}

	changes := f.hub.Changes("demo")
	if len(changes) != 1 {
		t.Fatalf("the hub holds the changes %+v of demo, want one", changes)
	}
	number := changes[0].Number
	var landed string
	eventually(t, r, "origin at the rule's landed commit", func() bool {
		ch, _ := f.hub.Change("demo", number)
		landed = ch.LandedSHA
		return landed != "" && f.hub.OriginHead("demo") == landed
	})
	checks := f.hub.Checks("demo", number)
	if len(checks) != 3 {
		t.Errorf("the checks = %+v, want three", checks)
	}
	for _, c := range checks {
		if c.Status != "passed" || c.Version != 1 || c.Summary != "rule approved by the owner" {
			t.Errorf("the check %+v, want passed on version 1 with the summary rule approved by the owner", c)
		}
	}
	diff := exec.Command("git", "diff", "--name-only", before, landed)
	diff.Dir = f.repo.Dir()
	if out, err := diff.Output(); err != nil || string(out) != "docs/adr/02-never-cache-greetings.md\n" {
		t.Errorf("the files the landed commit changes = %q (%v), want the ADR alone", out, err)
	}
	thread := strconv.FormatInt(it.Thread, 10)
	eventually(t, r, "the entries rule_landed and rule_published", func() bool {
		return inOrder(threadLines(t, r, thread), []string{
			fmt.Sprintf("rule_landed rule for decision %s landed as %s", id, landed),
			fmt.Sprintf("rule_published rule for decision %s is on origin", id),
		})
	})
	var scoped []hubtest.Session
	for _, s := range f.hub.Sessions() {
		if s.Archetype == "planner" && string(s.Metadata) == fmt.Sprintf(`{"scope":"rule-%s"}`, id) {
			scoped = append(scoped, s)
		}
	}
	if len(scoped) != 1 {
		t.Errorf("the hub's sessions = %+v, want one planner of the scope rule-%s", f.hub.Sessions(), id)
	}
}

// testClock is a daemon's time that the test sets, in the zone it was
// made in, which is the daemon's.
type testClock struct {
	now  atomic.Int64
	zone *time.Location
}

func newTestClock(at time.Time) *testClock {
	c := &testClock{zone: at.Location()}
	c.Set(at)
	return c
}

func (c *testClock) Now() time.Time   { return time.Unix(0, c.now.Load()).In(c.zone) }
func (c *testClock) Set(at time.Time) { c.now.Store(at.UnixNano()) }

func TestDaemon_WritesTheMorningsBriefAndAnswersTheNumbers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	table, docs := notifyScript(t)
	w := withWorkspaceConfig(t, "demo", table)
	zone := time.FixedZone("", 2*3600)
	morning := func(h, m int) time.Time { return time.Date(2026, 11, 28, h, m, 0, 0, zone) }
	c := newTestClock(morning(7, 59))
	r := startDaemon(t, w.files, daemon.Env{Clock: c.Now, BriefInterval: 10 * time.Millisecond, Wire: wireTestKind(t),
		NoPlanSteps: true, NoImplSteps: true, NoLandSteps: true, NoPublishSteps: true})
	registerWorkspace(t, r, "demo")

	done, err := r.d.Items().Create(ctx, item.NewItem{Workspace: "demo", Text: "Add a greeting"})
	if err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"ready", "implementing", "reviewing", "landing", "verifying", "publishing", "done"} {
		if _, err := r.d.Items().Transition(ctx, done.Number, to, ""); err != nil {
			t.Fatalf("Transition(%s): %v", to, err)
		}
	}
	for n, s := range []struct {
		role   string
		tokens int64
	}{{session.RoleImplementer, 1000}, {session.RoleReviewer, 200}} {
		end := morning(7, 0).Add(time.Duration(n) * time.Minute)
		if err := r.d.Sessions().RecordEnded(ctx, session.Record{ID: "s-" + strconv.Itoa(n), Item: done.Number, Workspace: "demo",
			Role: s.role, Step: "implement", Outcome: session.Completed, Tokens: s.tokens, StartedAt: end.Add(-time.Hour), EndedAt: end}); err != nil {
			t.Fatal(err)
		}
	}
	waiting, err := r.d.Items().Create(ctx, item.NewItem{Workspace: "demo", Text: "Add a farewell"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Inbox().Open(ctx, inbox.OpenRequest{Kind: "test", Thread: waiting.Thread, Question: "Say goodbye?", Recommended: "approve"}); err != nil {
		t.Fatal(err)
	}
	thread, err := r.d.Inbox().BriefThread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	briefs := func() int {
		entries, err := r.d.Inbox().Entries(ctx, thread.ID)
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}

	time.Sleep(50 * time.Millisecond)
	if n := briefs(); n != 0 {
		t.Fatalf("before 08:00 the brief thread holds %d entries, want none", n)
	}
	c.Set(morning(8, 0))
	eventually(t, r, "the morning's brief", func() bool { return briefs() == 1 })

	if code, stdout, _ := r.nightshift("inbox", "--unread"); code != 0 || !strings.Contains(stdout, "daily brief") {
		t.Errorf("inbox --unread = %d %q, want the brief thread listed", code, stdout)
	}
	_, shown, _ := r.nightshift("thread", "show", strconv.FormatInt(thread.ID, 10))
	for _, want := range []string{"  done:\n    #1 Add a greeting", "  decisions open:\n", ": Say goodbye?",
		"  tokens: planner 0, implementer 1000, reviewer 200, total 1200 of ", "  last 30 days:\n"} {
		if !strings.Contains(shown, want) {
			t.Errorf("thread show printed %q, want %q in it", shown, want)
		}
	}
	eventually(t, r, "the brief's notification", func() bool {
		var told int
		for _, doc := range notified(t, docs) {
			if doc["event"] == "brief" && doc["thread"] == "/api/v1/threads/"+strconv.FormatInt(thread.ID, 10) {
				told++
			}
		}
		return told == 1
	})
	if code, stdout, _ := r.nightshift("stats", "demo", "--days", "7"); code != 0 || !strings.HasPrefix(stdout, "demo, last 7 days\n  done 1, abandoned 0\n") {
		t.Errorf("stats demo --days 7 = %d %q, want the seven lines of demo with one item done", code, stdout)
	}
	c.Set(morning(11, 0))
	if code, stdout, _ := r.nightshift("brief"); code != 0 || !strings.HasPrefix(stdout, "brief ") {
		t.Errorf("nightshift brief = %d %q, want the brief since the morning's", code, stdout)
	}
	if n := briefs(); n != 1 {
		t.Errorf("after nightshift brief the brief thread holds %d entries, want still 1", n)
	}
}

func TestDaemon_WritesBackToAnImportedIssueAcrossAForgeOutage(t *testing.T) {
	t.Parallel()
	w := withWorkspace(t, "demo")
	w.hub.AddIssue("demo", hubtest.Issue{Number: 7, Title: "Greet the person"})
	c := newTestClock(time.Now())
	r := startDaemon(t, w.files, daemon.Env{Clock: c.Now, ForgeInterval: 10 * time.Millisecond, PassInterval: passInterval,
		NoPlanSteps: true, NoImplSteps: true, NoPublishSteps: true})
	registerWorkspace(t, r, "demo")
	code, stdout, stderr := r.nightshift("item", "import", "demo", "--issue", "7")
	if code != 0 {
		t.Fatalf("item import exit code = %d (stderr %q)", code, stderr)
	}
	_, thread := threadOf(t, stdout, "1")
	if _, err := r.d.Items().Transition(t.Context(), 1, item.StatePlanning, ""); err != nil {
		t.Fatal(err)
	}
	comments := func() []string { return w.hub.PostedComments("demo", 7) }

	rec := changeToLanding(t, r, w.hub, 1, "s-1", map[string]string{"api/greet.go": "package api\n"})
	eventually(t, r, "the approval's comment on issue 7", func() bool { return len(comments()) == 1 })
	if got := comments()[0]; !strings.Contains(got, fmt.Sprintf("change %d of demo", rec.Change)) {
		t.Errorf("issue 7's comment is %q, want it to name change %d of demo", got, rec.Change)
	}
	w.hub.FailNext(hubtest.RouteIssueComment, hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "forge_unreachable", Message: "the forge did not answer"})
	itemShows(t, r, 1, "state: "+item.StateVerifying)
	landed, _ := w.hub.Change("demo", rec.Change)
	for _, to := range []string{item.StatePublishing, item.StateDone} {
		if _, err := r.d.Items().Transition(t.Context(), 1, to, ""); err != nil {
			t.Fatalf("moving item 1 to %s: %v", to, err)
		}
	}
	eventually(t, r, "the done comment's failed try", func() bool { return len(w.hub.Sent(http.MethodPost, "/issues/7/comments")) == 2 })
	time.Sleep(50 * time.Millisecond)
	if is, _ := w.hub.Issue("demo", 7); len(comments()) != 1 || is.State != "open" {
		t.Errorf("before the clock moved issue 7 is %s with the comments %q, want open with the approval's alone", is.State, comments())
	}
	itemShows(t, r, 1, "state: "+item.StateDone)

	c.Set(c.Now().Add(10 * time.Minute))
	eventually(t, r, "the done comment and the close of issue 7", func() bool {
		is, _ := w.hub.Issue("demo", 7)
		return len(comments()) == 2 && is.State == "closed"
	})
	if got := comments()[1]; landed.LandedSHA == "" || got != "nightshift: done. Commit "+landed.LandedSHA+" is on origin." {
		t.Errorf("issue 7's second comment is %q, want it to name the landed commit %q", got, landed.LandedSHA)
	}
	for _, line := range threadLines(t, r, thread) {
		if strings.HasPrefix(line, forge.EntryForgeFailed) {
			t.Errorf("the item's thread holds %q, want no forge_failed entry", line)
		}
	}
}
