package session_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/cli"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

const clientToken = "client-token"

// streamLines are three lines a fake claude prints.
var streamLines = []string{
	`{"type":"system","subtype":"init"}`,
	`{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":1,"output_tokens":1}}}`,
	`{"type":"result","is_error":false,"result":"done"}`,
}

// router is an API server with the session routes of f.
func (f *fixture) router() *api.Server {
	srv := api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.svc.Mount(srv)
	return srv
}

// getLog asks the router for the stream of the session id.
func getLog(srv *api.Server, id string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/"+id+"/log", nil)
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestRun_KeepsTheStreamAndServesIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.claude.Script(t, `printf '{}' > "$(arg result)"`+"\n"+emit(streamLines...)+"\necho oops >&2")
	want := strings.Join(streamLines, "\n") + "\n"

	res := f.run(t, f.spec(t, session.RoleImplementer))

	if wantPath := filepath.Join(f.storeDir, "streams", res.ID+".jsonl"); res.StreamPath != wantPath {
		t.Errorf("stream path = %s, want %s", res.StreamPath, wantPath)
	}
	if got, err := os.ReadFile(res.StreamPath); err != nil || string(got) != want {
		t.Errorf("stream = %q, %v; want %q", got, err, want)
	}
	if got, err := os.ReadFile(strings.TrimSuffix(res.StreamPath, ".jsonl") + ".stderr"); err != nil || string(got) != "oops\n" {
		t.Errorf("stderr file = %q, %v; want oops", got, err)
	}

	srv := f.router()
	r := getLog(srv, res.ID)
	if r.Code != http.StatusOK || r.Header().Get("Content-Type") != "application/x-ndjson" || r.Body.String() != want {
		t.Errorf("GET log = %d %q %q, want 200 application/x-ndjson %q", r.Code, r.Header().Get("Content-Type"), r.Body.String(), want)
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte(clientToken+"\n"), 0o600)
	for _, extra := range [][]string{nil, {"--json"}} {
		var stdout, stderr bytes.Buffer
		args := append([]string{"session", "log", res.ID, "--addr", ts.Listener.Addr().String(), "--token-file", tokenFile}, extra...)
		code := cli.Run(args, cli.Env{Home: t.TempDir(), Getenv: func(string) string { return "" }, Stdout: &stdout, Stderr: &stderr})
		if code != 0 || stdout.String() != want {
			t.Errorf("nightshift %s = %d, %q (stderr %q); want 0, %q", strings.Join(args, " "), code, stdout.String(), stderr.String(), want)
		}
	}
}

func TestLog_ServesTheLinesSoFarOfARunningSession(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	gate := filepath.Join(t.TempDir(), "go")
	f.claude.Script(t, emit(streamLines[:2]...)+"\nwhile [ ! -e '"+gate+"' ]; do sleep 0.02; done\n"+completes)
	srv := f.router()
	spec := f.spec(t, session.RoleImplementer)
	done := make(chan session.RunResult, 1)
	go func() {
		res, _ := f.svc.Run(context.Background(), spec)
		done <- res
	}()

	want := strings.Join(streamLines[:2], "\n") + "\n"
	var got string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if sessions := f.hub.Sessions(); len(sessions) == 1 {
			if r := getLog(srv, sessions[0].ID); r.Code == http.StatusOK {
				if got = r.Body.String(); got == want {
					break
				}
			}
		}
	}
	os.WriteFile(gate, nil, 0o644)
	<-done
	if got != want {
		t.Errorf("the log of the running session = %q, want %q", got, want)
	}
}

func TestPruneStreams_RemovesTheStreamsOfSessionsEndedOver30DaysAgo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.claude.Script(t, completes)
	old := f.run(t, f.spec(t, session.RoleImplementer))
	f.clock.Set(t0.Add(2 * 24 * time.Hour))
	recent := f.run(t, f.spec(t, session.RoleImplementer))
	f.clock.Set(t0.Add(31 * 24 * time.Hour))

	if err := f.svc.PruneStreams(context.Background()); err != nil {
		t.Fatalf("PruneStreams: %v", err)
	}

	for _, path := range []string{old.StreamPath, strings.TrimSuffix(old.StreamPath, ".jsonl") + ".stderr"} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s of the session ended 31 days ago: %v, want it removed", path, err)
		}
	}
	if _, err := os.Stat(recent.StreamPath); err != nil {
		t.Errorf("the stream of the session ended 29 days ago: %v, want it kept", err)
	}
	if r := getLog(f.router(), old.ID); r.Code != http.StatusNotFound ||
		!strings.Contains(r.Body.String(), "the stream of session "+old.ID+" is no longer kept") {
		t.Errorf("GET log of the pruned session = %d %s, want 404 naming the stream as no longer kept", r.Code, r.Body.String())
	}
}

