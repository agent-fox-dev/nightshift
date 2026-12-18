package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/agentkit-go/tools"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/session/sessiontest"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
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
printf '%s' "$CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS" > "$rec/ceiling"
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
	// The fixture's stall time, in milliseconds: claude waits no longer
	// for its background work than the session may stay silent.
	if got, want := calls[0].Record("ceiling"), fmt.Sprint((30 * time.Minute).Milliseconds()); got != want {
		t.Errorf("CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS = %q, want the stall time %s", got, want)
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
	tests := []struct {
		name, role, script string
		turns              []sessiontest.Turn
		check              func(t *testing.T, res session.RunResult)
	}{
		{name: "an implementer writes its result file", role: session.RoleImplementer, script: completes,
			check: func(t *testing.T, res session.RunResult) {
				if string(res.ResultFile) != `{"outcome":"written"}` {
					t.Errorf("result file = %q, want the bytes written", res.ResultFile)
				}
			}},
		{name: "a reviewer objects", role: session.RoleReviewer,
			turns: []sessiontest.Turn{{Text: `Here: {"verdict":"object","findings":[{"text":"t","file":"a.go","line":3}]} done`}},
			check: func(t *testing.T, res session.RunResult) {
				want := &session.Verdict{Verdict: "object", Findings: []session.Finding{{Text: "t", File: "a.go", Line: 3}}}
				if !reflect.DeepEqual(res.Verdict, want) {
					t.Errorf("verdict = %+v, want %+v", res.Verdict, want)
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.claude.Script(t, tt.script)
			f.faux.Script(t, tt.turns...)
			spec := f.spec(t, tt.role)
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
				t.Fatalf("outcome = %s, %q; want completed", res.Outcome, res.Reason)
			}
			tt.check(t, res)
			if _, err := os.Stat(res.StreamPath); err != nil {
				t.Errorf("stream: %v", err)
			}
			if len(accepted) != 1 || accepted[0].ID != res.ID || string(accepted[0].ResultFile) != string(res.ResultFile) ||
				!reflect.DeepEqual(accepted[0].Verdict, res.Verdict) {
				t.Errorf("accept saw %+v, want the result once", accepted)
			}
			if !strings.Contains(streamAtAccept, `"type":"result"`) {
				t.Errorf("at the accept the stream was %q, want the process's whole output", streamAtAccept)
			}
		})
	}
}

