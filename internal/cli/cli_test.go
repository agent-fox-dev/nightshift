package cli_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/cli"
)

// show-addr, a command of the tests' own, prints the address a command
// sends its requests to, so that the default address is checked without a
// daemon listening on it.
func init() {
	cli.Register(cli.Command{
		Name:     "show-addr",
		Synopsis: "show-addr",
		Summary:  "print the daemon's address as resolved",
		Setup: func(*flag.FlagSet) func(*cli.Call, []string) int {
			return func(c *cli.Call, _ []string) int {
				fmt.Fprintln(c.Stdout, c.Addr())
				return 0
			}
		},
	})
}

// fakeDaemon stands in for nightshiftd: it answers every request with one
// status and body, or with the answer of the request's route, and records
// each request's method, path, Authorization header, body and query.
type fakeDaemon struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []seen
	routes   map[string]answer
}

type seen struct{ method, path, authorization, body, query string }

// answer is a status and a body to answer with.
type answer struct {
	status int
	body   string
}

// route answers the requests of method for uri, the path with its query
// as the client sends it, with status and body.
func (f *fakeDaemon) route(method, uri string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.routes == nil {
		f.routes = map[string]answer{}
	}
	f.routes[method+" "+uri] = answer{status, body}
}

func newFakeDaemon(t *testing.T, status int, body string) *fakeDaemon {
	t.Helper()
	return serveFake(t, httptest.NewUnstartedServer(nil), status, body)
}

// serveFake starts srv as a fake daemon answering status and body.
func serveFake(t *testing.T, srv *httptest.Server, status int, body string) *fakeDaemon {
	t.Helper()
	f := &fakeDaemon{srv: srv}
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, seen{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(sent), r.URL.RawQuery})
		a, ok := f.routes[r.Method+" "+r.URL.RequestURI()]
		f.mu.Unlock()
		if !ok {
			a = answer{status, body}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.status)
		w.Write([]byte(a.body))
	})
	srv.Start()
	t.Cleanup(srv.Close)
	return f
}

func (f *fakeDaemon) addr() string { return f.srv.Listener.Addr().String() }

func (f *fakeDaemon) seen() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seen(nil), f.requests...)
}

// client is a home directory with a client token in its default place and
// the environment the client runs in.
type client struct {
	home, token string
	vars        map[string]string
}

func newClient(t *testing.T) *client {
	t.Helper()
	c := &client{home: t.TempDir(), token: "home-token", vars: map[string]string{}}
	writeToken(t, filepath.Join(c.home, ".nightshift", "token"), c.token)
	return c
}

