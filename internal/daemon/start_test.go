package daemon_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/daemon"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/session/sessiontest"
	"github.com/agent-fox-dev/nightshift/internal/takeover"
	"github.com/agent-fox-dev/spec/afspec"
)

// files are the paths a daemon started from writeConfig's file would create.
type files struct {
	dir, config, token, store string
	// tables are the configuration's [roles] and [sessions] tables.
	tables string
}

// sessionTables are tables of three roles that pass the roles check, and
// sessions run unisolated, as the daemons of these tests run them.
const sessionTables = "[roles.planner]\nmodel = \"opus\"\n" +
	"[roles.implementer]\nmodel = \"sonnet\"\n" +
	"[roles.reviewer]\nprovider = \"anthropic\"\nmodel = \"opus\"\n" +
	"[sessions]\nunisolated = true\n"

// unisolatedWarning is the line a daemon whose sessions run unisolated
// prints at its start.
const unisolatedWarning = "warning: sessions run as the daemon's user and can read its credentials\n"

// writeConfig writes a configuration file into a directory of the test's
// own, with the [hub] table's lines hub and sessionTables, and returns its
// paths.
func writeConfig(t *testing.T, hub string) files {
	t.Helper()
	return writeConfigTables(t, hub, sessionTables)
}

// writeConfigTables is writeConfig with tables in place of sessionTables.
func writeConfigTables(t *testing.T, hub, tables string) files {
	t.Helper()
	dir := t.TempDir()
	f := files{
		dir:    dir,
		config: filepath.Join(dir, "config.toml"),
		token:  filepath.Join(dir, "token"),
		store:  filepath.Join(dir, "store", "store.db"),
		tables: tables,
	}
	f.rewrite(t, hub)
	return f
}

// rewrite writes f's configuration file again, with the [hub] table's lines
// hub and the same listen address, token file, store and tables.
func (f files) rewrite(t *testing.T, hub string) {
	t.Helper()
	content := "listen = \"127.0.0.1:0\"\n" +
		"token_file = \"" + f.token + "\"\n" +
		f.tables +
		"[store]\npath = \"" + f.store + "\"\n" +
		"[hub]\n" + hub
	if err := os.WriteFile(f.config, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// hubLines is a [hub] table naming endpoint and the two tokens.
func hubLines(endpoint, worker, approver string) string {
	return fmt.Sprintf("endpoint = %q\nworker_token = %q\napprover_token = %q\n", endpoint, worker, approver)
}

// run runs the daemon on f's configuration and returns its exit code and
// stderr. A daemon that starts although the test expects it not to stops
// at once, on a SIGTERM waiting for it, so that the test ends and reports
// it.
func run(t *testing.T, f files, env daemon.Env) (int, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	env.Home, env.Stdout, env.Stderr = f.dir, &stdout, &stderr
	if env.HelperEnv == nil {
		env.HelperEnv = helperEnv
	}
	if env.Signals == nil {
		signals := make(chan os.Signal, 1)
		signals <- syscall.SIGTERM
		env.Signals = signals
	}
	code := daemon.Run([]string{"--config", f.config}, env)
	return code, stderr.String()
}

// assertNothingCreated fails the test when the daemon created its token file
// or its store.
func assertNothingCreated(t *testing.T, f files) {
	t.Helper()
	for _, path := range []string{f.token, f.store} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s exists (stat error %v), want it not created", path, err)
		}
	}
}

func TestRun_ActivatesAPackageWithoutAConfiguration(t *testing.T) {
	t.Parallel()
	// No configuration file is in the home directory, and none is named.
	home := t.TempDir()
	dir := filepath.Join(t.TempDir(), "05_greeting")
	spec := afspec.CreateSpec("05", "greeting")
	spec.Title, spec.CreatedAt, spec.Source = "Greeting", "2026-11-28T00:00:00Z", "docs/prd/greeting.md"
	spec.PRDBody = "# Greeting\n\n## Intent\n\nGreet the person.\n"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := spec.Save(dir); err != nil {
		t.Fatalf("saving the draft package: %v", err)
	}
	var stdout, stderr bytes.Buffer

	code := daemon.Run([]string{"activate-package", dir}, daemon.Env{Home: home, Stdout: &stdout, Stderr: &stderr})

	if code != 0 || stderr.Len() != 0 || stdout.Len() != 0 {
		t.Errorf("Run = %d with %q on stderr and %q on stdout, want 0 and nothing", code, stderr.String(), stdout.String())
	}
	got, err := afspec.LoadSpec(dir)
	if err != nil {
		t.Fatalf("loading the package: %v", err)
	}
	if got.Status != "active" || got.IntentHash == nil {
		t.Errorf("the package has the status %q and the intent hash %v, want it active with one", got.Status, got.IntentHash)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Errorf("the home directory holds %d entries (%v), want nothing created: no store, no token", len(entries), err)
	}
}