func TestLog_RefusesAnUnknownSessionOrARemovedStream(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.claude.Script(t, completes)
	pruned := f.run(t, f.spec(t, session.RoleImplementer))
	f.clock.Set(t0.Add(31 * 24 * time.Hour))
	if err := f.svc.PruneStreams(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := f.router()
	const unknown = "6f1c2a4e-9b3d-4c7a-8e2f-0a1b2c3d4e5f"
	tests := []struct{ name, id, message string }{
		{"an unknown session", unknown, "no session " + unknown},
		{"a text that is no UUID", "nope", "no session nope"},
		{"a removed stream", pruned.ID, "the stream of session " + pruned.ID + " is no longer kept"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := getLog(srv, tt.id)
			var body struct {
				ErrorType string `json:"error_type"`
				Message   string `json:"message"`
			}
			json.Unmarshal(r.Body.Bytes(), &body)
			if r.Code != http.StatusNotFound || body.ErrorType != "not_found" || body.Message != tt.message {
				t.Errorf("GET log = %d %s, want 404 not_found %q", r.Code, r.Body.String(), tt.message)
			}
		})
	}
}

func TestRun_KeepsTheSessionsTokenOutOfItsStreams(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// A session that prints its environment prints git's settings, which
	// hold the token as the HTTP Basic credential.
	f.claude.Script(t, "env\nenv >&2\n"+completes)

	res := f.run(t, f.spec(t, session.RoleImplementer))

	if res.Outcome != session.Completed {
		t.Fatalf("outcome = %s, %q; want completed", res.Outcome, res.Reason)
	}
	secrets := secretForms(f.minted(t, 0).PAT())
	served := getLog(f.router(), res.ID).Body.String()
	stderr, _ := os.ReadFile(strings.TrimSuffix(res.StreamPath, ".jsonl") + ".stderr")
	for name, text := range map[string]string{"the stream": served, "the standard error": string(stderr)} {
		if !strings.Contains(text, "GIT_CONFIG_VALUE_0=Authorization: Basic <redacted>") {
			t.Errorf("%s does not hold the session's environment with the credential taken out:\n%s", name, text)
		}
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				t.Errorf("%s holds the session's token", name)
			}
		}
	}
}

func TestStreamWriter_TakesASecretOutAcrossWrites(t *testing.T) {
	t.Parallel()
	secrets := []string{"SECRET-1", "other"}
	tests := []struct {
		name   string
		writes []string
		want   string
	}{
		{"within one write", []string{"a SECRET-1 b\n"}, "a <redacted> b\n"},
		{"split across two writes", []string{"a SEC", "RET-1 b\n"}, "a <redacted> b\n"},
		{"split across three writes", []string{"a S", "ECRET", "-1 b\n"}, "a <redacted> b\n"},
		{"a start that turns out to be no secret", []string{"a SEC", "OND b\n"}, "a SECOND b\n"},
		{"a start at the end of the output", []string{"a SEC"}, "a SEC"},
		{"two secrets, one of them split", []string{"other SECRET-1 oth", "er\n"}, "<redacted> <redacted> <redacted>\n"},
		{"no secret", []string{"plain\n", "text\n"}, "plain\ntext\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			w := session.NewStreamWriter(&out, secrets, func(error) {})
			for _, text := range tt.writes {
				if n, err := w.Write([]byte(text)); n != len(text) || err != nil {
					t.Errorf("Write(%q) = %d, %v; want all of it taken", text, n, err)
				}
			}
			w.Flush()
			if out.String() != tt.want {
				t.Errorf("written = %q, want %q", out.String(), tt.want)
			}
		})
	}
}

// failingWriter refuses its first writes and takes the others.
type failingWriter struct {
	failures int
	taken    bytes.Buffer
}

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.failures > 0 {
		w.failures--
		return 0, errors.New("no space left on device")
	}
	return w.taken.Write(p)
}

