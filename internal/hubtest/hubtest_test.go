package hubtest_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
)

func TestHub_StartAfterStopServesTheSameAddress(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	url := h.URL() + "/readyz"

	h.Stop()
	// A stopped hub refuses a connection, or resets one: a git child that
	// another test forked holds a copy of the listener until it execs, and
	// a connection the system accepted on that copy is reset.
	if _, err := http.Get(url); !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("GET after Stop: %v, want connection refused or reset", err)
	}

	h.Start(t)
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET after Start: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("readyz answered %d, want 200", resp.StatusCode)
	}
	if n := len(h.Requests()); n != 1 {
		t.Errorf("the hub logged %d requests, want 1", n)
	}
}

func TestHub_GitEndpointServesAGitTokenAndCountsFetches(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	repo := h.AddRepository(t, "acme", "demo")
	worker, _ := h.GoodTokens()
	noGit := h.AddToken(hubtest.Token{Permissions: []string{"workspaces:read"}})
	get := func(pat string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, repo.URL()+"/info/refs?service=git-upload-pack", nil)
		if pat != "" {
			req.SetBasicAuth("x", pat)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET info/refs: %v", err)
		}
		resp.Body.Close()
		return resp
	}

	for _, pat := range []string{"", noGit} {
		if resp := get(pat); resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") == "" {
			t.Errorf("with %q: %d, WWW-Authenticate %q; want 401 asking for Basic", pat, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}
	if resp := get(worker); resp.StatusCode != http.StatusOK {
		t.Errorf("with the worker token: %d, want 200", resp.StatusCode)
	}
	if resp, err := http.Get(h.URL() + "/readyz"); err == nil {
		resp.Body.Close()
	}
	repo.SetAnswer(http.StatusServiceUnavailable)
	if resp := get(worker); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("scripted: %d, want 503", resp.StatusCode)
	}

	fetches := h.Fetches()
	if len(fetches) != 2 || len(fetches[0].Requests) != 3 || len(fetches[1].Requests) != 1 {
		t.Fatalf("fetches %+v, want two: three requests, then one", fetches)
	}
	if fetches[0].Repository != repo.Path() || fetches[0].Requests[2].Basic != worker || fetches[0].Requests[2].Status != http.StatusOK {
		t.Errorf("first fetch %+v, want %s ending in the worker's 200", fetches[0], repo.Path())
	}
}

// policyRequest sends a request to the policy of demo and decodes the
// answer's JSON.
func policyRequest(t *testing.T, h *hubtest.Hub, method, pat, ifMatch, body string) (int, http.Header, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, h.URL()+"/api/v1/workspaces/demo/policy", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+pat)
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s policy: %v", method, err)
	}
	defer resp.Body.Close()
	var answer map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		t.Fatalf("%s policy: decoding the answer: %v", method, err)
	}
	return resp.StatusCode, resp.Header, answer
}

func TestHub_PolicyGetAnswersTheNormalFormWithItsRevision(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	noScope := h.AddToken(hubtest.Token{Permissions: []string{"git:read"}})

	status, header, body := policyRequest(t, h, http.MethodGet, approver, "", "")
	if status != http.StatusOK || header.Get("ETag") != `"0"` {
		t.Fatalf("GET with changes:read: %d, ETag %q; want 200, \"0\"", status, header.Get("ETag"))
	}
	want := map[string]any{
		"approvals": float64(0), "approvers": []any{}, "checks": []any{}, "fresh_checks": false, "block": false,
	}
	if !reflect.DeepEqual(body["default"], want) || !reflect.DeepEqual(body["rules"], []any{}) || body["revision"] != float64(0) {
		t.Errorf("GET of a policy never set = %v, want revision 0, an empty default in normal form and no rules", body)
	}

	h.SetPolicy("demo", hubtest.Policy{Revision: 3})
	if rev := h.ReplacePolicy("demo", hubtest.Policy{Rules: []hubtest.Rule{{Name: "docs", Paths: []string{"docs/**"}}}}); rev != 4 {
		t.Errorf("ReplacePolicy = %d, want 4", rev)
	}
	status, header, body = policyRequest(t, h, http.MethodGet, worker, "", "")
	rules, _ := body["rules"].([]any)
	if status != http.StatusOK || header.Get("ETag") != `"4"` || len(rules) != 1 {
		t.Fatalf("GET after ReplacePolicy: %d, ETag %q, %v; want 200, \"4\" and the rule docs", status, header.Get("ETag"), body)
	}
	if got := rules[0].(map[string]any); !reflect.DeepEqual(got["exclude"], []any{}) || got["require"] == nil {
		t.Errorf("rule %v, want its missing members in normal form", got)
	}

	if status, _, body := policyRequest(t, h, http.MethodGet, noScope, "", ""); status != http.StatusForbidden {
		t.Errorf("GET without a changes scope: %d %v, want 403", status, body)
	}
}

