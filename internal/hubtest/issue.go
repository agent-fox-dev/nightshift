package hubtest

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// CommentsPerPage is how many comments one page of an issue's comments
// holds, on the issue route and on the comments route.
const CommentsPerPage = 100

// Issue is an issue of a workspace's forge as the hub's forge reads answer
// it. AddIssue fills the empty members with their defaults.
type Issue struct {
	Number int64
	Title  string
	Body   string
	Labels []string
	// IsPR makes the number a pull request's.
	IsPR bool
	// URL is the issue's page on the forge;
	// https://forge.example/<org>/<slug>/issues/<number> when empty.
	URL string
	// Comments are the issue's comments, oldest first. When nil,
	// CommentCount comments are made up: "comment 1" to "comment <n>",
	// by "commenter", a minute apart.
	Comments     []Comment
	CommentCount int
	// CommentsError, when set, is the comments_error the issue route
	// answers, with no comments, as Parley does when it read the issue but
	// not its comments.
	CommentsError *ErrorAnswer
	// Error, when set, is the error the issue route answers.
	Error *ErrorAnswer
	// PageError answers the comments page of that number, counted from 1,
	// with an error; page 1 is the one the issue route carries, so an error
	// there is answered to the comments route only.
	PageError map[int]*ErrorAnswer
}

// Comment is a comment of an issue.
type Comment struct {
	Body, Author string
	// CreatedAt is an RFC 3339 time.
	CreatedAt string
}

// commentEpoch is the time of the first made-up comment.
var commentEpoch = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

// AddIssue gives the workspace slug, which AddWorkspace added, the issue
// is, replacing one of the same number. An issue the hub was not given is
// answered 404 forge_not_found.
func (h *Hub) AddIssue(slug string, is Issue) {
	if is.Comments == nil {
		for n := range is.CommentCount {
			is.Comments = append(is.Comments, Comment{
				Body: fmt.Sprintf("comment %d", n+1), Author: "commenter",
				CreatedAt: commentEpoch.Add(time.Duration(n) * time.Minute).Format(time.RFC3339),
			})
		}
	}
	is.Labels = slices.Clone(is.Labels)
	is.Comments = slices.Clone(is.Comments)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.issues == nil {
		h.issues = map[string]map[int64]*Issue{}
	}
	if h.issues[slug] == nil {
		h.issues[slug] = map[int64]*Issue{}
	}
	h.issues[slug][is.Number] = &is
}

// issueOf is a copy of the issue of the request's path, its URL filled
// in, or false once the answer is written.
func (h *Hub) issueOf(w http.ResponseWriter, r *http.Request) (Issue, bool) {
	ws, _, ok := h.readableWorkspace(w, r, "forge:read", "forge:write")
	if !ok {
		return Issue{}, false
	}
	number, err := strconv.ParseInt(r.PathValue("number"), 10, 64)
	if err != nil || number < 1 {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "the issue number must be a positive integer")
		return Issue{}, false
	}
	h.mu.Lock()
	stored, known := h.issues[ws.Slug][number]
	var is Issue
	if known {
		is = *stored
	}
	h.mu.Unlock()
	if !known {
		h.fail(w, r, http.StatusNotFound, "forge_not_found", "the forge answered 404: 404 Not Found")
		return Issue{}, false
	}
	if is.URL == "" {
		is.URL = fmt.Sprintf("https://forge.example/%s/%s/issues/%d", ws.OrgSlug, ws.Slug, is.Number)
	}
	return is, true
}

// commentPage is page n, from 1, of the issue's comments, with the cursor
// of the next page or nil after the last.
func commentPage(is Issue, n int) ([]map[string]any, any) {
	start := min((n-1)*CommentsPerPage, len(is.Comments))
	end := min(start+CommentsPerPage, len(is.Comments))
	items := []map[string]any{}
	for i, c := range is.Comments[start:end] {
		id := start + i + 1
		items = append(items, map[string]any{
			"id": id, "body": c.Body, "author": map[string]any{"login": c.Author},
			"created_at": c.CreatedAt, "updated_at": c.CreatedAt,
			"url": fmt.Sprintf("%s#issuecomment-%d", is.URL, id),
		})
	}
	var next any
	if end < len(is.Comments) {
		next = "page-" + strconv.Itoa(n+1)
	}
	return items, next
}

func (h *Hub) getIssue(w http.ResponseWriter, r *http.Request) {
	is, ok := h.issueOf(w, r)
	if !ok {
		return
	}
	if is.Error != nil {
		h.fail(w, r, is.Error.Status, is.Error.Name, is.Error.Message)
		return
	}
	labels := is.Labels
	if labels == nil {
		labels = []string{}
	}
	body := map[string]any{
		"issue": map[string]any{
			"number": is.Number, "title": is.Title, "body": is.Body, "state": "open", "url": is.URL,
			"author": map[string]any{"login": "reporter"}, "labels": labels,
			"created_at": commentEpoch.Format(time.RFC3339), "updated_at": commentEpoch.Format(time.RFC3339),
			"closed_at": nil, "is_pr": is.IsPR,
		},
		"comments": []map[string]any{}, "comments_next_cursor": nil, "comments_error": nil,
	}
	if e := is.CommentsError; e != nil {
		body["comments_error"] = map[string]any{"error_type": e.Name, "message": e.Message}
	} else {
		body["comments"], body["comments_next_cursor"] = commentPage(is, 1)
	}
	h.answer(w, r, http.StatusOK, "", body)
}

func (h *Hub) getIssueComments(w http.ResponseWriter, r *http.Request) {
	is, ok := h.issueOf(w, r)
	if !ok {
		return
	}
	page := 1
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		n, err := strconv.Atoi(strings.TrimPrefix(cursor, "page-"))
		if !strings.HasPrefix(cursor, "page-") || err != nil || n < 2 {
			h.fail(w, r, http.StatusBadRequest, "invalid_cursor", "the cursor was not given by this hub")
			return
		}
		page = n
	}
	if e := is.PageError[page]; e != nil {
		h.fail(w, r, e.Status, e.Name, e.Message)
		return
	}
	items, next := commentPage(is, page)
	h.answer(w, r, http.StatusOK, "", map[string]any{"items": items, "next_cursor": next})
}
