package hubtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Policy is a workspace's landing policy as the hub holds it, in normal
// form. Every workspace slug has one: a policy never set is at revision 0
// with an empty default and no rules.
type Policy struct {
	Revision int         `json:"revision"`
	Default  Requirement `json:"default"`
	Rules    []Rule      `json:"rules"`
}

// Rule is one rule of a policy.
type Rule struct {
	Name    string   `json:"name"`
	Paths   []string `json:"paths"`
	Exclude []string `json:"exclude"`
	// Targets is nil for a rule without targets, which the hub then does
	// not answer.
	Targets []string    `json:"targets,omitzero"`
	Require Requirement `json:"require"`
}

// Requirement is what a rule, or the default, demands of a change.
type Requirement struct {
	Approvals   int      `json:"approvals"`
	Approvers   []string `json:"approvers"`
	Checks      []string `json:"checks"`
	FreshChecks bool     `json:"fresh_checks"`
	Block       bool     `json:"block"`
}

// PolicyPut is one PUT of a workspace's policy the hub saw, whatever it
// answered.
type PolicyPut struct {
	// IfMatch is the request's If-Match header as sent.
	IfMatch string
	Body    json.RawMessage
}

// policyState is the policy of one workspace with what tests scripted for
// it; it is guarded by Hub.mu.
type policyState struct {
	policy    Policy
	updatedAt string // empty until the policy is first written
	updatedBy string
	onGet     func()
	onPut     func()
	failNext  *scriptedError
	puts      []PolicyPut
	// evaluation is what an evaluation of the policy answers, and
	// evaluated the paths of each one asked for.
	evaluation []Evaluated
	evaluated  [][]string
}

type scriptedError struct {
	status        int
	name, message string
	details       any
}

// maxRules is the most rules a policy may hold.
const maxRules = 200

var ruleName = regexp.MustCompile(`^[a-z0-9_-]{1,63}$`)

// policyOf is the policy state of slug, made at revision 0 on first use.
// The caller holds h.mu.
func (h *Hub) policyOf(slug string) *policyState {
	if h.policies == nil {
		h.policies = map[string]*policyState{}
	}
	st, ok := h.policies[slug]
	if !ok {
		st = &policyState{policy: normalize(Policy{})}
		h.policies[slug] = st
	}
	return st
}

// Policy is the policy of the workspace slug, a copy the caller may change.
func (h *Hub) Policy(slug string) Policy {
	h.mu.Lock()
	defer h.mu.Unlock()
	return clonePolicy(h.policyOf(slug).policy)
}

// SetPolicy sets the policy of the workspace slug as given, its revision
// included, with missing members in normal form.
func (h *Hub) SetPolicy(slug string, p Policy) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.policyOf(slug).policy = normalize(clonePolicy(p))
}

// ReplacePolicy replaces the policy of the workspace slug as a person
// would, at the next revision, and returns that revision; p's own revision
// is ignored.
func (h *Hub) ReplacePolicy(slug string, p Policy) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.policyOf(slug)
	p = normalize(clonePolicy(p))
	p.Revision = st.policy.Revision + 1
	st.policy = p
	return p.Revision
}

// OnPolicyGet runs fn on every GET of the policy of the workspace slug,
// after the answer is taken and before it is sent, so that fn may replace
// the policy between a client's read and its write. A nil fn removes it.
func (h *Hub) OnPolicyGet(slug string, fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.policyOf(slug).onGet = fn
}

// OnPolicyPut runs fn on every PUT of the policy of the workspace slug,
// before the hub looks at it, so that fn may act while the client waits for
// the answer. A nil fn removes it.
func (h *Hub) OnPolicyPut(slug string, fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.policyOf(slug).onPut = fn
}

// FailNextPolicyPut makes the next PUT of the policy of slug that passes
// the credential checks answer status with the error name, message and,
// when not nil, details, and change nothing.
func (h *Hub) FailNextPolicyPut(slug string, status int, name, message string, details any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.policyOf(slug).failNext = &scriptedError{status: status, name: name, message: message, details: details}
}

// PolicyPuts is every PUT of the policy of slug the hub saw, in order.
func (h *Hub) PolicyPuts(slug string) []PolicyPut {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.policyOf(slug).puts)
}

