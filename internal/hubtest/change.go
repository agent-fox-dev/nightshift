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
	RouteChange        = "GET /api/v1/workspaces/{slug}/changes/{number}"
	RouteSetChange     = "PATCH /api/v1/workspaces/{slug}/changes/{number}"
	RouteReportCheck   = "PUT /api/v1/workspaces/{slug}/changes/{number}/checks/{name}"
	RouteChangeDiff    = "GET /api/v1/workspaces/{slug}/changes/{number}/diff"
	RouteRevert        = "POST /api/v1/workspaces/{slug}/changes/{number}/revert"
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
	// LandedSHA and LandID say how a landed change landed; the change
	// object answers them as its landed member.
	LandedSHA string `json:"-"`
	LandID    string `json:"-"`
	// LandingReason is what the change object answers as its landing's
	// reason.
	LandingReason string `json:"-"`
	// Reverts is the number of the change this one reverts, and
	// RevertedBy the number of the change that reverts it, 0 for none;
	// the change object answers null for none.
	Reverts    int64 `json:"-"`
	RevertedBy int64 `json:"-"`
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
// holds it, with the version its source branch's head makes it.
func (h *Hub) Change(slug string, number int64) (Change, bool) {
	h.countVersions(slug, number)
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.changeOf(slug, number); c != nil {
		return *c, true
	}
	return Change{}, false
}

