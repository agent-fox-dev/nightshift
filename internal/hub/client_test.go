package hub_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
)

func tokenID(t *testing.T, pat string) string {
	t.Helper()
	id, ok := hub.TokenID(pat)
	if !ok {
		t.Fatalf("TokenID(%q) refused a personal access token", pat)
	}
	return id
}

func TestTokenID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		pat, id string
		ok      bool
	}{
		{"parley_pat_tok1_secret", "tok1", true},
		{"parley_pat_tok1_sec_ret", "tok1", true},
		{"parley_pat__secret", "", false},
		{"parley_pat_tok1_", "", false},
		{"parley_pat_tok1", "", false},
		{"parley_ab_cd", "", false},
		{"parley_admin_xyz", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.pat, func(t *testing.T) {
			t.Parallel()
			id, ok := hub.TokenID(tt.pat)
			if id != tt.id || ok != tt.ok {
				t.Errorf("TokenID(%q) = %q, %v; want %q, %v", tt.pat, id, ok, tt.id, tt.ok)
			}
		})
	}
}

func TestClient_DoSendsTheNamedCredential(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	c := hub.New(h.URL(), worker, approver)

	for _, tt := range []struct {
		cred   hub.Credential
		name   string
		bearer string
	}{
		{hub.Worker, "worker", worker},
		{hub.Approver, "approver", approver},
	} {
		if got := tt.cred.String(); got != tt.name {
			t.Errorf("String() = %q, want %q", got, tt.name)
		}
		req, err := c.NewRequest(t.Context(), http.MethodGet, "/api/v1/elsewhere", nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := c.Do(t.Context(), tt.cred, req); err == nil {
			resp.Body.Close()
		}
		if n := len(h.Bearing(tt.bearer)); n != 1 {
			t.Errorf("%s: the hub saw %d requests bearing its token, want 1", tt.name, n)
		}
	}
}

func TestClient_TokenReadsTheTokenObject(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	bound := h.AddToken(hubtest.Token{Permissions: []string{"tokens:read"}, Workspace: "ws1", ReadsBound: true})
	c := hub.New(h.URL(), worker, approver)

	tok, err := c.Token(t.Context(), hub.Worker, tokenID(t, approver))
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok.TokenID != tokenID(t, approver) || tok.UserID != hubtest.Owner {
		t.Errorf("token_id, user_id = %q, %q; want %q, %q", tok.TokenID, tok.UserID, tokenID(t, approver), hubtest.Owner)
	}
	if !slices.Equal(tok.Permissions, hubtest.ApproverScopes()) {
		t.Errorf("permissions = %v, want %v", tok.Permissions, hubtest.ApproverScopes())
	}
	if !tok.Holds("changes:approve") || tok.Holds("changes") {
		t.Errorf("Holds: want changes:approve held and changes, a prefix, not held")
	}
	if tok.Bound() {
		t.Errorf("an unbound token reports Bound")
	}

	tok, err = c.WithTokens(bound, approver).Token(t.Context(), hub.Worker, tokenID(t, bound))
	if err != nil {
		t.Fatalf("Token of a bound token: %v", err)
	}
	if !tok.Bound() {
		t.Errorf("a token with a workspace does not report Bound")
	}
}

func TestClient_DecodesTheErrorEnvelope(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		token  hubtest.Token
		read   func(own string) string // the token id read
		status int
		want   string
	}{
		{"revoked", hubtest.Token{Permissions: []string{"tokens:read"}, Revoked: true}, nil, 401, "unauthenticated"},
		{"bound", hubtest.Token{Permissions: []string{"tokens:read"}, Workspace: "ws1"}, nil, 403, "token_bound"},
		{"no scope", hubtest.Token{Permissions: []string{"git:read"}}, nil, 403, "insufficient_scope"},
		{"unknown id", hubtest.Token{Permissions: []string{"tokens:read"}}, func(string) string { return "nosuch" }, 404, "not_found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			pat := h.AddToken(tt.token)
			id := tokenID(t, pat)
			if tt.read != nil {
				id = tt.read(id)
			}
			_, err := hub.New(h.URL(), pat, "").Token(t.Context(), hub.Worker, id)
			var he *hub.Error
			if !errors.As(err, &he) {
				t.Fatalf("Token error = %v, want a *hub.Error", err)
			}
			if he.Status != tt.status || he.Code != tt.want || he.ErrorType != tt.want || he.Message == "" {
				t.Errorf("error = %+v, want status %d, code and error_type %q and a message", he, tt.status, tt.want)
			}
			if !he.Named(tt.want) || he.Named("other") {
				t.Errorf("Named(%q) = %v, Named(other) = %v", tt.want, he.Named(tt.want), he.Named("other"))
			}
			if got, want := he.Error(), fmt.Sprintf("%d %s", tt.status, tt.want); got != want {
				t.Errorf("Error() = %q, want %q", got, want)
			}
		})
	}
}