func writeToken(t *testing.T, path, token string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// run runs the client with args and returns its exit code, stdout and
// stderr.
func (c *client) run(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := cli.Run(args, cli.Env{
		Home:   c.home,
		Getenv: func(k string) string { return c.vars[k] },
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return code, stdout.String(), stderr.String()
}

// closedAddr is an address on which nothing listens.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

const reachableStatus = `{"version":"1.2.3","hub":{"endpoint":"https://hub.example","reachable":true,"unreachable_since":null,"credential_error":null},"sessions":[],"workspaces":[]}`

func TestStatus_PrintsTheDaemonsState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		json bool
		want string
	}{
		{
			name: "reachable",
			body: reachableStatus,
			want: "nightshiftd 1.2.3\nhub: https://hub.example reachable\n",
		},
		{
			name: "unreachable",
			body: `{"version":"1.2.3","hub":{"endpoint":"https://hub.example","reachable":false,"unreachable_since":"2026-11-28T10:00:00Z","credential_error":null},"sessions":[],"workspaces":[]}`,
			want: "nightshiftd 1.2.3\nhub: unreachable since 2026-11-28T10:00:00Z\n",
		},
		{
			name: "credential error",
			body: `{"version":"1.2.3","hub":{"endpoint":"https://hub.example","reachable":true,"unreachable_since":null,"credential_error":"worker token: 401 unauthenticated"},"sessions":[],"workspaces":[]}`,
			want: "nightshiftd 1.2.3\nhub: https://hub.example reachable\nworker token: 401 unauthenticated\n",
		},
		{
			name: "workspaces",
			body: `{"version":"1.2.3","hub":{"endpoint":"https://hub.example","reachable":true,"unreachable_since":null,"credential_error":null},"sessions":[],` +
				`"workspaces":[{"slug":"demo","state":"green","tokens_used_today":0},{"slug":"web","state":"held","tokens_used_today":12}]}`,
			want: "nightshiftd 1.2.3\nhub: https://hub.example reachable\n" +
				"workspace demo: green, 0 tokens today\nworkspace web: held, 12 tokens today\n",
		},
		{
			name: "unisolated sessions",
			body: `{"version":"1.2.3","hub":{"endpoint":"https://hub.example","reachable":true,"unreachable_since":null,"credential_error":"worker token: 401 unauthenticated"},"isolation":"unisolated","sessions":[],` +
				`"workspaces":[{"slug":"demo","state":"green","tokens_used_today":0}]}`,
			want: "nightshiftd 1.2.3\nhub: https://hub.example reachable\nworker token: 401 unauthenticated\n" +
				"sessions: unisolated\nworkspace demo: green, 0 tokens today\n",
		},
		{
			name: "a running session, unisolated",
			body: `{"version":"1.2.3","hub":{"endpoint":"https://hub.example","reachable":true,"unreachable_since":null,"credential_error":null},"isolation":"unisolated",` +
				`"sessions":[{"id":"6f1c2a4e-9b3d-4c7a-8e2f-0a1b2c3d4e5f","item":7,"workspace":"demo","role":"implementer","model":"m-impl","started_at":"2026-11-28T09:00:00Z","tokens":170}],` +
				`"workspaces":[{"slug":"demo","state":"green","tokens_used_today":170}]}`,
			want: "nightshiftd 1.2.3\nhub: https://hub.example reachable\n" +
				"sessions: unisolated\nsession 6f1c2a4e-9b3d-4c7a-8e2f-0a1b2c3d4e5f item 7 implementer m-impl 170 tokens\n" +
				"workspace demo: green, 170 tokens today\n",
		},
		{
			name: "two running sessions of a session user",
			body: `{"version":"1.2.3","hub":{"endpoint":"https://hub.example","reachable":true,"unreachable_since":null,"credential_error":null},"isolation":"user",` +
				`"sessions":[{"id":"s-1","item":7,"workspace":"demo","role":"planner","model":"m-plan","started_at":"2026-11-28T09:00:00Z","tokens":0},` +
				`{"id":"s-2","item":9,"workspace":"web","role":"reviewer","model":"m-review","started_at":"2026-11-28T09:01:00Z","tokens":12}],"workspaces":[]}`,
			want: "nightshiftd 1.2.3\nhub: https://hub.example reachable\n" +
				"session s-1 item 7 planner m-plan 0 tokens\nsession s-2 item 9 reviewer m-review 12 tokens\n",
		},
		{
			name: "sessions of a session user",
			body: `{"version":"1.2.3","hub":{"endpoint":"https://hub.example","reachable":true,"unreachable_since":null,"credential_error":null},"isolation":"user","sessions":[],"workspaces":[]}`,
			want: "nightshiftd 1.2.3\nhub: https://hub.example reachable\n",
		},
		{
			name: "json",
			body: reachableStatus,
			json: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, http.StatusOK, tt.body)
			c := newClient(t)
			args := []string{"status", "--addr", d.addr()}
			if tt.json {
				args = append(args, "--json")
			}

			code, stdout, stderr := c.run(args...)

			if code != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
			}
			if tt.json {
				var got, want any
				if err := json.Unmarshal([]byte(stdout), &got); err != nil {
					t.Fatalf("stdout %q is not JSON: %v", stdout, err)
				}
				json.Unmarshal([]byte(tt.body), &want)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("stdout = %v, want the served %v", got, want)
				}
			} else if stdout != tt.want {
				t.Errorf("stdout = %q, want %q", stdout, tt.want)
			}
			if got := d.seen(); len(got) != 1 || got[0].path != "/api/v1/status" {
				t.Errorf("the daemon saw %v, want one request for /api/v1/status", got)
			}
		})
	}
}