func TestHub_PolicyGetHookRunsBeforeTheAnswerArrives(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, _ := h.GoodTokens()
	h.OnPolicyGet("demo", func() { h.ReplacePolicy("demo", hubtest.Policy{}) })

	status, header, body := policyRequest(t, h, http.MethodGet, worker, "", "")
	if status != http.StatusOK || header.Get("ETag") != `"0"` || body["revision"] != float64(0) {
		t.Errorf("GET with the hook: %d, ETag %q, %v; want the policy as it was, revision 0", status, header.Get("ETag"), body)
	}
	if got := h.Policy("demo").Revision; got != 1 {
		t.Errorf("after the GET the policy is at revision %d, want 1", got)
	}
	if status, _, _ := policyRequest(t, h, http.MethodPut, worker, "0", `{}`); status != http.StatusPreconditionFailed {
		t.Errorf("PUT against the revision read: %d, want 412", status)
	}
}

func TestHub_PolicyPutChecksTheRevisionAndTheFormat(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 256)
	rules := func(n int) string {
		var b strings.Builder
		for i := range n {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `{"name":"r%d","paths":["r/**"]}`, i)
		}
		return `{"rules":[` + b.String() + `]}`
	}
	tests := []struct {
		name    string
		pat     string // "worker" when empty
		ifMatch string
		body    string
		script  func(h *hubtest.Hub)
		status  int
		errType string
		details map[string]any
	}{
		{name: "quoted revision", ifMatch: `"2"`, body: `{"rules":[{"name":"docs","paths":["docs/**"]}]}`, status: 200},
		{name: "bare revision", ifMatch: "2", body: `{"default":{"approvals":1,"approvers":["owner"]}}`, status: 200},
		{name: "stale revision", ifMatch: "1", body: `{}`, status: 412, errType: "revision_mismatch"},
		{name: "no If-Match", body: `{}`, status: 428, errType: "precondition_required"},
		{name: "upper-case name", ifMatch: "2", body: `{"rules":[{"name":"Deploy","paths":["x"]}]}`, status: 400, errType: "invalid_policy",
			details: map[string]any{"rule": "Deploy", "index": float64(0), "field": "name"}},
		{name: "name default", ifMatch: "2", body: `{"rules":[{"name":"default","paths":["x"]}]}`, status: 400, errType: "invalid_policy",
			details: map[string]any{"rule": "default", "index": float64(0), "field": "name"}},
		{name: "name of 64 characters", ifMatch: "2", body: `{"rules":[{"name":"` + strings.Repeat("n", 64) + `","paths":["x"]}]}`, status: 400, errType: "invalid_policy",
			details: map[string]any{"rule": strings.Repeat("n", 64), "index": float64(0), "field": "name"}},
		{name: "name taken", ifMatch: "2", body: `{"rules":[{"name":"a","paths":["x"]},{"name":"a","paths":["y"]}]}`, status: 400, errType: "invalid_policy",
			details: map[string]any{"rule": "a", "index": float64(1), "field": "name"}},
		{name: "empty glob", ifMatch: "2", body: `{"rules":[{"name":"a","paths":[""]}]}`, status: 400, errType: "invalid_policy",
			details: map[string]any{"rule": "a", "index": float64(0), "field": "paths[0]"}},
		{name: "glob of 256 characters", ifMatch: "2", body: `{"rules":[{"name":"a","paths":["` + long + `"]}]}`, status: 400, errType: "invalid_policy",
			details: map[string]any{"rule": "a", "index": float64(0), "field": "paths[0]"}},
		{name: "glob with a leading slash", ifMatch: "2", body: `{"rules":[{"name":"a","paths":["ok","/etc/**"]}]}`, status: 400, errType: "invalid_policy",
			details: map[string]any{"rule": "a", "index": float64(0), "field": "paths[1]"}},
		{name: "exclude with a leading slash", ifMatch: "2", body: `{"rules":[{"name":"a","paths":["ok"],"exclude":["/tmp"]}]}`, status: 400, errType: "invalid_policy",
			details: map[string]any{"rule": "a", "index": float64(0), "field": "exclude[0]"}},
		{name: "201 rules", ifMatch: "2", body: rules(201), status: 400, errType: "invalid_policy",
			details: map[string]any{"rule": "", "index": float64(200), "field": "rules"}},
		{name: "200 rules", ifMatch: "2", body: rules(200), status: 200},
		{name: "without workspaces:write", pat: "approver", ifMatch: "2", body: `{}`, status: 403, errType: "insufficient_scope"},
		{name: "not the owner", pat: "stranger", ifMatch: "2", body: `{}`, status: 403, errType: "forbidden"},
		{name: "scripted", ifMatch: "2", body: `{}`, script: func(h *hubtest.Hub) {
			h.FailNextPolicyPut("demo", http.StatusBadRequest, "invalid_policy", "glob a[b is malformed",
				map[string]any{"rule": "nightshift-1", "index": 0, "field": "paths[0]"})
		}, status: 400, errType: "invalid_policy", details: map[string]any{"rule": "nightshift-1", "index": float64(0), "field": "paths[0]"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			worker, approver := h.GoodTokens()
			pat := map[string]string{
				"":         worker,
				"approver": approver,
				"stranger": h.AddToken(hubtest.Token{UserID: "u_stranger", Permissions: hubtest.WorkerScopes()}),
			}[tt.pat]
			h.SetPolicy("demo", hubtest.Policy{Revision: 2})
			if tt.script != nil {
				tt.script(h)
			}

			status, header, body := policyRequest(t, h, http.MethodPut, pat, tt.ifMatch, tt.body)
			if status != tt.status {
				t.Fatalf("PUT: %d %v, want %d", status, body, tt.status)
			}
			if puts := h.PolicyPuts("demo"); len(puts) != 1 || puts[0].IfMatch != tt.ifMatch || string(puts[0].Body) != tt.body {
				t.Errorf("PolicyPuts = %+v, want the one PUT with If-Match %q", puts, tt.ifMatch)
			}
			rev := h.Policy("demo").Revision
			if tt.status == http.StatusOK {
				if rev != 3 || body["revision"] != float64(3) || header.Get("ETag") != `"3"` {
					t.Errorf("accepted: the hub is at %d, answered %v with ETag %q; want revision 3", rev, body, header.Get("ETag"))
				}
				return
			}
			if rev != 2 {
				t.Errorf("refused: the hub's policy is at revision %d, want 2", rev)
			}
			envelope, _ := body["error"].(map[string]any)
			if envelope["error_type"] != tt.errType || envelope["message"] == "" {
				t.Errorf("error %v, want error_type %q with a message", envelope, tt.errType)
			}
			if tt.details != nil && !reflect.DeepEqual(envelope["details"], tt.details) {
				t.Errorf("details %v, want %v", envelope["details"], tt.details)
			}
			if tt.script != nil {
				if status, _, _ := policyRequest(t, h, http.MethodPut, pat, "2", `{}`); status != http.StatusOK {
					t.Errorf("the PUT after the scripted one: %d, want 200", status)
				}
			}
		})
	}
}

