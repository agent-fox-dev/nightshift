package hubtest

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
)

// The routes that read a repository at a revision, which SetError scripts
// too.
const (
	RouteFile = "GET /api/v1/workspaces/{slug}/scm/file"
	RouteTree = "GET /api/v1/workspaces/{slug}/scm/tree"
)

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
