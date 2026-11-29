package hubtest

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// revertChange opens the change that reverts a landed change, as Parley
// does: from the branch revert/<number> of the change's workspace, which
// holds one commit on the head of the default branch that gives every file
// the landed commit changed the content it had before, at version 1, its
// reverts naming the change, whose reverted_by names it in turn. A change
// reverted already answers 409 already_reverted with reverted_by in the
// details, one that has not landed 409 change_not_landed, a revert that
// changes nothing 400 nothing_to_land, and a file the default branch
// changed since 409 revert_conflict. A refusal leaves no branch and no
// change.
func (h *Hub) revertChange(w http.ResponseWriter, r *http.Request) {
	caller, target, ok := h.workspaceAs(w, r, "changes:write")
	if !ok || h.scripted(w, r, RouteRevert) {
		return
	}
	number, _ := strconv.ParseInt(r.PathValue("number"), 10, 64)
	h.mu.Lock()
	var orig Change
	c := h.changeOf(target.Slug, number)
	if c != nil {
		orig = *c
	}
	h.mu.Unlock()
	switch {
	case c == nil:
		h.fail(w, r, http.StatusNotFound, "change_not_found", "no such change")
		return
	case orig.RevertedBy != 0:
		h.failWith(w, r, http.StatusConflict, "already_reverted", fmt.Sprintf("the change is reverted by %s#%d", target.Slug, orig.RevertedBy),
			map[string]any{"reverted_by": orig.RevertedBy})
		return
	case orig.State != "landed":
		h.fail(w, r, http.StatusConflict, "change_not_landed", "the change is "+orig.State)
		return
	}
	repo := h.Repository(target.OrgSlug, target.Slug)
	if repo == nil {
		h.fail(w, r, http.StatusBadRequest, "target_not_found", "the workspace has no repository")
		return
	}
	head, err := resolveRef(repo.Dir(), "refs/heads/"+target.DefaultBranch)
	if err != nil {
		h.fail(w, r, http.StatusBadRequest, "target_not_found", "the workspace has no branch "+target.DefaultBranch)
		return
	}
	sha, name, err := revertCommit(repo.Dir(), head, orig.LandedSHA, "Revert "+orig.Ref)
	switch {
	case err != nil:
		h.fail(w, r, http.StatusInternalServerError, "internal", "building the revert: "+err.Error())
		return
	case name == "nothing_to_land":
		h.fail(w, r, http.StatusBadRequest, name, "the revert changes nothing on "+target.DefaultBranch)
		return
	case name != "":
		h.failWith(w, r, http.StatusConflict, name, "the revert does not apply to "+target.DefaultBranch, map[string]any{"conflict": nil})
		return
	}
	branch := "revert/" + strconv.FormatInt(number, 10)
	if _, err := runGit(repo.Dir(), nil, "", "update-ref", "refs/heads/"+branch, sha); err != nil {
		h.fail(w, r, http.StatusInternalServerError, "internal", "creating "+branch+": "+err.Error())
		return
	}
	h.mu.Lock()
	n := int64(len(h.changes[target.Slug]) + 1)
	rc := &Change{
		WorkspaceSlug: target.Slug, Number: n, Ref: target.Slug + "#" + strconv.FormatInt(n, 10), State: "open",
		Title: "Revert " + orig.Ref, Intent: "Reverts " + orig.Ref + ", which landed as " + orig.LandedSHA,
		Source: ChangeSource{WorkspaceSlug: target.Slug, Branch: branch}, Version: 1, HeadSHA: sha, Reverts: number,
	}
	h.changes[target.Slug] = append(h.changes[target.Slug], rc)
	h.detailsOf(rc).opener = caller.PAT()
	c.RevertedBy = n
	h.mu.Unlock()
	obj, err := h.changeObject(target, n, nil)
	if err != nil {
		h.fail(w, r, http.StatusInternalServerError, "internal", "reading the reverting change: "+err.Error())
		return
	}
	h.answer(w, r, http.StatusCreated, "", obj)
}

// revertCommit builds, in the bare repository gitDir, a commit on head
// whose tree is head's with every file the commit landed changed given the
// content it had in landed's parent, and returns it. A file head holds
// otherwise than landed left it is the refusal revert_conflict, a commit
// that would change nothing nothing_to_land; either builds nothing.
func revertCommit(gitDir, head, landed, message string) (sha, refusal string, err error) {
	parent, err := runGit(gitDir, nil, "", "rev-parse", landed+"^")
	if err != nil {
		return "", "", err
	}
	out, err := runGit(gitDir, nil, "", "diff", "--name-only", parent, landed)
	if err != nil {
		return "", "", err
	}
	var paths []string
	if out != "" {
		paths = strings.Split(out, "\n")
	}
	entry := func(rev, path string) (string, error) {
		return runGit(gitDir, nil, "", "ls-tree", rev, "--", path)
	}
	dir, err := os.MkdirTemp("", "hubtest-revert-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(dir)
	// The index is a file of its own, and the work tree, which a bare
	// repository lacks and no command here touches, an empty directory.
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index"), "GIT_WORK_TREE=" + dir}
	if _, err := runGit(gitDir, env, "", "read-tree", head); err != nil {
		return "", "", err
	}
	for _, path := range paths {
		now, err := entry(head, path)
		if err != nil {
			return "", "", err
		}
		left, err := entry(landed, path)
		if err != nil {
			return "", "", err
		}
		if now != left {
			return "", "revert_conflict", nil
		}
		before, err := entry(parent, path)
		if err != nil {
			return "", "", err
		}
		if before == "" {
			_, err = runGit(gitDir, env, "", "update-index", "--force-remove", "--", path)
		} else {
			// An entry of ls-tree is "<mode> blob <sha>\t<path>".
			fields := strings.Fields(strings.SplitN(before, "\t", 2)[0])
			_, err = runGit(gitDir, env, "", "update-index", "--add", "--cacheinfo", fields[0]+","+fields[2]+","+path)
		}
		if err != nil {
			return "", "", err
		}
	}
	tree, err := runGit(gitDir, env, "", "write-tree")
	if err != nil {
		return "", "", err
	}
	if was, err := runGit(gitDir, nil, "", "rev-parse", head+"^{tree}"); err != nil {
		return "", "", err
	} else if was == tree {
		return "", "nothing_to_land", nil
	}
	sha, err = runGit(gitDir, nil, "", "commit-tree", tree, "-p", head, "-m", message)
	return sha, "", err
}

// advanceDefault moves the default branch of the workspace slug to sha
// when sha is ahead of it, as the land of a reverting change built on the
// branch's head does; a branch that moved since is left as it is. The
// caller holds h.mu.
func (h *Hub) advanceDefault(slug, sha string) {
	ws, ok := h.workspaces[slug]
	if !ok {
		return
	}
	repo := h.repos["/git/"+ws.OrgSlug+"/"+slug+".git"]
	if repo == nil {
		return
	}
	branch := "refs/heads/" + ws.DefaultBranch
	if _, err := runGit(repo.Dir(), nil, "", "merge-base", "--is-ancestor", branch, sha); err != nil {
		return
	}
	_, _ = runGit(repo.Dir(), nil, "", "update-ref", branch, sha)
}
