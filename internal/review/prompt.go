package review

import (
	"context"
	"fmt"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/impl"
)

// diffLength is how many characters of a version's diff a prompt holds at
// most.
const diffLength = 400_000

// verbatim keeps the session service from taking a text it did not write
// for one of the placeholders it replaces in a prompt, {result} and
// {input:<name>}: a diff or a finding may hold either, and a prompt that
// names an input the session was not given is refused. A zero-width
// space after the brace leaves the text readable.
var verbatim = strings.NewReplacer("{result}", "{​result}", "{input:", "{​input:")

// prompt is what the reviewer of the version v of the item n's change is
// told: where the plan of the work is, the files the version changes and
// its diff against its base as the hub answers it, cut to what a prompt
// takes with a line that says how much was left out, what the gate said,
// every finding of the item's earlier reviews with the implementer's
// reply to it, and the form of the verdict the session ends with. The
// reviewer has no shell and cannot produce the diff itself; everything
// else it reads in its clone at the version's head.
func (s *Service) prompt(ctx context.Context, n int64, v impl.Version, gate impl.Gate) (string, error) {
	dir, err := s.impl.PackageDir(ctx, n)
	if err != nil {
		return "", err
	}
	diff, truncated, err := s.hub.ChangeDiff(ctx, v.Workspace, v.Change, v.Number)
	if err != nil {
		return "", err
	}
	history, err := s.impl.History(ctx, n)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Review version %d of the change %s#%d, which implements the work item %d.\n\n", v.Number, v.Workspace, v.Change, n)
	b.WriteString("You did not write this code and share nothing with its author. Your working directory is a clone of the\n" +
		"change's fork at the version's head: read there whatever you need. Judge whether the version does what its\n" +
		"specification package asks, whether its tests show that, and whether it is correct.\n\n")
	fmt.Fprintf(&b, "## Specification package\n\n%s (prd.md, requirements.json, tasks.json)\n\n", verbatim.Replace(dir))
	b.WriteString("## Files the version changes\n\n")
	for _, p := range v.Paths {
		fmt.Fprintf(&b, "- %s\n", verbatim.Replace(p))
	}
	fmt.Fprintf(&b, "\n## The gate's verdict\n\n%s\n\n", verbatim.Replace(strings.TrimSpace(gate.Summary)))
	if earlier := earlierFindings(history); earlier != "" {
		b.WriteString("## Findings of the earlier reviews, each with the implementer's reply\n\n" + verbatim.Replace(earlier) + "\n")
	}
	b.WriteString("## Diff of the version against its base\n\n")
	shown, left := cut(diff, diffLength)
	b.WriteString(verbatim.Replace(shown))
	if !strings.HasSuffix(shown, "\n") {
		b.WriteString("\n")
	}
	if left > 0 {
		fmt.Fprintf(&b, "diff cut: %d characters left out\n", left)
	}
	if truncated {
		// What the hub left out was never counted.
		b.WriteString("the hub cut the diff at its own limit before that: read the rest in the clone\n")
	}
	b.WriteString("\n## Your verdict\n\n" +
		"End with one JSON object and nothing after it:\n\n" +
		`{"verdict": "agree" | "object", "findings": [{"text": "...", "file": "...", "line": 1, "criterion": "..."}]}` + "\n\n" +
		"Agree when the version may land as it is. Object when something has to change: then every finding says what\n" +
		"is wrong in its text and names either the file and the line it is at, or the criterion of the package that\n" +
		"is not met. A finding of an agreement is a remark and holds nothing.\n")
	return b.String(), nil
}

// earlierFindings is the findings of history that came from a review, one
// paragraph each: where it was found, its text, and what the implementer
// replied.
func earlierFindings(history []impl.Answered) string {
	var b strings.Builder
	for _, a := range history {
		if a.Source != impl.SourceReview {
			continue
		}
		fmt.Fprintf(&b, "- %s\n", described(a))
	}
	return b.String()
}

// described is a finding with the implementer's reply for a reader: its
// place and its text, and the reply's action and text on a line of their
// own.
func described(a impl.Answered) string {
	if a.Reply.Action == "" && a.Reply.Text == "" {
		return located(a.Finding) + "\n  no reply"
	}
	return located(a.Finding) + "\n  " + a.Reply.Action + ": " + a.Reply.Text
}

// located is a finding for a reader: where it is, and its text.
func located(f impl.Finding) string {
	if place := placeOf(f); place != "" {
		return place + ": " + f.Text
	}
	return f.Text
}

// placeOf is where a finding is: its file and line, its criterion, both,
// or nothing.
func placeOf(f impl.Finding) string {
	var parts []string
	if f.File != "" {
		parts = append(parts, fmt.Sprintf("%s:%d", f.File, f.Line))
	}
	if f.Criterion != "" {
		parts = append(parts, "criterion "+f.Criterion)
	}
	return strings.Join(parts, ", ")
}

// cut is the first n characters of text, and how many it has beyond
// them.
func cut(text string, n int) (string, int) {
	// A text of at most n bytes has at most n characters.
	if len(text) <= n {
		return text, 0
	}
	r := []rune(text)
	if len(r) <= n {
		return text, 0
	}
	return string(r[:n]), len(r) - n
}