func TestRun_ReviewsTheCommitInAFreshContext(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.claude.Script(t, completes)
	if res := f.run(t, f.spec(t, session.RoleImplementer)); res.Outcome != session.Completed {
		t.Fatalf("the implementer session: %s, %q; want completed", res.Outcome, res.Reason)
	}
	cloneHead := git(t, f.clone(), "rev-parse", "HEAD")
	cloneStatus := git(t, f.clone(), "status", "--porcelain", "--untracked-files=all")
	reviewed := f.forkRepo.Head(t)
	f.forkRepo.AddCommit(t, map[string]string{"README.md": "# changed after the review's commit\n"}, "later")
	f.faux.Script(t,
		sessiontest.Turn{ToolCall: &sessiontest.ToolCall{ID: "1", Name: "read_file", Args: `{"path":"README.md"}`}},
		sessiontest.Turn{Text: `{"verdict":"agree","findings":[]}`})
	spec := f.spec(t, session.RoleReviewer)
	spec.Commit, spec.Prompt = reviewed, "review this"

	res := f.run(t, spec)

	if res.Outcome != session.Completed {
		t.Fatalf("outcome = %s, %q; want completed", res.Outcome, res.Reason)
	}
	if res.Verdict == nil || res.Verdict.Verdict != session.VerdictAgree {
		t.Errorf("verdict = %+v, want agree", res.Verdict)
	}
	// Each event of the run is one JSON line of the stream: the agent's
	// own events, the usage so far after each of the two turns, and the
	// result last.
	stream, err := os.ReadFile(res.StreamPath)
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]int{}
	last := ""
	for i, line := range strings.Split(strings.TrimSuffix(string(stream), "\n"), "\n") {
		var ev struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil || ev.Type == "" {
			t.Errorf("line %d of the stream is %q, want one JSON object with its type", i+1, line)
		}
		types[ev.Type]++
		last = ev.Type
	}
	if types["turn_end"] != 2 || types["tool_result"] != 1 || types["usage"] != 2 || types["result"] != 1 || last != "result" {
		t.Errorf("the stream's events by type = %v ending with %q, want the two turns' events with the tool's result, a usage line after each turn and the result last",
			types, last)
	}
	reqs := f.faux.Requests(t)
	if len(reqs) != 2 {
		t.Fatalf("the provider got %d requests, want 2: %+v", len(reqs), reqs)
	}
	if want := []sessiontest.Message{{Role: "user", Text: "review this"}}; !reflect.DeepEqual(reqs[0].Messages, want) {
		t.Errorf("the first request's messages = %+v, want the prompt alone", reqs[0].Messages)
	}
	// read_file beside the six navigation tools: a review reads files, and
	// tools.FileNavigationTools does not name it.
	gotTools := slices.Sorted(slices.Values(reqs[0].Tools))
	wantTools := slices.Sorted(slices.Values(append([]string{"read_file"}, tools.FileNavigationTools()...)))
	if !slices.Equal(gotTools, wantTools) {
		t.Errorf("the tools offered = %q, want %q", gotTools, wantTools)
	}
	var read string
	for _, m := range reqs[1].Messages {
		if m.Role == "tool_result" {
			read += m.Text
		}
	}
	if !strings.Contains(read, "The fake hub's repository.") || strings.Contains(read, "changed after") {
		t.Errorf("read_file returned %q, want README.md as it is at the commit", read)
	}
	if _, err := os.Stat(filepath.Join(f.itemDir(f.item.Number), "review", res.ID)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the review's clone: %v, want it removed", err)
	}
	if head, status := git(t, f.clone(), "rev-parse", "HEAD"), git(t, f.clone(), "status", "--porcelain", "--untracked-files=all"); head != cloneHead || status != cloneStatus {
		t.Errorf("the item's clone is at %s with %q, want it unchanged at %s with %q", head, status, cloneHead, cloneStatus)
	}

	f.faux.Script(t, sessiontest.Turn{Text: `{"verdict":"agree","findings":[]}`})
	again := f.spec(t, session.RoleReviewer)
	// A reviewer's prompt is sent as it is: it holds the hub's diff, which
	// may hold the placeholders an implementer's prompt has replaced.
	again.Prompt = "review again: {input:findings} {result}"
	if res := f.run(t, again); res.Outcome != session.Completed {
		t.Fatalf("the second review: %s, %q; want completed", res.Outcome, res.Reason)
	}
	second := f.faux.Requests(t)[len(reqs):]
	if want := []sessiontest.Message{{Role: "user", Text: again.Prompt}}; len(second) == 0 || !reflect.DeepEqual(second[0].Messages, want) {
		t.Errorf("the second review's requests = %+v, want the first to hold its prompt alone", second)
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
		// role is the session's, an implementer when empty; a reviewer
		// answers with turns.
		role  string
		turns []sessiontest.Turn
		// inputs are the session's input files.
		inputs map[string]string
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
		// The content would pass for the result the session never wrote.
		{name: "an input named as the result file",
			inputs: map[string]string{"result.json": `{"outcome":"given"}`},
			script: emit(resultLine(false, "done")), want: `invalid input name "result.json"`, noProcess: true},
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
		{name: "the reviewer gives no verdict object", role: session.RoleReviewer,
			turns: []sessiontest.Turn{{Text: "looks fine"}}, want: "no verdict"},
		{name: "the reviewer gives another verdict", role: session.RoleReviewer,
			turns: []sessiontest.Turn{{Text: `{"verdict":"maybe","findings":[]}`}}, want: "no verdict"},
		{name: "the reviewer objects without a finding", role: session.RoleReviewer,
			turns: []sessiontest.Turn{{Text: `{"verdict":"object","findings":[]}`}}, want: "no verdict"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tt.setup != nil {
				tt.setup(f)
			}
			f.claude.Script(t, tt.script)
			f.faux.Script(t, tt.turns...)
			role := tt.role
			if role == "" {
				role = session.RoleImplementer
			}
			spec := f.spec(t, role)
			spec.Inputs = tt.inputs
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
			if res.Usage.Tokens() != 170 {
				t.Errorf("tokens = %d, want 170", res.Usage.Tokens())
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
	tests := []struct {
		name string
		// route answers refusal at the first flush after the hub came
		// back, and as the hub does from the second on.
		route   string
		refusal *hubtest.ErrorAnswer
		// status and revoked are the hub's session and the session's token
		// after the first flush; after the second the session is completed
		// and the token revoked.
		status  string
		revoked bool
		// usage is how many usage records the hub holds in the end.
		usage int
	}{
		{name: "the hub was unreachable", status: "completed", revoked: true, usage: 1},
		{name: "the session is no longer active", route: hubtest.RouteUsage,
			refusal: &hubtest.ErrorAnswer{Status: 409, Name: "session_not_active", Message: "the session has ended"},
			status:  "completed", revoked: true, usage: 0},
		{name: "the hub refuses the worker token, then takes the report", route: hubtest.RouteUsage,
			refusal: &hubtest.ErrorAnswer{Status: 401, Name: "invalid_token", Message: "the token is not valid"},
			status:  "active", usage: 1},
		{name: "the hub limits the complete, then takes it", route: hubtest.RouteComplete,
			refusal: &hubtest.ErrorAnswer{Status: 429, Name: "rate_limited", Message: "too many requests"},
			status:  "active", usage: 1},
		{name: "the hub forbids the revocation, then takes it", route: hubtest.RouteRevokeToken,
			refusal: &hubtest.ErrorAnswer{Status: 403, Name: "insufficient_scope", Message: "the calling token does not hold tokens:manage"},
			status:  "completed", usage: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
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
			if tt.refusal != nil {
				f.hub.SetError(tt.route, tt.refusal)
			}
			f.svc.FlushReports(ctx)
			if s, _ := f.hub.Session(res.ID); s.Status != tt.status || f.minted(t, 0).Revoked != tt.revoked {
				t.Errorf("after the first flush the hub's session is %q and its token revoked = %t, want %q and %t",
					s.Status, f.minted(t, 0).Revoked, tt.status, tt.revoked)
			}
			f.hub.SetError(tt.route, nil)
			f.svc.FlushReports(ctx)
			f.svc.FlushReports(ctx)

			if usage := f.hub.Usage(res.ID); len(usage) != tt.usage {
				t.Errorf("usage records = %+v, want %d", usage, tt.usage)
			}
			if s, _ := f.hub.Session(res.ID); s.Status != "completed" {
				t.Errorf("hub session status = %q, want completed", s.Status)
			}
			if tok := f.minted(t, 0); !tok.Revoked {
				t.Errorf("the session's token is not revoked")
			}
			var left int
			if err := f.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM session_reports`).Scan(&left); err != nil || left != 0 {
				t.Errorf("the store holds %d reports (%v), want none once the hub took them", left, err)
			}
		})
	}
}

func TestInterrupt_ReturnsOnceTheEndIsRecordedWhileTheHubHangs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// The hub's calls may take far longer than the interrupt is given.
	f := newFixture(t, func(d *session.Deps) { d.HubTimeout, d.ReportWait = time.Minute, 50*time.Millisecond })
	// The interrupt comes once the session's tokens are read.
	var counted atomic.Int64
	f.svc.ObserveUsage(func(ch session.UsageChange) { counted.Store(ch.Tokens) })
	f.claude.Script(t, `echo $$ > "$rec/pid"`+"\n"+emit(assistantLine("m1", `{"input_tokens":70}`))+"\nexec sleep 30")
	spec := f.spec(t, session.RoleImplementer)
	ran := make(chan session.RunResult, 1)
	go func() {
		res, _ := f.svc.Run(ctx, spec)
		ran <- res
	}()
	pid := waitForPID(t, f)
	for deadline := time.Now().Add(10 * time.Second); counted.Load() < 70 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	f.hub.SetError(hubtest.RouteUsage, &hubtest.ErrorAnswer{Status: hubtest.Hang})

	within, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := f.svc.Interrupt(within, f.item.Number); err != nil {
		t.Fatalf("Interrupt while the hub hangs: %v, want it to return once the end is recorded", err)
	}

	got, err := f.svc.Started(ctx, f.item.Number, time.Time{})
	if err != nil || len(got) != 1 || got[0].Outcome != session.Interrupted {
		t.Fatalf("the item's sessions after the interrupt = %+v, %v; want the one interrupted", got, err)
	}
	if !gone(pid) {
		t.Errorf("the session's process %d remains", pid)
	}
	// The hub lets go of the call it held, and comes back answering.
	f.hub.Stop()
	res := <-ran
	f.hub.SetError(hubtest.RouteUsage, nil)
	f.hub.Start(t)
	f.svc.FlushReports(ctx)
	f.svc.FlushReports(ctx)

	if usage := f.hub.Usage(res.ID); len(usage) != 1 || usage[0].InputTokens != 70 {
		t.Errorf("usage records = %+v, want one with 70 input tokens", usage)
	}
	if s, _ := f.hub.Session(res.ID); s.Status != "failed" || s.ErrorMessage != "interrupted" {
		t.Errorf("hub session = %s, %q; want failed, interrupted", s.Status, s.ErrorMessage)
	}
	if tok := f.minted(t, 0); !tok.Revoked {
		t.Errorf("the session's token is not revoked")
	}
}

func TestRun_RecordsItsEndOnceTheStoreTakesIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.claude.Script(t, completes)
	db := f.store.DB()
	spec := f.spec(t, session.RoleImplementer)
	// The store refuses the end's write until the table is back.
	spec.Accept = func(ctx context.Context, _ session.RunResult) error {
		_, err := db.ExecContext(ctx, `ALTER TABLE session_reports RENAME TO session_reports_away`)
		return err
	}
	restored := make(chan error, 1)
	go func() {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if strings.Contains(f.logged.String(), "recording its end") {
				break
			}
		}
		_, err := db.ExecContext(ctx, `ALTER TABLE session_reports_away RENAME TO session_reports`)
		restored <- err
	}()

	res := f.run(t, spec)

	if err := <-restored; err != nil {
		t.Fatalf("giving the table back: %v", err)
	}
	if res.Outcome != session.Completed {
		t.Fatalf("outcome = %s, %q; want completed", res.Outcome, res.Reason)
	}
	got, err := f.svc.Started(ctx, f.item.Number, time.Time{})
	if err != nil || len(got) != 1 || got[0].Outcome != session.Completed {
		t.Errorf("the item's sessions = %+v, %v; want the one completed", got, err)
	}
	if s, _ := f.hub.Session(res.ID); s.Status != "completed" {
		t.Errorf("hub session status = %q, want completed", s.Status)
	}
	if tok := f.minted(t, 0); !tok.Revoked {
		t.Errorf("the session's token is not revoked")
	}
}

func TestEndItem_EndsTheItemsSessionsAndRemovesItsDirectory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := []struct {
		name string
		// end ends an item of f and returns the session it ran, if any.
		end func(t *testing.T, f *fixture) *session.RunResult
	}{
		{"an abandon while a session runs", func(t *testing.T, f *fixture) *session.RunResult {
			f.claude.Script(t, `echo $$ > "$rec/pid"
echo '{"type":"system"}'
exec sleep 30`)
			spec := f.spec(t, session.RoleImplementer)
			ran := make(chan session.RunResult, 1)
			go func() {
				res, _ := f.svc.Run(ctx, spec)
				ran <- res
			}()
			pid := waitForPID(t, f)
			if _, err := f.items.Abandon(ctx, f.item.Number, "not wanted"); err != nil {
				t.Fatalf("Abandon: %v", err)
			}
			var res session.RunResult
			select {
			case res = <-ran:
			default:
				t.Fatal("the abandon returned before the session ended")
			}
			if res.Outcome != session.Interrupted {
				t.Errorf("outcome = %s, %q; want interrupted", res.Outcome, res.Reason)
			}
			if !gone(pid) {
				t.Errorf("the session's process %d remains", pid)
			}
			if s, _ := f.hub.Session(res.ID); s.Status != "failed" || s.ErrorMessage != "interrupted" {
				t.Errorf("hub session = %s, %q; want failed, interrupted", s.Status, s.ErrorMessage)
			}
			return &res
		}},
		{"done after a completed session", func(t *testing.T, f *fixture) *session.RunResult {
			it, fork := f.newItem(t)
			f.claude.Script(t, completes)
			spec := f.spec(t, session.RoleImplementer)
			spec.Item, spec.Fork = it.Number, fork
			res := f.run(t, spec)
			if res.Outcome != session.Completed {
				t.Fatalf("outcome = %s, %q; want completed", res.Outcome, res.Reason)
			}
			if _, err := os.Stat(f.itemDir(it.Number)); err != nil {
				t.Fatalf("the item's directory before it is done: %v", err)
			}
			for _, to := range []string{item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding,
				item.StateVerifying, item.StatePublishing, item.StateDone} {
				if _, err := f.items.Transition(ctx, it.Number, to, ""); err != nil {
					t.Fatalf("Transition to %s: %v", to, err)
				}
			}
			f.item = it
			return &res
		}},
		{"an abandon of an item that never had a session", func(t *testing.T, f *fixture) *session.RunResult {
			it, _ := f.newItem(t)
			if _, err := f.items.Abandon(ctx, it.Number, "not wanted"); err != nil {
				t.Fatalf("Abandon: %v", err)
			}
			f.item = it
			return nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.svc.RegisterWith(f.items)

			res := tt.end(t, f)

			if _, err := os.Stat(f.itemDir(f.item.Number)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the item's directory: %v, want it removed", err)
			}
			if failed := f.entries(t, "abandon_hook_failed"); len(failed) != 0 {
				t.Errorf("abandon hooks failed: %+v", failed)
			}
			if res != nil {
				if _, err := os.Stat(res.StreamPath); err != nil {
					t.Errorf("the session's stream: %v, want it kept", err)
				}
			}
		})
	}
}

// waitForPID waits until the fixture's fake claude recorded its process
// id, and returns it.
func waitForPID(t *testing.T, f *fixture) int {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if calls := f.claude.Calls(t); len(calls) > 0 && strings.HasSuffix(calls[0].Record("pid"), "\n") {
			return recordedPID(t, calls[0])
		}
	}
	t.Fatal("the fake claude did not start")
	return 0
}

func TestProviderVars_KeepsOnlyTheProvidersVariables(t *testing.T) {
	t.Parallel()
	got := session.ProviderVars([]string{"ANTHROPIC_API_KEY=a", "OPENROUTER_API_KEY=o=x", "OLLAMA_HOST=h",
		"HOME=/home/d", "PATH=/bin", "MY_ANTHROPIC_KEY=no", "AWS_SECRET_ACCESS_KEY=s", "broken"})
	want := map[string]string{"ANTHROPIC_API_KEY": "a", "OPENROUTER_API_KEY": "o=x", "OLLAMA_HOST": "h"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ProviderVars = %v, want %v", got, want)
	}
}

func TestRun_HandsEachGrowthOfItsCountToTheObserver(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var mu sync.Mutex
	var changes []session.UsageChange
	f.svc.ObserveUsage(func(ch session.UsageChange) {
		mu.Lock()
		defer mu.Unlock()
		changes = append(changes, ch)
	})
	observed := func() []session.UsageChange {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(changes)
	}
	// The session goes on only once the test has seen what the observer
	// was given while it ran.
	gate := filepath.Join(t.TempDir(), "go")
	f.claude.Script(t, emit(
		assistantLine("m1", `{"input_tokens":600}`),
		assistantLine("m1", `{"input_tokens":600}`),
		`{"type":"system"}`,
		assistantLine("m2", `{"input_tokens":100,"output_tokens":50,"cache_read_input_tokens":1000}`),
	)+"\nwhile [ ! -e '"+gate+"' ]; do sleep 0.02; done\n"+completes)
	spec := f.spec(t, session.RoleImplementer)
	ran := make(chan session.RunResult, 1)
	go func() {
		res, _ := f.svc.Run(context.Background(), spec)
		ran <- res
	}()

	for deadline := time.Now().Add(10 * time.Second); len(observed()) < 2 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	during := observed()
	select {
	case res := <-ran:
		t.Fatalf("the session ended (%s, %q) before the test let it", res.Outcome, res.Reason)
	default:
	}
	os.WriteFile(gate, nil, 0o644)
	res := <-ran

	if res.Outcome != session.Completed {
		t.Fatalf("outcome = %s, %q; want completed", res.Outcome, res.Reason)
	}
	want := []session.UsageChange{
		{Session: res.ID, Item: f.item.Number, Workspace: "demo", Role: session.RoleImplementer, Tokens: 600, Delta: 600},
		{Session: res.ID, Item: f.item.Number, Workspace: "demo", Role: session.RoleImplementer, Tokens: 750, Delta: 150},
	}
	if !reflect.DeepEqual(during, want) {
		t.Errorf("while the session ran the observer was given %+v, want %+v", during, want)
	}
	if got := observed(); !reflect.DeepEqual(got, want) {
		t.Errorf("the observer was given %+v, want %+v", got, want)
	}
}

func TestRun_GivesAnObserverThatPanickedTheGrowthAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var mu sync.Mutex
	var changes []session.UsageChange
	failed := false
	f.svc.ObserveUsage(func(ch session.UsageChange) {
		mu.Lock()
		defer mu.Unlock()
		if !failed {
			failed = true
			panic("observer down")
		}
		changes = append(changes, ch)
	})
	f.claude.Script(t, emit(
		assistantLine("m1", `{"input_tokens":600}`),
		assistantLine("m2", `{"input_tokens":100,"output_tokens":50}`),
	)+"\n"+completes)

	res := f.run(t, f.spec(t, session.RoleImplementer))

	if res.Outcome != session.Completed || res.Usage.Tokens() != 750 {
		t.Fatalf("the session = %s, %q with %d tokens; want completed with 750", res.Outcome, res.Reason, res.Usage.Tokens())
	}
	mu.Lock()
	defer mu.Unlock()
	want := []session.UsageChange{
		{Session: res.ID, Item: f.item.Number, Workspace: "demo", Role: session.RoleImplementer, Tokens: 750, Delta: 750},
	}
	if !reflect.DeepEqual(changes, want) {
		t.Errorf("the observer was given %+v, want the growth it lost with the next: %+v", changes, want)
	}
	if !strings.Contains(f.logged.String(), "observer down") {
		t.Errorf("the log = %q, want the observer's panic", f.logged.String())
	}
}

func TestStarted_ListsTheSessionsAnItemStarted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.claude.Script(t, emit(assistantLine("m1", `{"input_tokens":70}`))+"\n"+completes)
	first := f.run(t, f.spec(t, session.RoleImplementer))
	f.clock.Set(t0.Add(time.Minute))
	f.claude.Script(t, completes)
	planner := f.run(t, f.spec(t, session.RolePlanner))
	f.clock.Set(t0.Add(2 * time.Minute))
	f.claude.Script(t, "echo broken >&2\nexit 3")
	failed := f.run(t, f.spec(t, session.RoleImplementer))
	other, otherFork := f.newItem(t)
	spec := f.spec(t, session.RoleImplementer)
	spec.Item, spec.Fork = other.Number, otherFork
	f.run(t, spec)

	for _, tc := range []struct {
		name  string
		since time.Time
		roles []string
		want  []session.Record
	}{
		{name: "every role since the first start", since: t0, want: []session.Record{
			{ID: first.ID, Role: session.RoleImplementer, Step: "implement", Outcome: session.Completed, Tokens: 70, StartedAt: t0},
			{ID: planner.ID, Role: session.RolePlanner, Step: "implement", Outcome: session.Completed, StartedAt: t0.Add(time.Minute)},
			{ID: failed.ID, Role: session.RoleImplementer, Step: "implement", Outcome: session.Failed, Reason: "broken", StartedAt: t0.Add(2 * time.Minute)},
		}},
		{name: "the implementers and reviewers since the first start", since: t0,
			roles: []string{session.RoleImplementer, session.RoleReviewer}, want: []session.Record{
				{ID: first.ID, Role: session.RoleImplementer, Step: "implement", Outcome: session.Completed, Tokens: 70, StartedAt: t0},
				{ID: failed.ID, Role: session.RoleImplementer, Step: "implement", Outcome: session.Failed, Reason: "broken", StartedAt: t0.Add(2 * time.Minute)},
			}},
		{name: "a session started at the time given is listed", since: t0.Add(time.Minute), want: []session.Record{
			{ID: planner.ID, Role: session.RolePlanner, Step: "implement", Outcome: session.Completed, StartedAt: t0.Add(time.Minute)},
			{ID: failed.ID, Role: session.RoleImplementer, Step: "implement", Outcome: session.Failed, Reason: "broken", StartedAt: t0.Add(2 * time.Minute)},
		}},
		{name: "none since", since: t0.Add(time.Hour), want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := f.svc.Started(ctx, f.item.Number, tc.since, tc.roles...)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Started = %+v,\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestItemTokens_SumsTheCountedTokensOfEverySessionOfTheItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.Open(t)
	svc := session.NewService(session.Deps{Store: st})
	// Each session: its item, status, input, output, cache-creation and
	// cache-read tokens. Cache reads are not counted.
	for i, s := range []struct {
		item                                int64
		status                              string
		input, output, creation, cacheReads int64
	}{
		{12, "completed", 1000, 150, 50, 9000},
		{12, "failed", 200, 60, 40, 700},
		{13, "completed", 5000, 5000, 5000, 5000},
	} {
		if _, err := st.DB().Exec(`INSERT INTO sessions (id, item, workspace, fork, role, model, step, status,
			input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, started_at)
			VALUES (?, ?, 'demo', 'demo--i1', 'implementer', 'm', 'implement', ?, ?, ?, ?, ?, ?)`,
			fmt.Sprintf("s-%d", i), s.item, s.status, s.input, s.output, s.creation, s.cacheReads, t0.UnixNano()); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name string
		item int64
		want int64
	}{
		{"an item with two sessions", 12, 1500},
		{"an item with none", 14, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := svc.ItemTokens(ctx, tc.item)
			if err != nil || got != tc.want {
				t.Errorf("ItemTokens(%d) = %d, %v; want %d", tc.item, got, err, tc.want)
			}
		})
	}
}

func TestRecover_InterruptsTheSessionsADeadDaemonLeftRunning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, hubDown := range []bool{false, true} {
		name := "the hub is available"
		if hubDown {
			name = "the hub is not available at the start"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var client *hub.Client
			f := newFixture(t, func(d *session.Deps) { client = d.Hub })
			// A session as a killed daemon leaves it: on the hub, with its
			// token, and running in the store.
			const id = "7d1c2a4e-9b3d-4c7a-8e2f-0a1b2c3d4e5f"
			if _, err := client.CreateSession(ctx, hub.NewSession{ID: id, WorkspaceSlug: "demo", Archetype: session.RoleImplementer, Model: "m-impl"}); err != nil {
				t.Fatal(err)
			}
			tok, err := client.MintWorkspaceToken(ctx, f.fork, hub.NewToken{Name: "nightshift session " + id, Permissions: []string{"git:write"}, Expires: 30})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.DB().ExecContext(ctx, `INSERT INTO sessions
				(id, item, workspace, fork, role, model, step, status, hub_token_id, started_at)
				VALUES (?, ?, 'demo', ?, ?, 'm-impl', 'implement', 'running', ?, ?)`,
				id, f.item.Number, f.fork, session.RoleImplementer, tok.TokenID, t0.UnixNano()); err != nil {
				t.Fatal(err)
			}
			if hubDown {
				f.hub.Stop()
			}

			if err := f.svc.Recover(ctx); err != nil {
				t.Fatalf("Recover: %v", err)
			}

			got, err := f.svc.Started(ctx, f.item.Number, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].Outcome != session.Interrupted || got[0].Reason != "interrupted" {
				t.Fatalf("the sessions of the item after Recover = %+v, want the one interrupted", got)
			}
			if hubDown {
				f.hub.Start(t)
				f.svc.FlushReports(ctx)
			}
			if s, ok := f.hub.Session(id); !ok || s.Status != "failed" || s.ErrorMessage != "interrupted" {
				t.Errorf("the hub's session = %+v, want failed with the error_message interrupted", s)
			}
			if tok := f.minted(t, 0); !tok.Revoked {
				t.Errorf("the session's token is not revoked")
			}
		})
	}
}

func TestStatus_ReportsTheRunningSessionsOldestFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	srv := api.New("client-token", api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.svc.Mount(srv)
	status := func(t *testing.T) []map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
		req.Header.Set("Authorization", "Bearer client-token")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var body struct {
			Sessions []map[string]any `json:"sessions"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("GET /api/v1/status = %d %s", rec.Code, rec.Body)
		}
		return body.Sessions
	}
	if got := status(t); len(got) != 0 {
		t.Fatalf("sessions = %v with none running, want []", got)
	}
	f.claude.Script(t, `echo $$ > "$rec/pid"`+"\n"+
		emit(assistantLine("m1", `{"input_tokens":100,"cache_creation_input_tokens":20,"cache_read_input_tokens":900,"output_tokens":50}`))+
		"\nexec sleep 30")
	other, otherFork := f.newItem(t)
	ctx, cancel := context.WithCancel(context.Background())
	var ran sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		ran.Wait()
	})
	for i, spec := range []session.Spec{f.spec(t, session.RoleImplementer), {Item: other.Number, Role: session.RolePlanner,
		Step: "plan", Fork: otherFork, Branch: fmt.Sprintf("item-%d", other.Number), Prompt: "plan --result {result}"}} {
		f.clock.Set(t0.Add(time.Duration(i) * time.Minute))
		ran.Go(func() { f.svc.Run(ctx, spec) })
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if calls := f.claude.Calls(t); len(calls) > i && strings.HasSuffix(calls[i].Record("pid"), "\n") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the fake claude of session %d did not start", i+1)
			}
		}
	}

	var got []map[string]any
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		got = status(t)
		if len(got) == 2 && got[0]["tokens"] == 170.0 && got[1]["tokens"] == 170.0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sessions = %v, want the two running with 170 tokens each", got)
		}
	}
	want := []map[string]any{
		{"item": float64(f.item.Number), "workspace": "demo", "role": "implementer", "model": "m-impl", "started_at": "2026-11-28T09:00:00Z", "tokens": 170.0},
		{"item": float64(other.Number), "workspace": "demo", "role": "planner", "model": "m-plan", "started_at": "2026-11-28T09:01:00Z", "tokens": 170.0},
	}
	for i, s := range got {
		id, _ := s["id"].(string)
		if !uuidPattern.MatchString(id) {
			t.Errorf("session %d's id = %v, want a UUID", i+1, s["id"])
		}
		delete(s, "id")
		if !reflect.DeepEqual(s, want[i]) {
			t.Errorf("session %d = %v, want %v", i+1, s, want[i])
		}
	}
	cancel()
	ran.Wait()
	if left := status(t); len(left) != 0 {
		t.Errorf("sessions = %v once both ended, want []", left)
	}
}

