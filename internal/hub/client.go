// Package hub is nightshift's client of a Parley hub.
package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Credential names which of nightshift's two hub tokens a request carries.
type Credential int

const (
	// Worker is the token nightshift acts with.
	Worker Credential = iota
	// Approver is the token that approves changes for the person.
	Approver
)

func (c Credential) String() string {
	switch c {
	case Worker:
		return "worker"
	case Approver:
		return "approver"
	}
	return "credential(" + strconv.Itoa(int(c)) + ")"
}

// Error is a hub's answer with a status of 400 or more, decoded from
// Parley's envelope {"error": {"code", "message", "error_type", "details"}}.
// An answer without the envelope leaves the names empty.
type Error struct {
	Status    int
	Code      string
	ErrorType string
	Message   string
	// Details is the envelope's error.details as the hub sent it, or nil;
	// a refused policy names the rule and the field in it.
	Details json.RawMessage
}

// Error is "<status> <name>", the name being Name.
func (e *Error) Error() string {
	if name := e.Name(); name != "" {
		return strconv.Itoa(e.Status) + " " + name
	}
	return strconv.Itoa(e.Status)
}

// Name is the error's name: its error_type, else its code, else "".
func (e *Error) Name() string {
	if e.ErrorType != "" {
		return e.ErrorType
	}
	return e.Code
}

// Reason is "<name>: <message>", the name being Name, else the status.
func (e *Error) Reason() string {
	name := e.Name()
	if name == "" {
		name = strconv.Itoa(e.Status)
	}
	return name + ": " + e.Message
}

// Named reports whether the hub named the error name. Parley's envelope
// carries a name in code and in error_type, and either may hold it.
func (e *Error) Named(name string) bool {
	return e.Code == name || e.ErrorType == name
}

// Final reports whether err is an answer of the hub that asking again
// does not change: a 4xx other than the ones for a token that is not
// accepted (401, 403), a request that took too long (408) and too many
// requests (429). No answer, and a failure of the hub itself, are not
// final.
func Final(err error) bool {
	var he *Error
	if !errors.As(err, &he) || he.Status < 400 || he.Status >= 500 {
		return false
	}
	switch he.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}
	return true
}

// Answered reports whether err holds the hub's answer of status that
// names name.
func Answered(err error, status int, name string) bool {
	var he *Error
	return errors.As(err, &he) && he.Status == status && he.Named(name)
}

// Token is Parley's Token object.
type Token struct {
	TokenID     string          `json:"token_id"`
	UserID      string          `json:"user_id"`
	Name        string          `json:"name"`
	Permissions []string        `json:"permissions"`
	Paths       json.RawMessage `json:"paths"`
	Workspace   json.RawMessage `json:"workspace"`
	ExpiresAt   *string         `json:"expires_at"`
	RevokedAt   *string         `json:"revoked_at"`
	CreatedAt   string          `json:"created_at"`
}

// Bound reports whether the token is bound to a workspace: its workspace
// member is present and not null.
func (t Token) Bound() bool {
	w := bytes.TrimSpace(t.Workspace)
	return len(w) > 0 && string(w) != "null"
}

// Holds reports whether the token holds scope, by exact name: the hub's own
// rule for minting counts exact names only.
func (t Token) Holds(scope string) bool {
	return slices.Contains(t.Permissions, scope)
}

const patPrefix = "parley_pat_"

// TokenID returns the token id of a personal access token,
// parley_pat_<token_id>_<secret>, and false for any other text. The token id
// runs to the next "_", and the secret, the rest, must not be empty.
func TokenID(pat string) (string, bool) {
	rest, ok := strings.CutPrefix(pat, patPrefix)
	if !ok {
		return "", false
	}
	id, secret, ok := strings.Cut(rest, "_")
	if !ok || id == "" || secret == "" {
		return "", false
	}
	return id, true
}

// Client sends requests to one hub with nightshift's two tokens, and
// reports the outcome of each to its monitor.
type Client struct {
	endpoint string
	http     *http.Client
	// monitor is nil for a client that checks tokens not yet in use, whose
	// outcomes say nothing about the tokens the daemon holds.
	monitor *Monitor

	// mu guards the tokens, which a reload swaps while requests are sent.
	mu       sync.RWMutex
	worker   string
	approver string
}

