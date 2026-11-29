package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The states a change is set to with SetChangeState.
const (
	ChangeDraft = "draft"
	ChangeOpen  = "open"
)

// The members a read of a change may ask for beside the change itself.
const (
	IncludeVersions = "versions"
	IncludeOverlaps = "overlaps"
	IncludeChecks   = "checks"
)

// Landing is the hub's evaluation of a change's current version against
// the landing policy of its workspace.
type Landing struct {
	// Status is ready, pending or blocked.
	Status       string        `json:"status"`
	Reason       string        `json:"reason"`
	Requirements []Requirement `json:"requirements"`
}

// ChangeVersion is one head the source branch of a change has had.
type ChangeVersion struct {
	Number    int    `json:"number"`
	HeadSHA   string `json:"head_sha"`
	BaseSHA   string `json:"base_sha"`
	Kind      string `json:"kind"`
	CreatedAt string `json:"created_at"`
}

// Overlap is another draft or open change with the same target branch
// that changes a file this change changes too.
type Overlap struct {
	Change Change `json:"change"`
	// Paths are the first 100 files the two have in common, of Count.
	Paths          []string `json:"paths"`
	PathsTruncated bool     `json:"paths_truncated"`
	Count          int      `json:"count"`
}

// ChangeCheck is a check result that applies to a change's current
// version: the one reported on that version, else the newest reported on
// an earlier one, which Version names.
type ChangeCheck struct {
	Name    string `json:"name"`
	Version int    `json:"version"`
	// Status is pending, passed or failed.
	Status  string `json:"status"`
	Summary string `json:"summary"`
}

// Landed is how a change that landed did.
type Landed struct {
	SHA    string `json:"sha"`
	At     string `json:"at"`
	LandID string `json:"land_id"`
}

// changePath is the path of the change number of the workspace slug.
func changePath(slug string, number int64) string {
	return workspacePath(slug) + "/changes/" + strconv.FormatInt(number, 10)
}

// Change reads the change number of the workspace slug with the worker
// credential: its state, its current version with its heads and paths,
// and what the policy asks of it. Each of include, IncludeVersions and
// IncludeOverlaps, adds that member to the answer.
func (c *Client) Change(ctx context.Context, slug string, number int64, include ...string) (Change, error) {
	path := changePath(slug, number)
	if len(include) > 0 {
		path += "?include=" + url.QueryEscape(strings.Join(include, ","))
	}
	var ch Change
	if err := c.sendJSON(ctx, http.MethodGet, path, nil, &ch); err != nil {
		return Change{}, fmt.Errorf("reading the change %d of %s: %w", number, slug, err)
	}
	return ch, nil
}

// SetChangeState sets the change number of the workspace slug to state
// with the worker credential: ChangeOpen marks a draft ready, which the
// hub refuses for a change without an intent, and ChangeDraft turns it
// back. It returns the change as it is then.
func (c *Client) SetChangeState(ctx context.Context, slug string, number int64, state string) (Change, error) {
	body := struct {
		State string `json:"state"`
	}{state}
	var ch Change
	if err := c.sendJSON(ctx, http.MethodPatch, changePath(slug, number), body, &ch); err != nil {
		return Change{}, fmt.Errorf("setting the change %d of %s %s: %w", number, slug, state, err)
	}
	return ch, nil
}

// Revert asks the hub, with the worker credential and no body, to revert
// the landed change number of the workspace slug, and returns the
// reverting change it opened. A change reverted already answers 409
// already_reverted, whose details name the reverting change in
// reverted_by.
func (c *Client) Revert(ctx context.Context, slug string, number int64) (Change, error) {
	var ch Change
	if err := c.sendJSON(ctx, http.MethodPost, changePath(slug, number)+"/revert", nil, &ch); err != nil {
		return Change{}, fmt.Errorf("reverting the change %d of %s: %w", number, slug, err)
	}
	return ch, nil
}

// The results a check is reported with.
const (
	CheckPassed = "passed"
	CheckFailed = "failed"
)

