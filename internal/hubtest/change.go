package hubtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The routes of the task forks, the refs and the changes, which SetError
// scripts too.
const (
	RouteCreateFork    = "POST /api/v1/workspaces/{slug}/forks"
	RouteRef           = "GET /api/v1/workspaces/{slug}/scm/refs/{name...}"
	RouteOpenChange    = "POST /api/v1/workspaces/{slug}/changes"
	RouteAbandonChange = "POST /api/v1/workspaces/{slug}/changes/{number}/abandon"
)

// ChangeSource is the branch a change lands, in a task fork of the
// change's workspace or in the workspace itself.
type ChangeSource struct {
	WorkspaceSlug string `json:"workspace_slug"`
	Branch        string `json:"branch"`
}

// Change is a change the hub holds, as POST
// /api/v1/workspaces/{slug}/changes opened it and its abandon changed it.
type Change struct {
	// WorkspaceSlug is the workspace the change lands in, and Number its
	// number there, from 1.
	WorkspaceSlug string `json:"workspace_slug"`
	Number        int64  `json:"number"`
	// Ref is <workspace>#<number>.
	Ref string `json:"ref"`
	// State is draft, open, landed or abandoned.
	State     string       `json:"state"`
	Title     string       `json:"title"`
	Intent    string       `json:"intent"`
	Source    ChangeSource `json:"source"`
	SessionID string       `json:"session_id"`
	Version   int          `json:"version"`
	HeadSHA   string       `json:"head_sha"`
	// AbandonReason is the reason its abandon gave; the hub's change object
	// does not carry it.
	AbandonReason string `json:"-"`
}

// forkName is the form of a fork's name: 1 to 32 characters of a to z,
// digits and hyphens, starting and ending with a letter or a digit.
var forkName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// Fork is the task fork slug as the hub holds it, and whether it holds
// it: a workspace of the kind fork, one a test seeded with AddWorkspace or
// one POST /api/v1/workspaces/{slug}/forks created. Its repository is
// Repository(fork.OrgSlug, slug).
func (h *Hub) Fork(slug string) (Workspace, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ws, ok := h.workspaces[slug]
	if !ok || ws.Kind != "fork" {
		return Workspace{}, false
	}
	return cloneWorkspace(*ws), true
}

// Ref is the commit the branch name of the workspace slug points at, or
// empty when the workspace or the branch does not exist; name may also be
// a full ref name.
func (h *Hub) Ref(slug, name string) string {
	h.mu.Lock()
	ws, ok := h.workspaces[slug]
	var org string
	if ok {
		org = ws.OrgSlug
	}
	h.mu.Unlock()
	if !ok {
		return ""
	}
	repo := h.Repository(org, slug)
	if repo == nil {
		return ""
	}
	ref := name
	if !strings.HasPrefix(ref, "refs/") {
		ref = "refs/heads/" + name
	}
	sha, err := resolveRef(repo.Dir(), ref)
	if err != nil {
		return ""
	}
	return sha
}

// Change is the change number of the workspace slug, and whether the hub
// holds it.
func (h *Hub) Change(slug string, number int64) (Change, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.changeOf(slug, number); c != nil {
		return *c, true
	}
	return Change{}, false
}

// Changes is every change of the workspace slug, in the order opened.
func (h *Hub) Changes(slug string) []Change {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Change, len(h.changes[slug]))
	for i, c := range h.changes[slug] {
		out[i] = *c
	}
	return out
}

// changeOf is the change number of the workspace slug, or nil. The caller
// holds h.mu.
func (h *Hub) changeOf(slug string, number int64) *Change {
	if number < 1 || number > int64(len(h.changes[slug])) {
		return nil
	}
	return h.changes[slug][number-1]
}

// workspaceAs authenticates the request, checks that the caller holds one
// of scopes and finds the workspace of the path, which the caller must be
// able to read, or answers 401, 403 or 404 as Parley does.
func (h *Hub) workspaceAs(w http.ResponseWriter, r *http.Request, scopes ...string) (Token, Workspace, bool) {
	caller, ok := h.authenticate(w, r)
	if !ok {
		return Token{}, Workspace{}, false
	}
	if !slices.ContainsFunc(scopes, func(s string) bool { return slices.Contains(caller.Permissions, s) }) {
		h.fail(w, r, http.StatusForbidden, "insufficient_scope", "the token lacks "+scopes[0])
		return Token{}, Workspace{}, false
	}
	h.mu.Lock()
	ws, known := h.workspaces[r.PathValue("slug")]
	var copied Workspace
	if known {
		copied = cloneWorkspace(*ws)
	}
	h.mu.Unlock()
	if !known || (caller.UserID != copied.Owner && copied.Access[caller.UserID] == "") {
		h.fail(w, r, http.StatusNotFound, "not_found", "no such workspace")
		return Token{}, Workspace{}, false
	}
	return caller, copied, true
}

