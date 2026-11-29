package hub

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
)

// TreeEntry is one entry of a directory of a workspace's repository.
type TreeEntry struct {
	// Path is the entry's path in the repository, and Name its last
	// segment.
	Path string `json:"path"`
	Name string `json:"name"`
	// Type is blob, tree, symlink or commit.
	Type string `json:"type"`
	Mode string `json:"mode"`
	SHA  string `json:"sha"`
	Size int64  `json:"size"`
}

// maxFile is how many bytes of a file the client reads: what is read is
// held in memory, and nothing the daemon reads whole is that large.
const maxFile = 16 << 20

// File reads the bytes of the file path of the workspace slug at the
// revision ref, a branch or a commit, with the worker credential. A path
// the revision does not hold answers 404 path_not_found; a file of more
// than 16 MiB is an error.
func (c *Client) File(ctx context.Context, slug, ref, path string) ([]byte, error) {
	query := url.Values{"path": {path}, "ref": {ref}}
	req, err := c.NewRequest(ctx, http.MethodGet, workspacePath(slug)+"/scm/file?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(ctx, Worker, req)
	if err != nil {
		return nil, fmt.Errorf("reading %s of %s at %s: %w", path, slug, ref, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxFile+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s of %s at %s: %w", path, slug, ref, err)
	}
	if len(data) > maxFile {
		return nil, fmt.Errorf("reading %s of %s at %s: the file is larger than %d MiB", path, slug, ref, maxFile>>20)
	}
	return data, nil
}

// Tree lists the entries of the directory path, not those below them, of
// the workspace slug at the revision ref with the worker credential,
// reading every page of the hub's answer. A path the revision does not
// hold answers 404 path_not_found.
func (c *Client) Tree(ctx context.Context, slug, ref, path string) ([]TreeEntry, error) {
	var entries []TreeEntry
	cursor := ""
	for {
		query := url.Values{"path": {path}, "ref": {ref}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		var page struct {
			Items      []TreeEntry `json:"items"`
			NextCursor *string     `json:"next_cursor"`
		}
		if err := c.sendJSON(ctx, http.MethodGet, workspacePath(slug)+"/scm/tree?"+query.Encode(), nil, &page); err != nil {
			return nil, fmt.Errorf("listing %s of %s at %s: %w", path, slug, ref, err)
		}
		entries = append(entries, page.Items...)
		// A cursor the hub repeats would be read for ever.
		if page.NextCursor == nil || *page.NextCursor == "" || *page.NextCursor == cursor {
			return entries, nil
		}
		cursor = *page.NextCursor
	}
}

// CreateRef creates the branch name of the workspace slug at the commit
// sha, a full commit id the workspace's repository holds, with the worker
// credential. A branch that exists answers 409 ref_exists, a commit the
// repository lacks 404 ref_not_found.
func (c *Client) CreateRef(ctx context.Context, slug, name, sha string) error {
	body := struct {
		Name string `json:"name"`
		SHA  string `json:"sha"`
	}{name, sha}
	if err := c.sendJSON(ctx, http.MethodPost, workspacePath(slug)+"/scm/refs", body, nil); err != nil {
		return fmt.Errorf("creating the branch %s of %s at %s: %w", name, slug, sha, err)
	}
	return nil
}

// Commit makes one commit with message that puts files, by their path in
// the repository, on the branch of the workspace slug, with the worker
// credential. A branch that does not exist is created at baseRef. The
// files are sent as they are, byte for byte.
func (c *Client) Commit(ctx context.Context, slug, branch, baseRef, message string, files map[string][]byte) error {
	type operation struct {
		Op            string `json:"op"`
		Path          string `json:"path"`
		ContentBase64 string `json:"content_base64"`
	}
	body := struct {
		Branch     string      `json:"branch"`
		BaseRef    string      `json:"base_ref,omitempty"`
		Message    string      `json:"message"`
		Operations []operation `json:"operations"`
	}{Branch: branch, BaseRef: baseRef, Message: message, Operations: []operation{}}
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		body.Operations = append(body.Operations, operation{Op: "put", Path: path, ContentBase64: base64.StdEncoding.EncodeToString(files[path])})
	}
	if err := c.sendJSON(ctx, http.MethodPost, workspacePath(slug)+"/scm/commits", body, nil); err != nil {
		return fmt.Errorf("committing to the branch %s of %s: %w", branch, slug, err)
	}
	return nil
}

// DiffFile is one file a diff of two revisions changes.
type DiffFile struct {
	Path    string `json:"path"`
	OldPath string `json:"old_path"`
	// Status is added, modified, deleted, renamed, copied or
	// type_changed.
	Status     string `json:"status"`
	Insertions int    `json:"insertions"`
	Deletions  int    `json:"deletions"`
	Binary     bool   `json:"binary"`
	// Patch is the file's hunks.
	Patch string `json:"patch"`
}

// Diff is what the hub answers for the diff of two revisions.
type Diff struct {
	BaseSHA      string     `json:"base_sha"`
	HeadSHA      string     `json:"head_sha"`
	MergeBaseSHA string     `json:"merge_base_sha"`
	Files        []DiffFile `json:"files"`
	Truncated    bool       `json:"truncated"`
}

// Diff reads the files the revision head of the workspace slug changes
// against its merge base with the revision base, each with its patch,
// with the worker credential: what a branch adds to the branch it left,
// whatever the latter gained since. A revision the workspace lacks answers
// 404 ref_not_found.
func (c *Client) Diff(ctx context.Context, slug, base, head string) (Diff, error) {
	query := url.Values{"base": {base}, "head": {head}, "mode": {"merge_base"}}
	var d Diff
	if err := c.sendJSON(ctx, http.MethodGet, workspacePath(slug)+"/scm/diff?"+query.Encode(), nil, &d); err != nil {
		return Diff{}, fmt.Errorf("reading the diff of %s against %s of %s: %w", head, base, slug, err)
	}
	return d, nil
}
