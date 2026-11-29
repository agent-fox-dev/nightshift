package rule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// The files each target holds.
const (
	adrDir       = "docs/adr"
	steeringFile = ".specs/steering.md"
	decisionsDir = "docs/decisions"
)

// failuresToFail is the number of sessions failed in a row that fails a
// rule.
const failuresToFail = 2

// maxTitle is the longest question a change's title holds, in Unicode
// code points (ADR 02); maxIntent is the hub's longest intent.
const (
	maxTitle  = 80
	maxIntent = 16000
)

// write carries a rule in writing on while the hub is available to the
// worker token: it checks the branch of a session that completed, or
// makes the rule's fork, chooses its target and asks for its session,
// until a session's change is proposed, a session is interrupted or not
// started, or the rule fails. A failed session, or a completed one whose
// change the target does not allow, is asked again once at once.
func (s *Service) write(ctx context.Context, r Rule) error {
	for ctx.Err() == nil {
		// Nothing of a rule is asked of the hub while it is not available:
		// the next pass after its return goes on where this one stopped.
		if !s.c.Hub.Available(hub.Worker) {
			return nil
		}
		if len(r.Failures) >= failuresToFail {
			return s.fail(ctx, r)
		}
		if r.checking {
			again, err := s.check(ctx, r)
			if err != nil || !again {
				return err
			}
		} else {
			if err := s.prepare(ctx, &r); err != nil {
				return err
			}
			res, err := s.c.Sessions.RunSession(ctx, s.request(r))
			if err != nil {
				if errors.Is(err, sched.ErrStopped) || errors.Is(err, sched.ErrNotStarted) || ctx.Err() != nil {
					return nil
				}
				return err
			}
			switch res.Outcome {
			case session.Completed:
				if _, err := s.db.ExecContext(ctx, `UPDATE rules SET checking = 1 WHERE decision = ?`, r.Decision); err != nil {
					return err
				}
			case session.Failed:
				if err := s.failed(ctx, r, res.Reason); err != nil {
					return err
				}
			default:
				// An interrupted session counts nothing; the next pass asks
				// again on the same branch.
				return nil
			}
		}
		var err error
		if r, err = s.get(ctx, r.Decision); err != nil {
			return err
		}
		if r.State != StateWriting {
			return nil
		}
	}
	return nil
}

// prepare gives the rule its fork and its target, where it has none.
func (s *Service) prepare(ctx context.Context, r *Rule) error {
	if r.Fork == "" {
		slug := r.Workspace + "--" + r.key()
		f, err := s.c.Hub.CreateFork(ctx, r.Workspace, r.key(), fmt.Sprintf("Rule for decision %d", r.Decision))
		var he *hub.Error
		switch {
		case err == nil && f.Workspace.Slug != "":
			slug = f.Workspace.Slug
		case errors.As(err, &he) && he.Status == http.StatusConflict && he.Named("conflict"):
			// The fork was created before a stop.
		case err != nil:
			return err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE rules SET fork = ? WHERE decision = ?`, slug, r.Decision); err != nil {
			return err
		}
		r.Fork = slug
	}
	if r.Target == "" {
		target, err := s.target(ctx, r.Fork)
		if err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE rules SET target = ? WHERE decision = ?`, target, r.Decision); err != nil {
			return err
		}
		r.Target = target
	}
	return nil
}

// target is where a rule of the fork is written: in an ADR where docs/adr
// holds an entry, else in the steering file where there is one, else under
// docs/decisions/. Any refusal of the hub to list docs/adr is a directory
// that is not there.
func (s *Service) target(ctx context.Context, fork string) (string, error) {
	entries, err := s.c.Hub.Tree(ctx, fork, "", adrDir)
	var he *hub.Error
	switch {
	case err == nil && len(entries) > 0:
		return TargetADR, nil
	case err != nil && !(errors.As(err, &he) && he.Status >= 400 && he.Status < 500):
		return "", err
	}
	_, err = s.c.Hub.File(ctx, fork, "", steeringFile)
	switch {
	case err == nil:
		return TargetSteering, nil
	case errors.As(err, &he) && he.Status == http.StatusNotFound:
		return TargetDecisions, nil
	}
	return "", err
}

