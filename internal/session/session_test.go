package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// emit is a shell line printing each line on its own line of stdout.
func emit(lines ...string) string {
	quoted := make([]string, len(lines))
	for i, l := range lines {
		quoted[i] = "'" + strings.ReplaceAll(l, "'", `'\''`) + "'"
	}
	return "printf '%s\\n' " + strings.Join(quoted, " ")
}

func TestRun_RegistersTheSessionOnTheHubWithATokenOfTheFork(t *testing.T) {
	t.Parallel()
	tests := []struct{ role, model, scope string }{
		{session.RolePlanner, "m-plan", "git:write"},
		{session.RoleImplementer, "m-impl", "git:write"},
		{session.RoleReviewer, "m-review", "git:read"},
	}
	for _, tt := range tests {
		t.Run(tt.role, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.claude.Script(t, completes)
			spec := f.spec(t, tt.role)
			var mu sync.Mutex
			var during []string
			spec.Accept = func(_ context.Context, res session.RunResult) error {
				s, _ := f.hub.Session(res.ID)
				mu.Lock()
				during = append(during, s.Status)
				mu.Unlock()
				return nil
			}

			res := f.run(t, spec)

			if !uuidPattern.MatchString(res.ID) {
				t.Errorf("session id = %q, want a UUID", res.ID)
			}
			got, ok := f.hub.Session(res.ID)
			if !ok {
				t.Fatalf("the hub holds no session %s; it holds %v", res.ID, f.hub.Sessions())
			}
			var metadata any
			json.Unmarshal(got.Metadata, &metadata)
			if got.WorkspaceSlug != "demo" || got.Archetype != tt.role || got.Model != tt.model ||
				!reflect.DeepEqual(metadata, map[string]any{"item": float64(f.item.Number)}) {
				t.Errorf("hub session = %+v (metadata %v), want workspace demo, archetype %s, model %s, metadata {item: %d}",
					got, metadata, tt.role, tt.model, f.item.Number)
			}
			if tt.role != session.RoleReviewer && !slices.Equal(during, []string{"active"}) {
				t.Errorf("hub session status while the session ran = %q, want active", during)
			}
			tok := f.minted(t, 0)
			if tok.Workspace != f.fork || !slices.Equal(tok.Permissions, []string{tt.scope}) || tok.Expires != 30 {
				t.Errorf("minted token bound to %q with %q expiring in %d days, want %s, [%s], 30",
					tok.Workspace, tok.Permissions, tok.Expires, f.fork, tt.scope)
			}
			if leaks := filesHolding(t, secretForms(tok.PAT()), f.storeDir, f.dir); len(leaks) > 0 {
				t.Errorf("the token's value is in %q", leaks)
			}
			for _, secret := range secretForms(tok.PAT()) {
				if strings.Contains(f.logged.String(), secret) {
					t.Errorf("the log holds the token's value: %q", f.logged.String())
				}
			}
			started := f.entries(t, "session_started")
			if len(started) != 1 || !strings.Contains(started[0].Text, tt.role) || !strings.Contains(started[0].Text, res.ID) ||
				started[0].Unread {
				t.Errorf("session_started entries = %+v, want one naming %s and %s, not unread", started, tt.role, res.ID)
			}
			if !slices.Contains(f.events(t), "session.started") {
				t.Errorf("events = %q, want session.started", f.events(t))
			}
		})
	}
}