// scopeSpec is a planner session of the scope rule-5 of demo on the branch
// rule-5-1 of the fork demo--rule-5, which the hub is given, with its
// entries on the thread of demo.
func (f *fixture) scopeSpec(t *testing.T) session.Spec {
	t.Helper()
	if _, ok := f.hub.Fork("demo--rule-5"); !ok {
		f.hub.AddWorkspace(t, hubtest.Workspace{Slug: "demo--rule-5", Kind: "fork"})
	}
	return session.Spec{
		Role: session.RolePlanner, Scope: session.Scope{Workspace: "demo", Thread: f.workspaceThread(t), Key: "rule-5"},
		Step: "rule", Fork: "demo--rule-5", Branch: "rule-5-1",
		Prompt: "write --rule {input:rule} --result {result}", Inputs: map[string]string{"rule": `{"decision":5}`},
	}
}

// workspaceThread is the id of the thread of demo.
func (f *fixture) workspaceThread(t *testing.T) int64 {
	t.Helper()
	th, err := f.inbox.WorkspaceThread(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	return th.ID
}

// threadKinds is the kinds of the entries of the thread id, in order.
func (f *fixture) threadKinds(t *testing.T, id int64) []string {
	t.Helper()
	all, err := f.inbox.Entries(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range all {
		out = append(out, e.Kind)
	}
	return out
}

func TestRun_RunsASessionOfAScopeInItsOwnDirectoryAndThread(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	spec := f.scopeSpec(t)
	f.claude.Script(t, `git rev-parse --abbrev-ref HEAD > "$rec/branch"
cat "$(arg rule)" > "$rec/rule"
printf '%s' "$(arg result)" > "$rec/result"
`+completes)

	res := f.run(t, spec)

	if res.Outcome != session.Completed {
		t.Fatalf("outcome = %s, %q; want completed", res.Outcome, res.Reason)
	}
	got, ok := f.hub.Session(res.ID)
	var metadata any
	json.Unmarshal(got.Metadata, &metadata)
	if !ok || got.WorkspaceSlug != "demo" || got.Archetype != session.RolePlanner ||
		!reflect.DeepEqual(metadata, map[string]any{"scope": "rule-5"}) {
		t.Errorf("hub session = %+v (metadata %v), want one of demo, archetype planner, metadata {scope: rule-5}", got, metadata)
	}
	if tok := f.minted(t, 0); tok.Workspace != "demo--rule-5" {
		t.Errorf("the session's token is bound to %q, want the fork demo--rule-5", tok.Workspace)
	}
	scope := filepath.Join(f.dir, "scopes", "rule-5")
	call := f.claude.Calls(t)[0]
	if call.Dir != filepath.Join(scope, "clone") {
		t.Errorf("claude ran in %s, want the scope's clone %s", call.Dir, filepath.Join(scope, "clone"))
	}
	if got := strings.TrimSpace(call.Record("branch")); got != "rule-5-1" {
		t.Errorf("the clone is on %q, want rule-5-1", got)
	}
	if want := filepath.Join(scope, "run", res.ID, "result.json"); call.Record("result") != want {
		t.Errorf("the result file is %q, want %q", call.Record("result"), want)
	}
	if got := call.Record("rule"); got != `{"decision":5}` {
		t.Errorf("the input rule held %q, want the spec's", got)
	}
	if got := f.threadKinds(t, spec.Scope.Thread); !slices.Equal(got, []string{"session_started", "session_ended"}) {
		t.Errorf("the scope's thread holds the entries %q, want session_started and session_ended", got)
	}
	if got := f.entries(t, "session_started"); len(got) != 0 {
		t.Errorf("the item's thread got %+v, want nothing of the scope's session", got)
	}
	var item int64
	var workspace string
	if err := f.store.DB().QueryRowContext(ctx, `SELECT item, workspace FROM sessions WHERE id = ?`, res.ID).Scan(&item, &workspace); err != nil ||
		item != 0 || workspace != "demo" {
		t.Errorf("the stored session has item %d and workspace %q (%v), want no item and demo", item, workspace, err)
	}

	if err := f.svc.RemoveScope(ctx, "rule-5"); err != nil {
		t.Fatalf("RemoveScope: %v", err)
	}
	if _, err := os.Stat(scope); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the scope's directory: %v, want it removed", err)
	}
	if _, err := os.Stat(res.StreamPath); err != nil {
		t.Errorf("the session's stream: %v, want it kept", err)
	}
}

func TestRun_RefusesASessionWithNeitherOrBothOfAnItemAndAScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		spec func(t *testing.T, f *fixture) session.Spec
	}{
		{"neither an item nor a scope", func(t *testing.T, f *fixture) session.Spec {
			spec := f.scopeSpec(t)
			spec.Scope = session.Scope{}
			return spec
		}},
		{"an item and a scope", func(t *testing.T, f *fixture) session.Spec {
			spec := f.scopeSpec(t)
			spec.Item = f.item.Number
			return spec
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			spec := tc.spec(t, f)
			f.claude.Script(t, completes)
			requests := len(f.hub.Requests())
			entries := f.threadKinds(t, f.workspaceThread(t))

			_, err := f.svc.Run(ctx, spec)

			if err == nil || err.Error() != "a session needs an item or a scope" {
				t.Errorf("Run = %v, want the error \"a session needs an item or a scope\"", err)
			}
			if got := f.hub.Requests()[requests:]; len(got) != 0 {
				t.Errorf("the hub saw %+v, want no request", got)
			}
			var stored int
			if err := f.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&stored); err != nil || stored != 0 {
				t.Errorf("the store holds %d sessions (%v), want none", stored, err)
			}
			if got := f.threadKinds(t, f.workspaceThread(t)); !slices.Equal(got, entries) || len(f.entries(t, "session_started")) != 0 {
				t.Errorf("the threads got entries: %q, want none", got)
			}
			if len(f.claude.Calls(t)) != 0 {
				t.Errorf("claude ran, want it not started")
			}
		})
	}
}

