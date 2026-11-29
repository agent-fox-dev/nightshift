package hub

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

// File reads the bytes of the file path of the workspace slug at the
// revision ref, a branch or a commit, with the worker credential. A path
// the revision does not hold answers 404 path_not_found.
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
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading %s of %s at %s: %w", path, slug, ref, err)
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
		if err := c.call(ctx, http.MethodGet, workspacePath(slug)+"/scm/tree?"+query.Encode(), &page); err != nil {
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
