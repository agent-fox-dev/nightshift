package hubtest

import (
	"net/http"
)

// RoutePush is the push of a workspace's branch to its origin, which
// SetError scripts too, for every workspace.
const RoutePush = "POST /api/v1/workspaces/{slug}/branches/{name}/push"

// PushAnswer is a scripted answer of a push: the error it answers when
// Error is set, else the result of a push that succeeds, pushed, forced or
// up_to_date; pushed and forced move origin's head of the branch to the
// hub's.
type PushAnswer struct {
	Result string
	Error  *ErrorAnswer
}

// ScriptPush queues answers for the pushes of the workspace slug, one per
// push, in order. With none queued the hub works the answer out from
// origin's head, which a workspace starts with at its repository's head:
// up_to_date when origin is at the hub's head, pushed when it is behind it,
// which moves it there, and 409 non_fast_forward otherwise.
func (h *Hub) ScriptPush(slug string, answers ...PushAnswer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pushScripts == nil {
		h.pushScripts = map[string][]PushAnswer{}
	}
	h.pushScripts[slug] = append(h.pushScripts[slug], answers...)
}

// OriginHead is the commit origin holds for the default branch of the
// workspace slug, empty for none.
func (h *Hub) OriginHead(slug string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	ws, ok := h.workspaces[slug]
	if !ok {
		return ""
	}
	return h.origins[[2]string{slug, ws.DefaultBranch}]
}

// SetOriginHead makes sha the commit origin holds for the default branch
// of the workspace slug, as a push to origin by someone else does.
func (h *Hub) SetOriginHead(slug, sha string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ws, ok := h.workspaces[slug]; ok {
		h.setOrigin(slug, ws.DefaultBranch, sha)
	}
}

// setOrigin makes sha the commit origin holds for the branch of the
// workspace slug. The caller holds h.mu.
func (h *Hub) setOrigin(slug, branch, sha string) {
	if h.origins == nil {
		h.origins = map[[2]string]string{}
	}
	h.origins[[2]string{slug, branch}] = sha
}

// pushBranch pushes a branch of a workspace to its origin, as Parley does
// without force: the answer a test queued, else up_to_date, pushed or 409
// non_fast_forward against origin's head. A fork has no origin, and a
// branch the repository lacks is 404 branch_not_found. A push that fails
// changes nothing on origin.
func (h *Hub) pushBranch(w http.ResponseWriter, r *http.Request) {
	_, ws, ok := h.workspaceAs(w, r, "workspaces:write")
	if !ok || h.scripted(w, r, RoutePush) {
		return
	}
	branch := r.PathValue("name")
	h.mu.Lock()
	var scripted *PushAnswer
	if q := h.pushScripts[ws.Slug]; len(q) > 0 {
		scripted, h.pushScripts[ws.Slug] = &q[0], q[1:]
	}
	h.mu.Unlock()
	if scripted != nil && scripted.Error != nil {
		h.fail(w, r, scripted.Error.Status, scripted.Error.Name, scripted.Error.Message)
		return
	}
	repo := h.Repository(ws.OrgSlug, ws.Slug)
	if ws.Kind == "fork" || repo == nil {
		h.fail(w, r, http.StatusBadRequest, "fork_has_no_origin", "the workspace has no origin")
		return
	}
	head, err := resolveRef(repo.Dir(), "refs/heads/"+branch)
	if err != nil {
		h.fail(w, r, http.StatusNotFound, "branch_not_found", "no branch "+branch)
		return
	}
	key := [2]string{ws.Slug, branch}
	h.mu.Lock()
	origin := h.origins[key]
	h.mu.Unlock()
	result := ""
	switch {
	case scripted != nil:
		result = scripted.Result
	case origin == head:
		result = "up_to_date"
	case origin == "":
		result = "pushed"
	default:
		if _, err := runGit(repo.Dir(), nil, "", "merge-base", "--is-ancestor", origin, head); err != nil {
			h.fail(w, r, http.StatusConflict, "non_fast_forward", "origin has commits on "+branch+" the hub lacks")
			return
		}
		result = "pushed"
	}
	if result == "pushed" || result == "forced" {
		h.mu.Lock()
		h.setOrigin(ws.Slug, branch, head)
		h.mu.Unlock()
	}
	h.answer(w, r, http.StatusOK, "", map[string]any{
		"branch": branch, "sha": head, "remote": "origin",
		"remote_url": "https://forge.example/" + ws.OrgSlug + "/" + ws.Slug + ".git", "result": result,
	})
}