func TestRun_ResolvesAddressAndToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// flagAddr, envAddr and tokenFile say which of --addr,
		// $NIGHTSHIFT_ADDR and --token-file the command line uses.
		flagAddr, envAddr, tokenFile bool
		// defaultAddr runs the daemon on the default address.
		defaultAddr bool
	}{
		{name: "flag before the environment", flagAddr: true, envAddr: true},
		{name: "environment only", envAddr: true},
		{name: "neither gives the default address", defaultAddr: true},
		{name: "token file flag", flagAddr: true, tokenFile: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newClient(t)
			var want, other *fakeDaemon
			var args []string
			switch {
			case tt.defaultAddr:
				// The default address is fixed and may be another daemon's,
				// so the address is read from the command, not served.
				code, stdout, stderr := c.run("show-addr")
				if code != 0 || stdout != "127.0.0.1:7878\n" {
					t.Errorf("show-addr = %d %q (stderr %q), want 0 \"127.0.0.1:7878\\n\"", code, stdout, stderr)
				}
				return
			case tt.flagAddr:
				want = newFakeDaemon(t, http.StatusOK, reachableStatus)
				args = append(args, "--addr", want.addr())
				if tt.envAddr {
					other = newFakeDaemon(t, http.StatusOK, reachableStatus)
					c.vars["NIGHTSHIFT_ADDR"] = other.addr()
				}
			default:
				want = newFakeDaemon(t, http.StatusOK, reachableStatus)
				c.vars["NIGHTSHIFT_ADDR"] = want.addr()
			}
			wantToken := c.token
			if tt.tokenFile {
				wantToken = "flag-token"
				path := filepath.Join(t.TempDir(), "elsewhere")
				writeToken(t, path, wantToken)
				args = append(args, "--token-file", path)
			}

			code, _, stderr := c.run(append([]string{"status"}, args...)...)

			if code != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
			}
			if got := want.seen(); len(got) != 1 || got[0].authorization != "Bearer "+wantToken {
				t.Errorf("the daemon saw %v, want one request bearing %q", got, wantToken)
			}
			if other != nil && len(other.seen()) != 0 {
				t.Errorf("the environment's daemon saw %v, want nothing", other.seen())
			}
		})
	}
}

func TestRun_FailsWithoutDaemonOrToken(t *testing.T) {
	t.Parallel()
	addr := closedAddr(t)
	missing := filepath.Join(t.TempDir(), "missing")
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"daemon unreachable", []string{"status", "--addr", addr}, "cannot reach nightshiftd at " + addr + "\n"},
		{"token file missing", []string{"status", "--addr", addr, "--token-file", missing}, "cannot read the client token at " + missing + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			code, stdout, stderr := newClient(t).run(tt.args...)

			if code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			if stderr != tt.want {
				t.Errorf("stderr = %q, want %q", stderr, tt.want)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
		})
	}
}

func TestRun_PrintsTheErrorMessageOfAnErrorAnswer(t *testing.T) {
	t.Parallel()
	const body = `{"error_type":"unauthorized","message":"the client token is missing or wrong"}`
	for _, asJSON := range []bool{false, true} {
		name := "text"
		if asJSON {
			name = "json"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, http.StatusUnauthorized, body)
			args := []string{"status", "--addr", d.addr()}
			if asJSON {
				args = append(args, "--json")
			}

			code, stdout, stderr := newClient(t).run(args...)

			if code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			if want := "the client token is missing or wrong\n"; stderr != want {
				t.Errorf("stderr = %q, want %q", stderr, want)
			}
			if !asJSON {
				if stdout != "" {
					t.Errorf("stdout = %q, want nothing", stdout)
				}
				return
			}
			var got, want any
			if err := json.Unmarshal([]byte(stdout), &got); err != nil {
				t.Fatalf("stdout %q is not JSON: %v", stdout, err)
			}
			json.Unmarshal([]byte(body), &want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("stdout = %v, want the error body %v", got, want)
			}
		})
	}
}

func TestRun_UsageErrorsSendNoRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		// want is a line the usage holds: the command's synopsis, or the
		// list of commands when no command was recognised.
		want string
	}{
		{"no command", nil, "  status "},
		{"unknown command", []string{"frobnicate"}, "  status "},
		{"unknown flag", []string{"status", "--nope"}, "usage: nightshift status"},
		{"extra argument", []string{"status", "extra"}, "usage: nightshift status"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, http.StatusOK, reachableStatus)
			c := newClient(t)
			c.vars["NIGHTSHIFT_ADDR"] = d.addr()

			code, stdout, stderr := c.run(tt.args...)

			if code != 2 {
				t.Errorf("exit code = %d, want 2", code)
			}
			if !strings.Contains(stderr, "usage: nightshift") || !strings.Contains(stderr, tt.want) {
				t.Errorf("stderr = %q, want a usage holding %q", stderr, tt.want)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
			if got := d.seen(); len(got) != 0 {
				t.Errorf("the daemon saw %v, want no request", got)
			}
		})
	}
}