// apiRequest sends body, as JSON, to the path of the hub's API with the
// token pat and decodes the answer's JSON.
func apiRequest(t *testing.T, h *hubtest.Hub, method, path, pat string, body any) (int, map[string]any) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(method, h.URL()+path, strings.NewReader(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+pat)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var answer map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		t.Fatalf("%s %s: decoding the answer: %v", method, path, err)
	}
	return resp.StatusCode, answer
}

func TestHub_CommitTakesTheBranchAtItsHeadAndRefusesOneThatChangesNothing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// branch is the branch committed to, work holding a.txt with "a";
		// expected is its expected_head_sha, "head" for its head.
		branch, expected, content string
		allowEmpty                bool
		status                    int
		errType                   string
	}{
		{name: "a new branch", branch: "fresh", content: "b", status: http.StatusCreated},
		{name: "a new branch that changes nothing", branch: "fresh", content: "a", status: http.StatusBadRequest, errType: "empty_commit"},
		{name: "a branch at its head", branch: "work", expected: "head", content: "b", status: http.StatusCreated},
		{name: "a branch without its head", branch: "work", content: "b", status: http.StatusConflict, errType: "ref_moved"},
		{name: "a branch at a stale head", branch: "work", expected: strings.Repeat("0", 40), content: "b", status: http.StatusConflict, errType: "ref_moved"},
		{name: "a commit that changes nothing", branch: "work", expected: "head", content: "a", status: http.StatusBadRequest, errType: "empty_commit"},
		{name: "an empty commit allowed", branch: "work", expected: "head", content: "a", allowEmpty: true, status: http.StatusCreated},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			repo := h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
			worker, _ := h.GoodTokens()
			head := repo.AddCommitTo(t, "work", map[string]string{"a.txt": "a"}, "a")
			if tc.branch == "fresh" {
				// The new branch starts at main, which holds a.txt too.
				repo.AddCommitTo(t, "main", map[string]string{"a.txt": "a"}, "a")
			}
			expected := tc.expected
			if expected == "head" {
				expected = head
			}
			body := map[string]any{"branch": tc.branch, "expected_head_sha": expected, "base_ref": "main", "message": "m",
				"allow_empty": tc.allowEmpty, "operations": []map[string]any{{"op": "put", "path": "a.txt", "content": tc.content}}}
			before := repo.BranchHead(t, tc.branch)
			status, answer := apiRequest(t, h, http.MethodPost, "/api/v1/workspaces/demo/scm/commits", worker, body)
			envelope, _ := answer["error"].(map[string]any)
			errType, _ := envelope["error_type"].(string)
			if status != tc.status || errType != tc.errType {
				t.Fatalf("the commit answered %d %q, want %d %q: %v", status, errType, tc.status, tc.errType, answer)
			}
			if moved := repo.BranchHead(t, tc.branch) != before; moved != (tc.status == http.StatusCreated) {
				t.Errorf("the branch %s moved: %v, want it to move only when the commit is made", tc.branch, moved)
			}
		})
	}
}