// Option configures a Client.
type Option func(*Client)

// New returns a client of the hub at endpoint holding the worker and the
// approver token.
func New(endpoint, worker, approver string, opts ...Option) *Client {
	c := &Client{
		endpoint: strings.TrimRight(endpoint, "/"),
		http:     &http.Client{Transport: transport},
		worker:   worker,
		approver: approver,
	}
	c.monitor = &Monitor{
		ready:    c.Ready,
		clock:    time.Now,
		interval: DefaultProbeInterval,
		wake:     make(chan struct{}, 1),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// WithTokens returns a client of the same hub holding other tokens, for
// checking tokens before they are taken into use. It has no monitor: a
// refusal of those tokens is not an error of the ones in use.
func (c *Client) WithTokens(worker, approver string) *Client {
	return &Client{endpoint: c.endpoint, http: c.http, worker: worker, approver: approver}
}

// SetTokens takes worker and approver into use for every later request and
// clears the credential errors, which were the previous tokens'.
func (c *Client) SetTokens(worker, approver string) {
	// Under the lock, so that a 401 to the previous tokens that Do is
	// recording cannot land after the errors are cleared.
	c.mu.Lock()
	defer c.mu.Unlock()
	c.worker, c.approver = worker, approver
	if c.monitor != nil {
		c.monitor.clearCredentials()
	}
}

// Endpoint is the hub's endpoint.
func (c *Client) Endpoint() string { return c.endpoint }

// token is the text of cred's token; every request takes it from here.
func (c *Client) token(cred Credential) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tokenLocked(cred)
}

// tokenLocked is token for a caller that holds c.mu.
func (c *Client) tokenLocked(cred Credential) string {
	if cred == Approver {
		return c.approver
	}
	return c.worker
}

// NewRequest makes a request for path, which starts with "/", under the
// hub's endpoint.
func (c *Client) NewRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	return http.NewRequestWithContext(ctx, method, c.endpoint+path, body)
}

// Do sends req with the token of cred, under ctx. An answer with a status of
// 400 or more is returned as an *Error, its body read and closed. A request
// that gets no answer marks the hub unreachable, and a 401 records cred's
// token as refused.
func (c *Client) Do(ctx context.Context, cred Credential, req *http.Request) (*http.Response, error) {
	token := c.token(cred)
	req = req.Clone(ctx)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.send(req)
	var he *Error
	// A 401 to a token a reload has replaced meanwhile is not the new
	// token's error; the comparison and the record are made under the lock
	// SetTokens takes, so that a reload cannot fall between them.
	if c.monitor != nil && errors.As(err, &he) && he.Status == http.StatusUnauthorized {
		c.mu.RLock()
		if c.tokenLocked(cred) == token {
			c.monitor.refuse(cred)
		}
		c.mu.RUnlock()
	}
	return resp, err
}

// transport is the clients' connection pool. The default keeps two idle
// connections to a host, fewer than the steps, the report flush, the
// sessions and the monitor ask the hub with at once.
var transport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 16
	return t
}()

// drain reads what is left of an answer's body, up to a bound, and closes
// it, so that its connection is kept for the next request.
func drain(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
	body.Close()
}

func (c *Client) send(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		if c.monitor != nil {
			c.monitor.observe(err)
		}
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer drain(resp.Body)
		return nil, decodeError(resp)
	}
	return resp, nil
}

func decodeError(resp *http.Response) *Error {
	var envelope struct {
		Error struct {
			Code      string          `json:"code"`
			Message   string          `json:"message"`
			ErrorType string          `json:"error_type"`
			Details   json.RawMessage `json:"details"`
		} `json:"error"`
	}
	// A body that is not the envelope still makes an error with the status.
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&envelope)
	return &Error{
		Status:    resp.StatusCode,
		Code:      envelope.Error.Code,
		ErrorType: envelope.Error.ErrorType,
		Message:   envelope.Error.Message,
		Details:   envelope.Error.Details,
	}
}

