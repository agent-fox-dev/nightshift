package hub

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

// User is a forge user as the hub's forge reads name one.
type User struct {
	Login string `json:"login"`
}

// Issue is the part of an issue of the workspace's forge nightshift reads.
type Issue struct {
	Number int64    `json:"number"`
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	State  string   `json:"state"`
	URL    string   `json:"url"`
	Author User     `json:"author"`
	Labels []string `json:"labels"`
	// IsPR is true for a number that is a pull request's.
	IsPR bool `json:"is_pr"`
}

// IssueComment is a comment of an issue.
type IssueComment struct {
	Body      string `json:"body"`
	Author    User   `json:"author"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	URL       string `json:"url"`
}

// ForgeError is an error of the forge the hub reports beside an answer
// it could give in part.
type ForgeError struct {
	ErrorType string `json:"error_type"`
	Message   string `json:"message"`
}

// IssueThread is the hub's answer for one issue: the issue, the first page
// of its comments, oldest first, and the cursor of the next page.
type IssueThread struct {
	Issue    Issue          `json:"issue"`
	Comments []IssueComment `json:"comments"`
	// CommentsNextCursor is nil after the last page.
	CommentsNextCursor *string `json:"comments_next_cursor"`
	// CommentsError is set when the hub read the issue but not its
	// comments.
	CommentsError *ForgeError `json:"comments_error"`
}

// CommentPage is a page of an issue's comments, oldest first.
type CommentPage struct {
	Items []IssueComment `json:"items"`
	// NextCursor is nil after the last page.
	NextCursor *string `json:"next_cursor"`
}

func issuePath(slug string, number int64) string {
	return workspacePath(slug) + "/issues/" + strconv.FormatInt(number, 10)
}

// Issue reads the issue number of the workspace slug's forge with the
// first page of its comments, with the worker credential. An answer of the
// hub is a *Error in the returned error; a hub that gave no answer is not.
func (c *Client) Issue(ctx context.Context, slug string, number int64) (IssueThread, error) {
	var th IssueThread
	if err := c.call(ctx, http.MethodGet, issuePath(slug, number), &th); err != nil {
		return IssueThread{}, fmt.Errorf("reading the issue #%d of %s: %w", number, slug, err)
	}
	return th, nil
}

// IssueComments reads the page of the issue number's comments that cursor,
// a cursor the hub gave, names, with the worker credential. Errors are as
// Issue's.
func (c *Client) IssueComments(ctx context.Context, slug string, number int64, cursor string) (CommentPage, error) {
	var page CommentPage
	path := issuePath(slug, number) + "/comments?cursor=" + url.QueryEscape(cursor)
	if err := c.call(ctx, http.MethodGet, path, &page); err != nil {
		return CommentPage{}, fmt.Errorf("reading the comments of the issue #%d of %s: %w", number, slug, err)
	}
	return page, nil
}