func TestHub_RecordsAVersionForEveryHeadOfAChangesSourceBranch(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	fork := h.AddWorkspace(t, hubtest.Workspace{Slug: "demo--f", Kind: "fork"})
	worker, _ := h.GoodTokens()
	first := fork.AddCommitTo(t, "work", map[string]string{"a.txt": "1"}, "one")
	status, answer := apiRequest(t, h, http.MethodPost, "/api/v1/workspaces/demo/changes", worker,
		map[string]any{"source": map[string]any{"workspace_slug": "demo--f", "branch": "work"}, "draft": true})
	if status != http.StatusCreated {
		t.Fatalf("opening the change answered %d: %v", status, answer)
	}

	// Two pushes and a commit of the API, with no read of the change
	// between them.
	second := fork.AddCommitTo(t, "work", map[string]string{"a.txt": "2"}, "two")
	third := fork.AddCommitTo(t, "work", map[string]string{"a.txt": "3"}, "three")
	status, answer = apiRequest(t, h, http.MethodPost, "/api/v1/workspaces/demo--f/scm/commits", worker, map[string]any{
		"branch": "work", "expected_head_sha": third, "message": "four",
		"operations": []map[string]any{{"op": "put", "path": "a.txt", "content": "4"}}})
	if status != http.StatusCreated {
		t.Fatalf("the commit answered %d: %v", status, answer)
	}
	fourth := fork.BranchHead(t, "work")

	var got []string
	versions := h.Versions("demo", 1)
	for _, v := range versions {
		got = append(got, fmt.Sprintf("%d %s", v.Number, v.HeadSHA))
	}
	want := []string{"1 " + first, "2 " + second, "3 " + third, "4 " + fourth}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the change's versions are %q, want %q", got, want)
	}
	if kind := versions[3].Kind; kind != "commit" {
		t.Errorf("the version of the API's commit is of the kind %q, want commit", kind)
	}
}