// Ready asks GET /readyz, which takes no credential. Any answer but 200 is
// an *Error.
func (c *Client) Ready(ctx context.Context) error {
	req, err := c.NewRequest(ctx, http.MethodGet, "/readyz", nil)
	if err != nil {
		return err
	}
	resp, err := c.send(req)
	if err != nil {
		return err
	}
	defer drain(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return &Error{Status: resp.StatusCode}
	}
	return nil
}

// Token reads the Token object tokenID with the token of cred.
func (c *Client) Token(ctx context.Context, cred Credential, tokenID string) (Token, error) {
	req, err := c.NewRequest(ctx, http.MethodGet, "/api/v1/user/tokens/"+url.PathEscape(tokenID), nil)
	if err != nil {
		return Token{}, err
	}
	resp, err := c.Do(ctx, cred, req)
	if err != nil {
		return Token{}, err
	}
	defer drain(resp.Body)
	var tok Token
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return Token{}, fmt.Errorf("decoding the Token object: %w", err)
	}
	return tok, nil
}

// Session is the part of Parley's agent session object nightshift reads.
type Session struct {
	ID            string `json:"id"`
	WorkspaceSlug string `json:"workspace_slug"`
	Archetype     string `json:"archetype"`
	Model         string `json:"model"`
	Status        string `json:"status"`
}

// NewSession is the body of POST /api/v1/sessions.
type NewSession struct {
	ID            string `json:"id"`
	WorkspaceSlug string `json:"workspace_slug"`
	Archetype     string `json:"archetype"`
	Model         string `json:"model"`
	Metadata      any    `json:"metadata,omitempty"`
}

// UsageRecord is the body of POST /api/v1/sessions/{id}/usage: an
// increment, not a running total.
type UsageRecord struct {
	// ID makes a report sent again count once.
	ID              string `json:"id"`
	Model           string `json:"model"`
	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	CacheReadTokens int64  `json:"cache_read_tokens"`
}

// Completion is the body of POST /api/v1/sessions/{id}/complete.
type Completion struct {
	// Status is completed, failed or timeout.
	Status                   string `json:"status"`
	ErrorMessage             string `json:"error_message,omitempty"`
	DurationMS               int64  `json:"duration_ms"`
	CacheCreationInputTokens int64  `json:"cache_creation_input_tokens"`
}

// NewToken is the body of POST /api/v1/workspaces/{slug}/tokens.
type NewToken struct {
	Name        string   `json:"name"`
	Permissions []string `json:"permissions"`
	// Expires is the lifetime in days: 0, 30, 60 or 90.
	Expires int `json:"expires"`
}

// MintedToken is a token the hub minted: its Token object and its text.
type MintedToken struct {
	Token
	// Secret is the token's text, parley_pat_<token_id>_<secret>.
	Secret string `json:"token"`
}

// CreateSession creates an agent session with the worker credential. The
// same id again for the same workspace answers the stored session, so the
// call is safe to repeat.
func (c *Client) CreateSession(ctx context.Context, s NewSession) (Session, error) {
	var out Session
	if err := c.sendJSON(ctx, http.MethodPost, "/api/v1/sessions", s, &out); err != nil {
		return Session{}, fmt.Errorf("creating the session %s: %w", s.ID, err)
	}
	return out, nil
}

// ReportUsage reports one usage record of the session id with the worker
// credential. A session that has ended answers 409 session_not_active.
func (c *Client) ReportUsage(ctx context.Context, id string, u UsageRecord) error {
	if err := c.sendJSON(ctx, http.MethodPost, sessionPath(id)+"/usage", u, nil); err != nil {
		return fmt.Errorf("reporting the usage of the session %s: %w", id, err)
	}
	return nil
}

// CompleteSession ends the session id on the hub with the worker
// credential; completing a session that has ended changes nothing.
func (c *Client) CompleteSession(ctx context.Context, id string, done Completion) error {
	if err := c.sendJSON(ctx, http.MethodPost, sessionPath(id)+"/complete", done, nil); err != nil {
		return fmt.Errorf("completing the session %s: %w", id, err)
	}
	return nil
}

