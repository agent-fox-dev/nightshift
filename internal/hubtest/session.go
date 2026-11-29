package hubtest

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
)

// Session is an agent session the hub holds, as POST /api/v1/sessions
// created it and its usage and complete changed it.
type Session struct {
	ID            string          `json:"id"`
	WorkspaceSlug string          `json:"workspace_slug"`
	Archetype     string          `json:"archetype"`
	Model         string          `json:"model"`
	Metadata      json.RawMessage `json:"metadata"`
	// Status is active until the complete, then completed, failed or
	// timeout.
	Status                   string `json:"status"`
	ErrorMessage             string `json:"error_message"`
	DurationMS               int64  `json:"duration_ms"`
	CacheCreationInputTokens int64  `json:"cache_creation_input_tokens"`
}

// Usage is one usage record of a session.
type Usage struct {
	ID              string `json:"id"`
	Model           string `json:"model"`
	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	CacheReadTokens int64  `json:"cache_read_tokens"`
}

// The routes SetError scripts.
const (
	RouteCreateSession = "POST /api/v1/sessions"
	RouteUsage         = "POST /api/v1/sessions/{id}/usage"
	RouteComplete      = "POST /api/v1/sessions/{id}/complete"
	RouteMintToken     = "POST /api/v1/workspaces/{slug}/tokens"
	RouteRevokeToken   = "DELETE /api/v1/user/tokens/{token_id}"
)

// sessionState is the hub's sessions, their usage records, the tokens
// minted through the workspace token route and the scripted errors. It is
// guarded by Hub.mu.
type sessionState struct {
	sessions []*Session
	usage    map[string][]Usage
	minted   []string // PATs, in the order minted
	errors   map[string]ErrorAnswer
	// failNext are the answers FailNext queued, by route.
	failNext map[string][]ErrorAnswer
}

// SetError makes the route, one of the Route constants, answer a with every
// request once the caller is authenticated; nil answers as the hub does. A
// status of Hang never answers: the request is held until the client gives
// up or the hub stops.
func (h *Hub) SetError(route string, a *ErrorAnswer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sess.errors == nil {
		h.sess.errors = map[string]ErrorAnswer{}
	}
	if a == nil {
		delete(h.sess.errors, route)
		return
	}
	h.sess.errors[route] = *a
}

// FailNext makes the next request of the route, one of the Route
// constants, answer a once the caller is authenticated, before any error
// SetError gave the route; each call queues one more answer, and the
// requests after them are answered as before. A status of Hang never
// answers.
func (h *Hub) FailNext(route string, a ErrorAnswer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sess.failNext == nil {
		h.sess.failNext = map[string][]ErrorAnswer{}
	}
	h.sess.failNext[route] = append(h.sess.failNext[route], a)
}

// Session is the session id the hub holds, and whether it holds it.
func (h *Hub) Session(id string) (Session, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.sess.sessions {
		if s.ID == id {
			return *s, true
		}
	}
	return Session{}, false
}

// Sessions is every session the hub holds, in the order created.
func (h *Hub) Sessions() []Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Session, len(h.sess.sessions))
	for i, s := range h.sess.sessions {
		out[i] = *s
	}
	return out
}

// Usage is the usage records of the session id, in the order reported.
func (h *Hub) Usage(id string) []Usage {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.sess.usage[id])
}

// MintedTokens is every token minted through POST
// /api/v1/workspaces/{slug}/tokens, in the order minted, as they are now.
func (h *Hub) MintedTokens() []Token {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Token, 0, len(h.sess.minted))
	for _, pat := range h.sess.minted {
		tok := *h.tokens[pat]
		tok.Permissions = slices.Clone(tok.Permissions)
		out = append(out, tok)
	}
	return out
}