func TestSessionLog_PrintsTheStreamOrTheRefusal(t *testing.T) {
	t.Parallel()
	const stream = "{\"type\":\"system\"}\n{\"type\":\"result\",\"is_error\":false}\n"
	const id = "6f1c2a4e-9b3d-4c7a-8e2f-0a1b2c3d4e5f"
	tests := []struct {
		name           string
		status         int
		body           string
		args           []string
		code           int
		stdout, stderr string
	}{
		{"the stream", http.StatusOK, stream, []string{"session", "log", id}, 0, stream, ""},
		{"the stream with --json", http.StatusOK, stream, []string{"session", "log", id, "--json"}, 0, stream, ""},
		{"an unknown session", http.StatusNotFound, `{"error_type":"not_found","message":"no session ` + id + `"}`,
			[]string{"session", "log", id}, 1, "", "no session " + id + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, tt.status, tt.body)
			c := newClient(t)
			c.vars["NIGHTSHIFT_ADDR"] = d.addr()

			code, stdout, stderr := c.run(tt.args...)

			if code != tt.code || stdout != tt.stdout || stderr != tt.stderr {
				t.Errorf("exit code, stdout, stderr = %d, %q, %q; want %d, %q, %q", code, stdout, stderr, tt.code, tt.stdout, tt.stderr)
			}
			if got := d.seen(); len(got) != 1 || got[0].method != http.MethodGet || got[0].path != "/api/v1/sessions/"+id+"/log" {
				t.Errorf("the daemon saw %v, want GET /api/v1/sessions/%s/log", got, id)
			}
		})
	}
	t.Run("no session id", func(t *testing.T) {
		t.Parallel()
		d := newFakeDaemon(t, http.StatusOK, stream)
		c := newClient(t)
		c.vars["NIGHTSHIFT_ADDR"] = d.addr()

		code, stdout, stderr := c.run("session", "log")

		if code != 2 || stdout != "" || !strings.Contains(stderr, "usage: nightshift session log") {
			t.Errorf("exit code, stdout, stderr = %d, %q, %q; want 2, nothing and the usage of session log", code, stdout, stderr)
		}
		if got := d.seen(); len(got) != 0 {
			t.Errorf("the daemon saw %v, want no request", got)
		}
	})
}

func TestItemNote_PrintsTheNoteOrTheRefusal(t *testing.T) {
	t.Parallel()
	const note = `{"id":1,"item":7,"text":"Keep the old log line","time":"2026-11-29T09:00:00Z","delivered":null}`
	tests := []struct {
		name           string
		args           []string
		status         int
		body           string
		code           int
		stdout, stderr string
	}{
		{"the note", []string{"item", "note", "7", "Keep the old log line"}, 201, note, 0, "note 1 added to item 7\n", ""},
		{"the note with --json", []string{"item", "note", "7", "Keep the old log line", "--json"}, 201, note, 0, note, ""},
		{"a note to an item that has landed", []string{"item", "note", "7", "Keep the old log line"}, 409,
			`{"error_type":"conflict","message":"item 7 has landed; create a new item"}`, 1, "", "item 7 has landed; create a new item\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, tt.status, tt.body)

			code, stdout, stderr := newClient(t).run(append(tt.args, "--addr", d.addr())...)

			if code != tt.code || stdout != tt.stdout || stderr != tt.stderr {
				t.Errorf("exit code, stdout, stderr = %d, %q, %q; want %d, %q, %q", code, stdout, stderr, tt.code, tt.stdout, tt.stderr)
			}
			got := d.seen()
			if len(got) != 1 || got[0].method != http.MethodPost || got[0].path != "/api/v1/items/7/notes" {
				t.Fatalf("the daemon saw %+v, want one POST /api/v1/items/7/notes", got)
			}
			var body map[string]any
			if err := json.Unmarshal([]byte(got[0].body), &body); err != nil || !reflect.DeepEqual(body, map[string]any{"text": "Keep the old log line"}) {
				t.Errorf("the request's body is %q, want the text alone", got[0].body)
			}
		})
	}
}