// MintWorkspaceToken mints a token bound to the workspace slug with the
// worker credential, which can grant only the scopes it holds itself.
func (c *Client) MintWorkspaceToken(ctx context.Context, slug string, t NewToken) (MintedToken, error) {
	var tok MintedToken
	if err := c.sendJSON(ctx, http.MethodPost, workspacePath(slug)+"/tokens", t, &tok); err != nil {
		return MintedToken{}, fmt.Errorf("minting a token of %s: %w", slug, err)
	}
	return tok, nil
}

// fetchRevokeTimeout bounds each try to revoke the token of a fetch or a
// push, and fetchRevokeTries is how many are made.
const (
	fetchRevokeTimeout = 15 * time.Second
	fetchRevokeTries   = 3
)

// WithFetchToken mints a token for one git fetch of the workspace slug,
// bound to it and holding git:read alone, calls fetch with its text and
// revokes it when fetch returns, also when ctx has ended by then. git may
// run as a user who must not read the worker token, and every process of
// that user can read what git is given (ADR 05); what it is given here
// reads one repository and is dead once the fetch is over.
//
// The error is fetch's, or the mint's, or, when the token could not be
// revoked, one that names the token so that a person can revoke it.
func (c *Client) WithFetchToken(ctx context.Context, slug string, fetch func(token string) error) error {
	return c.withGitToken(ctx, slug, "fetch", "git:read", fetch)
}

// WithPushToken mints a token for one git push to the workspace slug,
// bound to it and holding git:write alone, calls push with its text and
// revokes it when push returns, as WithFetchToken does for a fetch and
// for the same reason (ADR 05): what git is given writes one repository,
// the task fork the push goes to, and is dead once the push is over. Its
// error follows the same rules.
func (c *Client) WithPushToken(ctx context.Context, slug string, push func(token string) error) error {
	return c.withGitToken(ctx, slug, "push", "git:write", push)
}

// withGitToken mints a token bound to the workspace slug that holds scope
// alone, calls use, which is the one fetch or push named by what, with its
// text, and revokes it when use returns, also when ctx has ended by then.
func (c *Client) withGitToken(ctx context.Context, slug, what, scope string, use func(token string) error) error {
	// The hub's shortest lifetime, which bounds a token left unrevoked.
	tok, err := c.MintWorkspaceToken(ctx, slug, NewToken{
		Name: "nightshift " + what + " of " + slug, Permissions: []string{scope}, Expires: 30,
	})
	if err != nil {
		return err
	}
	err = use(tok.Secret)
	revokeErr := c.revokeFetchToken(context.WithoutCancel(ctx), tok.TokenID)
	switch {
	case revokeErr == nil:
		return err
	case err == nil:
		return fmt.Errorf("the %s's token %s is still valid: %w", what, tok.TokenID, revokeErr)
	}
	return fmt.Errorf("%w (and the %s's token %s is still valid: %v)", err, what, tok.TokenID, revokeErr)
}

// revokeFetchToken revokes the token of a fetch or a push, trying again
// while the hub gives no answer.
func (c *Client) revokeFetchToken(ctx context.Context, tokenID string) error {
	var err error
	for try := 0; try < fetchRevokeTries; try++ {
		if try > 0 {
			time.Sleep(time.Second)
		}
		rctx, cancel := context.WithTimeout(ctx, fetchRevokeTimeout)
		err = c.RevokeToken(rctx, tokenID)
		cancel()
		var he *Error
		if err == nil || errors.As(err, &he) {
			return err
		}
	}
	return err
}