func (h *Hub) getPolicy(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if !slices.Contains(caller.Permissions, "changes:read") && !slices.Contains(caller.Permissions, "changes:write") {
		h.fail(w, r, http.StatusForbidden, "insufficient_scope", "the token lacks changes:read")
		return
	}
	if h.scripted(w, r, RoutePolicy) {
		return
	}
	slug := r.PathValue("slug")
	h.mu.Lock()
	st := h.policyOf(slug)
	body := policyBody(st)
	rev := st.policy.Revision
	hook := st.onGet
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
	w.Header().Set("ETag", etag(rev))
	h.answer(w, r, http.StatusOK, "", body)
}

func (h *Hub) putPolicy(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	h.mu.Lock()
	h.policyOf(slug).puts = append(h.policyOf(slug).puts, PolicyPut{IfMatch: r.Header.Get("If-Match"), Body: raw})
	onPut := h.policyOf(slug).onPut
	h.mu.Unlock()
	if onPut != nil {
		onPut()
	}

	caller, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if !slices.Contains(caller.Permissions, "workspaces:write") {
		h.fail(w, r, http.StatusForbidden, "insufficient_scope", "the token lacks workspaces:write")
		return
	}
	h.mu.Lock()
	owner := h.ownerOf(slug)
	h.mu.Unlock()
	if caller.UserID != owner {
		h.fail(w, r, http.StatusForbidden, "forbidden", "only the workspace's owner may change its policy")
		return
	}

	h.mu.Lock()
	st := h.policyOf(slug)
	scripted := st.failNext
	st.failNext = nil
	current := st.policy.Revision
	h.mu.Unlock()
	if scripted != nil {
		h.failWith(w, r, scripted.status, scripted.name, scripted.message, scripted.details)
		return
	}

	ifMatch := r.Header.Get("If-Match")
	if ifMatch == "" {
		h.fail(w, r, http.StatusPreconditionRequired, "precondition_required", "a policy is written with If-Match")
		return
	}
	if rev, err := strconv.Atoi(strings.Trim(ifMatch, `"`)); err != nil || rev != current {
		h.fail(w, r, http.StatusPreconditionFailed, "revision_mismatch",
			fmt.Sprintf("the policy is at revision %d, not %s", current, ifMatch))
		return
	}

	var doc struct {
		Default *Requirement `json:"default"`
		Rules   []Rule       `json:"rules"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		h.failWith(w, r, http.StatusBadRequest, "invalid_policy", "the body is not a policy document: "+err.Error(), nil)
		return
	}
	if d := validate(doc.Rules); d != nil {
		h.failWith(w, r, http.StatusBadRequest, "invalid_policy", d.message,
			map[string]any{"rule": d.rule, "index": d.index, "field": d.field})
		return
	}
	next := Policy{Rules: doc.Rules}
	if doc.Default != nil {
		next.Default = *doc.Default
	}

	h.mu.Lock()
	st = h.policyOf(slug)
	if st.policy.Revision != current {
		h.mu.Unlock()
		h.fail(w, r, http.StatusPreconditionFailed, "revision_mismatch", "the policy changed meanwhile")
		return
	}
	next = normalize(next)
	next.Revision = current + 1
	st.policy = next
	st.updatedAt = time.Now().UTC().Format(time.RFC3339)
	st.updatedBy = caller.UserID
	body := policyBody(st)
	h.mu.Unlock()
	w.Header().Set("ETag", etag(next.Revision))
	h.answer(w, r, http.StatusOK, "", body)
}

// failWith answers Parley's error envelope with details.
func (h *Hub) failWith(w http.ResponseWriter, r *http.Request, status int, name, message string, details any) {
	envelope := map[string]any{"code": name, "message": message, "error_type": name}
	if details != nil {
		envelope["details"] = details
	}
	h.answer(w, r, status, name, map[string]any{"error": envelope})
}

type refusal struct {
	rule    string
	index   int
	field   string
	message string
}

// validate checks the rules against the policy format, as Parley does,
// and names the first rule and field that break it.
func validate(rules []Rule) *refusal {
	if len(rules) > maxRules {
		return &refusal{index: maxRules, field: "rules", message: fmt.Sprintf("a policy has at most %d rules", maxRules)}
	}
	seen := map[string]bool{}
	for i, rule := range rules {
		refuse := func(field, message string) *refusal {
			return &refusal{rule: rule.Name, index: i, field: field, message: fmt.Sprintf("rule %q: %s: %s", rule.Name, field, message)}
		}
		switch {
		case rule.Name == "default":
			return refuse("name", "default is the default requirement's name")
		case !ruleName.MatchString(rule.Name):
			return refuse("name", "a name is 1 to 63 lower-case letters, digits, _ and -")
		case seen[rule.Name]:
			return refuse("name", "the name is taken by an earlier rule")
		}
		seen[rule.Name] = true
		for _, list := range []struct {
			field string
			globs []string
		}{{"paths", rule.Paths}, {"exclude", rule.Exclude}, {"targets", rule.Targets}} {
			for j, g := range list.globs {
				if len(g) < 1 || len(g) > 255 || strings.HasPrefix(g, "/") {
					return refuse(fmt.Sprintf("%s[%d]", list.field, j), "a glob is 1 to 255 characters and does not start with /")
				}
			}
		}
	}
	return nil
}

// policyBody is the policy as the hub answers it. The caller holds h.mu.
func policyBody(st *policyState) map[string]any {
	p := clonePolicy(st.policy)
	var at, by any
	if st.updatedAt != "" {
		at, by = st.updatedAt, st.updatedBy
	}
	return map[string]any{
		"revision": p.Revision, "default": p.Default, "rules": p.Rules,
		"updated_at": at, "updated_by": by,
	}
}

func etag(revision int) string { return `"` + strconv.Itoa(revision) + `"` }

// normalize gives every member of p a value, a list being [] rather than
// absent; a rule's targets stay absent when it has none.
func normalize(p Policy) Policy {
	p.Default = normalizeRequirement(p.Default)
	if p.Rules == nil {
		p.Rules = []Rule{}
	}
	for i := range p.Rules {
		r := &p.Rules[i]
		r.Paths = orEmpty(r.Paths)
		r.Exclude = orEmpty(r.Exclude)
		r.Require = normalizeRequirement(r.Require)
	}
	return p
}

func normalizeRequirement(req Requirement) Requirement {
	req.Approvers = orEmpty(req.Approvers)
	req.Checks = orEmpty(req.Checks)
	return req
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func clonePolicy(p Policy) Policy {
	p.Default = cloneRequirement(p.Default)
	if p.Rules != nil {
		rules := make([]Rule, len(p.Rules))
		for i, r := range p.Rules {
			r.Paths = slices.Clone(r.Paths)
			r.Exclude = slices.Clone(r.Exclude)
			r.Targets = slices.Clone(r.Targets)
			r.Require = cloneRequirement(r.Require)
			rules[i] = r
		}
		p.Rules = rules
	}
	return p
}

func cloneRequirement(req Requirement) Requirement {
	req.Approvers = slices.Clone(req.Approvers)
	req.Checks = slices.Clone(req.Checks)
	return req
}

// RouteEvaluatePolicy is the route that says which requirements of a
// workspace's policy a list of paths would select; SetError scripts it.
const RouteEvaluatePolicy = "POST /api/v1/workspaces/{slug}/policy/evaluate"

// RoutePolicy is the read of a workspace's policy, which SetError scripts
// too.
const RoutePolicy = "GET /api/v1/workspaces/{slug}/policy"

// maxEvaluatedPaths is the most paths one evaluation takes.
const maxEvaluatedPaths = 2000

// Evaluated is one requirement an evaluation of a workspace's policy
// answers: the rule it comes from, default for the default requirement,
// how many approvals it requires and whether it blocks.
type Evaluated struct {
	Rule      string
	Approvals int
	Block     bool
}

// SetEvaluation scripts what POST …/policy/evaluate of the workspace slug
// answers, whatever the paths: the requirements reqs, in order. A
// workspace nothing was scripted for, or scripted with no requirement,
// answers what its stored policy selects for the paths.
func (h *Hub) SetEvaluation(slug string, reqs ...Evaluated) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.policyOf(slug).evaluation = slices.Clone(reqs)
}

// Evaluations is the paths of every evaluation of the policy of slug the
// hub was asked for by a caller it let through, in order.
func (h *Hub) Evaluations(slug string) [][]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([][]string, 0, len(h.policyOf(slug).evaluated))
	for _, paths := range h.policyOf(slug).evaluated {
		out = append(out, slices.Clone(paths))
	}
	return out
}

// evaluatePolicy answers the requirements the workspace's policy selects
// for 1 to 2,000 paths none of which starts with a slash, or those a test
// scripted in their place; it writes nothing.
func (h *Hub) evaluatePolicy(w http.ResponseWriter, r *http.Request) {
	_, ws, ok := h.workspaceAs(w, r, "changes:read", "changes:write")
	if !ok || h.scripted(w, r, RouteEvaluatePolicy) {
		return
	}
	var body struct {
		Paths []string `json:"paths"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	if len(body.Paths) < 1 || len(body.Paths) > maxEvaluatedPaths ||
		slices.ContainsFunc(body.Paths, func(p string) bool { return p == "" || strings.HasPrefix(p, "/") }) {
		h.fail(w, r, http.StatusBadRequest, "invalid_request", "paths holds 1 to 2,000 repository paths, none starting with /")
		return
	}
	h.mu.Lock()
	st := h.policyOf(ws.Slug)
	st.evaluated = append(st.evaluated, slices.Clone(body.Paths))
	scripted := slices.Clone(st.evaluation)
	policy := clonePolicy(st.policy)
	h.mu.Unlock()
	reqs := selectRequirements(policy, scripted, body.Paths)
	status := "ready"
	requirements := make([]map[string]any, 0, len(reqs))
	for _, req := range reqs {
		switch {
		case req.Block:
			status = "blocked"
		case req.Approvals > 0 && status == "ready":
			status = "pending"
		}
		requirements = append(requirements, map[string]any{
			"rule": req.Rule, "paths": req.paths,
			"approvals": map[string]any{"required": req.Approvals, "counted": 0, "approvers": []string{}},
			"checks":    []any{}, "block": req.Block, "satisfied": !req.Block && req.Approvals == 0,
		})
	}
	h.answer(w, r, http.StatusOK, "", map[string]any{"policy_revision": policy.Revision, "status": status, "requirements": requirements})
}

// selected is one requirement a policy selects, with the paths it holds
// for, the checks its rule requires and whether they count only on the
// version itself.
type selected struct {
	Evaluated
	paths  []string
	checks []string
	fresh  bool
}

// selectRequirements is the requirements policy selects for paths: one for
// each rule with a glob in paths and none in exclude that matches, with
// the paths it holds for, and the default for the paths no rule selects.
// The requirements a test scripted take their place, whatever the paths.
func selectRequirements(policy Policy, scripted []Evaluated, paths []string) []selected {
	var reqs []selected
	for _, req := range scripted {
		reqs = append(reqs, selected{Evaluated: req, paths: paths})
	}
	if scripted != nil {
		return reqs
	}
	rest := slices.Clone(paths)
	for _, rule := range policy.Rules {
		var held []string
		for _, p := range paths {
			if matchesAny(rule.Paths, p) && !matchesAny(rule.Exclude, p) {
				held = append(held, p)
				rest = slices.DeleteFunc(rest, func(r string) bool { return r == p })
			}
		}
		if len(held) > 0 {
			reqs = append(reqs, selected{Evaluated{Rule: rule.Name, Approvals: rule.Require.Approvals, Block: rule.Require.Block}, held,
				rule.Require.Checks, rule.Require.FreshChecks})
		}
	}
	// The default holds for the paths no rule selects.
	if len(rest) > 0 {
		reqs = append(reqs, selected{Evaluated{Rule: "default", Approvals: policy.Default.Approvals, Block: policy.Default.Block}, rest,
			policy.Default.Checks, policy.Default.FreshChecks})
	}
	return reqs
}

// matchesAny reports whether one of the globs matches the repository path
// name.
func matchesAny(globs []string, name string) bool {
	return slices.ContainsFunc(globs, func(glob string) bool {
		return matchSegments(strings.Split(glob, "/"), strings.Split(name, "/"))
	})
}

// matchSegments matches a path, by its segments, against a glob's: ** is
// any number of segments, none included, and any other segment matches
// one segment as path.Match has it.
func matchSegments(glob, name []string) bool {
	if len(glob) == 0 {
		return len(name) == 0
	}
	if glob[0] == "**" {
		for skip := 0; skip <= len(name); skip++ {
			if matchSegments(glob[1:], name[skip:]) {
				return true
			}
		}
		return false
	}
	if len(name) == 0 {
		return false
	}
	if ok, err := path.Match(glob[0], name[0]); err != nil || !ok {
		return false
	}
	return matchSegments(glob[1:], name[1:])
}