func TestRun_BringsTheItemsCloneToTheForksBranch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	branch := f.branch()

	f.claude.Script(t, `cat "$(arg rework)" > "$rec/findings"
echo left > left.txt
echo a > a.txt && git add a.txt && git commit -q -m pushed
git push -q origin HEAD:refs/heads/`+branch+` 2> "$rec/push.err"
echo b > b.txt && git add b.txt && git commit -q -m unpushed
`+completes)
	spec := f.spec(t, session.RoleImplementer)
	spec.Prompt = "af-impl x --rework {input:findings} --result {result}"
	spec.Inputs = map[string]string{"findings": "[]"}
	first := f.run(t, spec)
	if first.Outcome != session.Completed {
		t.Fatalf("first session: %s, %q; want completed", first.Outcome, first.Reason)
	}

	calls := f.claude.Calls(t)
	if len(calls) != 1 {
		t.Fatalf("claude ran %d times, want once", len(calls))
	}
	run := filepath.Join(f.dir, "items", fmt.Sprint(f.item.Number), "run", first.ID)
	wantArgs := []string{"-p", "af-impl x --rework " + filepath.Join(run, "findings") + " --result " + filepath.Join(run, "result.json"),
		"--model", "m-impl", "--output-format", "stream-json", "--verbose", "--permission-mode", "bypassPermissions",
		"--disallowedTools", "ScheduleWakeup,CronCreate"}
	if !slices.Equal(calls[0].Args, wantArgs) {
		t.Errorf("claude's arguments = %q, want %q", calls[0].Args, wantArgs)
	}
	if calls[0].Dir != f.clone() {
		t.Errorf("claude ran in %s, want the clone %s", calls[0].Dir, f.clone())
	}
	if got := calls[0].Record("findings"); got != "[]" {
		t.Errorf("the input file held %q, want []", got)
	}
	if got := git(t, f.clone(), "rev-parse", "--abbrev-ref", "HEAD"); got != branch {
		t.Errorf("the clone is on %q, want %s", got, branch)
	}
	pushed := false
	for _, p := range f.hub.Pushes() {
		if p.Repository == f.forkRepo.Path() && p.Credential == f.minted(t, 0).PAT() &&
			slices.Contains(p.Options, "parley.session="+first.ID) {
			pushed = true
		}
	}
	if !pushed {
		t.Errorf("pushes = %+v (push error %q), want one to %s with the session's token and parley.session=%s",
			f.hub.Pushes(), calls[0].Record("push.err"), f.forkRepo.Path(), first.ID)
	}

	f.claude.Script(t, `ls > "$rec/ls"; git log --format=%s > "$rec/log"
`+completes)
	if res := f.run(t, f.spec(t, session.RoleImplementer)); res.Outcome != session.Completed {
		t.Fatalf("second session: %s, %q; want completed", res.Outcome, res.Reason)
	}
	second := f.claude.Calls(t)[1]
	if !strings.Contains(second.Record("ls"), "left.txt") {
		t.Errorf("the second session saw %q, want left.txt among them", second.Record("ls"))
	}
	if log := second.Record("log"); !strings.HasPrefix(log, "unpushed\n") {
		t.Errorf("the second session's log = %q, want the unpushed commit on top", log)
	}

	forkHead := f.forkRepo.AddCommitTo(t, branch, map[string]string{"outside.txt": "x\n"}, "pushed from outside")
	os.WriteFile(filepath.Join(f.clone(), "local.txt"), []byte("local\n"), 0o644)
	git(t, f.clone(), "add", "local.txt")
	git(t, f.clone(), "commit", "-q", "-m", "local only")
	f.claude.Script(t, `git rev-parse HEAD > "$rec/head"
`+completes)
	if res := f.run(t, f.spec(t, session.RoleImplementer)); res.Outcome != session.Completed {
		t.Fatalf("third session: %s, %q; want completed", res.Outcome, res.Reason)
	}
	if got := strings.TrimSpace(f.claude.Calls(t)[2].Record("head")); got != forkHead {
		t.Errorf("the third session started at %s, want the fork's head %s", got, forkHead)
	}

	config, err := os.ReadFile(filepath.Join(f.clone(), ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(config)), "extraheader") {
		t.Errorf(".git/config holds an extraheader:\n%s", config)
	}
	for _, tok := range f.hub.MintedTokens() {
		for _, secret := range secretForms(tok.PAT()) {
			if strings.Contains(string(config), secret) {
				t.Errorf(".git/config holds a session's token:\n%s", config)
			}
		}
	}

	unknown := f.spec(t, session.RoleImplementer)
	unknown.Prompt = "af-impl x --rework {input:nope} --result {result}"
	res := f.run(t, unknown)
	if res.Outcome != session.Failed || res.Reason != `unknown input "nope"` {
		t.Errorf("a prompt naming an unknown input: %s, %q; want failed, unknown input \"nope\"", res.Outcome, res.Reason)
	}
}

func TestRun_CompletesWithTheResultFileOnceAccepted(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.claude.Script(t, completes)
	spec := f.spec(t, session.RoleImplementer)
	var mu sync.Mutex
	var accepted []session.RunResult
	var streamAtAccept string
	spec.Accept = func(_ context.Context, res session.RunResult) error {
		data, _ := os.ReadFile(res.StreamPath)
		mu.Lock()
		defer mu.Unlock()
		accepted = append(accepted, res)
		streamAtAccept = string(data)
		return nil
	}

	res, err := f.svc.Run(context.Background(), spec)

	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Outcome != session.Completed || res.Reason != "" {
		t.Errorf("outcome = %s, %q; want completed", res.Outcome, res.Reason)
	}
	if string(res.ResultFile) != `{"outcome":"written"}` {
		t.Errorf("result file = %q, want the bytes written", res.ResultFile)
	}
	if _, err := os.Stat(res.StreamPath); err != nil {
		t.Errorf("stream: %v", err)
	}
	if len(accepted) != 1 || accepted[0].ID != res.ID || string(accepted[0].ResultFile) != string(res.ResultFile) {
		t.Errorf("accept saw %+v, want the result once", accepted)
	}
	if !strings.Contains(streamAtAccept, `"type":"result"`) {
		t.Errorf("at the accept the stream was %q, want the process's whole output", streamAtAccept)
	}
}