func TestRun_ConfigFailureStartsNothing(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	f := writeConfig(t, "worker_token = \"parley_pat_w1_secret\"\napprover_token = \"parley_pat_a1_secret\"\n")

	code, stderr := run(t, f, daemon.Env{})

	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if want := "config: hub.endpoint is not set\n"; stderr != want {
		t.Errorf("stderr = %q, want %q", stderr, want)
	}
	if n := len(h.Requests()); n != 0 {
		t.Errorf("the hub saw %d requests, want none", n)
	}
	assertNothingCreated(t, f)
}

func TestRun_ChecksRunInOrderAndStopAtTheFirstFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// setup scripts the hub and returns the two configured tokens.
		setup      func(h *hubtest.Hub) (worker, approver string)
		wantPrefix string
		// wantAPI is whether the hub may have seen requests under /api/v1.
		wantAPI bool
	}{
		{
			name: "hub fails before credentials are read",
			setup: func(h *hubtest.Hub) (string, string) {
				h.SetReady(http.StatusServiceUnavailable)
				// Tokens the hub does not know: it would answer them 401.
				return "parley_pat_w1_secret", "parley_pat_a1_secret"
			},
			wantPrefix: "hub: ",
		},
		{
			name: "credentials fail after the hub answered",
			setup: func(h *hubtest.Hub) (string, string) {
				return "parley_pat_w1_secret", "parley_pat_a1_secret"
			},
			wantPrefix: "credentials: ",
			wantAPI:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			worker, approver := tt.setup(h)
			f := writeConfig(t, hubLines(h.URL(), worker, approver))

			code, stderr := run(t, f, daemon.Env{})

			if code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			if lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n"); len(lines) != 1 || !strings.HasPrefix(stderr, tt.wantPrefix) {
				t.Errorf("stderr = %q, want one line starting %q", stderr, tt.wantPrefix)
			}
			if n := h.APIRequests(); !tt.wantAPI && n != 0 {
				t.Errorf("the hub saw %d requests under /api/v1, want none", n)
			}
			assertNothingCreated(t, f)
		})
	}
}

func TestRun_HubCheckFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// endpoint scripts the hub and returns the endpoint the daemon is
		// configured with.
		endpoint func(h *hubtest.Hub) string
		want     string
	}{
		{"connection refused", func(*hubtest.Hub) string { return refusedEndpoint }, "hub: connection refused\n"},
		{"readyz not ready", func(h *hubtest.Hub) string {
			h.SetReady(http.StatusServiceUnavailable)
			return h.URL()
		}, "hub: readyz answered 503\n"},
		{"readyz never answers", func(h *hubtest.Hub) string {
			h.SetReady(hubtest.Hang)
			return h.URL()
		}, "hub: timeout\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			worker, approver := h.GoodTokens()
			f := writeConfig(t, hubLines(tt.endpoint(h), worker, approver))

			code, stderr := run(t, f, daemon.Env{HubTimeout: 50 * time.Millisecond})

			if code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			if stderr != tt.want {
				t.Errorf("stderr = %q, want %q", stderr, tt.want)
			}
			assertNothingCreated(t, f)
		})
	}
}

// refusedEndpoint is a hub endpoint that refuses every connection. A stopped
// hub's freed port cannot serve: the system may hand it at once to another
// parallel test's listener, which accepts the connection. Port 1 is outside
// every ephemeral range, so no listener on port 0 is given it, and nothing in
// the suite listens on a port it names.
const refusedEndpoint = "http://127.0.0.1:1"