func TestRecover_EndsAScopedSessionOnTheScopesThread(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var deps session.Deps
	f := newFixture(t, func(d *session.Deps) { deps = *d })
	spec := f.scopeSpec(t)
	f.claude.Script(t, `echo $$ > "$rec/pid"
echo '{"type":"system"}'
exec sleep 30`)
	// A session the daemon died in: its row stays running.
	ran := make(chan session.RunResult, 1)
	go func() {
		res, _ := f.svc.Run(ctx, spec)
		ran <- res
	}()
	waitForPID(t, f)
	var id string
	if err := f.store.DB().QueryRowContext(ctx, `SELECT id FROM sessions WHERE status = 'running'`).Scan(&id); err != nil {
		t.Fatalf("the running session: %v", err)
	}
	// The service of the next start, over the same store.
	if err := session.NewService(deps).Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if got := f.threadKinds(t, spec.Scope.Thread); !slices.Equal(got, []string{"session_started", "session_ended"}) {
		t.Errorf("the scope's thread holds the entries %q, want session_started and session_ended", got)
	}
	var status string
	if err := f.store.DB().QueryRowContext(ctx, `SELECT status FROM sessions WHERE id = ?`, id).Scan(&status); err != nil || status != session.Interrupted {
		t.Errorf("the session is %q (%v), want interrupted", status, err)
	}
	f.svc.InterruptAll(ctx)
	<-ran
}