func TestClient_Ready(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		want   int // the *hub.Error's status, or 0 for none
	}{
		{"ready", http.StatusOK, 0},
		{"not ready", http.StatusServiceUnavailable, http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			h.SetReady(tt.status)
			err := hub.New(h.URL(), "", "").Ready(context.Background())
			var he *hub.Error
			switch {
			case tt.want == 0 && err != nil:
				t.Errorf("Ready = %v, want nil", err)
			case tt.want != 0 && (!errors.As(err, &he) || he.Status != tt.want):
				t.Errorf("Ready = %v, want a *hub.Error with status %d", err, tt.want)
			}
			if r := h.Requests(); len(r) != 1 || r[0].Path != "/readyz" || r[0].Bearer != "" {
				t.Errorf("requests = %+v, want one GET /readyz without a credential", r)
			}
		})
	}
}

func TestClient_KeepsTheErrorDetails(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	c := hub.New(h.URL(), worker, approver)
	h.FailNextPolicyPut("demo", http.StatusBadRequest, "invalid_policy", "glob is refused",
		map[string]any{"rule": "docs", "index": 0, "field": "paths[0]"})

	tests := []struct {
		name, method, path string
		want               string // the details as JSON, or empty for none
	}{
		{"with details", http.MethodPut, "/api/v1/workspaces/demo/policy", `{"field":"paths[0]","index":0,"rule":"docs"}`},
		{"without details", http.MethodGet, "/api/v1/user/tokens/nosuch", ""},
	}
	for _, tt := range tests {
		req, err := c.NewRequest(t.Context(), tt.method, tt.path, strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Do(t.Context(), hub.Worker, req)
		var he *hub.Error
		if !errors.As(err, &he) {
			t.Fatalf("%s: Do = %v, want a *hub.Error", tt.name, err)
		}
		if got := strings.TrimSpace(string(he.Details)); got != tt.want {
			t.Errorf("%s: Details = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestClient_RecordsASessionAndItsToken(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	h.AddWorkspace(t, hubtest.Workspace{Slug: "demo--i7", Kind: "fork"})
	c := hub.New(h.URL(), worker, approver)
	ctx := context.Background()
	const id = "6f1c2a4e-9b3d-4c7a-8e2f-0a1b2c3d4e5f"

	s, err := c.CreateSession(ctx, hub.NewSession{ID: id, WorkspaceSlug: "demo", Archetype: "implementer", Model: "m", Metadata: map[string]any{"item": 7}})
	if err != nil || s.ID != id || s.Status != "active" {
		t.Fatalf("CreateSession = %+v, %v; want the active session %s", s, err, id)
	}
	tok, err := c.MintWorkspaceToken(ctx, "demo--i7", hub.NewToken{Name: "session " + id, Permissions: []string{"git:write"}, Expires: 30})
	if err != nil {
		t.Fatalf("MintWorkspaceToken: %v", err)
	}
	if got := h.MintedTokens(); len(got) != 1 || got[0].PAT() != tok.Secret || got[0].ID != tok.TokenID || got[0].Workspace != "demo--i7" {
		t.Errorf("minted %+v, the client read %+v", got, tok)
	}
	if err := c.ReportUsage(ctx, id, hub.UsageRecord{ID: "u1", Model: "m", InputTokens: 3, OutputTokens: 2, CacheReadTokens: 1}); err != nil {
		t.Fatalf("ReportUsage: %v", err)
	}
	if err := c.CompleteSession(ctx, id, hub.Completion{Status: "failed", ErrorMessage: "why", CacheCreationInputTokens: 4}); err != nil {
		t.Fatalf("CompleteSession: %v", err)
	}
	if err := c.RevokeToken(ctx, tok.TokenID); err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}
	if u := h.Usage(id); len(u) != 1 || u[0] != (hubtest.Usage{ID: "u1", Model: "m", InputTokens: 3, OutputTokens: 2, CacheReadTokens: 1}) {
		t.Errorf("usage = %+v", u)
	}
	if got, _ := h.Session(id); got.Status != "failed" || got.ErrorMessage != "why" || got.CacheCreationInputTokens != 4 {
		t.Errorf("session = %+v, want failed with why and 4 cache-creation tokens", got)
	}
	if !h.MintedTokens()[0].Revoked {
		t.Errorf("the token is not revoked")
	}

	err = c.ReportUsage(ctx, id, hub.UsageRecord{Model: "m"})
	var he *hub.Error
	if !errors.As(err, &he) || !he.Named("session_not_active") {
		t.Errorf("usage after the end: %v, want 409 session_not_active", err)
	}
}

func TestWithFetchToken_RevokesTheTokenWhateverTheFetchReturns(t *testing.T) {
	t.Parallel()
	failed := errors.New("the fetch failed")
	for _, r := range []struct {
		name        string
		fetch       error
		revoke      *hubtest.ErrorAnswer
		wantRevoked bool
		// wantText is what the error holds, beside the token's id when the
		// token is still valid.
		wantText string
	}{
		{name: "a fetch that succeeds", wantRevoked: true},
		{name: "a fetch that fails", fetch: failed, wantRevoked: true, wantText: "the fetch failed"},
		{name: "a token the hub does not revoke", revoke: &hubtest.ErrorAnswer{Status: 500, Name: "internal", Message: "no"},
			wantText: "is still valid"},
		{name: "a failed fetch whose token the hub does not revoke", fetch: failed,
			revoke: &hubtest.ErrorAnswer{Status: 500, Name: "internal", Message: "no"}, wantText: "the fetch failed (and the fetch's token"},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			worker, approver := h.GoodTokens()
			h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
			if r.revoke != nil {
				h.SetError(hubtest.RouteRevokeToken, r.revoke)
			}
			c := hub.New(h.URL(), worker, approver)
			// The fetch ends its own context, as a caller that went away does.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			given := ""
			err := c.WithFetchToken(ctx, "demo", func(token string) error {
				given = token
				cancel()
				return r.fetch
			})

			minted := h.MintedTokens()
			if len(minted) != 1 {
				t.Fatalf("the hub minted %d tokens, want 1", len(minted))
			}
			tok := minted[0]
			if given != tok.PAT() || given == worker || tok.Workspace != "demo" || !slices.Equal(tok.Permissions, []string{"git:read"}) {
				t.Errorf("the fetch was given %q, minted %+v; want a token bound to demo holding git:read alone", given, tok)
			}
			if tok.Revoked != r.wantRevoked {
				t.Errorf("revoked = %v, want %v", tok.Revoked, r.wantRevoked)
			}
			switch {
			case r.wantText == "" && err != nil:
				t.Errorf("WithFetchToken = %v, want nil", err)
			case r.wantText != "" && (err == nil || !strings.Contains(err.Error(), r.wantText)):
				t.Errorf("WithFetchToken = %v, want an error holding %q", err, r.wantText)
			}
			if r.fetch != nil && !errors.Is(err, r.fetch) {
				t.Errorf("WithFetchToken = %v, want it to wrap the fetch's error", err)
			}
			if !r.wantRevoked && (err == nil || !strings.Contains(err.Error(), tok.ID)) {
				t.Errorf("WithFetchToken = %v, want it to name the token %s", err, tok.ID)
			}
		})
	}
}

// lastBody is the JSON body of the newest request the hub saw with method
// whose path ends in suffix, and the credential it bore.
func lastBody(t *testing.T, h *hubtest.Hub, method, suffix string) (map[string]any, string) {
	t.Helper()
	reqs := h.Requests()
	for i := len(reqs) - 1; i >= 0; i-- {
		if reqs[i].Method != method || !strings.HasSuffix(reqs[i].Path, suffix) {
			continue
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(reqs[i].Body), &body); err != nil {
			t.Fatalf("the body %q of %s %s is not a JSON object: %v", reqs[i].Body, method, reqs[i].Path, err)
		}
		return body, reqs[i].Bearer
	}
	t.Fatalf("the hub saw no %s …%s", method, suffix)
	return nil, ""
}

func hasKey(m map[string]any, key string) bool {
	_, ok := m[key]
	return ok
}

func TestClient_ForksAWorkspaceAndOpensAndAbandonsAChangeFromTheFork(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	repo := h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	c := hub.New(h.URL(), worker, approver)
	ctx := context.Background()
	named := func(err error, status int, name string) bool {
		var he *hub.Error
		return errors.As(err, &he) && he.Status == status && he.Named(name)
	}

	fork, err := c.CreateFork(ctx, "demo", "i7", "nightshift item 7: Sort the list")
	if err != nil {
		t.Fatalf("CreateFork: %v", err)
	}
	remote := h.URL() + "/git/acme/demo--i7.git"
	if fork.Workspace.Slug != "demo--i7" || fork.Workspace.Kind != "fork" || fork.Remote == nil || *fork.Remote != remote {
		t.Errorf("CreateFork = %+v, want the fork demo--i7 at %s", fork, remote)
	}
	body, bearer := lastBody(t, h, http.MethodPost, "/workspaces/demo/forks")
	if want := map[string]any{"name": "i7", "auto_change": false, "purpose": "nightshift item 7: Sort the list"}; !reflect.DeepEqual(body, want) || bearer != worker {
		t.Errorf("the fork was created with %v bearing %q, want %v bearing the worker token", body, bearer, want)
	}
	// The worker's user owns the fork, as minting a token bound to it needs.
	if _, err := c.MintWorkspaceToken(ctx, "demo--i7", hub.NewToken{Name: "session", Permissions: []string{"git:write"}, Expires: 30}); err != nil {
		t.Errorf("minting a token of the fork: %v", err)
	}
	if _, err := c.CreateFork(ctx, "demo", "i7", "again"); !named(err, http.StatusConflict, "conflict") {
		t.Errorf("a second CreateFork of the name = %v, want 409 conflict", err)
	}

	if _, err := c.Ref(ctx, "demo--i7", "item-7"); !named(err, http.StatusNotFound, "ref_not_found") {
		t.Errorf("Ref of a branch the fork lacks = %v, want 404 ref_not_found", err)
	}
	head := h.Repository("acme", "demo--i7").AddCommitTo(t, "item-7", map[string]string{"plan.md": "a plan\n"}, "Plan the item")
	ref, err := c.Ref(ctx, "demo--i7", "item-7")
	if err != nil || ref.SHA != head || ref.Name != "item-7" {
		t.Errorf("Ref = %+v, %v; want item-7 at %s", ref, err, head)
	}
	if main, err := c.Ref(ctx, "demo--i7", "refs/heads/main"); err != nil || main.SHA != repo.Head(t) {
		t.Errorf("Ref of the fork's main by its full name = %+v, %v; want the workspace's head %s", main, err, repo.Head(t))
	}
	if _, err := c.Ref(ctx, "demo", "item-7"); !named(err, http.StatusNotFound, "ref_not_found") {
		t.Errorf("Ref of the fork's branch on the workspace = %v, want 404 ref_not_found: a push to a fork stays there", err)
	}

	opened, err := c.OpenChange(ctx, "demo", hub.NewChange{
		Source: hub.ChangeSource{WorkspaceSlug: "demo--i7", Branch: "item-7"}, Title: "Sort the list", Intent: "Because y",
		Draft: true, SessionID: "sess-1",
	})
	want := hub.Change{WorkspaceSlug: "demo", Number: 1, Ref: "demo#1", State: "draft", Title: "Sort the list", Intent: "Because y",
		Source: hub.ChangeSource{WorkspaceSlug: "demo--i7", Branch: "item-7"}, SessionID: "sess-1", Version: 1, HeadSHA: head}
	if err != nil || opened != want {
		t.Errorf("OpenChange = %+v, %v; want %+v", opened, err, want)
	}
	body, bearer = lastBody(t, h, http.MethodPost, "/workspaces/demo/changes")
	if want := map[string]any{"source": map[string]any{"workspace_slug": "demo--i7", "branch": "item-7"},
		"title": "Sort the list", "intent": "Because y", "draft": true, "session_id": "sess-1"}; !reflect.DeepEqual(body, want) || bearer != worker {
		t.Errorf("the change was opened with %v bearing %q, want %v bearing the worker token", body, bearer, want)
	}
	_, err = c.OpenChange(ctx, "demo", hub.NewChange{Source: hub.ChangeSource{WorkspaceSlug: "demo--i7", Branch: "item-7"}, Draft: true})
	var he *hub.Error
	var details struct {
		Number int64  `json:"number"`
		Ref    string `json:"ref"`
	}
	if !named(err, http.StatusConflict, "change_exists") || !errors.As(err, &he) || json.Unmarshal(he.Details, &details) != nil ||
		details.Number != 1 || details.Ref != "demo#1" {
		t.Errorf("a second OpenChange of the branch = %v with the details %s, want 409 change_exists naming demo#1", err, he.Details)
	}
	if body, _ = lastBody(t, h, http.MethodPost, "/workspaces/demo/changes"); hasKey(body, "session_id") {
		t.Errorf("a change opened without a session was sent with %v, want no session_id", body)
	}
	if _, err := c.OpenChange(ctx, "demo", hub.NewChange{Source: hub.ChangeSource{WorkspaceSlug: "demo--i7", Branch: "nosuch"}, Draft: true}); !named(err, http.StatusBadRequest, "source_not_found") {
		t.Errorf("OpenChange of a branch the fork lacks = %v, want 400 source_not_found", err)
	}

	abandoned, err := c.AbandonChange(ctx, "demo", 1, "no longer wanted")
	if err != nil || abandoned.State != "abandoned" || abandoned.Number != 1 {
		t.Errorf("AbandonChange = %+v, %v; want the change 1 abandoned", abandoned, err)
	}
	body, bearer = lastBody(t, h, http.MethodPost, "/workspaces/demo/changes/1/abandon")
	if want := map[string]any{"reason": "no longer wanted"}; !reflect.DeepEqual(body, want) || bearer != worker {
		t.Errorf("the change was abandoned with %v bearing %q, want %v bearing the worker token", body, bearer, want)
	}
	if got, _ := h.Change("demo", 1); got.State != "abandoned" || got.AbandonReason != "no longer wanted" {
		t.Errorf("the hub's change is %+v, want abandoned for the reason given", got)
	}
	if _, err := c.AbandonChange(ctx, "demo", 1, "again"); !named(err, http.StatusConflict, "change_closed") {
		t.Errorf("a second AbandonChange = %v, want 409 change_closed", err)
	}
}

func TestWithPushToken_GivesATokenThatWritesTheWorkspaceAndRevokesIt(t *testing.T) {
	t.Parallel()
	failed := errors.New("the push failed")
	for _, r := range []struct {
		name        string
		push        error
		revoke      *hubtest.ErrorAnswer
		wantRevoked bool
		wantText    string
	}{
		{name: "a push that succeeds", wantRevoked: true},
		{name: "a push that fails", push: failed, wantRevoked: true, wantText: "the push failed"},
		{name: "a token the hub does not revoke", revoke: &hubtest.ErrorAnswer{Status: 500, Name: "internal", Message: "no"},
			wantText: "the push's token"},
		{name: "a failed push whose token the hub does not revoke", push: failed,
			revoke: &hubtest.ErrorAnswer{Status: 500, Name: "internal", Message: "no"}, wantText: "the push failed (and the push's token"},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			h := hubtest.New(t)
			worker, approver := h.GoodTokens()
			h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
			if r.revoke != nil {
				h.SetError(hubtest.RouteRevokeToken, r.revoke)
			}
			c := hub.New(h.URL(), worker, approver)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			given := ""
			err := c.WithPushToken(ctx, "demo", func(token string) error {
				given = token
				cancel()
				return r.push
			})

			minted := h.MintedTokens()
			if len(minted) != 1 {
				t.Fatalf("the hub minted %d tokens, want 1 (WithPushToken = %v)", len(minted), err)
			}
			tok := minted[0]
			if given != tok.PAT() || given == worker || tok.Workspace != "demo" || !slices.Equal(tok.Permissions, []string{"git:write"}) || tok.Expires != 30 {
				t.Errorf("the push was given %q, minted %+v; want a token bound to demo holding git:write alone for 30 days", given, tok)
			}
			if tok.Revoked != r.wantRevoked {
				t.Errorf("revoked = %v, want %v", tok.Revoked, r.wantRevoked)
			}
			switch {
			case r.wantText == "" && err != nil:
				t.Errorf("WithPushToken = %v, want nil", err)
			case r.wantText != "" && (err == nil || !strings.Contains(err.Error(), r.wantText)):
				t.Errorf("WithPushToken = %v, want an error holding %q", err, r.wantText)
			}
			if r.push != nil && !errors.Is(err, r.push) {
				t.Errorf("WithPushToken = %v, want it to wrap the push's error", err)
			}
			if !r.wantRevoked && (err == nil || !strings.Contains(err.Error(), tok.ID)) {
				t.Errorf("WithPushToken = %v, want it to name the token %s", err, tok.ID)
			}
		})
	}
}