// scripted answers the next error FailNext queued for the route, else the
// error SetError gave it, and reports whether it did.
func (h *Hub) scripted(w http.ResponseWriter, r *http.Request, route string) bool {
	h.mu.Lock()
	a, ok := h.sess.errors[route]
	if q := h.sess.failNext[route]; len(q) > 0 {
		a, ok, h.sess.failNext[route] = q[0], true, q[1:]
	}
	quit := h.quit
	h.mu.Unlock()
	switch {
	case ok && a.Status == Hang:
		select {
		case <-r.Context().Done():
		case <-quit:
		}
		// The connection ends without an answer; returning would answer
		// 200.
		panic(http.ErrAbortHandler)
	case ok:
		h.fail(w, r, a.Status, a.Name, a.Message)
	}
	return ok
}

// callerWith authenticates the request and checks that the caller holds
// scope and, for an unbound route, is not bound to a workspace.
func (h *Hub) callerWith(w http.ResponseWriter, r *http.Request, scope string, unbound bool) (Token, bool) {
	caller, ok := h.authenticate(w, r)
	if !ok {
		return Token{}, false
	}
	if unbound && caller.Workspace != "" {
		h.fail(w, r, http.StatusForbidden, "token_bound", "a workspace-bound token cannot use this route")
		return Token{}, false
	}
	if !slices.Contains(caller.Permissions, scope) {
		h.fail(w, r, http.StatusForbidden, "insufficient_scope", "the token lacks "+scope)
		return Token{}, false
	}
	return caller, true
}

// decode reads the request's JSON body into v, or answers 400.
func (h *Hub) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "the body is not JSON: "+err.Error())
		return false
	}
	return true
}

// sessionOf is the session id, or nil. The caller holds h.mu.
func (h *Hub) sessionOf(id string) *Session {
	for _, s := range h.sess.sessions {
		if s.ID == id {
			return s
		}
	}
	return nil
}

func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (h *Hub) createSession(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.callerWith(w, r, "sessions:write", false); !ok || h.scripted(w, r, RouteCreateSession) {
		return
	}
	var body Session
	if !h.decode(w, r, &body) {
		return
	}
	if body.WorkspaceSlug == "" {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "workspace_slug is required")
		return
	}
	h.mu.Lock()
	_, known := h.workspaces[body.WorkspaceSlug]
	if !known {
		h.mu.Unlock()
		h.fail(w, r, http.StatusNotFound, "not_found", "no such workspace")
		return
	}
	if body.ID == "" {
		body.ID = newUUID()
	}
	if s := h.sessionOf(body.ID); s != nil {
		stored := *s
		h.mu.Unlock()
		if stored.WorkspaceSlug != body.WorkspaceSlug {
			h.fail(w, r, http.StatusConflict, "conflict", "the id names a session of another workspace")
			return
		}
		h.answer(w, r, http.StatusOK, "", stored)
		return
	}
	if len(body.Metadata) == 0 {
		body.Metadata = json.RawMessage("null")
	}
	s := &Session{ID: body.ID, WorkspaceSlug: body.WorkspaceSlug, Archetype: body.Archetype, Model: body.Model,
		Metadata: body.Metadata, Status: "active"}
	h.sess.sessions = append(h.sess.sessions, s)
	stored := *s
	h.mu.Unlock()
	h.answer(w, r, http.StatusCreated, "", stored)
}

func (h *Hub) reportUsage(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.callerWith(w, r, "sessions:write", false); !ok || h.scripted(w, r, RouteUsage) {
		return
	}
	var body Usage
	if !h.decode(w, r, &body) {
		return
	}
	if body.Model == "" {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "model is required")
		return
	}
	id := r.PathValue("id")
	h.mu.Lock()
	s := h.sessionOf(id)
	switch {
	case s == nil:
		h.mu.Unlock()
		h.fail(w, r, http.StatusNotFound, "not_found", "no such session")
		return
	case s.Status != "active":
		h.mu.Unlock()
		h.fail(w, r, http.StatusConflict, "session_not_active", "the session has ended")
		return
	}
	if body.ID == "" {
		body.ID = newUUID()
	}
	if h.sess.usage == nil {
		h.sess.usage = map[string][]Usage{}
	}
	for _, u := range h.sess.usage[id] {
		if u.ID == body.ID {
			h.mu.Unlock()
			h.answer(w, r, http.StatusOK, "", u)
			return
		}
	}
	h.sess.usage[id] = append(h.sess.usage[id], body)
	h.mu.Unlock()
	h.answer(w, r, http.StatusCreated, "", body)
}