func TestRun_FailuresAfterTheChecksServeNothing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// edit changes the configuration's paths and listen address so that
		// one of them fails, and returns the edited file's content.
		edit       func(t *testing.T, f files, h *hubtest.Hub) string
		wantPrefix string
	}{
		{
			name: "store path under a regular file",
			edit: func(t *testing.T, f files, h *hubtest.Hub) string {
				notADir := filepath.Join(f.dir, "plain")
				if err := os.WriteFile(notADir, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return configWith(t, h, "127.0.0.1:0", f.token, filepath.Join(notADir, "store.db"))
			},
			wantPrefix: "store: ",
		},
		{
			name: "token file in a read-only directory",
			edit: func(t *testing.T, f files, h *hubtest.Hub) string {
				readOnly := filepath.Join(f.dir, "read-only")
				if err := os.Mkdir(readOnly, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(readOnly, 0o700) })
				return configWith(t, h, "127.0.0.1:0", filepath.Join(readOnly, "token"), f.store)
			},
			wantPrefix: "token: ",
		},
		{
			name: "listen address already held",
			edit: func(t *testing.T, f files, h *hubtest.Hub) string {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { ln.Close() })
				return configWith(t, h, ln.Addr().String(), f.token, f.store)
			},
			wantPrefix: "listen: ",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			f := writeConfig(t, "")
			if err := os.WriteFile(f.config, []byte(tt.edit(t, f, h)), 0o600); err != nil {
				t.Fatal(err)
			}
			// A daemon that serves anyway stops at once on this signal, so
			// that the test ends and reports it.
			signals := make(chan os.Signal, 1)
			signals <- syscall.SIGTERM

			code, stderr := run(t, f, daemon.Env{Signals: signals})
			// The checks passed, so the warning of unisolated sessions
			// comes first.
			stderr = strings.TrimPrefix(stderr, unisolatedWarning)

			if code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			if lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n"); len(lines) != 1 || !strings.HasPrefix(stderr, tt.wantPrefix) {
				t.Errorf("stderr = %q, want one line starting %q", stderr, tt.wantPrefix)
			}
		})
	}
}

// hiding is the decision kinds of the daemon's inbox without one of them.
type hiding struct {
	takeover.Options
	kind string
}

func (h hiding) Kind(name string) (inbox.Kind, bool) {
	if name == h.kind {
		return inbox.Kind{}, false
	}
	return h.Options.Kind(name)
}

func TestRun_AKindOfTheTakeOverThatIsNotDeclaredEndsTheStart(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	f := writeConfig(t, "")
	// A free address of the test's own, named in the configuration, so
	// that the test can ask whether it is still listened on.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	if err := os.WriteFile(f.config, []byte(configWith(t, h, addr, f.token, f.store)), 0o600); err != nil {
		t.Fatal(err)
	}

	code, stderr := run(t, f, daemon.Env{TakeOverOptions: func(o takeover.Options) takeover.Options {
		return hiding{Options: o, kind: land.KindConflict}
	}})
	stderr = strings.TrimPrefix(stderr, unisolatedWarning)

	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	want := `take_over: decision kind "conflict" is not declared` + "\n"
	if strings.Count(stderr, "\n") != 1 || !strings.HasSuffix(stderr, want) {
		t.Errorf("stderr = %q, want one line ending %q", stderr, want)
	}
	if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		conn.Close()
		t.Errorf("%s accepted a connection, want it refused", addr)
	}
}

// configWith is a configuration against h's two good tokens with the
// listen address and the paths given.
func configWith(t *testing.T, h *hubtest.Hub, listen, token, store string) string {
	t.Helper()
	worker, approver := h.GoodTokens()
	return fmt.Sprintf("listen = %q\ntoken_file = %q\n%s[store]\npath = %q\n[hub]\n", listen, token, sessionTables, store) +
		hubLines(h.URL(), worker, approver)
}

// roleTables are sessionTables without the [sessions] table.
const roleTables = "[roles.planner]\nmodel = \"opus\"\n" +
	"[roles.implementer]\nmodel = \"sonnet\"\n" +
	"[roles.reviewer]\nprovider = \"anthropic\"\nmodel = \"opus\"\n"

// runAsLog is a run-as function that starts the test binary as the session
// helper directly, without sudo, and records the user of every start.
type runAsLog struct {
	mu    sync.Mutex
	users []string
}

func (l *runAsLog) runAs(user, exe string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.users = append(l.users, user)
	return []string{exe, session.HelperArg}
}

func (l *runAsLog) started() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.users)
}

// agentLookup knows one user, agent, who is not the daemon's.
func agentLookup(name string) (*user.User, error) {
	if name != "agent" {
		return nil, user.UnknownUserError(name)
	}
	return &user.User{Username: "agent", Uid: strconv.Itoa(os.Getuid() + 1000), HomeDir: "/home/agent"}, nil
}

// isolatedEnv is an Env whose session user agent passes the sessions check:
// the helper is started directly, and on its PATH a fake test answers that
// no file can be read, as for another user.
func isolatedEnv(t *testing.T, runAs *runAsLog) daemon.Env {
	t.Helper()
	bin := sessiontest.Bin(t, map[string]string{"claude": sessiontest.FakeClaude, "test": "#!/bin/sh\nexit 1\n"})
	return daemon.Env{RunAs: runAs.runAs, LookupUser: agentLookup, HelperEnv: sessiontest.Env(sessiontest.PathWith(bin))}
}

