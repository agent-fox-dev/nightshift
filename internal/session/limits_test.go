package session_test

import (
	"testing"
	"time"

	"github.com/agent-fox-dev/agentkit-go/core"

	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/session/sessiontest"
)

// assistantLine is an assistant event of claude's stream for the message
// id with usage.
func assistantLine(id, usage string) string {
	return `{"type":"assistant","message":{"id":"` + id + `","usage":` + usage + `}}`
}

func TestRun_EndsASessionAtItsBounds(t *testing.T) {
	t.Parallel()
	// The stall time counts from the helper's start, which on a loaded
	// machine (the whole suite runs packages in parallel) takes most of a
	// second before the fake claude writes; the stall time is well above
	// that, and the writing rows' lines come more than ten times as often,
	// so that no row depends on the scheduling of the processes. The
	// writing rows write for longer than the stall time in all: a session
	// whose output did not start the time again would be ended.
	const stall, maxTokens = 2 * time.Second, 1000
	tests := []struct {
		name, role, script string
		turns              []sessiontest.Turn
		outcome, reason    string
		// tokens, when not negative, is the session's count.
		tokens int64
		// pid makes the fake claude record its process id.
		pid bool
	}{
		{name: "a session that stalls",
			script:  `echo '{"type":"system"}'` + "\nexec sleep 5",
			outcome: session.Failed, reason: "stalled", tokens: -1, pid: true},
		{name: "a session that writes before each stall time",
			script: `i=0
while [ $i -lt 18 ]; do echo '{"type":"system"}'; sleep 0.15; i=$((i+1)); done
` + completes,
			outcome: session.Completed, tokens: -1},
		{name: "a session that writes only to its standard error before each stall time",
			script: `i=0
while [ $i -lt 18 ]; do echo working >&2; sleep 0.15; i=$((i+1)); done
` + completes,
			outcome: session.Completed, tokens: -1},
		{name: "a session that reaches the token limit",
			script: emit(assistantLine("m1", `{"input_tokens":600,"cache_creation_input_tokens":300,"output_tokens":100}`)) +
				"\nexec sleep 5",
			outcome: session.Failed, reason: "token limit", tokens: 1000, pid: true},
		{name: "cache reads are not counted",
			script:  emit(assistantLine("m1", `{"input_tokens":10,"cache_read_input_tokens":5000}`)) + "\n" + completes,
			outcome: session.Completed, tokens: 10},
		{name: "a message reported twice is counted once",
			script: emit(assistantLine("m1", `{"input_tokens":600}`), assistantLine("m1", `{"input_tokens":600}`)) +
				"\n" + completes,
			outcome: session.Completed, tokens: 600},
		{name: "a reviewer that reaches the token limit", role: session.RoleReviewer,
			turns: []sessiontest.Turn{{Text: `{"verdict":"agree","findings":[]}`,
				Usage: core.Usage{InputTokens: 700, CacheWriteTokens: 200, OutputTokens: 100}}},
			outcome: session.Failed, reason: "token limit", tokens: 1000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, func(d *session.Deps) { d.Stall, d.MaxTokens = stall, maxTokens })
			script := tt.script
			if tt.pid {
				script = `echo $$ > "$rec/pid"` + "\n" + script
			}
			f.claude.Script(t, script)
			f.faux.Script(t, tt.turns...)
			role := tt.role
			if role == "" {
				role = session.RoleImplementer
			}

			res := f.run(t, f.spec(t, role))

			if res.Outcome != tt.outcome || res.Reason != tt.reason {
				t.Errorf("outcome = %s, %q; want %s, %q", res.Outcome, res.Reason, tt.outcome, tt.reason)
			}
			if tt.tokens >= 0 && res.Usage.Tokens() != tt.tokens {
				t.Errorf("tokens = %d, want %d", res.Usage.Tokens(), tt.tokens)
			}
			if tt.pid {
				if pid := recordedPID(t, f.claude.Calls(t)[0]); !gone(pid) {
					t.Errorf("the session's process %d remains", pid)
				}
			}
			if s, _ := f.hub.Session(res.ID); s.ErrorMessage != res.Reason {
				t.Errorf("hub session error message = %q, want %q", s.ErrorMessage, res.Reason)
			}
		})
	}
}
