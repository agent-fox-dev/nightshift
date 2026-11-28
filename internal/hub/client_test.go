package hub_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