// RevokeToken revokes the token tokenID with the worker credential;
// revoking a revoked token changes nothing.
func (c *Client) RevokeToken(ctx context.Context, tokenID string) error {
	req, err := c.NewRequest(ctx, http.MethodDelete, "/api/v1/user/tokens/"+url.PathEscape(tokenID), nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(ctx, Worker, req)
	if err != nil {
		return fmt.Errorf("revoking the token %s: %w", tokenID, err)
	}
	drain(resp.Body)
	return nil
}

// Fork is the hub's answer to a created task fork.
type Fork struct {
	// Workspace is the fork's workspace object; its slug is
	// <parent>--<name>.
	Workspace Workspace `json:"workspace"`
	// Remote is the fork's git URL, nil when the hub has no external URL.
	Remote *string `json:"remote"`
}

// Ref is the part of Parley's ref object nightshift reads.
type Ref struct {
	Name string `json:"name"`
	// Kind is branch, tag or hub.
	Kind string `json:"kind"`
	SHA  string `json:"sha"`
}

// ChangeSource is the branch a change lands: Branch of the task fork
// WorkspaceSlug, or of the change's own workspace when that is empty.
type ChangeSource struct {
	WorkspaceSlug string `json:"workspace_slug,omitempty"`
	Branch        string `json:"branch"`
}

// NewChange is the body of POST /api/v1/workspaces/{slug}/changes.
type NewChange struct {
	Source ChangeSource `json:"source"`
	// Title holds at most 200 characters, Intent at most 16,000.
	Title  string `json:"title"`
	Intent string `json:"intent"`
	// Draft opens the change as a draft, which the hub never lands.
	Draft bool `json:"draft"`
	// SessionID names the agent session the change comes from; it is left
	// out when empty.
	SessionID string `json:"session_id,omitempty"`
}

// Change is the part of Parley's change object nightshift reads.
type Change struct {
	WorkspaceSlug string `json:"workspace_slug"`
	Number        int64  `json:"number"`
	// Ref names the change for a person, such as demo#3.
	Ref string `json:"ref"`
	// State is draft, open, landed or abandoned.
	State     string       `json:"state"`
	Title     string       `json:"title"`
	Intent    string       `json:"intent"`
	Source    ChangeSource `json:"source"`
	SessionID string       `json:"session_id"`
	// Version numbers the heads the source branch has had, from 1, and
	// HeadSHA is the head of the current one; BaseSHA is where it left the
	// target branch.
	Version int    `json:"version"`
	HeadSHA string `json:"head_sha"`
	BaseSHA string `json:"base_sha"`
	// Paths are the files the current version changes, at most 2,000 of
	// them; PathsTruncated says that there are more.
	Paths          []string `json:"paths"`
	PathsTruncated bool     `json:"paths_truncated"`
	// Landing is what the workspace's policy asks of the current version.
	Landing Landing `json:"landing"`
	// Landed is how the change landed, nil while it has not.
	Landed *Landed `json:"landed"`
	// Reverts is the number of the change this one reverts, 0 for none,
	// and RevertedBy the number of the change that reverts it, nil while
	// none does.
	Reverts    int64  `json:"reverts"`
	RevertedBy *int64 `json:"reverted_by"`
	// Versions, Overlaps and Checks are answered only to a read that asks
	// for them.
	Versions []ChangeVersion `json:"versions"`
	Overlaps []Overlap       `json:"overlaps"`
	Checks   []ChangeCheck   `json:"checks"`
}

// CreateFork creates the task fork name of the workspace parent with the
// worker credential, whose user owns it. No push to the fork opens a
// change by itself: nightshift opens an item's change, as a draft with the
// plan's intent. The fork gets the hub's default lifetime. A name the
// parent already has a fork of answers 409 conflict.
func (c *Client) CreateFork(ctx context.Context, parent, name, purpose string) (Fork, error) {
	body := struct {
		Name       string `json:"name"`
		AutoChange bool   `json:"auto_change"`
		Purpose    string `json:"purpose"`
	}{Name: name, Purpose: purpose}
	var f Fork
	if err := c.sendJSON(ctx, http.MethodPost, workspacePath(parent)+"/forks", body, &f); err != nil {
		return Fork{}, fmt.Errorf("creating the fork %s of %s: %w", name, parent, err)
	}
	return f, nil
}

// Ref reads the ref name, a branch name or a full ref name, of the
// workspace slug with the worker credential. A ref the workspace lacks
// answers 404 ref_not_found.
func (c *Client) Ref(ctx context.Context, slug, name string) (Ref, error) {
	// A full ref name keeps its slashes in the path.
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	var ref Ref
	if err := c.sendJSON(ctx, http.MethodGet, workspacePath(slug)+"/scm/refs/"+strings.Join(parts, "/"), nil, &ref); err != nil {
		return Ref{}, fmt.Errorf("reading the ref %s of %s: %w", name, slug, err)
	}
	return ref, nil
}

// OpenChange opens a change of the workspace slug with the worker
// credential. A source branch that has an open change already answers 409
// change_exists, whose details name it.
func (c *Client) OpenChange(ctx context.Context, slug string, n NewChange) (Change, error) {
	var ch Change
	if err := c.sendJSON(ctx, http.MethodPost, workspacePath(slug)+"/changes", n, &ch); err != nil {
		return Change{}, fmt.Errorf("opening a change of %s: %w", slug, err)
	}
	return ch, nil
}

// AbandonChange abandons the change number of the workspace slug with the
// worker credential and reason. A change that is abandoned or landed
// already answers 409 change_closed.
func (c *Client) AbandonChange(ctx context.Context, slug string, number int64, reason string) (Change, error) {
	body := struct {
		Reason string `json:"reason"`
	}{reason}
	var ch Change
	path := workspacePath(slug) + "/changes/" + strconv.FormatInt(number, 10) + "/abandon"
	if err := c.sendJSON(ctx, http.MethodPost, path, body, &ch); err != nil {
		return Change{}, fmt.Errorf("abandoning the change %d of %s: %w", number, slug, err)
	}
	return ch, nil
}

// Evaluation is the hub's answer to which requirements of a workspace's
// landing policy a list of paths would select.
type Evaluation struct {
	PolicyRevision int `json:"policy_revision"`
	// Status is ready, pending or blocked.
	Status       string        `json:"status"`
	Requirements []Requirement `json:"requirements"`
}

// Requirement is one requirement of an Evaluation: what the rule Rule, or
// the default requirement under the name default, asks of a change that
// touches Paths.
type Requirement struct {
	Rule      string    `json:"rule"`
	Paths     []string  `json:"paths"`
	Approvals Approvals `json:"approvals"`
	// Checks are the checks the rule requires, each with its result for
	// the version; an evaluation of paths alone names none.
	Checks []RequiredCheck `json:"checks"`
	// Block is whether the rule keeps such a change from landing at all.
	Block     bool `json:"block"`
	Satisfied bool `json:"satisfied"`
}

// RequiredCheck is a check a Requirement asks for, with its status for the
// change's current version: pending, passed or failed.
type RequiredCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// Approvals is the approvals a Requirement asks for and has.
type Approvals struct {
	Required  int      `json:"required"`
	Counted   int      `json:"counted"`
	Approvers []string `json:"approvers"`
}

// EvaluatePaths asks the hub, with the worker credential, which
// requirements of the policy of the workspace slug a change that touches
// paths would select; it writes nothing. The hub takes 1 to 2,000
// repository paths, none starting with a slash, and answers anything else
// 400 invalid_request.
func (c *Client) EvaluatePaths(ctx context.Context, slug string, paths []string) (Evaluation, error) {
	body := struct {
		Paths []string `json:"paths"`
	}{paths}
	var ev Evaluation
	if err := c.sendJSON(ctx, http.MethodPost, workspacePath(slug)+"/policy/evaluate", body, &ev); err != nil {
		return Evaluation{}, fmt.Errorf("evaluating the policy of %s: %w", slug, err)
	}
	return ev, nil
}

func sessionPath(id string) string { return "/api/v1/sessions/" + url.PathEscape(id) }

// sendJSON sends body as JSON, or no body when it is nil, for path with
// the worker credential and decodes the answer into v unless v is nil.
func (c *Client) sendJSON(ctx context.Context, method, path string, body, v any) error {
	var r io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(data)
	}
	req, err := c.NewRequest(ctx, method, path, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(ctx, Worker, req)
	if err != nil {
		return err
	}
	defer drain(resp.Body)
	if v == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		return fmt.Errorf("decoding the answer: %w", err)
	}
	return nil
}
