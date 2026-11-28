package session_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