// createFork creates a task fork of the workspace: a workspace
// <parent>--<name> of the kind fork, owned by the caller, whose repository
// starts as a copy of the parent's and is served at a git endpoint of its
// own, so that a push to the fork does not reach the parent.
func (h *Hub) createFork(w http.ResponseWriter, r *http.Request) {
	caller, parent, ok := h.workspaceAs(w, r, "workspaces:write")
	if !ok || h.scripted(w, r, RouteCreateFork) {
		return
	}
	var body struct {
		Name       string `json:"name"`
		AutoChange *bool  `json:"auto_change"`
		Purpose    string `json:"purpose"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	if parent.Kind == "fork" {
		h.fail(w, r, http.StatusBadRequest, "not_supported_on_fork", "a fork has no forks")
		return
	}
	h.mu.Lock()
	if body.Name == "" {
		h.nextID++
		body.Name = fmt.Sprintf("fork%d", h.nextID)
	}
	h.mu.Unlock()
	switch {
	case !forkName.MatchString(body.Name) || strings.Contains(body.Name, "--"):
		h.fail(w, r, http.StatusBadRequest, "invalid_request",
			"name must hold 1 to 32 of a-z, 0-9 and -, start and end with a letter or a digit and hold no --")
		return
	case utf8.RuneCountInString(body.Purpose) > 1024:
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "purpose must hold at most 1024 characters")
		return
	}
	fork := Workspace{
		Slug: parent.Slug + "--" + body.Name, OrgSlug: parent.OrgSlug, Owner: caller.UserID, Kind: "fork",
		DefaultBranch: parent.DefaultBranch, Parent: parent.Slug, AutoChange: body.AutoChange == nil || *body.AutoChange,
		Purpose: body.Purpose,
	}
	// The name is taken before the repository is copied, so that of two
	// requests for one name the second is refused.
	h.mu.Lock()
	_, taken := h.workspaces[fork.Slug]
	if !taken {
		h.workspaces[fork.Slug] = &fork
	}
	h.mu.Unlock()
	if taken {
		h.fail(w, r, http.StatusConflict, "conflict", "the workspace has a fork named "+body.Name)
		return
	}
	if err := h.copyRepository(parent, fork.Slug); err != nil {
		h.mu.Lock()
		delete(h.workspaces, fork.Slug)
		h.mu.Unlock()
		h.fail(w, r, http.StatusInternalServerError, "internal", "copying the repository: "+err.Error())
		return
	}
	obj := h.workspaceObject(fork, "owner")
	h.answer(w, r, http.StatusCreated, "", map[string]any{"workspace": obj, "remote": obj["hub_url"]})
}

// copyRepository gives the hub a repository for the fork slug that holds
// what the parent's holds now.
func (h *Hub) copyRepository(parent Workspace, slug string) error {
	from := h.Repository(parent.OrgSlug, parent.Slug)
	if from == nil {
		return errors.New("the parent has no repository")
	}
	root, err := os.MkdirTemp(h.dir, "fork-")
	if err != nil {
		return err
	}
	if err := os.CopyFS(filepath.Join(root, parent.OrgSlug, slug+".git"), os.DirFS(from.Dir())); err != nil {
		return err
	}
	return h.serveRepository(parent.OrgSlug, slug, root)
}

// getRef answers the ref object of a branch, or of a full ref name, from
// the workspace's repository.
func (h *Hub) getRef(w http.ResponseWriter, r *http.Request) {
	_, ws, ok := h.workspaceAs(w, r, "git:read", "git:write")
	if !ok || h.scripted(w, r, RouteRef) {
		return
	}
	name := r.PathValue("name")
	sha := h.Ref(ws.Slug, name)
	if sha == "" {
		h.fail(w, r, http.StatusNotFound, "ref_not_found", "no such ref: "+name)
		return
	}
	h.answer(w, r, http.StatusOK, "", map[string]any{
		"name": name, "kind": "branch", "sha": sha, "protected": false, "tracking": nil, "change": nil,
	})
}

// openChange opens a change of the workspace from a branch of one of its
// task forks, or of its own.
func (h *Hub) openChange(w http.ResponseWriter, r *http.Request) {
	_, target, ok := h.workspaceAs(w, r, "changes:write")
	if !ok || h.scripted(w, r, RouteOpenChange) {
		return
	}
	var body struct {
		Source    ChangeSource `json:"source"`
		Title     string       `json:"title"`
		Intent    string       `json:"intent"`
		Draft     bool         `json:"draft"`
		SessionID string       `json:"session_id"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	if body.Source.WorkspaceSlug == "" {
		body.Source.WorkspaceSlug = target.Slug
	}
	h.mu.Lock()
	source, known := h.workspaces[body.Source.WorkspaceSlug]
	related := known && (source.Slug == target.Slug || (source.Kind == "fork" && source.Parent == target.Slug))
	h.mu.Unlock()
	switch {
	case body.Source.Branch == "":
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "source.branch is required")
		return
	case utf8.RuneCountInString(body.Title) > 200:
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "title must hold at most 200 characters")
		return
	case utf8.RuneCountInString(body.Intent) > 16000:
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "intent must hold at most 16000 characters")
		return
	case !related:
		h.fail(w, r, http.StatusBadRequest, "source_not_related", "the source is not a task fork of the workspace")
		return
	case body.Intent == "" && !body.Draft:
		h.fail(w, r, http.StatusBadRequest, "intent_required", "a change that is not a draft needs an intent")
		return
	}
	head := h.Ref(body.Source.WorkspaceSlug, body.Source.Branch)
	switch {
	case head == "":
		h.fail(w, r, http.StatusBadRequest, "source_not_found", "the source has no branch "+body.Source.Branch)
		return
	case head == h.Ref(target.Slug, target.DefaultBranch):
		h.fail(w, r, http.StatusBadRequest, "nothing_to_land", "the branch holds nothing the workspace lacks")
		return
	}
	if body.Title == "" {
		if repo := h.Repository(target.OrgSlug, body.Source.WorkspaceSlug); repo != nil {
			title, err := runGit(repo.Dir(), nil, "", "log", "-1", "--format=%s", head)
			if err != nil {
				h.fail(w, r, http.StatusInternalServerError, "internal", "reading the subject of "+head+": "+err.Error())
				return
			}
			body.Title = title
		}
	}
	state := "open"
	if body.Draft {
		state = "draft"
	}
	h.mu.Lock()
	for _, c := range h.changes[target.Slug] {
		if c.Source == body.Source && (c.State == "draft" || c.State == "open") {
			existing := *c
			h.mu.Unlock()
			h.failWith(w, r, http.StatusConflict, "change_exists", "the branch has the change "+existing.Ref,
				map[string]any{"workspace_slug": existing.WorkspaceSlug, "number": existing.Number, "ref": existing.Ref})
			return
		}
	}
	if h.changes == nil {
		h.changes = map[string][]*Change{}
	}
	number := int64(len(h.changes[target.Slug]) + 1)
	c := &Change{
		WorkspaceSlug: target.Slug, Number: number, Ref: target.Slug + "#" + strconv.FormatInt(number, 10), State: state,
		Title: body.Title, Intent: body.Intent, Source: body.Source, SessionID: body.SessionID, Version: 1, HeadSHA: head,
	}
	h.changes[target.Slug] = append(h.changes[target.Slug], c)
	stored := *c
	h.mu.Unlock()
	h.answer(w, r, http.StatusCreated, "", stored)
}

// abandonChange abandons a change that is a draft or open; its body, a
// reason, is optional.
func (h *Hub) abandonChange(w http.ResponseWriter, r *http.Request) {
	_, target, ok := h.workspaceAs(w, r, "changes:write")
	if !ok || h.scripted(w, r, RouteAbandonChange) {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "the body is not JSON: "+err.Error())
		return
	}
	number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	if err != nil {
		h.fail(w, r, http.StatusNotFound, "not_found", "no such change")
		return
	}
	h.mu.Lock()
	c := h.changeOf(target.Slug, number)
	var stored Change
	closed := false
	if c != nil {
		closed = c.State == "abandoned" || c.State == "landed"
		if !closed {
			c.State, c.AbandonReason = "abandoned", body.Reason
		}
		stored = *c
	}
	h.mu.Unlock()
	switch {
	case c == nil:
		h.fail(w, r, http.StatusNotFound, "not_found", "no such change")
	case closed:
		h.fail(w, r, http.StatusConflict, "change_closed", "the change is "+stored.State+" already")
	default:
		h.answer(w, r, http.StatusOK, "", stored)
	}
}