func TestParseVerdict_TakesTheObjectOfTheLastMessage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, text string
		want       session.Verdict
		ok         bool
	}{
		{"an objection with text around it",
			`Here: {"verdict":"object","findings":[{"text":"t","file":"a.go","line":3,"criterion":"c"}]} done`,
			session.Verdict{Verdict: "object", Findings: []session.Finding{{Text: "t", File: "a.go", Line: 3, Criterion: "c"}}}, true},
		{"an agreement", `{"verdict":"agree","findings":[]}`, session.Verdict{Verdict: "agree", Findings: []session.Finding{}}, true},
		{"no object", "looks fine", session.Verdict{}, false},
		{"another verdict", `{"verdict":"maybe","findings":[]}`, session.Verdict{}, false},
		{"an objection without a finding", `{"verdict":"object","findings":[]}`, session.Verdict{}, false},
		{"an objection whose finding has no text", `{"verdict":"object","findings":[{"file":"a.go"}]}`, session.Verdict{}, false},
		{"no JSON between the braces", `{verdict} and {`, session.Verdict{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := session.ParseVerdict(tt.text)
			if ok != tt.ok || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ParseVerdict(%q) = %+v, %v; want %+v, %v", tt.text, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestRun_FailsWithTheReason(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		setup  func(f *fixture)
		script string
		accept error
		want   string
		// prefix makes want the start of the reason.
		prefix    bool
		noProcess bool
	}{
		{name: "the hub refuses the session",
			setup: func(f *fixture) {
				f.hub.SetError(hubtest.RouteCreateSession, &hubtest.ErrorAnswer{Status: 403, Name: "forbidden", Message: "the token cannot create sessions here"})
			},
			script: completes, want: "the token cannot create sessions here", noProcess: true},
		{name: "the hub refuses the token",
			setup: func(f *fixture) {
				f.hub.SetError(hubtest.RouteMintToken, &hubtest.ErrorAnswer{Status: 403, Name: "insufficient_scope", Message: "the calling token does not hold git:write"})
			},
			script: completes, want: "the calling token does not hold git:write", noProcess: true},
		{name: "the fork has no git endpoint",
			setup:  func(f *fixture) { f.forkRepo.SetAnswer(http.StatusNotFound) },
			script: completes, want: "fatal: repository", prefix: true, noProcess: true},
		{name: "the result event is an error",
			script: emit(resultLine(true, "API Error: overloaded\nmore")), want: "API Error: overloaded"},
		{name: "a long error is cut",
			script: emit(resultLine(true, strings.Repeat("a", 300))), want: strings.Repeat("a", 200)},
		{name: "claude exits with an error",
			script: "echo 'not logged in' >&2\necho 'second line' >&2\nexit 2", want: "not logged in"},
		{name: "claude exits silently", script: "exit 1", want: "exit status 1"},
		{name: "no result file", script: emit(resultLine(false, "done")), want: "no result"},
		{name: "a result file that is no JSON document",
			script: `printf 'x{' > "$(arg result)"` + "\n" + emit(resultLine(false, "done")), want: "no result"},
		{name: "the accept function refuses",
			script: completes, accept: errors.New("tasks still open\ndetail"), want: "tasks still open"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tt.setup != nil {
				tt.setup(f)
			}
			f.claude.Script(t, tt.script)
			spec := f.spec(t, session.RoleImplementer)
			var mu sync.Mutex
			accepts := 0
			spec.Accept = func(context.Context, session.RunResult) error {
				mu.Lock()
				defer mu.Unlock()
				accepts++
				return tt.accept
			}

			res, err := f.svc.Run(context.Background(), spec)

			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.Outcome != session.Failed {
				t.Errorf("outcome = %q, want failed", res.Outcome)
			}
			if tt.prefix && !strings.HasPrefix(res.Reason, tt.want) || !tt.prefix && res.Reason != tt.want ||
				strings.Contains(res.Reason, "\n") {
				t.Errorf("reason = %q, want %q", res.Reason, tt.want)
			}
			if tt.accept == nil && accepts != 0 {
				t.Errorf("accept was called %d times for a session that failed before it", accepts)
			}
			if calls := f.claude.Calls(t); tt.noProcess && len(calls) != 0 {
				t.Errorf("claude ran %d times, want not at all", len(calls))
			}
		})
	}
}