// ReportCheck reports the result of the check name for the version of the
// change number of the workspace slug with the worker credential: its
// status, CheckPassed or CheckFailed, and a summary of at most 2,000
// characters. The hub holds one result for each version and name; a
// report replaces the earlier one whole.
func (c *Client) ReportCheck(ctx context.Context, slug string, number int64, name, status string, version int, summary string) error {
	body := struct {
		Status  string `json:"status"`
		Version int    `json:"version"`
		Summary string `json:"summary"`
	}{status, version, summary}
	path := changePath(slug, number) + "/checks/" + url.PathEscape(name)
	if err := c.sendJSON(ctx, http.MethodPut, path, body, nil); err != nil {
		return fmt.Errorf("reporting the check %s for version %d of the change %d of %s: %w", name, version, number, slug, err)
	}
	return nil
}

// maxDiff is how many bytes of a diff the client reads: what is read is
// held in memory. The hub cuts a patch at 8 MiB.
const maxDiff = 9 << 20

// ChangeDiff reads the diff of the version of the change number of the
// workspace slug against that version's base, as a patch, with the worker
// credential. truncated is whether the hub cut the patch at its limit, or
// the client at its own of 9 MiB; a version the change does not have
// answers 404 not_found.
func (c *Client) ChangeDiff(ctx context.Context, slug string, number int64, version int) (text string, truncated bool, err error) {
	query := url.Values{"version": {strconv.Itoa(version)}, "format": {"patch"}}
	req, err := c.NewRequest(ctx, http.MethodGet, changePath(slug, number)+"/diff?"+query.Encode(), nil)
	if err != nil {
		return "", false, err
	}
	resp, err := c.Do(ctx, Worker, req)
	if err != nil {
		return "", false, fmt.Errorf("reading the diff of version %d of the change %d of %s: %w", version, number, slug, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDiff+1))
	if err != nil {
		return "", false, fmt.Errorf("reading the diff of version %d of the change %d of %s: %w", version, number, slug, err)
	}
	truncated = resp.Header.Get("X-Parley-Truncated") == "true"
	if len(data) > maxDiff {
		data, truncated = data[:maxDiff], true
	}
	return string(data), truncated, nil
}

// LandBody is the body of a land request: the version to land and the
// agent session it comes from, left out when empty. It has no member for
// the hub's override or stack, so that no land nightshift asks for can
// carry either: nightshift never lands over the policy, nor a stack.
type LandBody struct {
	ExpectedVersion int    `json:"expected_version"`
	SessionID       string `json:"session_id,omitempty"`
}

// The statuses of a land attempt.
const (
	AttemptRunning  = "running"
	AttemptLanded   = "landed"
	AttemptConflict = "conflict"
	AttemptBlocked  = "blocked"
	AttemptFailed   = "failed"
)

// LandAttempt is the part of Parley's land attempt nightshift reads.
type LandAttempt struct {
	ID string `json:"id"`
	// Status is running, landed, conflict, blocked or failed.
	Status    string `json:"status"`
	LandedSHA string `json:"landed_sha"`
	// Noop says that the change's commits were on the target already.
	Noop     bool            `json:"noop"`
	Conflict *ConflictReport `json:"conflict"`
	Blocked  *LandBlocked    `json:"blocked"`
	// Error is why a failed attempt failed: contention, timeout,
	// origin_rejected or internal.
	Error     string `json:"error"`
	SessionID string `json:"session_id"`
}

// LandBlocked is what kept a land attempt from landing under the policy.
type LandBlocked struct {
	Change int64 `json:"change"`
	// Status is pending, while a requirement is not met yet, or blocked.
	Status       string        `json:"status"`
	Requirements []Requirement `json:"requirements"`
}

// ConflictReport is the hub's account of a commit of a change that did
// not apply on the target's head.
type ConflictReport struct {
	TargetSHA string `json:"target_sha"`
	HeadSHA   string `json:"head_sha"`
	BaseSHA   string `json:"base_sha"`
	// CommitSHA is the first commit that did not apply.
	CommitSHA     string         `json:"commit_sha"`
	Files         []ConflictFile `json:"files"`
	LandedChanges []LandedChange `json:"landed_changes"`
	Change        *int64         `json:"change"`
}