func (h *Hub) completeSession(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.callerWith(w, r, "sessions:write", false); !ok || h.scripted(w, r, RouteComplete) {
		return
	}
	var body Session
	if !h.decode(w, r, &body) {
		return
	}
	if !slices.Contains([]string{"completed", "failed", "timeout"}, body.Status) {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "status must be completed, failed or timeout")
		return
	}
	h.mu.Lock()
	s := h.sessionOf(r.PathValue("id"))
	if s == nil {
		h.mu.Unlock()
		h.fail(w, r, http.StatusNotFound, "not_found", "no such session")
		return
	}
	if s.Status == "active" {
		s.Status, s.ErrorMessage, s.DurationMS = body.Status, body.ErrorMessage, body.DurationMS
		s.CacheCreationInputTokens = body.CacheCreationInputTokens
	}
	stored := *s
	h.mu.Unlock()
	h.answer(w, r, http.StatusOK, "", stored)
}

func (h *Hub) mintToken(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.callerWith(w, r, "tokens:manage", true)
	if !ok || h.scripted(w, r, RouteMintToken) {
		return
	}
	var body struct {
		Name        string   `json:"name"`
		Permissions []string `json:"permissions"`
		Expires     *int     `json:"expires"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	expires := 90
	if body.Expires != nil {
		expires = *body.Expires
	}
	switch {
	case body.Name == "" || len(body.Name) > 255:
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "name must hold 1 to 255 characters")
		return
	case len(body.Permissions) == 0:
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "permissions are required")
		return
	case !slices.Contains([]int{0, 30, 60, 90}, expires):
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "expires must be 0, 30, 60 or 90")
		return
	}
	slug := r.PathValue("slug")
	h.mu.Lock()
	ws, known := h.workspaces[slug]
	owner := known && ws.Owner == caller.UserID
	h.mu.Unlock()
	switch {
	case !known:
		h.fail(w, r, http.StatusNotFound, "not_found", "no such workspace")
		return
	case !owner:
		h.fail(w, r, http.StatusForbidden, "forbidden", "only the workspace's owner can mint its tokens")
		return
	}
	// Parley's subset rule counts exact names.
	for _, p := range body.Permissions {
		if !slices.Contains(caller.Permissions, p) {
			h.fail(w, r, http.StatusForbidden, "insufficient_scope", "the calling token does not hold "+p)
			return
		}
	}
	pat := h.AddToken(Token{UserID: caller.UserID, Name: body.Name, Permissions: body.Permissions, Workspace: slug, Expires: expires})
	h.mu.Lock()
	h.sess.minted = append(h.sess.minted, pat)
	tok := *h.tokens[pat]
	h.mu.Unlock()
	obj := tokenObject(tok)
	obj["workspace"] = slug
	obj["token"] = pat
	h.answer(w, r, http.StatusCreated, "", obj)
}

func (h *Hub) revokeToken(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.callerWith(w, r, "tokens:manage", true)
	if !ok || h.scripted(w, r, RouteRevokeToken) {
		return
	}
	id := r.PathValue("token_id")
	h.mu.Lock()
	var found *Token
	for _, tok := range h.tokens {
		if tok.ID == id && tok.UserID == caller.UserID {
			tok.Revoked = true
			copied := *tok
			found = &copied
			break
		}
	}
	h.mu.Unlock()
	if found == nil {
		h.fail(w, r, http.StatusNotFound, "not_found", "no such token")
		return
	}
	h.answer(w, r, http.StatusOK, "", tokenObject(*found))
}