func TestItemNote_RefusesAWrongCommandLine(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
	}{
		{"no argument", []string{"item", "note"}},
		{"no text", []string{"item", "note", "7"}},
		{"a third argument", []string{"item", "note", "7", "a", "b"}},
		{"a number that is not one", []string{"item", "note", "x", "a"}},
		{"an empty text", []string{"item", "note", "7", ""}},
		{"a text of 20,001 code points", []string{"item", "note", "7", strings.Repeat("é", 20_001)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, 201, `{}`)

			code, stdout, stderr := newClient(t).run(append(tt.args, "--addr", d.addr())...)

			if code != 2 || stdout != "" || !strings.Contains(stderr, "usage: nightshift item note") {
				t.Errorf("exit code, stdout, stderr = %d, %q, %q; want 2, nothing and the usage of item note", code, stdout, stderr)
			}
			if got := d.seen(); len(got) != 0 {
				t.Errorf("the daemon saw %v, want no request", got)
			}
		})
	}
}

func TestItemTakeOver_PrintsWhereToPushOrTheRefusal(t *testing.T) {
	t.Parallel()
	const answer = `{"item":{"number":7,"workspace":"demo","state":"implementing","markers":["paused","taken over"]},` +
		`"git_url":"https://hub.example/git/acme/demo--i7.git","branch":"item-7","version":3}`
	tests := []struct {
		name           string
		args           []string
		status         int
		body           string
		code           int
		stdout, stderr string
	}{
		{"the take-over", []string{"item", "take-over", "7"}, 200, answer, 0,
			"item 7 taken over\ngit https://hub.example/git/acme/demo--i7.git\nbranch item-7\n", ""},
		{"the take-over with --json", []string{"item", "take-over", "7", "--json"}, 200, answer, 0, answer, ""},
		{"an item with no change yet", []string{"item", "take-over", "7"}, 409,
			`{"error_type":"conflict","message":"item 7 has no change yet"}`, 1, "", "item 7 has no change yet\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, tt.status, tt.body)

			code, stdout, stderr := newClient(t).run(append(tt.args, "--addr", d.addr())...)

			if code != tt.code || stdout != tt.stdout || stderr != tt.stderr {
				t.Errorf("exit code, stdout, stderr = %d, %q, %q; want %d, %q, %q", code, stdout, stderr, tt.code, tt.stdout, tt.stderr)
			}
			if got := d.seen(); len(got) != 1 || got[0].method != http.MethodPost || got[0].path != "/api/v1/items/7/take-over" {
				t.Errorf("the daemon saw %+v, want one POST /api/v1/items/7/take-over", got)
			}
		})
	}
}

func TestItemTakeOver_RefusesAWrongCommandLine(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
	}{
		{"no argument", []string{"item", "take-over"}},
		{"a number that is not one", []string{"item", "take-over", "x"}},
		{"a second argument", []string{"item", "take-over", "7", "8"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, 200, `{}`)

			code, stdout, stderr := newClient(t).run(append(tt.args, "--addr", d.addr())...)

			if code != 2 || stdout != "" || !strings.Contains(stderr, "usage: nightshift item take-over") {
				t.Errorf("exit code, stdout, stderr = %d, %q, %q; want 2, nothing and the usage of item take-over", code, stdout, stderr)
			}
			if got := d.seen(); len(got) != 0 {
				t.Errorf("the daemon saw %v, want no request", got)
			}
		})
	}
}

