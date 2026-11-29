package hubtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The routes of a land and of its attempt, which SetError scripts too.
const (
	RouteLand        = "POST /api/v1/workspaces/{slug}/changes/{number}/land"
	RouteLandAttempt = "GET /api/v1/workspaces/{slug}/lands/{id}"
	RouteApprovals   = "POST /api/v1/workspaces/{slug}/changes/{number}/approvals"
)

// Attempt is a land attempt as the hub answers it.
type Attempt struct {
	// ID is given one by the hub when empty.
	ID string
	// Status is running, landed, conflict, blocked or failed.
	Status string
	// LandedSHA is the commit a landed attempt landed as; the head of the
	// change's current version when empty.
	LandedSHA string
	Noop      bool
	Conflict  *ConflictReport
	Blocked   *Blocked
	// Error is why a failed attempt failed: contention, timeout,
	// origin_rejected or internal.
	Error string
}

// Blocked is what kept an attempt from landing under the policy.
type Blocked struct {
	// Change is the change's number; the land's change when 0.
	Change int64
	// Status is pending or blocked.
	Status       string
	Requirements []Required
}

// Required is one requirement of a landing as the hub answers it: what the
// rule Rule asks of a change, Approvals approvals and the checks Checks,
// with what the change has of it.
type Required struct {
	Rule      string
	Paths     []string
	Approvals int
	Counted   int
	Approvers []string
	Checks    []RequiredCheck
	Block     bool
	Satisfied bool
}

// RequiredCheck is a check a requirement asks for, with its status:
// pending, passed or failed.
type RequiredCheck struct {
	Name, Status string
}

// ConflictReport is the account of a commit of a change that did not
// apply on the target's head.
type ConflictReport struct {
	TargetSHA, HeadSHA, BaseSHA, CommitSHA string
	Files                                  []ConflictFile
	LandedChanges                          []LandedChange
	// Change is the conflicting change's number; the land's change when 0.
	Change int64
}

// ConflictFile is one file of a conflict, with the landed changes that
// touched it.
type ConflictFile struct {
	Path, Kind string
	LandedBy   []int64
}

// LandedChange is a change that landed and touched a conflicting file.
type LandedChange struct {
	Number                      int64
	Title, LandedSHA, SessionID string
}

// LandAnswer is one answer ScriptLand gives a land request.
type LandAnswer struct {
	// Status is the answer's status; Name and Message make the error of
	// one of 400 or more.
	Status        int
	Name, Message string
	// Attempt is the attempt the answer carries, in its body or in the
	// error's details; nil for none.
	Attempt *Attempt
	// Then is what the reads of the attempt answer, in order, the last
	// one repeated; the attempt as answered when empty.
	Then []Attempt
	// LandingReason, when set, is what the change answers as its
	// landing's reason from this answer on.
	LandingReason string
	// Hold, when set, holds the answer until it is closed; a request
	// whose client gives up meanwhile gets no answer.
	Hold <-chan struct{}
}

// Approval is a verdict recorded for a version of a change.
type Approval struct {
	// Credential is the token the verdict was recorded with.
	Credential string
	// Verdict is approve or reject.
	Verdict string
	Comment string
	Version int
}

// landState is the hub's land attempts and the answers scripted for land
// requests. It is guarded by Hub.mu.
type landState struct {
	// scripts are the answers left for the land requests of each change,
	// by changeKey.
	scripts map[string][]LandAnswer
	// attempts are the attempts the hub answered, by id.
	attempts map[string]*heldAttempt
	next     int
}

// heldAttempt is an attempt with what its reads answer next.
type heldAttempt struct {
	slug    string
	number  int64
	attempt Attempt
	then    []Attempt
}

func changeKey(slug string, number int64) string { return slug + "#" + strconv.FormatInt(number, 10) }