// ruleInput is the input file rule of a rule's session: the decision and
// its answer, and where the rule is written.
type ruleInput struct {
	Decision int64  `json:"decision"`
	Kind     string `json:"kind"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Comment  string `json:"comment"`
	Target   string `json:"target"`
}

// request is the session that writes the rule r on its next branch, or
// rewrites it on the branch of its change with the comment of the
// person's revise. What the person wrote is in the input files, never in
// the prompt (ADR 07).
func (s *Service) request(r Rule) sched.Request {
	input, _ := json.Marshal(ruleInput{Decision: r.Decision, Kind: r.Kind, Question: r.Question, Answer: r.Option,
		Comment: r.Comment, Target: r.Target})
	inputs := map[string]string{"rule": string(input)}
	revised := r.Revision != ""
	if revised {
		inputs["comment"] = r.Revision
	}
	return sched.Request{Spec: session.Spec{
		Role: session.RolePlanner, Step: "rule", Fork: r.Fork, Branch: r.branch(),
		Scope:  session.Scope{Workspace: r.Workspace, Thread: r.Thread, Key: r.key()},
		Prompt: prompt(r.Target, r.branch(), revised), Inputs: inputs,
	}}
}

// where says, for each target, which one file the session writes.
var where = map[string]string{
	TargetADR: "Add exactly one new file directly in " + adrDir + "/: an ADR, numbered after the last one there and " +
		"named and written as the others are.",
	TargetSteering: "Append the rule as one or more lines at the end of " + steeringFile + ": change, move or remove " +
		"no line that is there.",
	TargetDecisions: "Add exactly one new file under " + decisionsDir + "/, named for the rule.",
}

// revise is what the prompt of a session that rewrites a rule adds.
const revise = "This branch holds the rule as it was written before, and the file {input:comment} holds the " +
	"person's comment on it. Rewrite that rule as the comment asks, in the file it is in, so that the branch " +
	"still does no more than this: "

// prompt is the prompt of a rule's session for target, on branch; a
// revised one names the person's comment.
func prompt(target, branch string, revised bool) string {
	again := ""
	if revised {
		again = revise
	}
	return "You write one rule into this repository, and nothing else.\n\n" +
		"The file {input:rule} holds, as JSON, a decision the person answered and asked to keep: its question, " +
		"the answer, the person's comment and the target. Write the answer, with the reasons the comment gives, " +
		"as a rule a later session reads and follows.\n\n" + again +
		where[target] + " Change no other file.\n\n" +
		"Commit the change and push it to origin with git push origin HEAD:refs/heads/" + branch + ". " +
		`Then write the JSON object {"file": "<the path of the file you wrote>"} to {result}.`
}

// check judges the branch of the rule's session that completed against
// the rule's target, with the diff of the branch against the fork's
// default branch, and proposes an allowed change. A branch the fork lacks
// holds no rule, and neither does a session of a rule with a change that
// left the change at the version proposed: the rule's text there is the
// one the person asked to revise. It reports whether a session is to be
// asked again.
func (s *Service) check(ctx context.Context, r Rule) (again bool, err error) {
	if r.Change != 0 {
		ch, err := s.c.Hub.Change(ctx, r.Workspace, r.Change)
		if err != nil {
			return false, err
		}
		if ch.Version == r.Version {
			return true, s.failed(ctx, r, "no rule written")
		}
	}
	fork, err := s.c.Hub.Workspace(ctx, r.Fork)
	if err != nil {
		return false, err
	}
	diff, err := s.c.Hub.Diff(ctx, r.Fork, fork.DefaultBranch, r.branch())
	var he *hub.Error
	switch {
	case errors.As(err, &he) && he.Status == http.StatusNotFound:
		diff = hub.Diff{}
	case err != nil:
		return false, err
	}
	file, text, reason := judge(r.Target, diff.Files)
	if reason != "" {
		return true, s.failed(ctx, r, reason)
	}
	return false, s.propose(ctx, r, file, text)
}

// judge decides whether files, the file changes of a rule's branch, are
// the one file target allows, in the form it allows: for adr a file added
// directly in docs/adr/, for decisions one added under docs/decisions/,
// for steering the steering file with lines appended and none removed.
// It returns the file and the lines it adds, or the reason it is refused.
func judge(target string, files []hub.DiffFile) (file, text, reason string) {
	if len(files) == 0 {
		return "", "", "no rule written"
	}
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b hub.DiffFile) int { return strings.Compare(a.Path, b.Path) })
	allowed := func(p string) bool {
		switch target {
		case TargetADR:
			return path.Dir(p) == adrDir
		case TargetSteering:
			return p == steeringFile
		}
		return strings.HasPrefix(p, decisionsDir+"/")
	}
	for _, f := range files {
		if !allowed(f.Path) {
			return "", "", "rule change touches " + f.Path
		}
	}
	if len(files) > 1 {
		return "", "", "rule change touches " + files[1].Path
	}
	f := files[0]
	added, appended := addedLines(f.Patch)
	switch {
	case f.Binary:
		appended = false
	case target == TargetSteering:
		appended = appended && f.Status == "modified" && f.Deletions == 0
	default:
		appended = f.Status == "added"
	}
	if !appended || len(added) == 0 {
		return "", "", "rule change alters " + f.Path
	}
	return f.Path, strings.Join(added, "\n"), ""
}

// addedLines is the lines a file's patch adds, without their leading +,
// and whether the patch only appends: it removes no line and keeps none
// after the first it adds. What comes before the first hunk is a header.
func addedLines(patch string) (added []string, appended bool) {
	appended = true
	inHunk := false
	for _, line := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "@@"):
			inHunk = true
		case !inHunk || line == "" || strings.HasPrefix(line, `\`):
		case strings.HasPrefix(line, "+"):
			added = append(added, line[1:])
		case strings.HasPrefix(line, "-"):
			appended = false
		case len(added) > 0:
			appended = false
		}
	}
	return added, appended
}

// failed counts a failed session, or a refused branch, of the rule r with
// reason: at the first in a row a rule without a change gives its branch
// up, and at the second the rule fails. A branch given up takes the
// scope's directory with it, so that the session on the next branch
// clones afresh, with nothing left of the refused one.
func (s *Service) failed(ctx context.Context, r Rule, reason string) error {
	failures, err := json.Marshal(append(slices.Clone(r.Failures), reason))
	if err != nil {
		return err
	}
	discarded := r.Discarded
	if r.Change == 0 && len(r.Failures)+1 < failuresToFail {
		discarded++
	}
	_, err = s.db.ExecContext(ctx, `UPDATE rules SET failures = ?, discarded = ?, checking = 0 WHERE decision = ?`,
		string(failures), discarded, r.Decision)
	if err != nil || discarded == r.Discarded {
		return err
	}
	s.removeScope(ctx, r)
	return nil
}

// fail ends the rule r, whose sessions failed twice in a row: its change,
// where it has one, is abandoned, then it is failed with the unread entry
// rule_failed on its thread, and its scope's directory is removed. A
// change the hub could not be asked to abandon leaves the rule for the
// next pass.
func (s *Service) fail(ctx context.Context, r Rule) error {
	if err := s.abandon(ctx, r, "the rule could not be written"); err != nil {
		return err
	}
	text := fmt.Sprintf("rule for decision %d not written: %s", r.Decision, strings.Join(r.Failures, "; "))
	return s.finish(ctx, r, StateWriting, StateFailed, inbox.Entry{Kind: "rule_failed", Text: text, Unread: true})
}

// propose opens the change of the rule r's branch, where the rule has
// none, and proposes the rule at the change's current version, with the
// file and its added text, then asks the person about it.
func (s *Service) propose(ctx context.Context, r Rule, file, text string) error {
	number := r.Change
	var version int
	if number == 0 {
		ch, err := s.c.Hub.OpenChange(ctx, r.Workspace, hub.NewChange{
			Source: hub.ChangeSource{WorkspaceSlug: r.Fork, Branch: r.branch()},
			Title:  "Rule: " + cut(r.Question, maxTitle),
			Intent: cut(fmt.Sprintf("Recorded from decision %d: %s", r.Decision, r.Question), maxIntent),
		})
		var he *hub.Error
		switch {
		case err == nil:
			number, version = ch.Number, ch.Version
		case errors.As(err, &he) && he.Status == http.StatusConflict && he.Named("change_exists"):
			// The change was opened before a stop: its details name it.
			var details struct {
				Number int64 `json:"number"`
			}
			if json.Unmarshal(he.Details, &details) != nil || details.Number == 0 {
				return err
			}
			number = details.Number
		default:
			return err
		}
	}
	if version == 0 {
		ch, err := s.c.Hub.Change(ctx, r.Workspace, number)
		if err != nil {
			return err
		}
		version = ch.Version
	}
	_, err := s.db.ExecContext(ctx, `UPDATE rules SET state = ?, change_number = ?, change_version = ?, failures = '[]',
		checking = 0, file = ?, text = ?, rule_decision = 0 WHERE decision = ? AND state = ?`,
		StateProposed, number, version, file, text, r.Decision, StateWriting)
	if err != nil {
		return err
	}
	r.State, r.Change, r.Version, r.File, r.Text, r.Failures = StateProposed, number, version, file, text, nil
	return s.ask(ctx, r)
}

// ask opens the rule decision of the proposed rule r in its thread, or
// takes the one opened for its change before a stop, and stores it.
func (s *Service) ask(ctx context.Context, r Rule) error {
	ref := fmt.Sprintf("%s#%d", r.Workspace, r.Change)
	d, found, err := s.opened(ctx, r.Thread, ref)
	if err != nil {
		return err
	}
	if !found {
		d, err = s.c.Inbox.Open(ctx, inbox.OpenRequest{
			Kind: KindRule, Thread: r.Thread, Question: "Add this rule to " + r.Workspace + "?",
			Evidence:    []inbox.Evidence{{Label: "rule", Text: r.Text}, {Label: "file", Text: r.File}, {Label: "change", Text: ref}},
			Recommended: OptionApprove, Blocks: "nothing",
		})
		if err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx, `UPDATE rules SET rule_decision = ? WHERE decision = ?`, d.ID, r.Decision)
	return err
}

// opened finds the open rule decision of the thread th whose evidence
// names the change ref.
func (s *Service) opened(ctx context.Context, th int64, ref string) (inbox.Decision, bool, error) {
	cursor := ""
	for {
		page, err := s.c.Inbox.Decisions(ctx, inbox.DecisionQuery{Cursor: cursor})
		if err != nil {
			return inbox.Decision{}, false, err
		}
		for _, d := range page.Decisions {
			if d.Kind == KindRule && d.Thread == th && slices.Contains(d.Evidence, inbox.Evidence{Label: "change", Text: ref}) {
				return d, true, nil
			}
		}
		if page.Next == "" {
			return inbox.Decision{}, false, nil
		}
		cursor = page.Next
	}
}

// cut is s cut to n Unicode code points.
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
