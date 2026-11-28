package daemon_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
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
	"github.com/agent-fox-dev/nightshift/internal/cli"
	"github.com/agent-fox-dev/nightshift/internal/daemon"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/policy"
	"github.com/agent-fox-dev/nightshift/internal/session"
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
	return hubWorkspace{files: writeConfig(t, hubLines(h.URL(), worker, approver)+extra), hub: h, repo: repo, slug: slug}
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
	first := startDaemon(t, w.files, daemon.Env{})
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
	env := daemon.Env{Wire: wireTestKind(t)}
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
	r := startDaemon(t, w.files, daemon.Env{Wire: func(d *daemon.Daemon) {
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