func TestClient_AsksWhichRequirementsPathsWouldSelect(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	h.SetEvaluation("demo", hubtest.Evaluated{Rule: "deploy", Approvals: 2}, hubtest.Evaluated{Rule: "secrets", Block: true})
	c := hub.New(h.URL(), worker, approver)
	ctx := context.Background()

	got, err := c.EvaluatePaths(ctx, "demo", []string{"a.go", "b/c.go"})

	if err != nil {
		t.Fatalf("EvaluatePaths: %v", err)
	}
	if got.Status != "blocked" || len(got.Requirements) != 2 {
		t.Fatalf("EvaluatePaths = %+v, want the status blocked and two requirements", got)
	}
	first, second := got.Requirements[0], got.Requirements[1]
	if first.Rule != "deploy" || first.Approvals.Required != 2 || first.Block || second.Rule != "secrets" || !second.Block {
		t.Errorf("the requirements are %+v, want deploy asking for 2 approvals and secrets blocking", got.Requirements)
	}
	body, bearer := lastBody(t, h, http.MethodPost, "/workspaces/demo/policy/evaluate")
	if want := map[string]any{"paths": []any{"a.go", "b/c.go"}}; !reflect.DeepEqual(body, want) || bearer != worker {
		t.Errorf("the evaluation was asked with %v bearing %q, want %v bearing the worker token", body, bearer, want)
	}

	_, err = c.EvaluatePaths(ctx, "demo", []string{"/abs"})
	var he *hub.Error
	if !errors.As(err, &he) || he.Status != http.StatusBadRequest || !he.Named("invalid_request") {
		t.Errorf("EvaluatePaths of a path from the root = %v, want the hub's 400 invalid_request", err)
	}
}
