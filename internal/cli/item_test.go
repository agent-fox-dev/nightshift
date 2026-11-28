package cli_test

import (
	"net/http"
	"strings"
	"testing"
)

func TestWorkspaceList_PrintsTheOpenItemsOfEachWorkspace(t *testing.T) {
	t.Parallel()
	const workspace = `"state":"green","health_command":"true","health_timeout":"30m0s","daily_tokens":100,` +
		`"tokens_used_today":0,"created_at":"2026-11-28T12:00:00Z"`
	served := `{"workspaces":[` +
		`{"slug":"demo",` + workspace + `,"items":{"landing":1,"ready":2}},` +
		`{"slug":"other",` + workspace + `,"items":{}},` +
		`{"slug":"plain",` + workspace + `}]}`
	d := newFakeDaemon(t, http.StatusOK, served)

	code, stdout, stderr := newClient(t).run("workspace", "list", "--addr", d.addr())

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	want := []string{
		"demo  green  0/100 tokens  health: true (30m0s)  3 open (2 ready, 1 landing)",
		"other  green  0/100 tokens  health: true (30m0s)  0 open",
		"plain  green  0/100 tokens  health: true (30m0s)",
	}
	if len(lines) != len(want) {
		t.Fatalf("stdout = %q, want the lines %q", stdout, want)
	}
	for n := range want {
		if lines[n] != want[n] {
			t.Errorf("line %d = %q, want %q", n+1, lines[n], want[n])
		}
	}
}