func TestPauseAndResume_PrintTheirLineOrTheRefusal(t *testing.T) {
	t.Parallel()
	const (
		item      = `{"number":7,"workspace":"demo","state":"implementing","markers":["paused"]}`
		workspace = `{"slug":"demo","state":"green","paused":true}`
	)
	tests := []struct {
		name           string
		args           []string
		path           string
		status         int
		body           string
		code           int
		stdout, stderr string
	}{
		{"item pause", []string{"item", "pause", "7"}, "/api/v1/items/7/pause", 200, item, 0, "paused item 7\n", ""},
		{"item pause with --json", []string{"item", "pause", "7", "--json"}, "/api/v1/items/7/pause", 200, item, 0, item, ""},
		{"item resume", []string{"item", "resume", "7"}, "/api/v1/items/7/resume", 200, item, 0, "resumed item 7\n", ""},
		{"workspace pause", []string{"workspace", "pause", "demo"}, "/api/v1/workspaces/demo/pause", 200, workspace, 0, "paused demo\n", ""},
		{"workspace pause with --json", []string{"workspace", "pause", "demo", "--json"}, "/api/v1/workspaces/demo/pause", 200, workspace, 0, workspace, ""},
		{"workspace resume", []string{"workspace", "resume", "demo"}, "/api/v1/workspaces/demo/resume", 200, workspace, 0, "resumed demo\n", ""},
		{"the pause of an unknown item", []string{"item", "pause", "999"}, "/api/v1/items/999/pause", 404,
			`{"error_type":"not_found","message":"item 999 does not exist"}`, 1, "", "item 999 does not exist\n"},
		{"the resume of an item that is not paused", []string{"item", "resume", "7"}, "/api/v1/items/7/resume", 409,
			`{"error_type":"conflict","message":"item 7 is not paused"}`, 1, "", "item 7 is not paused\n"},
		{"the pause of a paused workspace", []string{"workspace", "pause", "demo"}, "/api/v1/workspaces/demo/pause", 409,
			`{"error_type":"conflict","message":"workspace demo is already paused"}`, 1, "", "workspace demo is already paused\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, tt.status, tt.body)

			code, stdout, stderr := newClient(t).run(append(tt.args, "--addr", d.addr())...)

			if code != tt.code || stdout != tt.stdout || stderr != tt.stderr {
				t.Errorf("exit code, stdout, stderr = %d, %q, %q; want %d, %q, %q", code, stdout, stderr, tt.code, tt.stdout, tt.stderr)
			}
			if got := d.seen(); len(got) != 1 || got[0].method != http.MethodPost || got[0].path != tt.path {
				t.Errorf("the daemon saw %+v, want one POST %s", got, tt.path)
			}
		})
	}
}

// statsRow is a workspace's row of GET /api/v1/stats with the members
// given replacing those of the demo row of 30 days.
func statsRow(replace ...string) string {
	members := []string{`"workspace":"demo"`, `"done":2`, `"abandoned":1`, `"first_pass":50`, `"sessions_per_item":4`,
		`"reverted":1`, `"taken_over":1`, `"decisions_per_done_item":1.5`, `"decision_wait_seconds":7200`,
		`"creation_to_done_seconds":50400`, `"tokens_per_done_item":1175`}
	for _, r := range replace {
		name, _, _ := strings.Cut(r, ":")
		for i, m := range members {
			if strings.HasPrefix(m, name+":") {
				members[i] = r
			}
		}
	}
	return "{" + strings.Join(members, ",") + "}"
}