// isolatedTables configure the session user agent, whose directory is in
// the daemon's home.
const isolatedTables = roleTables + "[sessions]\nuser = \"agent\"\ndir = \"~/sessions\"\n"

func TestRun_RolesAndSessionsChecksRefuseTheStart(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, tables, want string
	}{
		{
			name:   "a reviewer without a model",
			tables: strings.Replace(sessionTables, "provider = \"anthropic\"\nmodel = \"opus\"\n", "provider = \"anthropic\"\n", 1),
			want:   "roles: reviewer names no model\n",
		},
		{
			name:   "no session user and not unisolated",
			tables: roleTables,
			want:   "sessions: no user configured; set [sessions].user or [sessions].unisolated\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			worker, approver := h.GoodTokens()
			f := writeConfigTables(t, hubLines(h.URL(), worker, approver), tt.tables)
			var runAs runAsLog

			code, stderr := run(t, f, daemon.Env{RunAs: runAs.runAs})

			if code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			if stderr != tt.want {
				t.Errorf("stderr = %q, want %q", stderr, tt.want)
			}
			if started := runAs.started(); len(started) != 0 {
				t.Errorf("the session helper was started for %q, want never", started)
			}
			assertNothingCreated(t, f)
		})
	}
}

func TestRun_ReportsHowTheSessionsAreIsolated(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		tables string
		env    func(t *testing.T, runAs *runAsLog) daemon.Env
		// isolation is the status's member; empty when the start fails.
		isolation   string
		wantWarning bool
	}{
		{
			name:        "unisolated with claude",
			tables:      sessionTables,
			env:         func(*testing.T, *runAsLog) daemon.Env { return daemon.Env{} },
			isolation:   "unisolated",
			wantWarning: true,
		},
		{
			name:   "unisolated without claude",
			tables: sessionTables,
			env: func(t *testing.T, _ *runAsLog) daemon.Env {
				return daemon.Env{HelperEnv: sessiontest.Env(t.TempDir())}
			},
		},
		{
			name:      "a session user",
			tables:    isolatedTables,
			env:       isolatedEnv,
			isolation: "user",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			worker, approver := h.GoodTokens()
			f := writeConfigTables(t, hubLines(h.URL(), worker, approver), tt.tables)
			var runAs runAsLog
			env := tt.env(t, &runAs)

			if tt.isolation == "" {
				code, stderr := run(t, f, env)
				if code != 1 || strings.Count(stderr, "\n") != 1 || !strings.HasPrefix(stderr, `sessions: claude is not available to "`) {
					t.Errorf("exit code %d, stderr %q; want 1 and one line of the sessions check naming claude", code, stderr)
				}
				assertNothingCreated(t, f)
				return
			}
			r := startDaemon(t, f, env)
			code, stdout, stderr := r.status("--json")
			if code != 0 {
				t.Fatalf("nightshift status --json exit code = %d (stderr %q)", code, stderr)
			}
			var body struct {
				Isolation string `json:"isolation"`
			}
			if err := json.Unmarshal([]byte(stdout), &body); err != nil {
				t.Fatalf("status body %q: %v", stdout, err)
			}
			if body.Isolation != tt.isolation {
				t.Errorf("status isolation = %q, want %q", body.Isolation, tt.isolation)
			}
			want := 0
			if tt.wantWarning {
				want = 1
			}
			if n := strings.Count(r.stderr.String(), unisolatedWarning); n != want {
				t.Errorf("stderr %q holds the warning %d times, want %d", r.stderr.String(), n, want)
			}
		})
	}
}

func TestRun_RunsTheDaemonsCommandsThroughTheSessionHelper(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := writeConfigTables(t, hubLines(h.URL(), worker, approver), isolatedTables)
	var runAs runAsLog
	r := startDaemon(t, f, isolatedEnv(t, &runAs))
	before := len(runAs.started())

	res, err := r.d.Runner().Run(t.Context(), command.Spec{Dir: t.TempDir(), Line: "echo $GREETING", Timeout: 10 * time.Second, TailLines: 5, Env: []string{"GREETING=hello"}})

	if err != nil || res.ExitCode != 0 || !slices.Equal(res.Tail, []string{"hello"}) {
		t.Errorf("Run = %+v, %v; want hello and exit code 0", res, err)
	}
	if started := runAs.started()[before:]; !slices.Equal(started, []string{"agent"}) {
		t.Errorf("after the start the helper was started for %q, want once for agent", started)
	}
}