// ConflictFile is one file of a conflict, with the landed changes that
// touched it.
type ConflictFile struct {
	Path string `json:"path"`
	// Kind is content, add_add, modify_delete, delete_modify, rename,
	// mode, binary or submodule.
	Kind     string  `json:"kind"`
	LandedBy []int64 `json:"landed_by"`
}

// LandedChange is a change that landed on the target since the
// conflicting change left it.
type LandedChange struct {
	Number    int64  `json:"number"`
	Title     string `json:"title"`
	LandedSHA string `json:"landed_sha"`
	SessionID string `json:"session_id"`
}

// LandAnswer is the hub's answer to a land request: its status, the
// attempt, from the body or from the error's details, and for a refusal
// the error's name and message.
type LandAnswer struct {
	Status    int
	Attempt   LandAttempt
	ErrorType string
	Message   string
}

// Land asks the hub, with the worker credential, to land the change
// number of the workspace slug as body says, waiting at most wait seconds
// for the attempt to end. Every answer of the hub, a refusal included, is
// a LandAnswer; the error is for a request the hub did not answer.
func (c *Client) Land(ctx context.Context, slug string, number int64, body LandBody, wait int) (LandAnswer, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return LandAnswer{}, err
	}
	path := changePath(slug, number) + "/land?wait=" + strconv.Itoa(wait)
	req, err := c.NewRequest(ctx, http.MethodPost, path, bytes.NewReader(data))
	if err != nil {
		return LandAnswer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(ctx, Worker, req)
	var he *Error
	switch {
	case errors.As(err, &he):
		answer := LandAnswer{Status: he.Status, ErrorType: he.ErrorType, Message: he.Message}
		if answer.ErrorType == "" {
			answer.ErrorType = he.Code
		}
		// A refusal that carries no attempt has details of another shape,
		// or none; it is still the hub's answer.
		_ = json.Unmarshal(he.Details, &answer.Attempt)
		return answer, nil
	case err != nil:
		return LandAnswer{}, fmt.Errorf("landing the change %d of %s: %w", number, slug, err)
	}
	defer resp.Body.Close()
	answer := LandAnswer{Status: resp.StatusCode}
	if err := json.NewDecoder(resp.Body).Decode(&answer.Attempt); err != nil {
		return LandAnswer{}, fmt.Errorf("landing the change %d of %s: decoding the attempt: %w", number, slug, err)
	}
	return answer, nil
}

// LandAttempt reads the land attempt id of the workspace slug with the
// worker credential. An attempt the hub does not hold answers 404
// land_not_found.
func (c *Client) LandAttempt(ctx context.Context, slug, id string) (LandAttempt, error) {
	var a LandAttempt
	if err := c.sendJSON(ctx, http.MethodGet, workspacePath(slug)+"/lands/"+url.PathEscape(id), nil, &a); err != nil {
		return LandAttempt{}, fmt.Errorf("reading the land attempt %s of %s: %w", id, slug, err)
	}
	return a, nil
}

// The verdicts of an approval.
const (
	VerdictApprove = "approve"
	VerdictReject  = "reject"
)

// Verdict records the verdict, VerdictApprove or VerdictReject, on the
// version of the change number of the workspace slug with the approver
// credential, and with no other: a verdict counts only from a credential
// that created no version of the change, which the worker's did. The
// comment, of at most 16,000 characters, is left out when empty. A second
// verdict of the credential on the version replaces the first.
func (c *Client) Verdict(ctx context.Context, slug string, number int64, verdict string, version int, comment string) error {
	body := struct {
		Verdict string `json:"verdict"`
		Comment string `json:"comment,omitempty"`
		Version int    `json:"version"`
	}{verdict, comment, version}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := c.NewRequest(ctx, http.MethodPost, changePath(slug, number)+"/approvals", bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(ctx, Approver, req)
	if err != nil {
		return fmt.Errorf("recording the verdict %s on version %d of the change %d of %s: %w", verdict, version, number, slug, err)
	}
	resp.Body.Close()
	return nil
}