func TestStats_PrintsTheNumbersOfEachWorkspace(t *testing.T) {
	t.Parallel()
	const demo = "demo, last 30 days\n  done 2, abandoned 1\n  first pass 50%, sessions per item 4\n  reverted 1, taken over 1\n" +
		"  decisions per done item 1.5, decision wait 2h 0m\n  creation to done 14h 0m\n  tokens per done item 1175\n"
	empty := statsRow(`"workspace":"empty"`, `"done":0`, `"abandoned":0`, `"first_pass":null`, `"sessions_per_item":null`,
		`"reverted":0`, `"taken_over":0`, `"decisions_per_done_item":null`, `"decision_wait_seconds":null`,
		`"creation_to_done_seconds":null`, `"tokens_per_done_item":null`)
	tests := []struct {
		name   string
		args   []string
		query  string
		body   string
		stdout string
	}{
		{"the demo row of 30 days", []string{"stats", "demo", "--days", "30"}, "days=30&workspace=demo",
			`{"days":30,"workspaces":[` + statsRow() + `]}`, demo},
		{"the days before the slug", []string{"stats", "--days", "30", "demo"}, "days=30&workspace=demo",
			`{"days":30,"workspaces":[` + statsRow() + `]}`, demo},
		{"every workspace, nothing asked", []string{"stats"}, "",
			`{"days":30,"workspaces":[` + statsRow() + `,` + empty + `]}`,
			demo + "empty, last 30 days\n  done 0, abandoned 0\n  first pass -, sessions per item -\n  reverted 0, taken over 0\n" +
				"  decisions per done item -, decision wait -\n  creation to done -\n  tokens per done item -\n"},
		{"a wait of a day and more", []string{"stats", "demo"}, "workspace=demo",
			`{"days":30,"workspaces":[` + statsRow(`"decision_wait_seconds":93600`, `"creation_to_done_seconds":540`,
				`"sessions_per_item":3.5`, `"tokens_per_done_item":1175.5`) + `]}`,
			"demo, last 30 days\n  done 2, abandoned 1\n  first pass 50%, sessions per item 3.5\n  reverted 1, taken over 1\n" +
				"  decisions per done item 1.5, decision wait 1d 2h\n  creation to done 9m\n  tokens per done item 1175.5\n"},
		{"--json", []string{"stats", "demo", "--days", "30", "--json"}, "days=30&workspace=demo",
			`{"days":30,"workspaces":[` + statsRow() + `]}`, `{"days":30,"workspaces":[` + statsRow() + `]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, 200, tt.body)

			code, stdout, stderr := newClient(t).run(append(tt.args, "--addr", d.addr())...)

			if code != 0 || stdout != tt.stdout || stderr != "" {
				t.Errorf("exit code, stdout, stderr = %d, %q, %q; want 0, %q, nothing", code, stdout, stderr, tt.stdout)
			}
			if got := d.seen(); len(got) != 1 || got[0].method != http.MethodGet || got[0].path != "/api/v1/stats" || got[0].query != tt.query {
				t.Errorf("the daemon saw %+v, want one GET /api/v1/stats?%s", got, tt.query)
			}
		})
	}
}

func TestStats_RefusesAWrongCommandLine(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
	}{
		{"no days", []string{"stats", "--days", "0"}},
		{"more days than a year", []string{"stats", "--days", "366"}},
		{"days that are no number", []string{"stats", "--days", "x"}},
		{"days with a fraction", []string{"stats", "demo", "--days", "1.5"}},
		{"a second slug", []string{"stats", "a", "b"}},
		{"an unknown flag", []string{"stats", "--weeks", "2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, 200, `{"days":30,"workspaces":[]}`)

			code, stdout, stderr := newClient(t).run(append(tt.args, "--addr", d.addr())...)

			if code != 2 || stdout != "" || !strings.Contains(stderr, "usage: nightshift stats") {
				t.Errorf("exit code, stdout, stderr = %d, %q, %q; want 2, nothing and the usage of stats", code, stdout, stderr)
			}
			if got := d.seen(); len(got) != 0 {
				t.Errorf("the daemon saw %v, want no request", got)
			}
		})
	}
}

func TestBrief_PrintsTheServedBrief(t *testing.T) {
	t.Parallel()
	const body = `{"since":"2026-11-27T07:00:00Z","until":"2026-11-28T07:00:00Z",` +
		`"text":"brief 2026-11-27T07:00:00Z to 2026-11-28T07:00:00Z\n\ndemo\n  tokens: planner 0, implementer 0, reviewer 0, total 0 of 7000 a day",` +
		`"workspaces":[]}`
	tests := []struct {
		name   string
		args   []string
		stdout string
	}{
		{"the text", []string{"brief"},
			"brief 2026-11-27T07:00:00Z to 2026-11-28T07:00:00Z\n\ndemo\n  tokens: planner 0, implementer 0, reviewer 0, total 0 of 7000 a day\n"},
		{"--json", []string{"brief", "--json"}, body},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, 200, body)

			code, stdout, stderr := newClient(t).run(append(tt.args, "--addr", d.addr())...)

			if code != 0 || stdout != tt.stdout || stderr != "" {
				t.Errorf("exit code, stdout, stderr = %d, %q, %q; want 0, %q, nothing", code, stdout, stderr, tt.stdout)
			}
			if got := d.seen(); len(got) != 1 || got[0].method != http.MethodGet || got[0].path != "/api/v1/brief" || got[0].query != "" {
				t.Errorf("the daemon saw %+v, want one GET /api/v1/brief", got)
			}
		})
	}
}

func TestBrief_RefusesAnArgument(t *testing.T) {
	t.Parallel()
	d := newFakeDaemon(t, 200, `{"text":"brief"}`)

	code, stdout, stderr := newClient(t).run("brief", "extra", "--addr", d.addr())

	if code != 2 || stdout != "" || !strings.Contains(stderr, "usage: nightshift brief") {
		t.Errorf("exit code, stdout, stderr = %d, %q, %q; want 2, nothing and the usage of brief", code, stdout, stderr)
	}
	if got := d.seen(); len(got) != 0 {
		t.Errorf("the daemon saw %v, want no request", got)
	}
}