func TestHub_RunsNoAutomaticGitMaintenanceInItsRepositories(t *testing.T) {
	t.Parallel()
	// The automatic maintenance git starts in the background after a
	// command writes in a repository while the hub copies it for a fork,
	// and the fork's creation fails at random. demo is set up so that such
	// a maintenance, were it started, runs in the foreground and leaves a
	// commit-graph behind.
	tests := []struct {
		name string
		// move moves a ref of demo as the case's git command does.
		move func(t *testing.T, h *hubtest.Hub, worker string)
	}{
		{name: "a push through the git endpoint", move: func(t *testing.T, h *hubtest.Hub, worker string) {
			fork := h.Repository("acme", "demo--f")
			sha := fork.AddCommitTo(t, "work", map[string]string{"a.txt": "1"}, "one")
			auth := "http.extraHeader=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+worker))
			git(t, fork.Dir(), "-c", auth, "push", "-q", h.Repository("acme", "demo").URL(), sha+":refs/heads/pushed")
			if got := h.Repository("acme", "demo").BranchHead(t, "pushed"); got != sha {
				t.Fatalf("the pushed branch is at %q, want %s", got, sha)
			}
		}},
		{name: "the keeping of a change's versions when its fork expires", move: func(t *testing.T, h *hubtest.Hub, worker string) {
			h.Repository("acme", "demo--f").AddCommitTo(t, "work", map[string]string{"a.txt": "1"}, "one")
			status, answer := apiRequest(t, h, http.MethodPost, "/api/v1/workspaces/demo/changes", worker,
				map[string]any{"source": map[string]any{"workspace_slug": "demo--f", "branch": "work"}, "draft": true})
			if status != http.StatusCreated {
				t.Fatalf("opening the change answered %d: %v", status, answer)
			}
			h.ExpireFork(t, "demo--f")
			if h.Ref("demo", "refs/parley/changes/1/1") == "" {
				t.Fatal("the expiry kept no version of the change in demo")
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			dir := h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"}).Dir()
			h.AddWorkspace(t, hubtest.Workspace{Slug: "demo--f", Kind: "fork"})
			worker, _ := h.GoodTokens()
			for _, kv := range [][2]string{{"maintenance.autoDetach", "false"}, {"maintenance.commit-graph.enabled", "true"}, {"maintenance.commit-graph.auto", "-1"}} {
				git(t, dir, "config", kv[0], kv[1])
			}

			tc.move(t, h, worker)
			if found, _ := filepath.Glob(filepath.Join(dir, "objects", "info", "commit-graph*")); len(found) != 0 {
				t.Errorf("demo's repository holds %v, want no commit-graph: git ran its automatic maintenance there", found)
			}
		})
	}
}

// git runs git with args in dir, without the user's or the system's
// configuration.
func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

func TestHub_LandOnDefaultMovesTheDefaultBranchToTheLandedCommit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// moved commits on main after the change was opened.
		moved bool
	}{
		{name: "a branch the change's head is ahead of"},
		{name: "a branch that moved since the change was opened", moved: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			repo := h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
			worker, _ := h.GoodTokens()
			head := repo.AddCommitTo(t, "work", map[string]string{"a.txt": "1"}, "one")
			status, answer := apiRequest(t, h, http.MethodPost, "/api/v1/workspaces/demo/changes", worker,
				map[string]any{"source": map[string]any{"branch": "work"}, "title": "One", "intent": "Because"})
			if status != http.StatusCreated {
				t.Fatalf("opening the change answered %d: %v", status, answer)
			}
			before := repo.Head(t)
			if tc.moved {
				before = repo.AddCommit(t, map[string]string{"b.txt": "2"}, "two")
			}

			sha := h.LandOnDefault(t, "demo", 1)
			if got := h.Ref("demo", "main"); got != sha {
				t.Errorf("main is at %s, want the landed commit %s", got, sha)
			}
			revParse := func(rev string) string {
				t.Helper()
				out, err := exec.Command("git", "-C", repo.Dir(), "rev-parse", rev).Output()
				if err != nil {
					t.Fatalf("git rev-parse %s: %v", rev, err)
				}
				return strings.TrimSpace(string(out))
			}
			if tc.moved {
				parent, tree, want := revParse(sha+"^"), revParse(sha+"^{tree}"), revParse(head+"^{tree}")
				if sha == head || parent != before || tree != want {
					t.Errorf("the landed commit %s has the parent %s and the tree %s, want a commit on %s with the tree %s", sha, parent, tree, before, want)
				}
			} else if sha != head {
				t.Errorf("the landed commit is %s, want the change's head %s", sha, head)
			}
			status, answer = apiRequest(t, h, http.MethodGet, "/api/v1/workspaces/demo/changes/1", worker, nil)
			landed, _ := answer["landed"].(map[string]any)
			if status != http.StatusOK || answer["state"] != "landed" || landed == nil || landed["sha"] != sha {
				t.Errorf("the change answers %d %v, want it landed as %s", status, answer, sha)
			}
			if answer["reverts"] != nil || answer["reverted_by"] != nil {
				t.Errorf("the change answers reverts %v and reverted_by %v, want null for a change no revert concerns", answer["reverts"], answer["reverted_by"])
			}
		})
	}
}