// usageStream is a stream whose assistant events repeat a message id and
// whose result event's totals are greater: input 100, cache creation 20,
// cache read 900, output 50.
var usageStream = emit(
	`{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":60,"cache_creation_input_tokens":20,"cache_read_input_tokens":500,"output_tokens":30}}}`,
	`{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":60,"cache_creation_input_tokens":20,"cache_read_input_tokens":500,"output_tokens":30}}}`,
	`{"type":"result","is_error":false,"result":"done","usage":{"input_tokens":100,"cache_creation_input_tokens":20,"cache_read_input_tokens":900,"output_tokens":50}}`,
)

// fetchRefused reports whether the fork's git endpoint refuses pat.
func fetchRefused(t *testing.T, f *fixture, pat string) bool {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, f.forkRepo.URL()+"/info/refs?service=git-upload-pack", nil)
	req.SetBasicAuth("x", pat)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusUnauthorized
}

func TestRun_ReportsTheSessionsEndToTheHub(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, script, status string
	}{
		{"completed", `printf '{}' > "$(arg result)"` + "\n" + usageStream, "completed"},
		{"failed", usageStream + "\nexit 3", "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.claude.Script(t, tt.script)

			res := f.run(t, f.spec(t, session.RoleImplementer))

			if res.Outcome != tt.status {
				t.Fatalf("outcome = %s, %q; want %s", res.Outcome, res.Reason, tt.status)
			}
			if res.Tokens != 170 {
				t.Errorf("tokens = %d, want 170", res.Tokens)
			}
			usage := f.hub.Usage(res.ID)
			if len(usage) != 1 || usage[0].Model != "m-impl" || usage[0].InputTokens != 100 ||
				usage[0].OutputTokens != 50 || usage[0].CacheReadTokens != 900 {
				t.Errorf("usage records = %+v, want one of m-impl with input 100, output 50, cache read 900", usage)
			}
			s, _ := f.hub.Session(res.ID)
			if s.Status != tt.status || s.CacheCreationInputTokens != 20 || s.ErrorMessage != res.Reason {
				t.Errorf("hub session = %+v, want status %s, cache creation 20, error message %q", s, tt.status, res.Reason)
			}
			tok := f.minted(t, 0)
			if !tok.Revoked || !fetchRefused(t, f, tok.PAT()) {
				t.Errorf("the session's token is not revoked (%+v)", tok)
			}
			ended := f.entries(t, "session_ended")
			if len(ended) != 1 || !strings.Contains(ended[0].Text, tt.status) || !strings.Contains(ended[0].Text, "170") ||
				!strings.Contains(ended[0].Text, session.RoleImplementer) || !strings.Contains(ended[0].Text, res.Reason) || ended[0].Unread {
				t.Errorf("session_ended entries = %+v, want one with the role, %s, the reason and 170 tokens, not unread", ended, tt.status)
			}
			if !slices.Contains(f.events(t), "session.ended") {
				t.Errorf("events = %q, want session.ended", f.events(t))
			}
		})
	}
}

func TestFlushReports_SendsWhatTheHubDidNotTakeOnce(t *testing.T) {
	t.Parallel()
	for _, notActive := range []bool{false, true} {
		name := "the hub was unreachable"
		if notActive {
			name = "the session is no longer active"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.claude.Script(t, `printf '{}' > "$(arg result)"`+"\n"+usageStream)
			spec := f.spec(t, session.RoleImplementer)
			spec.Accept = func(context.Context, session.RunResult) error {
				f.hub.Stop()
				return nil
			}

			res := f.run(t, spec)
			if res.Outcome != session.Completed {
				t.Fatalf("outcome = %s, %q; want completed", res.Outcome, res.Reason)
			}
			f.hub.Start(t)
			if notActive {
				f.hub.SetError(hubtest.RouteUsage, &hubtest.ErrorAnswer{Status: 409, Name: "session_not_active", Message: "the session has ended"})
			}
			f.svc.FlushReports(context.Background())
			f.hub.SetError(hubtest.RouteUsage, nil)
			f.svc.FlushReports(context.Background())

			want := 1
			if notActive {
				want = 0
			}
			if usage := f.hub.Usage(res.ID); len(usage) != want {
				t.Errorf("usage records = %+v, want %d", usage, want)
			}
			if s, _ := f.hub.Session(res.ID); s.Status != "completed" {
				t.Errorf("hub session status = %q, want completed", s.Status)
			}
			if tok := f.minted(t, 0); !tok.Revoked {
				t.Errorf("the session's token is not revoked")
			}
		})
	}
}
