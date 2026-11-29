package hub_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
	if err != nil || !reflect.DeepEqual(opened, want) {
		t.Errorf("OpenChange = %+v, %v; want %+v", opened, err, want)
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
	if _, err := c.OpenChange(ctx, "demo", hub.NewChange{Source: hub.ChangeSource{WorkspaceSlug: "demo--i7", Branch: "nosuch"}, Draft: true}); !named(err, http.StatusBadRequest, "source_not_found") {
		t.Errorf("OpenChange of a branch the fork lacks = %v, want 400 source_not_found", err)
	}

	abandoned, err := c.AbandonChange(ctx, "demo", 1, "no longer wanted")
	if err != nil || abandoned.State != "abandoned" || abandoned.Number != 1 {
		t.Errorf("AbandonChange = %+v, %v; want the change 1 abandoned", abandoned, err)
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
	sent := h.LastSent(t, http.MethodPost, "/workspaces/demo/policy/evaluate")
	if body, want := sent.JSON(t), map[string]any{"paths": []any{"a.go", "b/c.go"}}; !reflect.DeepEqual(body, want) || sent.Bearer != worker {
		t.Errorf("the evaluation was asked with %v bearing %q, want %v bearing the worker token", body, sent.Bearer, want)
	}

	_, err = c.EvaluatePaths(ctx, "demo", []string{"/abs"})
	var he *hub.Error
	if !errors.As(err, &he) || he.Status != http.StatusBadRequest || !he.Named("invalid_request") {
		t.Errorf("EvaluatePaths of a path from the root = %v, want the hub's 400 invalid_request", err)
	}
}

func TestClient_ReadsAChangeWithItsVersionsAndWhatThePolicyAsks(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	c := hub.New(h.URL(), worker, approver)
	ctx := context.Background()
	h.SetPolicy("demo", hubtest.Policy{Rules: []hubtest.Rule{
		{Name: "secrets", Paths: []string{"secrets/**"}, Require: hubtest.Requirement{Block: true}},
		{Name: "api", Paths: []string{"api/**"}, Require: hubtest.Requirement{Checks: []string{"nightshift-gate"}}},
	}})
	for _, name := range []string{"i7", "i8"} {
		if _, err := c.CreateFork(ctx, "demo", name, ""); err != nil {
			t.Fatalf("CreateFork: %v", err)
		}
	}
	fork := h.Repository("acme", "demo--i7")
	base := fork.BranchHead(t, "main")
	first := fork.AddCommitTo(t, "item-7", map[string]string{"api/greet.go": "package api\n"}, "Greet")
	source := hub.ChangeSource{WorkspaceSlug: "demo--i7", Branch: "item-7"}
	if _, err := c.OpenChange(ctx, "demo", hub.NewChange{Source: source, Title: "Greet", Intent: "Because", Draft: true}); err != nil {
		t.Fatalf("OpenChange: %v", err)
	}
	h.Repository("acme", "demo--i8").AddCommitTo(t, "item-8", map[string]string{"api/greet.go": "package api // other\n"}, "Greet too")
	if _, err := c.OpenChange(ctx, "demo", hub.NewChange{Source: hub.ChangeSource{WorkspaceSlug: "demo--i8", Branch: "item-8"}, Draft: true}); err != nil {
		t.Fatalf("OpenChange: %v", err)
	}

	got, err := c.Change(ctx, "demo", 1)
	want := hub.Change{WorkspaceSlug: "demo", Number: 1, Ref: "demo#1", State: "draft", Title: "Greet", Intent: "Because", Source: source,
		Version: 1, HeadSHA: first, BaseSHA: base, Paths: []string{"api/greet.go"},
		Landing: hub.Landing{Status: "pending", Requirements: []hub.Requirement{{Rule: "api", Paths: []string{"api/greet.go"},
			Approvals: hub.Approvals{Approvers: []string{}}, Checks: []hub.RequiredCheck{{Name: "nightshift-gate", Status: "pending"}}}}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Change = %+v, %v; want\n%+v", got, err, want)
	}

	// Every head the source branch has while the change is open is a
	// version, and the hub evaluates the newest.
	opened, err := c.SetChangeState(ctx, "demo", 1, hub.ChangeOpen)
	if err != nil || opened.State != "open" || opened.Version != 1 {
		t.Errorf("SetChangeState = %+v, %v; want the change open at version 1", opened, err)
	}
	second := fork.AddCommitTo(t, "item-7", map[string]string{"secrets/key": "k\n"}, "Add a key")
	h.SetOverlaps("demo", 1, hubtest.Overlap{Change: 2, Paths: []string{"api/greet.go"}})
	got, err = c.Change(ctx, "demo", 1, hub.IncludeVersions, hub.IncludeOverlaps)
	if err != nil {
		t.Fatalf("Change with its versions and overlaps: %v", err)
	}
	if got.State != "open" || got.Version != 2 || got.HeadSHA != second || !reflect.DeepEqual(got.Paths, []string{"api/greet.go", "secrets/key"}) {
		t.Errorf("after a push the change is %+v, want it open at version 2 with both files", got)
	}
	versions := []hub.ChangeVersion{
		{Number: 1, HeadSHA: first, BaseSHA: base, Kind: "push"},
		{Number: 2, HeadSHA: second, BaseSHA: base, Kind: "push"},
	}
	read := slices.Clone(got.Versions)
	for i := range read {
		// When a version was made is the fake hub's own constant.
		read[i].CreatedAt = ""
	}
	if !reflect.DeepEqual(read, versions) {
		t.Errorf("the versions are %+v, want %+v", got.Versions, versions)
	}
	if got.Landing.Status != "blocked" || len(got.Landing.Requirements) != 2 || !got.Landing.Requirements[0].Block ||
		got.Landing.Requirements[0].Rule != "secrets" || !reflect.DeepEqual(got.Landing.Requirements[0].Paths, []string{"secrets/key"}) {
		t.Errorf("the landing is %+v, want it blocked by the rule secrets for secrets/key", got.Landing)
	}
	if len(got.Overlaps) != 1 || got.Overlaps[0].Change.Number != 2 || got.Overlaps[0].Change.Ref != "demo#2" || got.Overlaps[0].Count != 1 ||
		!reflect.DeepEqual(got.Overlaps[0].Paths, []string{"api/greet.go"}) {
		t.Errorf("the overlaps are %+v, want the change demo#2 for api/greet.go", got.Overlaps)
	}
	// A version's head is read in the workspace the change lands in.
	if data, err := c.File(ctx, "demo", second, "secrets/key"); err != nil || string(data) != "k\n" {
		t.Errorf("File of the version's head in the target = %q, %v; want the file", data, err)
	}

	var he *hub.Error
	if _, err := c.Change(ctx, "demo", 9); !errors.As(err, &he) || he.Status != http.StatusNotFound {
		t.Errorf("Change of a number the workspace lacks = %v, want 404", err)
	}
	if _, err := c.AbandonChange(ctx, "demo", 2, ""); err != nil {
		t.Fatalf("AbandonChange: %v", err)
	}
	if _, err := c.SetChangeState(ctx, "demo", 2, hub.ChangeOpen); !errors.As(err, &he) || !he.Named("change_closed") {
		t.Errorf("SetChangeState of an abandoned change = %v, want 409 change_closed", err)
	}
}

func TestClient_LandsAVersionOnceThePolicyIsSatisfiedOnIt(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	c := hub.New(h.URL(), worker, approver)
	ctx := context.Background()
	h.SetPolicy("demo", hubtest.Policy{Default: hubtest.Requirement{Checks: []string{"nightshift-gate"}, FreshChecks: true}})
	if _, err := c.CreateFork(ctx, "demo", "i7", ""); err != nil {
		t.Fatalf("CreateFork: %v", err)
	}
	fork := h.Repository("acme", "demo--i7")
	fork.AddCommitTo(t, "item-7", map[string]string{"greet.go": "package main // hello\n"}, "Greet")
	source := hub.ChangeSource{WorkspaceSlug: "demo--i7", Branch: "item-7"}
	if _, err := c.OpenChange(ctx, "demo", hub.NewChange{Source: source, Title: "Greet", Intent: "Because", Draft: true}); err != nil {
		t.Fatalf("OpenChange: %v", err)
	}
	land := func(version int) hub.LandAnswer {
		t.Helper()
		answer, err := c.Land(ctx, "demo", 1, hub.LandBody{ExpectedVersion: version}, 0)
		if err != nil {
			t.Fatalf("Land of version %d: %v", version, err)
		}
		return answer
	}

	if got := land(1); got.Status != http.StatusConflict || got.ErrorType != "change_not_open" {
		t.Errorf("the land of a draft = %+v, want 409 change_not_open", got)
	}
	if _, err := c.SetChangeState(ctx, "demo", 1, hub.ChangeOpen); err != nil {
		t.Fatalf("SetChangeState: %v", err)
	}
	if got := land(2); got.Status != http.StatusConflict || got.ErrorType != "version_mismatch" {
		t.Errorf("the land of a version the change does not have = %+v, want 409 version_mismatch", got)
	}
	got := land(1)
	if got.Status != http.StatusConflict || got.ErrorType != "policy_blocked" || got.Attempt.Status != hub.AttemptBlocked ||
		got.Attempt.Blocked == nil || got.Attempt.Blocked.Status != "pending" || len(got.Attempt.Blocked.Requirements) != 1 ||
		!reflect.DeepEqual(got.Attempt.Blocked.Requirements[0].Checks, []hub.RequiredCheck{{Name: "nightshift-gate", Status: "pending"}}) {
		t.Errorf("the land of a version with no check = %+v, want 409 policy_blocked pending on nightshift-gate", got)
	}

	// A check passed on an earlier version applies to the current one, but
	// does not count for a requirement of fresh checks.
	if err := c.ReportCheck(ctx, "demo", 1, "nightshift-gate", hub.CheckPassed, 1, "gated"); err != nil {
		t.Fatalf("ReportCheck: %v", err)
	}
	head := fork.AddCommitTo(t, "item-7", map[string]string{"greet.go": "package main // hello, world\n"}, "Greet the world")
	ch, err := c.Change(ctx, "demo", 1, hub.IncludeChecks)
	if err != nil || ch.Version != 2 || !reflect.DeepEqual(ch.Checks, []hub.ChangeCheck{{Name: "nightshift-gate", Version: 1, Status: "passed", Summary: "gated"}}) {
		t.Errorf("Change with its checks = %+v, %v; want version 2 with the check passed on version 1", ch, err)
	}
	if got := land(2); got.ErrorType != "policy_blocked" || got.Attempt.Blocked == nil || got.Attempt.Blocked.Requirements[0].Satisfied {
		t.Errorf("the land of a version whose check was passed on an earlier one = %+v, want policy_blocked", got)
	}

	if err := c.ReportCheck(ctx, "demo", 1, "nightshift-gate", hub.CheckPassed, 2, "gated again"); err != nil {
		t.Fatalf("ReportCheck: %v", err)
	}
	got = land(2)
	if got.Status != http.StatusOK || got.Attempt.Status != hub.AttemptLanded || got.Attempt.LandedSHA != head || got.Attempt.ID == "" {
		t.Fatalf("the land of a version that satisfies the policy = %+v, want 200 landed as %s", got, head)
	}
	ch, err = c.Change(ctx, "demo", 1)
	if err != nil || ch.State != "landed" || ch.Landed == nil || ch.Landed.SHA != head || ch.Landed.LandID != got.Attempt.ID {
		t.Errorf("the change after its land = %+v, %v; want it landed as %s by %s", ch, err, head, got.Attempt.ID)
	}
	attempt, err := c.LandAttempt(ctx, "demo", got.Attempt.ID)
	if err != nil || attempt.Status != hub.AttemptLanded || attempt.LandedSHA != head {
		t.Errorf("LandAttempt = %+v, %v; want the attempt landed as %s", attempt, err, head)
	}
	if got := land(2); got.ErrorType != "change_not_open" {
		t.Errorf("the land of a landed change = %+v, want change_not_open", got)
	}
	var he *hub.Error
	if _, err := c.LandAttempt(ctx, "demo", "nosuch"); !errors.As(err, &he) || !he.Named("land_not_found") {
		t.Errorf("LandAttempt of an attempt the hub lacks = %v, want 404 land_not_found", err)
	}
}

func TestClient_RevertsALandedChange(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	repo := h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	c := hub.New(h.URL(), worker, approver)
	ctx := context.Background()
	before := repo.Head(t)
	repo.AddCommitTo(t, "greet", map[string]string{"greet.go": "package main\n", "README.md": "changed\n"}, "Greet")
	if _, err := c.OpenChange(ctx, "demo", hub.NewChange{Source: hub.ChangeSource{Branch: "greet"}, Title: "Greet", Intent: "Because"}); err != nil {
		t.Fatalf("OpenChange: %v", err)
	}
	repo.AddCommitTo(t, "other", map[string]string{"other.go": "package main\n"}, "Other")
	if _, err := c.OpenChange(ctx, "demo", hub.NewChange{Source: hub.ChangeSource{Branch: "other"}, Title: "Other", Intent: "Because"}); err != nil {
		t.Fatalf("OpenChange: %v", err)
	}
	named := func(err error, status int, name string) bool {
		var he *hub.Error
		return errors.As(err, &he) && he.Status == status && he.Named(name)
	}
	if _, err := c.Revert(ctx, "demo", 2); !named(err, http.StatusConflict, "change_not_landed") {
		t.Errorf("Revert of an open change = %v, want 409 change_not_landed", err)
	}
	if _, err := c.Revert(ctx, "demo", 9); !named(err, http.StatusNotFound, "change_not_found") {
		t.Errorf("Revert of a change the hub lacks = %v, want 404 change_not_found", err)
	}
	landed := h.LandOnDefault(t, "demo", 1)

	got, err := c.Revert(ctx, "demo", 1)

	if err != nil || got.Number != 3 || got.Reverts != 1 || got.Version != 1 || got.State != "open" ||
		got.Source != (hub.ChangeSource{WorkspaceSlug: "demo", Branch: "revert/1"}) {
		t.Fatalf("Revert = %+v, %v; want the open change 3 from revert/1 at version 1 that reverts change 1", got, err)
	}
	if r := h.LastSent(t, http.MethodPost, "/changes/1/revert"); r.Body != "" || r.Bearer != worker {
		t.Errorf("the revert was sent with the body %q and the bearer %q, want no body and the worker token", r.Body, r.Bearer)
	}
	if ch, err := c.Change(ctx, "demo", 1); err != nil || ch.RevertedBy == nil || *ch.RevertedBy != 3 {
		t.Errorf("the reverted change = %+v, %v; want it reverted by change 3", ch, err)
	}
	_, err = c.Revert(ctx, "demo", 1)
	var he *hub.Error
	var details struct {
		RevertedBy int64 `json:"reverted_by"`
	}
	if !named(err, http.StatusConflict, "already_reverted") || !errors.As(err, &he) || json.Unmarshal(he.Details, &details) != nil ||
		details.RevertedBy != 3 {
		t.Errorf("a second Revert = %v, want 409 already_reverted naming change 3 in reverted_by", err)
	}

	answer, err := c.Land(ctx, "demo", 3, hub.LandBody{ExpectedVersion: 1}, 0)
	if err != nil || answer.Attempt.Status != hub.AttemptLanded {
		t.Fatalf("Land of the reverting change = %+v, %v; want it landed", answer, err)
	}
	if head := h.Ref("demo", "main"); head != answer.Attempt.LandedSHA || head == landed {
		t.Errorf("main is at %s, want the reverting change's landed commit %s", head, answer.Attempt.LandedSHA)
	}
	if _, err := c.File(ctx, "demo", "main", "greet.go"); err == nil {
		t.Error("main holds greet.go after the revert, want it gone")
	}
	for path, want := range map[string]string{"README.md": "README.md", "main.go": "main.go"} {
		at, err := c.File(ctx, "demo", "main", path)
		was, werr := c.File(ctx, "demo", before, want)
		if err != nil || werr != nil || string(at) != string(was) {
			t.Errorf("main holds %s as %q (%v), want it as before the reverted change: %q (%v)", path, at, err, was, werr)
		}
	}

	h.SetError(hubtest.RouteRevert, &hubtest.ErrorAnswer{Status: http.StatusConflict, Name: "revert_conflict", Message: "the revert does not apply"})
	if _, err := c.Revert(ctx, "demo", 2); !named(err, http.StatusConflict, "revert_conflict") {
		t.Errorf("a scripted Revert = %v, want 409 revert_conflict", err)
	}
}

func TestClient_PushesTheDefaultBranchToOrigin(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	repo := h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	c := hub.New(h.URL(), worker, approver)
	ctx := context.Background()
	before := repo.Head(t)
	if got := h.OriginHead("demo"); got != before {
		t.Fatalf("origin holds %q, want the repository's head %s at the start", got, before)
	}

	got, err := c.Push(ctx, "demo", "main")
	if err != nil || got.Result != "up_to_date" || got.SHA != before || got.Branch != "main" {
		t.Errorf("Push with origin at the head = %+v, %v; want main up_to_date at %s", got, err, before)
	}
	head := repo.AddCommit(t, map[string]string{"greet.go": "package main\n"}, "Greet")
	got, err = c.Push(ctx, "demo", "main")
	if err != nil || got.Result != "pushed" || got.SHA != head || h.OriginHead("demo") != head {
		t.Errorf("Push of a branch ahead of origin = %+v, %v, origin at %s; want main pushed at %s", got, err, h.OriginHead("demo"), head)
	}
	if r := h.LastSent(t, http.MethodPost, "/api/v1/workspaces/demo/branches/main/push"); r.Body != "" || r.Bearer != worker {
		t.Errorf("the push was sent with the body %q and the bearer %q, want no body and the worker token", r.Body, r.Bearer)
	}

	named := func(err error, status int, name, message string) bool {
		var he *hub.Error
		return errors.As(err, &he) && he.Status == status && he.Named(name) && (message == "" || he.Message == message)
	}
	h.ScriptPush("demo", hubtest.PushAnswer{Error: &hubtest.ErrorAnswer{Status: http.StatusUnprocessableEntity, Name: "origin_rejected", Message: "protected branch hook declined"}})
	repo.AddCommit(t, map[string]string{"bye.go": "package main\n"}, "Bye")
	if _, err := c.Push(ctx, "demo", "main"); !named(err, http.StatusUnprocessableEntity, "origin_rejected", "protected branch hook declined") {
		t.Errorf("a scripted Push = %v, want 422 origin_rejected with origin's reason", err)
	}
	if h.OriginHead("demo") != head {
		t.Errorf("origin is at %s after a refused push, want it at %s", h.OriginHead("demo"), head)
	}
	h.SetOriginHead("demo", repo.AddCommitTo(t, "elsewhere", map[string]string{"other.go": "package main\n"}, "Other"))
	if _, err := c.Push(ctx, "demo", "main"); !named(err, http.StatusConflict, "non_fast_forward", "") {
		t.Errorf("Push of a branch origin has moved away from = %v, want 409 non_fast_forward", err)
	}
	if _, err := c.Push(ctx, "demo", "nope"); !named(err, http.StatusNotFound, "branch_not_found", "") {
		t.Errorf("Push of a branch the workspace lacks = %v, want 404 branch_not_found", err)
	}
}

func TestClient_RecordsAVerdictWithTheApproverToken(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	c := hub.New(h.URL(), worker, approver)
	ctx := context.Background()
	if _, err := c.CreateFork(ctx, "demo", "i7", ""); err != nil {
		t.Fatalf("CreateFork: %v", err)
	}
	h.Repository("acme", "demo--i7").AddCommitTo(t, "item-7", map[string]string{"greet.go": "package main\n"}, "Greet")
	source := hub.ChangeSource{WorkspaceSlug: "demo--i7", Branch: "item-7"}
	if _, err := c.OpenChange(ctx, "demo", hub.NewChange{Source: source, Title: "Greet", Intent: "Because"}); err != nil {
		t.Fatalf("OpenChange: %v", err)
	}

	if err := c.Verdict(ctx, "demo", 1, hub.VerdictReject, 1, "Not yet"); err != nil {
		t.Fatalf("Verdict reject: %v", err)
	}
	if err := c.Verdict(ctx, "demo", 1, hub.VerdictApprove, 1, ""); err != nil {
		t.Fatalf("Verdict approve: %v", err)
	}
	sent := h.Sent(http.MethodPost, "/changes/1/approvals")
	if len(sent) != 2 || sent[0].Status != http.StatusCreated || sent[1].Status != http.StatusOK {
		t.Fatalf("the verdicts were answered %+v, want 201 for the first and 200 for its replacement", sent)
	}
	for _, r := range sent {
		if r.Bearer != approver {
			t.Errorf("a verdict was sent with %q, want the approver token", r.Bearer)
		}
	}
	if got := sent[1].JSON(t); !reflect.DeepEqual(got, map[string]any{"verdict": "approve", "version": float64(1)}) {
		t.Errorf("the body of a verdict without a comment is %v, want verdict and version alone", got)
	}
	want := []hubtest.Approval{{Credential: approver, Verdict: "approve", Version: 1}}
	if got := h.Approvals("demo", 1); !reflect.DeepEqual(got, want) {
		t.Errorf("the hub holds %+v, want %+v", got, want)
	}

	var he *hub.Error
	if err := c.WithTokens(worker, worker).Verdict(ctx, "demo", 1, hub.VerdictApprove, 1, ""); !errors.As(err, &he) || he.Status != http.StatusForbidden {
		t.Errorf("a verdict with a token without changes:approve = %v, want 403", err)
	}
	if err := c.Verdict(ctx, "demo", 1, hub.VerdictApprove, 2, ""); !errors.As(err, &he) || !he.Named("not_found") {
		t.Errorf("a verdict on a version the change does not have = %v, want 404 not_found", err)
	}
}

func TestClient_ReadsFilesAndDirectoriesAtARevision(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	repo := h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	c := hub.New(h.URL(), worker, approver)
	ctx := context.Background()
	before := repo.Head(t)
	// More entries than one page of the hub's list holds.
	files := map[string]string{"docs/guide/intro.md": "# Intro\n\n"}
	for i := range 150 {
		files[fmt.Sprintf("docs/page-%03d.md", i)] = fmt.Sprintf("page %d\n", i)
	}
	head := repo.AddCommit(t, files, "Add the docs")

	entries, err := c.Tree(ctx, "demo", head, "docs")
	if err != nil || len(entries) != 151 {
		t.Fatalf("Tree = %d entries, %v; want the 151 of docs over two pages", len(entries), err)
	}
	if dir := entries[0]; dir.Name != "guide" || dir.Path != "docs/guide" || dir.Type != "tree" {
		t.Errorf("the first entry is %+v, want the directory docs/guide", dir)
	}
	if file := entries[150]; file.Name != "page-149.md" || file.Path != "docs/page-149.md" || file.Type != "blob" || file.Size != 9 {
		t.Errorf("the last entry is %+v, want the file docs/page-149.md of 9 bytes", file)
	}
	if n := len(h.Sent(http.MethodGet, "/scm/tree")); n != 2 {
		t.Errorf("the hub saw %d requests for the directory, want one for each page", n)
	}
	if data, err := c.File(ctx, "demo", head, "docs/guide/intro.md"); err != nil || string(data) != "# Intro\n\n" {
		t.Errorf("File = %q, %v; want the file's bytes as they are", data, err)
	}
	if data, err := c.File(ctx, "demo", "main", "README.md"); err != nil || !strings.HasPrefix(string(data), "# demo") {
		t.Errorf("File of a branch = %q, %v; want the README", data, err)
	}

	for name, read := range map[string]func() error{
		"a file the revision lacks":      func() error { _, err := c.File(ctx, "demo", before, "docs/page-001.md"); return err },
		"a directory the revision lacks": func() error { _, err := c.Tree(ctx, "demo", before, "docs"); return err },
	} {
		var he *hub.Error
		if err := read(); !errors.As(err, &he) || he.Status != http.StatusNotFound || !he.Named("path_not_found") {
			t.Errorf("%s: %v, want 404 path_not_found", name, err)
		}
	}
	var he *hub.Error
	if _, err := c.File(ctx, "demo", "nosuch", "README.md"); !errors.As(err, &he) || !he.Named("ref_not_found") {
		t.Errorf("File at a revision the repository lacks = %v, want 404 ref_not_found", err)
	}

	// A file of 16 MiB is read whole, and one byte more is refused.
	const most = 16 << 20
	large := repo.AddCommit(t, map[string]string{"data/most.bin": strings.Repeat("a", most), "data/more.bin": strings.Repeat("a", most+1)}, "Add large files")
	if data, err := c.File(ctx, "demo", large, "data/most.bin"); err != nil || len(data) != most {
		t.Errorf("File of 16 MiB = %d bytes, %v; want the file whole", len(data), err)
	}
	if data, err := c.File(ctx, "demo", large, "data/more.bin"); err == nil || !strings.Contains(err.Error(), "data/more.bin") || errors.As(err, &he) {
		t.Errorf("File of more than 16 MiB = %d bytes, %v; want an error of the client that names the path", len(data), err)
	}
}

func TestClient_ReadsTheDiffOfAVersionOfAChange(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	repo := h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	c := hub.New(h.URL(), worker, approver)
	ctx := context.Background()
	repo.AddCommitTo(t, "feature", map[string]string{"greet.go": "package greet\n"}, "Greet")
	ch, err := c.OpenChange(ctx, "demo", hub.NewChange{Source: hub.ChangeSource{WorkspaceSlug: "demo", Branch: "feature"},
		Title: "Greet", Intent: "Greet the person."})
	if err != nil {
		t.Fatalf("OpenChange: %v", err)
	}
	repo.AddCommitTo(t, "feature", map[string]string{"greet.go": "package greet\n\nconst hello = \"hello\"\n"}, "Say hello")

	// Each version's diff is the one against its own base, whole.
	for version, line := range map[int]string{1: "+package greet", 2: "+const hello = \"hello\""} {
		text, truncated, err := c.ChangeDiff(ctx, "demo", ch.Number, version)
		if err != nil || truncated || !strings.Contains(text, "+++ b/greet.go") || !strings.Contains(text, line) {
			t.Errorf("ChangeDiff of version %d = %q, %v, %v; want the patch of greet.go with the line %q, not cut", version, text, truncated, err, line)
		}
	}

	h.SetDiff("demo", ch.Number, 2, "+cut here", true)
	if text, truncated, err := c.ChangeDiff(ctx, "demo", ch.Number, 2); err != nil || !truncated || text != "+cut here" {
		t.Errorf("ChangeDiff of a diff the hub cut = %q, %v, %v; want its text and that it was cut", text, truncated, err)
	}
	// A diff longer than the hub's own limit allows for is cut at 9 MiB.
	const most = 9 << 20
	h.SetDiff("demo", ch.Number, 2, strings.Repeat("+", most+1), false)
	if text, truncated, err := c.ChangeDiff(ctx, "demo", ch.Number, 2); err != nil || !truncated || len(text) != most {
		t.Errorf("ChangeDiff of a diff of more than 9 MiB = %d bytes, %v, %v; want its first 9 MiB and that it was cut", len(text), truncated, err)
	}
	h.SetDiff("demo", ch.Number, 2, strings.Repeat("+", most), false)
	if text, truncated, err := c.ChangeDiff(ctx, "demo", ch.Number, 2); err != nil || truncated || len(text) != most {
		t.Errorf("ChangeDiff of a diff of 9 MiB = %d bytes, %v, %v; want it whole and not cut", len(text), truncated, err)
	}
	var he *hub.Error
	if _, _, err := c.ChangeDiff(ctx, "demo", ch.Number, 9); !errors.As(err, &he) || he.Status != http.StatusNotFound {
		t.Errorf("ChangeDiff of a version the change does not have = %v, want 404", err)
	}
}

func TestClient_ReadsTheFilesABranchChangesAgainstItsMergeBase(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	repo := h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	c := hub.New(h.URL(), worker, approver)
	ctx := context.Background()
	repo.AddCommitTo(t, "rule", map[string]string{
		"docs/adr/01-x.md": "# x\n",
		"README.md":        "# demo\n\nThe fake hub's repository.\nOne line more.\n",
	}, "Write the rule")
	// What main gained since the branch left it is not the branch's.
	repo.AddCommit(t, map[string]string{"later.go": "package main\n"}, "Later")

	diff, err := c.Diff(ctx, "demo", "main", "rule")
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	var got []string
	for _, f := range diff.Files {
		got = append(got, fmt.Sprintf("%s %s +%d -%d", f.Path, f.Status, f.Insertions, f.Deletions))
	}
	want := []string{"README.md modified +1 -0", "docs/adr/01-x.md added +1 -0"}
	if !slices.Equal(got, want) {
		t.Errorf("Diff files = %q, want %q", got, want)
	}
	if len(diff.Files) == 2 && (!strings.HasPrefix(diff.Files[1].Patch, "@@") || !strings.Contains(diff.Files[1].Patch, "\n+# x")) {
		t.Errorf("the patch of the added file = %q, want its hunk adding # x", diff.Files[1].Patch)
	}
	if diff.HeadSHA != repo.BranchHead(t, "rule") || diff.MergeBaseSHA == "" || diff.MergeBaseSHA == diff.BaseSHA {
		t.Errorf("Diff heads = base %s, head %s, merge base %s; want the branch's head and the commit it left main at",
			diff.BaseSHA, diff.HeadSHA, diff.MergeBaseSHA)
	}
	if q, _ := url.ParseQuery(h.LastSent(t, http.MethodGet, "/scm/diff").Query); q.Get("mode") != "merge_base" ||
		q.Get("base") != "main" || q.Get("head") != "rule" {
		t.Errorf("the diff was asked with %q, want base main, head rule and the mode merge_base", q.Encode())
	}

	var he *hub.Error
	if _, err := c.Diff(ctx, "demo", "main", "nosuch"); !errors.As(err, &he) || he.Status != http.StatusNotFound || !he.Named("ref_not_found") {
		t.Errorf("Diff of a branch the workspace lacks = %v, want 404 ref_not_found", err)
	}
}

func TestClient_CommentsOnAnIssueOnceForAKeyAndClosesIt(t *testing.T) {
	t.Parallel()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	h.AddIssue("demo", hubtest.Issue{Number: 7, Title: "Crash on start"})
	c := hub.New(h.URL(), worker, approver)
	ctx := context.Background()

	url, err := c.CommentIssue(ctx, "demo", 7, "the plan is approved", "key-1")
	if err != nil || url == "" {
		t.Fatalf("CommentIssue = %q, %v; want the comment's URL", url, err)
	}
	again, err := c.CommentIssue(ctx, "demo", 7, "the plan is approved", "key-1")
	if err != nil || again != url {
		t.Errorf("CommentIssue again with the key = %q, %v; want the first answer %q", again, err, url)
	}
	if _, err := c.CommentIssue(ctx, "demo", 7, "done", "key-2"); err != nil {
		t.Fatalf("CommentIssue with another key: %v", err)
	}
	if got, want := h.PostedComments("demo", 7), []string{"the plan is approved", "done"}; !slices.Equal(got, want) {
		t.Errorf("the issue's posted comments = %q, want %q", got, want)
	}
	sent := h.Sent(http.MethodPost, "/api/v1/workspaces/demo/issues/7/comments")
	if len(sent) != 3 || sent[0].IdempotencyKey != "key-1" || sent[2].IdempotencyKey != "key-2" || sent[0].Bearer != worker {
		t.Fatalf("the comment requests are %+v, want three with the worker token and the keys key-1, key-1, key-2", sent)
	}
	if got := sent[0].JSON(t); !reflect.DeepEqual(got, map[string]any{"body": "the plan is approved"}) {
		t.Errorf("the comment's body = %v, want only the body", got)
	}

	for range 2 {
		if err := c.CloseIssue(ctx, "demo", 7); err != nil {
			t.Fatalf("CloseIssue: %v", err)
		}
	}
	if is, _ := h.Issue("demo", 7); is.State != "closed" {
		t.Errorf("the issue is %q after the close, want closed", is.State)
	}
	if r := h.LastSent(t, http.MethodPost, "/api/v1/workspaces/demo/issues/7/close"); r.Body != "" || r.Bearer != worker {
		t.Errorf("the close was sent with the body %q and the bearer %q, want no body and the worker token", r.Body, r.Bearer)
	}
	if got := h.PostedComments("demo", 7); len(got) != 2 {
		t.Errorf("the closes posted comments: %q", got)
	}

	named := func(err error, status int, name, message string) bool {
		var he *hub.Error
		return errors.As(err, &he) && he.Status == status && he.Named(name) && he.Message == message
	}
	h.FailNext(hubtest.RouteIssueComment, hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "forge_unreachable", Message: "the forge did not answer"})
	if _, err := c.CommentIssue(ctx, "demo", 7, "retried", "key-3"); !named(err, http.StatusBadGateway, "forge_unreachable", "the forge did not answer") {
		t.Errorf("a scripted CommentIssue = %v, want 502 forge_unreachable with its message", err)
	}
	if _, err := c.CommentIssue(ctx, "demo", 7, "retried", "key-3"); err != nil {
		t.Errorf("CommentIssue after the scripted error: %v", err)
	}
	h.FailNext(hubtest.RouteIssueClose, hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "forge_error", Message: "the forge failed"})
	if err := c.CloseIssue(ctx, "demo", 7); !named(err, http.StatusBadGateway, "forge_error", "the forge failed") {
		t.Errorf("a scripted CloseIssue = %v, want 502 forge_error with its message", err)
	}
	if _, err := c.CommentIssue(ctx, "demo", 8, "lost", "key-4"); !named(err, http.StatusNotFound, "forge_not_found", "the forge answered 404: 404 Not Found") {
		t.Errorf("CommentIssue on an issue the forge lacks = %v, want 404 forge_not_found", err)
	}
	if err := c.CloseIssue(ctx, "demo", 8); !named(err, http.StatusNotFound, "forge_not_found", "the forge answered 404: 404 Not Found") {
		t.Errorf("CloseIssue of an issue the forge lacks = %v, want 404 forge_not_found", err)
	}
}
