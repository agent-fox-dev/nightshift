package hubtest

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// The routes that read a repository at a revision, and those that write
// a branch of it without a push, which SetError scripts too.
const (
	RouteFile      = "GET /api/v1/workspaces/{slug}/scm/file"
	RouteTree      = "GET /api/v1/workspaces/{slug}/scm/tree"
	RouteCreateRef = "POST /api/v1/workspaces/{slug}/scm/refs"
	RouteCommit    = "POST /api/v1/workspaces/{slug}/scm/commits"
	RouteDiff      = "GET /api/v1/workspaces/{slug}/scm/diff"
)

// commitID is the form of a full commit id.
var commitID = regexp.MustCompile(`^[0-9a-f]{40}$`)

// branchName reports whether name can name a branch: it is not empty and
// is neither an option of git nor a revision expression.
func branchName(name string) bool {
	return name != "" && !strings.HasPrefix(name, "-") && !strings.ContainsAny(name, ": ~^")
}

// treePage is how many entries one page of a directory's list holds.
const treePage = 100

// gitBytes is the output of git with args in the repository in dir, as git
// wrote it.
func gitBytes(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), isolatedGitEnv...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// revision finds the repository of the request's workspace and the
// revision its query names, the default branch when it names none, or
// answers 401, 403 or 404 as Parley does.
func (h *Hub) revision(w http.ResponseWriter, r *http.Request, route string) (dir, ref string, ok bool) {
	_, ws, ok := h.workspaceAs(w, r, "git:read", "git:write")
	if !ok || h.scripted(w, r, route) {
		return "", "", false
	}
	repo := h.Repository(ws.OrgSlug, ws.Slug)
	ref = r.URL.Query().Get("ref")
	if ref == "" {
		ref = ws.DefaultBranch
	}
	// A revision is a branch, a full ref name or a commit, never an option
	// of git.
	if repo == nil || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, ": ") {
		h.fail(w, r, http.StatusNotFound, "ref_not_found", "no such revision: "+ref)
		return "", "", false
	}
	return repo.Dir(), ref, true
}

// missing answers a path git could not read at ref: 404 ref_not_found for
// a revision the repository lacks, 404 path_not_found otherwise.
func (h *Hub) missing(w http.ResponseWriter, r *http.Request, dir, ref, name string) {
	if _, err := gitBytes(dir, "rev-parse", "-q", "--verify", ref+"^{commit}"); err != nil {
		h.fail(w, r, http.StatusNotFound, "ref_not_found", "no such revision: "+ref)
		return
	}
	h.fail(w, r, http.StatusNotFound, "path_not_found", "no such path at "+ref+": "+name)
}

// getFile answers the bytes of a file of the workspace's repository at a
// revision.
func (h *Hub) getFile(w http.ResponseWriter, r *http.Request) {
	dir, ref, ok := h.revision(w, r, RouteFile)
	if !ok {
		return
	}
	name := r.URL.Query().Get("path")
	if name == "" {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "path is required")
		return
	}
	data, err := gitBytes(dir, "cat-file", "blob", ref+":"+name)
	if err != nil {
		h.missing(w, r, dir, ref, name)
		return
	}
	h.note(r, http.StatusOK, "")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(data)
}

// getTree answers the entries of a directory of the workspace's
// repository at a revision, those below them too when recursive is true,
// a page at a time: the cursor of the next page is the number of entries
// before it.
func (h *Hub) getTree(w http.ResponseWriter, r *http.Request) {
	dir, ref, ok := h.revision(w, r, RouteTree)
	if !ok {
		return
	}
	query := r.URL.Query()
	base := strings.Trim(query.Get("path"), "/")
	start := 0
	if cursor := query.Get("cursor"); cursor != "" {
		var err error
		if start, err = strconv.Atoi(cursor); err != nil || start < 0 {
			h.fail(w, r, http.StatusBadRequest, "invalid_request", "the cursor is none the hub gave")
			return
		}
	}
	args := []string{"ls-tree", "-z", "-l"}
	if query.Get("recursive") == "true" {
		args = append(args, "-r", "-t")
	}
	treeish := ref
	if base != "" {
		treeish += ":" + base
	}
	out, err := gitBytes(dir, append(args, treeish)...)
	if err != nil {
		h.missing(w, r, dir, ref, base)
		return
	}
	items := []map[string]any{}
	for _, record := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		// <mode> <type> <sha> <size>\t<name>, the size - for a directory.
		meta, name, found := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !found || len(fields) != 4 {
			continue
		}
		kind := fields[1]
		if fields[0] == "120000" {
			kind = "symlink"
		}
		size, _ := strconv.ParseInt(fields[3], 10, 64)
		items = append(items, map[string]any{
			"path": path.Join(base, name), "name": path.Base(name), "type": kind, "mode": fields[0], "sha": fields[2], "size": size,
		})
	}
	var next any
	if start > len(items) {
		start = len(items)
	}
	items = items[start:]
	if len(items) > treePage {
		items, next = items[:treePage], strconv.Itoa(start+treePage)
	}
	h.answer(w, r, http.StatusOK, "", map[string]any{"items": items, "next_cursor": next})
}