// Changes is every change of the workspace slug, in the order opened, each
// with the version its source branch's head makes it.
func (h *Hub) Changes(slug string) []Change {
	h.mu.Lock()
	held := int64(len(h.changes[slug]))
	h.mu.Unlock()
	for number := int64(1); number <= held; number++ {
		h.countVersions(slug, number)
	}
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
	access := ""
	if known {
		copied, access = cloneWorkspace(*ws), h.accessOf(*ws, caller.UserID)
	}
	h.mu.Unlock()
	if !known || access == "" {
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
	caller, target, ok := h.workspaceAs(w, r, "changes:write")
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
	h.detailsOf(c).opener = caller.PAT()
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

// ChangeVersion is one version of a change: a head its source branch had
// while the change was a draft or open.
type ChangeVersion struct {
	Number  int    `json:"number"`
	HeadSHA string `json:"head_sha"`
	// BaseSHA is where the head left the target branch; it is known once
	// the change was read through the API.
	BaseSHA   string `json:"base_sha"`
	Kind      string `json:"kind"`
	CreatedAt string `json:"created_at"`
}

// Overlap is an overlap a test gives a change: the other change of the
// same workspace, by its number, and the files the two have in common.
type Overlap struct {
	Change int64
	Paths  []string
}

// The most paths a change object lists, of its own, of one requirement
// and of one overlap.
const (
	maxChangePaths      = 2000
	maxRequirementPaths = 50
	maxOverlapPaths     = 100
)

// changeDetails is what the hub holds of a change beside its Change.
type changeDetails struct {
	// versions are the change's versions, oldest first; the first kept of
	// them have their head under refs/parley/changes/<number>/<version>
	// in the target workspace's repository, and their BaseSHA.
	versions []ChangeVersion
	kept     int
	// paths are the files the newest kept version changes.
	paths    []string
	overlaps []Overlap
	// checks are the results reported for the change's versions, one for
	// each version and name.
	checks []Check
	// diffs are the diffs a test gave the change's versions, by version.
	diffs map[int]scriptedDiff
	// opener is the credential that opened the change, and creators the
	// credential that created each version, by version, where it is known;
	// a version of an unknown creator is the opener's.
	opener   string
	creators map[int]string
	// approvals are the verdicts recorded for the change's versions.
	approvals []Approval
}

// setCreator records credential as the creator of the version.
func (d *changeDetails) setCreator(version int, credential string) {
	if d.creators == nil {
		d.creators = map[int]string{}
	}
	d.creators[version] = credential
}

// creator is the credential that created the version.
func (d *changeDetails) creator(version int) string {
	if c, ok := d.creators[version]; ok {
		return c
	}
	return d.opener
}

// detailsOf is the details of the change c, with its first version. The
// caller holds h.mu.
func (h *Hub) detailsOf(c *Change) *changeDetails {
	if h.details == nil {
		h.details = map[*Change]*changeDetails{}
	}
	d, ok := h.details[c]
	if !ok {
		// The head the change was opened at is its first version.
		d = &changeDetails{versions: []ChangeVersion{{Number: 1, HeadSHA: c.HeadSHA, Kind: "push", CreatedAt: versionTime}}}
		h.details[c] = d
	}
	return d
}

// versionTime is when every version of the fake hub was made.
const versionTime = "2026-11-28T00:00:00Z"

// countVersions gives the change number of the workspace slug a new
// version when its source branch has another head than its newest
// version, while it is a draft or open. Parley records a version in the
// write that moves the branch, which moved does here; a change is counted
// again when it is read, for a branch a test moved in the repository
// itself, as Parley catches up with a branch that moved while it was
// stopped. It starts no git command.
func (h *Hub) countVersions(slug string, number int64) {
	h.recordVersion(slug, number, "push", "")
}

// moved records a version, of the kind kind, of every draft or open
// change whose source branch is a branch of the workspace source that
// moved, created by the credential that moved it, or by an unknown one
// when empty: Parley records every head the source branch has, so two
// pushes between two reads of a change are two versions.
func (h *Hub) moved(source, kind, credential string) {
	type held struct {
		target string
		number int64
	}
	var changes []held
	h.mu.Lock()
	for target, cs := range h.changes {
		for _, c := range cs {
			if c.Source.WorkspaceSlug == source && (c.State == "draft" || c.State == "open") {
				changes = append(changes, held{target, c.Number})
			}
		}
	}
	h.mu.Unlock()
	for _, c := range changes {
		h.recordVersion(c.target, c.number, kind, credential)
	}
}

// recordVersion gives the change number of the workspace slug a version
// of the kind kind, created by credential, when its source branch has
// another head than its newest version, while it is a draft or open.
func (h *Hub) recordVersion(slug string, number int64, kind, credential string) {
	h.mu.Lock()
	c := h.changeOf(slug, number)
	if c == nil || (c.State != "draft" && c.State != "open") {
		h.mu.Unlock()
		return
	}
	source := c.Source
	h.mu.Unlock()
	head := h.Ref(source.WorkspaceSlug, source.Branch)
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.detailsOf(c)
	if head == "" || head == d.versions[len(d.versions)-1].HeadSHA {
		return
	}
	d.versions = append(d.versions, ChangeVersion{Number: len(d.versions) + 1, HeadSHA: head, Kind: kind, CreatedAt: versionTime})
	c.Version, c.HeadSHA = len(d.versions), head
	if credential != "" {
		d.setCreator(c.Version, credential)
	}
}

// Versions is the versions of the change number of the workspace slug,
// oldest first.
func (h *Hub) Versions(slug string, number int64) []ChangeVersion {
	h.countVersions(slug, number)
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.changeOf(slug, number)
	if c == nil {
		return nil
	}
	return slices.Clone(h.detailsOf(c).versions)
}

// SetOverlaps makes overlaps what the change number of the workspace slug
// answers as its overlaps, while it is a draft or open.
func (h *Hub) SetOverlaps(slug string, number int64, overlaps ...Overlap) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.changeOf(slug, number); c != nil {
		h.detailsOf(c).overlaps = slices.Clone(overlaps)
	}
}

// keepVersions keeps the head of every version of the change number of
// the workspace target in the target's repository, under
// refs/parley/changes/<number>/<version>, as Parley does, so that a
// version is read from the target also when its fork is gone, and works
// out each version's base and the files the newest one changes.
func (h *Hub) keepVersions(target Workspace, number int64) error {
	h.countVersions(target.Slug, number)
	h.keeping.Lock()
	defer h.keeping.Unlock()
	h.mu.Lock()
	c := h.changeOf(target.Slug, number)
	if c == nil {
		h.mu.Unlock()
		return nil
	}
	d := h.detailsOf(c)
	source, kept := c.Source, d.kept
	pending := slices.Clone(d.versions[kept:])
	h.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	into := h.Repository(target.OrgSlug, target.Slug)
	from := h.Repository(target.OrgSlug, source.WorkspaceSlug)
	if into == nil || from == nil {
		return fmt.Errorf("no repository of %s or of %s", target.Slug, source.WorkspaceSlug)
	}
	for i, v := range pending {
		ref := fmt.Sprintf("refs/parley/changes/%d/%d", number, v.Number)
		var err error
		if from == into {
			_, err = runGit(into.Dir(), nil, "", "update-ref", ref, v.HeadSHA)
		} else {
			_, err = runGit(into.Dir(), nil, "", "-c", "uploadpack.allowAnySHA1InWant=true", "fetch", "-q", from.Dir(), "+"+v.HeadSHA+":"+ref)
		}
		if err != nil {
			return err
		}
		if pending[i].BaseSHA, err = runGit(into.Dir(), nil, "", "merge-base", v.HeadSHA, "refs/heads/"+target.DefaultBranch); err != nil {
			return err
		}
	}
	last := pending[len(pending)-1]
	out, err := runGit(into.Dir(), nil, "", "diff", "--name-only", last.BaseSHA, last.HeadSHA)
	if err != nil {
		return err
	}
	var paths []string
	if out != "" {
		paths = strings.Split(out, "\n")
	}
	slices.Sort(paths)
	h.mu.Lock()
	defer h.mu.Unlock()
	copy(d.versions[kept:], pending)
	d.kept, d.paths = kept+len(pending), paths
	return nil
}

// changeObject is Parley's change object of the change number of the
// workspace target: the change with its current version's base and paths,
// what the workspace's policy asks of those paths, and the members
// include names, versions and overlaps. It is nil for a change the hub
// does not hold.
func (h *Hub) changeObject(target Workspace, number int64, include []string) (map[string]any, error) {
	if err := h.keepVersions(target, number); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.changeOf(target.Slug, number)
	if c == nil {
		return nil, nil
	}
	d := h.detailsOf(c)
	paths := d.paths
	if len(paths) > maxChangePaths {
		paths = paths[:maxChangePaths]
	}
	status, reqs := h.evaluate(target.Slug, c, d)
	requirements := []map[string]any{}
	for _, req := range reqs {
		requirements = append(requirements, req.object())
	}
	var sessionID, landed any
	if c.SessionID != "" {
		sessionID = c.SessionID
	}
	if c.State == "landed" {
		landed = map[string]any{"sha": c.LandedSHA, "at": versionTime, "by": h.ownerOf(target.Slug), "land_id": c.LandID,
			"commits": []string{c.LandedSHA}}
	}
	obj := map[string]any{
		"workspace_slug": c.WorkspaceSlug, "number": c.Number, "ref": c.Ref, "state": c.State, "title": c.Title,
		"intent": c.Intent, "source": c.Source, "session_id": sessionID, "version": c.Version, "head_sha": c.HeadSHA,
		"base_sha": d.versions[len(d.versions)-1].BaseSHA, "paths": orEmpty(paths), "paths_truncated": len(d.paths) > maxChangePaths,
		"landing": map[string]any{"status": status, "reason": c.LandingReason, "requirements": requirements},
		"landed":  landed, "reverts": orNull(c.Reverts), "reverted_by": orNull(c.RevertedBy),
	}
	if slices.Contains(include, "checks") {
		applying := []map[string]any{}
		for _, check := range d.applying(c.Version) {
			applying = append(applying, map[string]any{"name": check.Name, "change": c.Number, "version": check.Version,
				"status": check.Status, "summary": check.Summary})
		}
		obj["checks"] = applying
	}
	if slices.Contains(include, "versions") {
		obj["versions"] = slices.Clone(d.versions)
	}
	if slices.Contains(include, "overlaps") {
		overlaps := []map[string]any{}
		for _, o := range d.overlaps {
			other := h.changeOf(target.Slug, o.Change)
			// A closed change overlaps nothing, and nothing overlaps it.
			if other == nil || (c.State != "draft" && c.State != "open") || (other.State != "draft" && other.State != "open") {
				continue
			}
			common := o.Paths
			if len(common) > maxOverlapPaths {
				common = common[:maxOverlapPaths]
			}
			overlaps = append(overlaps, map[string]any{
				"change": map[string]any{"workspace_slug": other.WorkspaceSlug, "number": other.Number, "ref": other.Ref,
					"title": other.Title, "state": other.State, "version": other.Version},
				"paths": orEmpty(common), "paths_truncated": len(o.Paths) > maxOverlapPaths, "count": len(o.Paths),
			})
		}
		obj["overlaps"] = overlaps
	}
	return obj, nil
}

// answerChange answers the change object of the change number of target,
// or 404 for a change the hub does not hold.
func (h *Hub) answerChange(w http.ResponseWriter, r *http.Request, target Workspace, number int64) {
	var include []string
	for _, list := range r.URL.Query()["include"] {
		include = append(include, strings.Split(list, ",")...)
	}
	obj, err := h.changeObject(target, number, include)
	switch {
	case err != nil:
		h.fail(w, r, http.StatusInternalServerError, "internal", "reading the change's versions: "+err.Error())
	case obj == nil:
		h.fail(w, r, http.StatusNotFound, "change_not_found", "no such change")
	default:
		h.answer(w, r, http.StatusOK, "", obj)
	}
}

// OnChangeGet runs fn on every GET of a change of the workspace slug,
// before the hub looks at the request, so that fn may push a version or
// script an error between two reads of a client. A nil fn removes it.
func (h *Hub) OnChangeGet(slug string, fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.onChangeGet == nil {
		h.onChangeGet = map[string]func(){}
	}
	h.onChangeGet[slug] = fn
}

// getChange answers a change of the workspace with its current version.
func (h *Hub) getChange(w http.ResponseWriter, r *http.Request) {
	_, target, ok := h.workspaceAs(w, r, "changes:read", "changes:write")
	if !ok {
		return
	}
	h.mu.Lock()
	hook := h.onChangeGet[target.Slug]
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
	if h.scripted(w, r, RouteChange) {
		return
	}
	// A number that is none names no change.
	number, _ := strconv.ParseInt(r.PathValue("number"), 10, 64)
	h.answerChange(w, r, target, number)
}

// setChange marks a draft ready, which needs an intent, or turns an open
// change back into a draft; a change that is abandoned or landed takes
// neither.
func (h *Hub) setChange(w http.ResponseWriter, r *http.Request) {
	_, target, ok := h.workspaceAs(w, r, "changes:write")
	if !ok || h.scripted(w, r, RouteSetChange) {
		return
	}
	var body struct {
		State string `json:"state"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	number, _ := strconv.ParseInt(r.PathValue("number"), 10, 64)
	if body.State != "open" && body.State != "draft" {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "state must be open or draft")
		return
	}
	// The version is counted while the change still is what it was: a
	// head pushed to a draft is a version of it.
	h.countVersions(target.Slug, number)
	h.mu.Lock()
	c := h.changeOf(target.Slug, number)
	refusal := ""
	switch {
	case c == nil:
		refusal = "change_not_found"
	case c.State == "abandoned" || c.State == "landed":
		refusal = "change_closed"
	case body.State == "open" && c.Intent == "":
		refusal = "intent_required"
	default:
		c.State = body.State
	}
	h.mu.Unlock()
	switch refusal {
	case "":
		h.answerChange(w, r, target, number)
	case "change_not_found":
		h.fail(w, r, http.StatusNotFound, refusal, "no such change")
	case "change_closed":
		h.fail(w, r, http.StatusConflict, refusal, "the change is abandoned or landed")
	default:
		h.fail(w, r, http.StatusBadRequest, refusal, "a change that is not a draft needs an intent")
	}
}

// Check is the result of a check reported for one version of a change.
type Check struct {
	Name string `json:"name"`
	// Status is pending, passed or failed.
	Status  string `json:"status"`
	Version int    `json:"version"`
	Summary string `json:"summary"`
}

// maxCheckSummary is how many characters the summary of a check has at
// most.
const maxCheckSummary = 2000

// Checks is the results of the checks reported for the change number of
// the workspace slug, by version and then by name.
func (h *Hub) Checks(slug string, number int64) []Check {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.changeOf(slug, number)
	if c == nil {
		return nil
	}
	out := slices.Clone(h.detailsOf(c).checks)
	slices.SortStableFunc(out, func(a, b Check) int {
		if a.Version != b.Version {
			return a.Version - b.Version
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// Check is the result of the check name reported for the newest version
// of the change number of the workspace slug that has one, and whether
// any has.
func (h *Hub) Check(slug string, number int64, name string) (Check, bool) {
	var found Check
	var ok bool
	for _, c := range h.Checks(slug, number) {
		if c.Name == name {
			found, ok = c, true
		}
	}
	return found, ok
}

// reportCheck takes the result of a check for a version of a change: one
// result for each version and name, a later report replacing the earlier
// one whole.
func (h *Hub) reportCheck(w http.ResponseWriter, r *http.Request) {
	_, target, ok := h.workspaceAs(w, r, "checks:write")
	if !ok || h.scripted(w, r, RouteReportCheck) {
		return
	}
	var body struct {
		Status  string `json:"status"`
		Version int    `json:"version"`
		Summary string `json:"summary"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	number, _ := strconv.ParseInt(r.PathValue("number"), 10, 64)
	h.countVersions(target.Slug, number)
	h.mu.Lock()
	c := h.changeOf(target.Slug, number)
	var refusal string
	var check Check
	switch {
	case c == nil:
		refusal = "no such change"
	case body.Status != "pending" && body.Status != "passed" && body.Status != "failed":
		refusal = "status must be pending, passed or failed"
	case utf8.RuneCountInString(body.Summary) > maxCheckSummary:
		refusal = "summary has more than 2,000 characters"
	case body.Version < 1 || body.Version > c.Version:
		refusal = "the change has no such version"
	default:
		check = Check{Name: r.PathValue("name"), Status: body.Status, Version: body.Version, Summary: body.Summary}
		d := h.detailsOf(c)
		d.checks = slices.DeleteFunc(d.checks, func(old Check) bool { return old.Name == check.Name && old.Version == check.Version })
		d.checks = append(d.checks, check)
	}
	h.mu.Unlock()
	switch {
	case refusal == "":
		h.answer(w, r, http.StatusOK, "", check)
	case c == nil:
		h.fail(w, r, http.StatusNotFound, "change_not_found", refusal)
	default:
		h.fail(w, r, http.StatusBadRequest, "invalid_request", refusal)
	}
}

// scriptedDiff is a diff a test gave a version of a change, and whether
// the hub says it cut it.
type scriptedDiff struct {
	text      string
	truncated bool
}

// SetDiff makes text what the hub answers as the diff of the version of
// the change number of the workspace slug, in place of the one its
// repositories give, with the header that says the hub cut it when
// truncated.
func (h *Hub) SetDiff(slug string, number int64, version int, text string, truncated bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.changeOf(slug, number); c != nil {
		d := h.detailsOf(c)
		if d.diffs == nil {
			d.diffs = map[int]scriptedDiff{}
		}
		d.diffs[version] = scriptedDiff{text: text, truncated: truncated}
	}
}

// getChangeDiff answers the diff of a version of a change against the
// version's base as a patch, the newest version's when the query names
// none: 404 not_found for a version the change does not have.
func (h *Hub) getChangeDiff(w http.ResponseWriter, r *http.Request) {
	_, target, ok := h.workspaceAs(w, r, "changes:read", "changes:write")
	if !ok || h.scripted(w, r, RouteChangeDiff) {
		return
	}
	if format := r.URL.Query().Get("format"); format != "patch" {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "the fake hub answers a diff with format=patch only")
		return
	}
	number, _ := strconv.ParseInt(r.PathValue("number"), 10, 64)
	if err := h.keepVersions(target, number); err != nil {
		h.fail(w, r, http.StatusInternalServerError, "internal", "reading the change's versions: "+err.Error())
		return
	}
	h.mu.Lock()
	c := h.changeOf(target.Slug, number)
	if c == nil {
		h.mu.Unlock()
		h.fail(w, r, http.StatusNotFound, "change_not_found", "no such change")
		return
	}
	d := h.detailsOf(c)
	version := len(d.versions)
	if asked := r.URL.Query().Get("version"); asked != "" && asked != "latest" {
		// A version that is no number is one the change does not have.
		version, _ = strconv.Atoi(asked)
	}
	if version < 1 || version > len(d.versions) {
		h.mu.Unlock()
		h.fail(w, r, http.StatusNotFound, "not_found", "the change has no such version")
		return
	}
	v := d.versions[version-1]
	diff, given := d.diffs[version]
	h.mu.Unlock()
	if !given {
		repo := h.Repository(target.OrgSlug, target.Slug)
		out, err := gitBytes(repo.Dir(), "diff", v.BaseSHA, v.HeadSHA)
		if err != nil {
			h.fail(w, r, http.StatusNotFound, "ref_not_found", "the version's commits are gone: "+err.Error())
			return
		}
		diff.text = string(out)
	}
	h.note(r, http.StatusOK, "")
	w.Header().Set("Content-Type", "text/x-diff")
	if diff.truncated {
		w.Header().Set("X-Parley-Truncated", "true")
	}
	io.WriteString(w, diff.text)
}

// orNull is n, or nil for 0, which a JSON answer gives as null.
func orNull(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}