// ScriptLand makes the land requests of the change number of the
// workspace slug answer answers, one each, in order, in place of what the
// hub works out; once they are used up, the hub works the answer out
// again. A scripted 400 unknown_session answers a request whose body
// carries a session id alone, and is passed over for one that carries
// none. An attempt that lands, as answered or as read, lands the change.
// The change need not exist.
func (h *Hub) ScriptLand(slug string, number int64, answers ...LandAnswer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lands.scripts == nil {
		h.lands.scripts = map[string][]LandAnswer{}
	}
	key := changeKey(slug, number)
	for _, a := range answers {
		if a.Attempt != nil {
			copied := *a.Attempt
			a.Attempt = &copied
		}
		a.Then = slices.Clone(a.Then)
		h.lands.scripts[key] = append(h.lands.scripts[key], a)
	}
}

// LandRequests is every land request of the change number of the
// workspace slug the hub saw, in order, with its bearer, query and body.
func (h *Hub) LandRequests(slug string, number int64) []Request {
	path := "/api/v1/workspaces/" + slug + "/changes/" + strconv.FormatInt(number, 10) + "/land"
	var out []Request
	for _, r := range h.Requests() {
		if r.Method == http.MethodPost && r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

// Approvals is the verdicts recorded for the change number of the
// workspace slug, in order: one for each credential and version, a
// replacement in the place of the verdict it replaced.
func (h *Hub) Approvals(slug string, number int64) []Approval {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.changeOf(slug, number)
	if c == nil {
		return nil
	}
	return slices.Clone(h.detailsOf(c).approvals)
}

// SetLanded lands the change number of the workspace slug, a draft or an
// open one, as the commit sha, as a land asked for by another client
// would: the change answers the state landed with sha as its landed
// commit.
func (h *Hub) SetLanded(slug string, number int64, sha string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lands.next++
	h.settle(slug, number, Attempt{ID: fmt.Sprintf("land-%d", h.lands.next), Status: "landed", LandedSHA: sha})
}

// LandOnDefault lands the change number of the workspace slug, a draft
// or an open one, as SetLanded does, at a commit of the workspace's
// default branch, which it moves there as a land does: the head of the
// change's current version when the branch is an ancestor of it, else a
// commit on top of the branch with that head's tree. It returns the
// commit, which a clone of the workspace fetches with its branch.
func (h *Hub) LandOnDefault(t testing.TB, slug string, number int64) string {
	t.Helper()
	h.mu.Lock()
	target, ok := h.workspaces[slug]
	h.mu.Unlock()
	if !ok {
		t.Fatalf("hubtest: no workspace %s", slug)
	}
	// The head is kept in the target's repository, as a read of the change
	// keeps it.
	if err := h.keepVersions(*target, number); err != nil {
		t.Fatalf("hubtest: keeping the versions of %s#%d: %v", slug, number, err)
	}
	c, ok := h.Change(slug, number)
	repo := h.Repository(target.OrgSlug, slug)
	if !ok || repo == nil {
		t.Fatalf("hubtest: no change %s#%d with a repository", slug, number)
	}
	branch := "refs/heads/" + target.DefaultBranch
	sha := c.HeadSHA
	if _, err := runGit(repo.Dir(), nil, "", "merge-base", "--is-ancestor", branch, sha); err != nil {
		if sha, err = runGit(repo.Dir(), nil, "", "commit-tree", sha+"^{tree}", "-p", branch, "-m", "Land "+c.Ref); err != nil {
			t.Fatalf("hubtest: landing %s#%d: %v", slug, number, err)
		}
	}
	if _, err := runGit(repo.Dir(), nil, "", "update-ref", branch, sha); err != nil {
		t.Fatalf("hubtest: moving %s of %s: %v", branch, slug, err)
	}
	h.SetLanded(slug, number, sha)
	h.moved(slug, "push", "")
	return sha
}

// SetVersionCreator makes credential, a token's text, the creator of the
// version of the change number of the workspace slug: a verdict of that
// credential counts for no version from it on. A version a test made
// with AddCommit or AddCommitTo is the change's opener's unless set.
func (h *Hub) SetVersionCreator(slug string, number int64, version int, credential string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.changeOf(slug, number); c != nil {
		h.detailsOf(c).setCreator(version, credential)
	}
}

// applying is, for each check name, the result that applies to the
// version: the one reported on it, else the newest one reported on an
// earlier version, by name.
func (d *changeDetails) applying(version int) []Check {
	newest := map[string]Check{}
	for _, c := range d.checks {
		if c.Version > version {
			continue
		}
		if old, ok := newest[c.Name]; !ok || c.Version > old.Version {
			newest[c.Name] = c
		}
	}
	out := make([]Check, 0, len(newest))
	for _, c := range newest {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b Check) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// evaluate is what the workspace's stored policy asks of the current
// version of the change c, and what the version has of it: the landing's
// status, ready, pending or blocked, and its requirements. A check counts
// as its result on the version, or, for a requirement without fresh
// checks, as the newest result on an earlier one; an approval counts when
// it was recorded for the version with a credential that created none of
// the versions up to it. The caller holds h.mu.
func (h *Hub) evaluate(slug string, c *Change, d *changeDetails) (string, []Required) {
	paths := d.paths
	if len(paths) > maxChangePaths {
		paths = paths[:maxChangePaths]
	}
	if len(paths) == 0 {
		return "ready", nil
	}
	creators := map[string]bool{}
	for v := 1; v <= c.Version; v++ {
		creators[d.creator(v)] = true
	}
	var approvers []string
	for _, a := range d.approvals {
		if a.Version == c.Version && a.Verdict == "approve" && !creators[a.Credential] && !slices.Contains(approvers, a.Credential) {
			approvers = append(approvers, a.Credential)
		}
	}
	applying := d.applying(c.Version)
	st := h.policyOf(slug)
	status := "ready"
	var out []Required
	for _, req := range selectRequirements(clonePolicy(st.policy), slices.Clone(st.evaluation), paths) {
		r := Required{Rule: req.Rule, Paths: req.paths, Approvals: req.Approvals, Counted: len(approvers), Block: req.Block}
		if len(r.Paths) > maxRequirementPaths {
			r.Paths = r.Paths[:maxRequirementPaths]
		}
		checked := true
		for _, name := range req.checks {
			check := RequiredCheck{Name: name, Status: "pending"}
			for _, result := range applying {
				if result.Name == name && (!req.fresh || result.Version == c.Version) {
					check.Status = result.Status
				}
			}
			checked = checked && check.Status == "passed"
			r.Checks = append(r.Checks, check)
		}
		r.Satisfied = !r.Block && checked && r.Counted >= r.Approvals
		switch {
		case r.Block:
			status = "blocked"
		case !r.Satisfied && status == "ready":
			status = "pending"
		}
		out = append(out, r)
	}
	return status, out
}

// object is the requirement as Parley answers it.
func (r Required) object() map[string]any {
	checks := []map[string]string{}
	for _, c := range r.Checks {
		checks = append(checks, map[string]string{"name": c.Name, "status": c.Status})
	}
	return map[string]any{
		"rule": r.Rule, "paths": orEmpty(r.Paths),
		"approvals": map[string]any{"required": r.Approvals, "counted": r.Counted, "approvers": orEmpty(r.Approvers)},
		"checks":    checks, "block": r.Block, "satisfied": r.Satisfied,
	}
}

// object is the attempt as Parley answers it, for a land of the change
// number of the workspace slug.
func (a Attempt) object(slug string, number int64) map[string]any {
	var landedSHA, conflict, blocked, failure any
	if a.LandedSHA != "" {
		landedSHA = a.LandedSHA
	}
	if a.Error != "" {
		failure = a.Error
	}
	if b := a.Blocked; b != nil {
		reqs := []map[string]any{}
		for _, r := range b.Requirements {
			reqs = append(reqs, r.object())
		}
		change := b.Change
		if change == 0 {
			change = number
		}
		blocked = map[string]any{"change": change, "status": b.Status, "requirements": reqs}
	}
	if r := a.Conflict; r != nil {
		files := []map[string]any{}
		for _, f := range r.Files {
			files = append(files, map[string]any{"path": f.Path, "kind": f.Kind, "base": nil, "ours": nil, "theirs": nil,
				"landed_by": orEmptyOf(f.LandedBy)})
		}
		landed := []map[string]any{}
		for _, l := range r.LandedChanges {
			var session any
			if l.SessionID != "" {
				session = l.SessionID
			}
			landed = append(landed, map[string]any{"number": l.Number, "title": l.Title, "landed_sha": l.LandedSHA, "session_id": session})
		}
		change := r.Change
		if change == 0 {
			change = number
		}
		conflict = map[string]any{"target_sha": r.TargetSHA, "head_sha": r.HeadSHA, "base_sha": r.BaseSHA, "commit_sha": r.CommitSHA,
			"files": files, "landed_changes": landed, "change": change}
	}
	return map[string]any{
		"id": a.ID, "workspace_slug": slug, "changes": []int64{number}, "status": a.Status, "trigger": "api",
		"landed_sha": landedSHA, "noop": a.Noop, "conflict": conflict, "blocked": blocked, "error": failure, "override": nil,
	}
}

func orEmptyOf[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// hold keeps the attempt a of a land of the change number of slug, with
// what its reads answer, giving it an id when it has none, and lands the
// change when a landed. It returns the attempt as kept. The caller holds
// h.mu.
func (h *Hub) hold(slug string, number int64, a Attempt, then []Attempt) Attempt {
	if a.ID == "" {
		h.lands.next++
		a.ID = fmt.Sprintf("land-%d", h.lands.next)
	}
	a = h.settle(slug, number, a)
	if h.lands.attempts == nil {
		h.lands.attempts = map[string]*heldAttempt{}
	}
	h.lands.attempts[a.ID] = &heldAttempt{slug: slug, number: number, attempt: a, then: then}
	return a
}

// settle lands the change number of slug, a draft or open one, when the
// attempt a landed, as the head of its current version unless a names
// another commit, and returns a with the commit it landed as; a reverting
// change moves the default branch to it. The caller holds h.mu.
func (h *Hub) settle(slug string, number int64, a Attempt) Attempt {
	if a.Status != "landed" {
		return a
	}
	c := h.changeOf(slug, number)
	if c == nil {
		return a
	}
	if a.LandedSHA == "" {
		a.LandedSHA = c.HeadSHA
	}
	if c.State == "draft" || c.State == "open" {
		c.State, c.LandedSHA, c.LandID = "landed", a.LandedSHA, a.ID
		// A reverting change is built on the head of the default branch,
		// and its land is what takes the reverted commit back there.
		if ws := h.workspaces[slug]; c.Reverts != 0 || ws != nil && ws.LandsOnDefault {
			h.advanceDefault(slug, a.LandedSHA)
		}
	}
	return a
}

// scriptedLand takes the next answer scripted for a land of the change
// number of slug, passing over an unknown_session for a request that
// carries no session, and reports whether there was one. The caller holds
// h.mu.
func (h *Hub) scriptedLand(slug string, number int64, session bool) (LandAnswer, bool) {
	key := changeKey(slug, number)
	for len(h.lands.scripts[key]) > 0 {
		a := h.lands.scripts[key][0]
		h.lands.scripts[key] = h.lands.scripts[key][1:]
		if a.Name == "unknown_session" && !session {
			continue
		}
		return a, true
	}
	return LandAnswer{}, false
}

// land answers a land request of a change: from the answers a test
// scripted, else as Parley would, landing at once the version the
// request expects when the policy is satisfied on it.
func (h *Hub) land(w http.ResponseWriter, r *http.Request) {
	_, target, ok := h.workspaceAs(w, r, "changes:write")
	if !ok || h.scripted(w, r, RouteLand) {
		return
	}
	var body struct {
		ExpectedVersion *int    `json:"expected_version"`
		SessionID       *string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "the body is not JSON: "+err.Error())
		return
	}
	number, _ := strconv.ParseInt(r.PathValue("number"), 10, 64)
	h.mu.Lock()
	scripted, ok := h.scriptedLand(target.Slug, number, body.SessionID != nil && *body.SessionID != "")
	quit := h.quit
	h.mu.Unlock()
	if ok && scripted.Hold != nil {
		select {
		case <-scripted.Hold:
		case <-r.Context().Done():
			panic(http.ErrAbortHandler)
		case <-quit:
			panic(http.ErrAbortHandler)
		}
	}
	if ok {
		h.answerLand(w, r, target.Slug, number, scripted)
		return
	}
	if body.ExpectedVersion != nil && *body.ExpectedVersion < 1 {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "expected_version is an integer of at least 1")
		return
	}
	// The paths of the current version are worked out before it is
	// evaluated.
	if err := h.keepVersions(target, number); err != nil {
		h.fail(w, r, http.StatusInternalServerError, "internal", "reading the change's versions: "+err.Error())
		return
	}
	h.mu.Lock()
	c := h.changeOf(target.Slug, number)
	var refusal LandAnswer
	switch {
	case c == nil:
		refusal = LandAnswer{Status: http.StatusNotFound, Name: "change_not_found", Message: "no such change"}
	case c.State != "open":
		refusal = LandAnswer{Status: http.StatusConflict, Name: "change_not_open", Message: "the change is " + c.State}
	case body.ExpectedVersion != nil && *body.ExpectedVersion != c.Version:
		refusal = LandAnswer{Status: http.StatusConflict, Name: "version_mismatch",
			Message: fmt.Sprintf("the change is at version %d", c.Version)}
	}
	if refusal.Status != 0 {
		h.mu.Unlock()
		h.answerLand(w, r, target.Slug, number, refusal)
		return
	}
	status, reqs := h.evaluate(target.Slug, c, h.detailsOf(c))
	h.mu.Unlock()
	if status == "ready" {
		h.answerLand(w, r, target.Slug, number, LandAnswer{Status: http.StatusOK, Attempt: &Attempt{Status: "landed"}})
		return
	}
	h.answerLand(w, r, target.Slug, number, LandAnswer{
		Status: http.StatusConflict, Name: "policy_blocked", Message: "the landing policy is not satisfied: " + status,
		Attempt: &Attempt{Status: "blocked", Blocked: &Blocked{Status: status, Requirements: reqs}},
	})
}

// answerLand answers a land of the change number of slug with a, keeping
// its attempt for the reads of it.
func (h *Hub) answerLand(w http.ResponseWriter, r *http.Request, slug string, number int64, a LandAnswer) {
	var details any
	h.mu.Lock()
	if a.LandingReason != "" {
		if c := h.changeOf(slug, number); c != nil {
			c.LandingReason = a.LandingReason
		}
	}
	if a.Attempt != nil {
		details = h.hold(slug, number, *a.Attempt, a.Then).object(slug, number)
	}
	h.mu.Unlock()
	if a.Status >= http.StatusBadRequest {
		h.failWith(w, r, a.Status, a.Name, a.Message, details)
		return
	}
	h.answer(w, r, a.Status, "", details)
}

// getLandAttempt answers a land attempt of the workspace, as the next of
// the reads a test scripted for it, or as it was answered last.
func (h *Hub) getLandAttempt(w http.ResponseWriter, r *http.Request) {
	_, target, ok := h.workspaceAs(w, r, "changes:read", "changes:write")
	if !ok || h.scripted(w, r, RouteLandAttempt) {
		return
	}
	h.mu.Lock()
	held, ok := h.lands.attempts[r.PathValue("id")]
	if !ok || held.slug != target.Slug {
		h.mu.Unlock()
		h.fail(w, r, http.StatusNotFound, "land_not_found", "no such land attempt")
		return
	}
	if len(held.then) > 0 {
		next := held.then[0]
		if len(held.then) > 1 {
			held.then = held.then[1:]
		}
		next.ID = held.attempt.ID
		held.attempt = h.settle(held.slug, held.number, next)
	}
	obj := held.attempt.object(held.slug, held.number)
	h.mu.Unlock()
	h.answer(w, r, http.StatusOK, "", obj)
}

// maxVerdictComment is how many characters the comment of a verdict may
// have.
const maxVerdictComment = 16000

// approve records a verdict on a version of a change, the current one
// when the body names none, for the caller's credential: 201 for the
// credential's first verdict on the version, 200 for one that replaces
// it. It answers the verdict with the rules it counts for, none when the
// credential created the version or an earlier one.
func (h *Hub) approve(w http.ResponseWriter, r *http.Request) {
	caller, target, ok := h.workspaceAs(w, r, "changes:approve")
	if !ok || h.scripted(w, r, RouteApprovals) {
		return
	}
	var body struct {
		Verdict string `json:"verdict"`
		Comment string `json:"comment"`
		Version int    `json:"version"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	number, _ := strconv.ParseInt(r.PathValue("number"), 10, 64)
	h.countVersions(target.Slug, number)
	h.mu.Lock()
	c := h.changeOf(target.Slug, number)
	if c != nil && body.Version == 0 {
		body.Version = c.Version
	}
	var refusal LandAnswer
	switch {
	case c == nil:
		refusal = LandAnswer{Status: http.StatusNotFound, Name: "change_not_found", Message: "no such change"}
	case body.Verdict != "approve" && body.Verdict != "reject":
		refusal = LandAnswer{Status: http.StatusBadRequest, Name: "invalid_request", Message: "verdict must be approve or reject"}
	case len([]rune(body.Comment)) > maxVerdictComment:
		refusal = LandAnswer{Status: http.StatusBadRequest, Name: "invalid_request", Message: "comment has more than 16,000 characters"}
	case c.State != "draft" && c.State != "open":
		refusal = LandAnswer{Status: http.StatusConflict, Name: "change_closed", Message: "the change is " + c.State}
	case body.Version < 1 || body.Version > c.Version:
		refusal = LandAnswer{Status: http.StatusNotFound, Name: "not_found", Message: "the change has no such version"}
	}
	if refusal.Status != 0 {
		h.mu.Unlock()
		h.fail(w, r, refusal.Status, refusal.Name, refusal.Message)
		return
	}
	d := h.detailsOf(c)
	verdict := Approval{Credential: caller.PAT(), Verdict: body.Verdict, Comment: body.Comment, Version: body.Version}
	status := http.StatusCreated
	if i := slices.IndexFunc(d.approvals, func(a Approval) bool {
		return a.Credential == verdict.Credential && a.Version == verdict.Version
	}); i >= 0 {
		d.approvals[i], status = verdict, http.StatusOK
	} else {
		d.approvals = append(d.approvals, verdict)
	}
	counts := verdict.Verdict == "approve"
	for v := 1; v <= verdict.Version && counts; v++ {
		counts = d.creator(v) != verdict.Credential
	}
	countsFor := []string{}
	if counts && verdict.Version == c.Version {
		_, reqs := h.evaluate(target.Slug, c, d)
		for _, req := range reqs {
			if req.Approvals > 0 {
				countsFor = append(countsFor, req.Rule)
			}
		}
	}
	id := fmt.Sprintf("approval-%d-%d", number, len(d.approvals))
	h.mu.Unlock()
	var comment any
	if verdict.Comment != "" {
		comment = verdict.Comment
	}
	h.answer(w, r, status, "", map[string]any{
		"id": id, "change": number, "version": verdict.Version,
		"verdict": verdict.Verdict, "comment": comment, "by": caller.UserID, "counts_for": countsFor,
		"carried_from": nil, "created_at": "2026-11-29T00:00:00Z",
	})
}