// createRef creates a branch of the workspace's repository at a commit
// the repository holds: 409 ref_exists for a branch that is there, 404
// ref_not_found for a commit that is not.
func (h *Hub) createRef(w http.ResponseWriter, r *http.Request) {
	_, ws, ok := h.workspaceAs(w, r, "git:write")
	if !ok || h.scripted(w, r, RouteCreateRef) {
		return
	}
	var body struct {
		Name string `json:"name"`
		SHA  string `json:"sha"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	repo := h.Repository(ws.OrgSlug, ws.Slug)
	switch {
	case repo == nil || !branchName(body.Name) || !commitID.MatchString(body.SHA):
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "name must be a branch and sha a full commit id")
		return
	case h.Ref(ws.Slug, body.Name) != "":
		h.fail(w, r, http.StatusConflict, "ref_exists", "the workspace has the branch "+body.Name)
		return
	}
	if _, err := gitBytes(repo.Dir(), "cat-file", "-e", body.SHA+"^{commit}"); err != nil {
		h.fail(w, r, http.StatusNotFound, "ref_not_found", "no such commit: "+body.SHA)
		return
	}
	if _, err := runGit(repo.Dir(), nil, "", "update-ref", "refs/heads/"+body.Name, body.SHA); err != nil {
		h.fail(w, r, http.StatusInternalServerError, "internal", "creating the branch: "+err.Error())
		return
	}
	h.answer(w, r, http.StatusCreated, "", map[string]any{
		"name": body.Name, "kind": "branch", "sha": body.SHA, "protected": false, "tracking": nil, "change": nil,
	})
}

// createCommit makes one commit of the files its operations put on a
// branch of the workspace's repository, which is created at base_ref when
// it does not exist, as Parley does: a branch that exists is committed to
// only at the expected_head_sha the request names (409 ref_moved), and a
// commit that changes nothing is refused (400 empty_commit) unless
// allow_empty is true. The commit is the next version of a change whose
// source is the branch.
func (h *Hub) createCommit(w http.ResponseWriter, r *http.Request) {
	caller, ws, ok := h.workspaceAs(w, r, "git:write")
	if !ok || h.scripted(w, r, RouteCommit) {
		return
	}
	var body struct {
		Branch       string `json:"branch"`
		ExpectedHead string `json:"expected_head_sha"`
		BaseRef      string `json:"base_ref"`
		Message      string `json:"message"`
		AllowEmpty   bool   `json:"allow_empty"`
		Operations   []struct {
			Op            string  `json:"op"`
			Path          string  `json:"path"`
			Content       *string `json:"content"`
			ContentBase64 *string `json:"content_base64"`
		} `json:"operations"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	repo := h.Repository(ws.OrgSlug, ws.Slug)
	if repo == nil || !branchName(body.Branch) || body.Message == "" || len(body.Operations) == 0 {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "branch, message and operations are required")
		return
	}
	files := map[string]string{}
	for _, op := range body.Operations {
		content := ""
		switch {
		case op.Op != "put" || op.Path == "" || (op.Content == nil) == (op.ContentBase64 == nil):
			h.fail(w, r, http.StatusBadRequest, "invalid_request", "an operation is a put of a path with content or content_base64")
			return
		case op.Content != nil:
			content = *op.Content
		default:
			data, err := base64.StdEncoding.DecodeString(*op.ContentBase64)
			if err != nil {
				h.fail(w, r, http.StatusBadRequest, "invalid_request", "content_base64 of "+op.Path+" is not base64")
				return
			}
			content = string(data)
		}
		files[op.Path] = content
	}
	ref := "refs/heads/" + body.Branch
	head := h.Ref(ws.Slug, body.Branch)
	switch {
	case head != "" && body.ExpectedHead != head:
		h.fail(w, r, http.StatusConflict, "ref_moved", "the branch "+body.Branch+" is at "+head)
		return
	case head == "" && body.BaseRef == "":
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "base_ref is required for a branch that does not exist")
		return
	case head == "":
		if branchName(body.BaseRef) {
			head = h.Ref(ws.Slug, body.BaseRef)
		}
		if head == "" {
			h.fail(w, r, http.StatusNotFound, "ref_not_found", "no such ref: "+body.BaseRef)
			return
		}
	}
	if !body.AllowEmpty && unchanged(repo.Dir(), head, files) {
		h.fail(w, r, http.StatusBadRequest, "empty_commit", "the operations change nothing")
		return
	}
	if h.Ref(ws.Slug, body.Branch) == "" {
		if _, err := runGit(repo.Dir(), nil, "", "update-ref", ref, head); err != nil {
			h.fail(w, r, http.StatusInternalServerError, "internal", "creating the branch: "+err.Error())
			return
		}
	}
	sha, err := commitTo(repo.Dir(), ref, files, body.Message)
	if err != nil {
		h.fail(w, r, http.StatusInternalServerError, "internal", "committing: "+err.Error())
		return
	}
	h.moved(ws.Slug, "commit", caller.PAT())
	h.answer(w, r, http.StatusCreated, "", map[string]any{"sha": sha, "branch": body.Branch})
}