func TestStreamWriter_ReportsItsFirstWriteErrorOnceAndGoesOn(t *testing.T) {
	t.Parallel()
	file := &failingWriter{failures: 2}
	var reported []string
	w := session.NewStreamWriter(file, nil, func(err error) { reported = append(reported, err.Error()) })

	for _, line := range []string{"one\n", "two\n", "three\n"} {
		if n, err := w.Write([]byte(line)); n != len(line) || err != nil {
			t.Errorf("Write(%q) = %d, %v; want the session's output taken whatever the file does", line, n, err)
		}
	}
	w.Flush()

	if len(reported) != 1 || reported[0] != "no space left on device" {
		t.Errorf("reported %q, want the first error once", reported)
	}
	if file.taken.String() != "three\n" {
		t.Errorf("the file took %q, want what was written once it took writes again", file.taken.String())
	}
}

func TestRun_PassesALineOverTheLimitThroughUnread(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// A line of nine mebibytes, whose usage is not read: reading it would
	// take the whole line into memory.
	const pad = 9 << 20
	const head, tail = `{"type":"assistant","message":{"id":"big","usage":{"input_tokens":5}},"pad":"`, `"}`
	f.claude.Script(t, emit(assistantLine("m1", `{"input_tokens":600}`))+"\n"+
		"printf '%s' '"+head+"'\n"+
		fmt.Sprintf("head -c %d /dev/zero | tr '\\0' a\n", pad)+
		"printf '%s\\n' '"+tail+"'\n"+completes)

	res := f.run(t, f.spec(t, session.RoleImplementer))

	if res.Outcome != session.Completed || res.Usage.Tokens() != 600 {
		t.Errorf("the session = %s, %q with %d tokens; want completed with the 600 of the line within the limit", res.Outcome, res.Reason, res.Usage.Tokens())
	}
	data, err := os.ReadFile(res.StreamPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n"))
	if len(lines) != 3 {
		t.Fatalf("the stream holds %d lines, want 3", len(lines))
	}
	if long := lines[1]; len(long) != len(head)+pad+len(tail) || !bytes.HasPrefix(long, []byte(head)) || !bytes.HasSuffix(long, []byte(tail)) {
		t.Errorf("the long line is %d bytes in the stream, want it unchanged with %d", len(long), len(head)+pad+len(tail))
	}
}

// TestRun_CountsTheTokensOfARecordedClaudeStream reads a stream claude
// itself wrote. testdata/claude_stream.jsonl is the standard output of
// claude 2.1.332, run as a session runs it (claude -p <prompt> --model
// haiku and the session's other flags), with the paths and the local
// configuration of its init event and the output of its hook event taken
// out. Its three assistant messages report 6 input, 24700 cache-creation,
// 46663 cache-read and 23 output tokens, the second message in two events;
// its result event reports the same with 212 output tokens.
func TestRun_CountsTheTokensOfARecordedClaudeStream(t *testing.T) {
	t.Parallel()
	recorded, err := filepath.Abs(filepath.Join("testdata", "claude_stream.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	var mu sync.Mutex
	var counts []int64
	f.svc.ObserveUsage(func(ch session.UsageChange) {
		mu.Lock()
		defer mu.Unlock()
		counts = append(counts, ch.Tokens)
	})
	f.claude.Script(t, `printf '{}' > "$(arg result)"`+"\n"+`cat '`+recorded+`'`)

	res := f.run(t, f.spec(t, session.RoleImplementer))

	if res.Outcome != session.Completed {
		t.Fatalf("outcome = %s, %q; want completed", res.Outcome, res.Reason)
	}
	want := session.Usage{InputTokens: 6, OutputTokens: 212, CacheCreationTokens: 24700, CacheReadTokens: 46663}
	if res.Usage != want || res.Usage.Tokens() != 24918 {
		t.Errorf("usage = %+v, %d tokens; want %+v, 24918 tokens", res.Usage, res.Usage.Tokens(), want)
	}
	// While it ran, the count was that of the messages, each once.
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(counts, 24729) || counts[len(counts)-1] != 24918 {
		t.Errorf("counts while running = %v, want 24729 after the last message and 24918 at the end", counts)
	}
	usage := f.hub.Usage(res.ID)
	if len(usage) != 1 || usage[0].InputTokens != 6 || usage[0].OutputTokens != 212 || usage[0].CacheReadTokens != 46663 {
		t.Errorf("usage records = %+v, want one with input 6, output 212, cache read 46663", usage)
	}
	if s, _ := f.hub.Session(res.ID); s.CacheCreationInputTokens != 24700 {
		t.Errorf("hub session = %+v, want cache creation 24700", s)
	}
}