func TestRecords_ListsTheFinishedSessionsOfAnItemOrAWorkspace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := session.NewService(session.Deps{Store: storetest.Open(t)})
	at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	records := []session.Record{
		{ID: "s-1", Item: 12, Workspace: "demo", Role: session.RoleImplementer, Step: "implement", Outcome: session.Failed,
			Reason: "broken", Tokens: 50, StartedAt: at(0), EndedAt: at(1)},
		{ID: "s-3", Item: 12, Workspace: "demo", Role: session.RoleReviewer, Step: "review", Outcome: session.Completed,
			Tokens: 200, StartedAt: at(4), EndedAt: at(5)},
		{ID: "s-2", Item: 12, Workspace: "demo", Role: session.RoleImplementer, Step: "implement", Outcome: session.Completed,
			Tokens: 1000, StartedAt: at(2), EndedAt: at(3)},
		{ID: "s-4", Item: 13, Workspace: "other", Role: session.RolePlanner, Step: "plan", Outcome: session.Interrupted,
			Tokens: 70, StartedAt: at(1), EndedAt: at(6)},
		{ID: "s-5", Workspace: "demo", Role: session.RolePlanner, Step: "rule", Outcome: session.Completed,
			Tokens: 30, StartedAt: at(6), EndedAt: at(7)},
	}
	for _, rec := range records {
		if err := svc.RecordEnded(ctx, rec); err != nil {
			t.Fatalf("RecordEnded(%s): %v", rec.ID, err)
		}
	}
	// A session that runs is no finished one; it is listed by item and
	// workspace, and left out by the end.
	running := session.Record{ID: "s-6", Item: 12, Workspace: "demo", Role: session.RoleImplementer, Step: "implement",
		Outcome: "running", StartedAt: at(8)}
	if err := svc.RecordEnded(ctx, running); err == nil {
		t.Error("RecordEnded(a running session) = nil, want an error")
	}

	s1, s2, s3, s4, s5 := records[0], records[2], records[1], records[3], records[4]
	for _, tc := range []struct {
		name   string
		filter session.RecordFilter
		want   []session.Record
	}{
		{"the item's, oldest start first", session.RecordFilter{Item: 12}, []session.Record{s1, s2, s3}},
		{"the workspace's, a scope's among them", session.RecordFilter{Workspace: "demo"}, []session.Record{s1, s2, s3, s5}},
		{"those ended from the start of the time and before its end", session.RecordFilter{EndedFrom: at(3), EndedTo: at(7)}, []session.Record{s4, s2, s3}},
		{"the workspace's ended in a time", session.RecordFilter{Workspace: "demo", EndedFrom: at(1), EndedTo: at(4)}, []session.Record{s1, s2}},
		{"an item with none", session.RecordFilter{Item: 14}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := svc.Records(ctx, tc.filter)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Records(%+v) =\n%+v\nwant\n%+v", tc.filter, got, tc.want)
			}
		})
	}
}