// unchanged reports whether every file of files, path to content, is
// already in the commit sha of the repository in gitDir with that
// content.
func unchanged(gitDir, sha string, files map[string]string) bool {
	for name, content := range files {
		held, err := gitBytes(gitDir, "cat-file", "blob", sha+":"+name)
		if err != nil || string(held) != content {
			return false
		}
	}
	return true
}

// diffStatus is the status Parley names for each status letter of git.
var diffStatus = map[string]string{"A": "added", "M": "modified", "D": "deleted", "T": "type_changed"}

// getDiff answers the files the revision head changes against base, as
// Parley does: against the merge base of the two (mode merge_base, the
// default) or against base itself (mode direct), each with its status, its
// counts and its patch, the hunks of git's diff with three lines of
// context. A revision the repository lacks is 404 ref_not_found. Renames
// are not detected: a moved file is a deletion and an addition.
func (h *Hub) getDiff(w http.ResponseWriter, r *http.Request) {
	_, ws, ok := h.workspaceAs(w, r, "git:read", "git:write")
	if !ok || h.scripted(w, r, RouteDiff) {
		return
	}
	query := r.URL.Query()
	base, head, mode := query.Get("base"), query.Get("head"), query.Get("mode")
	switch {
	case base == "" || head == "":
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "base and head are required")
		return
	case mode != "" && mode != "merge_base" && mode != "direct":
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "mode must be merge_base or direct")
		return
	}
	repo := h.Repository(ws.OrgSlug, ws.Slug)
	if repo == nil {
		h.fail(w, r, http.StatusNotFound, "ref_not_found", "the workspace has no repository")
		return
	}
	dir := repo.Dir()
	resolve := func(rev string) (string, bool) {
		if strings.HasPrefix(rev, "-") || strings.ContainsAny(rev, ": ") {
			return "", false
		}
		sha, err := gitBytes(dir, "rev-parse", "-q", "--verify", rev+"^{commit}")
		return strings.TrimSpace(string(sha)), err == nil
	}
	baseSHA, okBase := resolve(base)
	headSHA, okHead := resolve(head)
	if !okBase || !okHead {
		missing := base
		if okBase {
			missing = head
		}
		h.fail(w, r, http.StatusNotFound, "ref_not_found", "no such revision: "+missing)
		return
	}
	from := baseSHA
	if mode != "direct" {
		out, err := gitBytes(dir, "merge-base", baseSHA, headSHA)
		if err != nil {
			h.fail(w, r, http.StatusUnprocessableEntity, "no_merge_base", "the revisions have no common ancestor")
			return
		}
		from = strings.TrimSpace(string(out))
	}
	files, err := diffFiles(dir, from, headSHA)
	if err != nil {
		h.fail(w, r, http.StatusInternalServerError, "internal", "reading the diff: "+err.Error())
		return
	}
	insertions, deletions := 0, 0
	for _, f := range files {
		insertions += f["insertions"].(int)
		deletions += f["deletions"].(int)
	}
	h.answer(w, r, http.StatusOK, "", map[string]any{
		"base_sha": baseSHA, "head_sha": headSHA, "merge_base_sha": from, "files": files,
		"stats": map[string]any{"files": len(files), "insertions": insertions, "deletions": deletions}, "truncated": false,
	})
}

// diffFiles is the file changes of the repository in dir from the commit
// from to the commit to, in the order of their paths.
func diffFiles(dir, from, to string) ([]map[string]any, error) {
	statuses, err := gitBytes(dir, "diff", "--no-renames", "--name-status", "-z", from, to)
	if err != nil {
		return nil, err
	}
	counts, err := gitBytes(dir, "diff", "--no-renames", "--numstat", "-z", from, to)
	if err != nil {
		return nil, err
	}
	type count struct {
		insertions, deletions int
		binary                bool
	}
	byPath := map[string]count{}
	for _, record := range strings.Split(strings.TrimSuffix(string(counts), "\x00"), "\x00") {
		fields := strings.SplitN(record, "\t", 3)
		if len(fields) != 3 {
			continue
		}
		ins, errIns := strconv.Atoi(fields[0])
		del, errDel := strconv.Atoi(fields[1])
		byPath[fields[2]] = count{insertions: ins, deletions: del, binary: errIns != nil || errDel != nil}
	}
	files := []map[string]any{}
	parts := strings.Split(strings.TrimSuffix(string(statuses), "\x00"), "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		letter, name := parts[i], parts[i+1]
		patch, err := gitBytes(dir, "diff", "--no-renames", from, to, "--", name)
		if err != nil {
			return nil, err
		}
		hunks := string(patch)
		if at := strings.Index(hunks, "\n@@"); at >= 0 {
			hunks = hunks[at+1:]
		} else {
			hunks = ""
		}
		c := byPath[name]
		status := diffStatus[letter[:1]]
		if status == "" {
			status = "modified"
		}
		files = append(files, map[string]any{
			"path": name, "old_path": name, "status": status, "insertions": c.insertions, "deletions": c.deletions,
			"binary": c.binary, "patch": hunks,
		})
	}
	return files, nil
}
