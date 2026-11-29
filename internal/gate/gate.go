// Package gate runs the gate of a specification package, its linter and
// its tests, through speca in a directory, and reads the verdict.
package gate

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
)

// CheckName is the name of the check a gate's verdict is reported to the
// hub as.
const CheckName = "nightshift-gate"

// margin is how long a run may take beyond twice the timeout of its
// commands, before it is ended.
var margin = time.Minute

// Options says which package's gate to run, where and as whom.
type Options struct {
	// Runner runs speca, and makes and removes the directory of its state.
	Runner *command.Runner
	// Dir is the directory speca runs in: a clone at the commit to gate.
	Dir string
	// Package is the package's directory, as speca is given it.
	Package string
	// Timeout is how long each command of the gate may run.
	Timeout time.Duration
	// StateDir is a directory of the runner's user, under which the
	// directory of speca's state is made.
	StateDir string
}

// Verdict is how a gate ended.
type Verdict struct {
	// Passed is whether speca's verdict was pass.
	Passed bool
	// Summary is speca's summary, or why the gate did not run, with what
	// failed; at most 2,000 characters.
	Summary string
	// Tail is the end of the output of what failed.
	Tail string
}

// stateName is the name, under Options.StateDir, of the directory of
// speca's state for a run.
const stateName = "gate-state"

// outputBytes is how much of what speca prints is read: its answer with
// the tails of every command is far smaller, and an answer that is cut is
// none.
const outputBytes = 1 << 20

// tailLines is how many of the last lines speca writes to its standard
// error are kept, for a speca that did not answer.
const tailLines = 40

// summaryLength is how many characters a verdict's summary has at most:
// what the hub takes as the summary of a check.
const summaryLength = 2000

// notRun is what the summary of a gate starts with whose verdict speca
// did not give.
const notRun = "gate did not run: "

// envelope is what speca prints for a gate, as far as the verdict is read
// from it.
type envelope struct {
	Summary string `json:"summary"`
	Result  struct {
		Gate struct {
			Verdict  string `json:"verdict"`
			Reason   string `json:"reason"`
			Commands []struct {
				Name     string          `json:"name"`
				ExitCode *int            `json:"exit_code"`
				Tail     json.RawMessage `json:"tail"`
				TimedOut bool            `json:"timed_out"`
			} `json:"commands"`
		} `json:"gate"`
	} `json:"result"`
}

// Run runs the full gate of the package o.Package with speca in o.Dir, as
// the runner's user, and returns its verdict. speca keeps a pass under
// its state directory and answers a later gate of the same tree from it;
// a state directory the session user can write would make a pass the
// session's word, so each run gets an empty one of its own, made before
// it and removed after it by the runner (ADR 04). speca's answer is read
// from its standard output through a pipe, never from a file: the
// package's linter and tests run as the same user in the same run and
// could replace a file with a pass of their own (ADR 08).
//
// Everything but speca's verdict pass is a verdict that did not pass:
// fail and not_run, a speca that exits with another code than 0 or is
// not found, output that is not one answer with a verdict, and a run that
// is still going
// after twice the timeout and a minute. The error is ctx's, when it ended
// the run, and no other.
func Run(ctx context.Context, o Options) (Verdict, error) {
	state := filepath.Join(o.StateDir, stateName)
	// What an earlier run left is removed with the state directory: the
	// directory speca is given is empty.
	clean := func(ctx context.Context) error { return o.Runner.RemoveAll(ctx, state) }
	defer func() {
		// Removed also when ctx ended the run.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		clean(cleanup)
	}()
	err := clean(ctx)
	if err == nil {
		err = o.Runner.MkdirAll(ctx, state)
	}
	if err != nil {
		if ctx.Err() != nil {
			return Verdict{}, ctx.Err()
		}
		return failed(notRun+firstLine(err.Error()), ""), nil
	}
	// A directory whose name starts with a dash would be a flag to speca.
	pkg := o.Package
	if strings.HasPrefix(pkg, "-") {
		pkg = "./" + pkg
	}
	res, err := o.Runner.Run(ctx, command.Spec{
		Dir:         o.Dir,
		Line:        "speca " + command.Quote(pkg) + " --gate full --timeout " + o.Timeout.String(),
		Timeout:     2*o.Timeout + margin,
		TailLines:   tailLines,
		StdoutBytes: outputBytes,
		Env:         []string{"XDG_STATE_HOME=" + state},
	})
	if err != nil {
		if ctx.Err() != nil {
			return Verdict{}, ctx.Err()
		}
		return failed(notRun+firstLine(err.Error()), ""), nil
	}
	said := strings.Join(res.Tail, "\n")
	switch {
	case res.TimedOut:
		return failed(notRun+"timed out", said), nil
	case res.ExitCode != 0:
		return failed(fmt.Sprintf("%sspeca exited %d", notRun, res.ExitCode), said), nil
	}
	// speca prints one JSON object. Anything beside it was not printed by
	// the speca that was started, so it is no answer at all.
	var env envelope
	if res.StdoutCut || json.Unmarshal(res.Stdout, &env) != nil || env.Result.Gate.Verdict == "" {
		return failed(notRun+"no verdict in speca's output", said), nil
	}
	if env.Result.Gate.Verdict == "pass" {
		return Verdict{Passed: true, Summary: cut(env.Summary, summaryLength)}, nil
	}
	lines := []string{env.Summary}
	if reason := env.Result.Gate.Reason; reason != "" && !strings.Contains(env.Summary, reason) {
		lines = append(lines, reason)
	}
	var tails []string
	for _, c := range env.Result.Gate.Commands {
		switch {
		case c.TimedOut:
			lines = append(lines, c.Name+" timed out")
		case c.ExitCode != nil && *c.ExitCode != 0:
			lines = append(lines, fmt.Sprintf("%s exited %d", c.Name, *c.ExitCode))
		default:
			continue
		}
		if tail := tailOf(c.Tail); tail != "" {
			lines = append(lines, tail)
			tails = append(tails, tail)
		}
	}
	return failed(strings.Join(lines, "\n"), strings.Join(tails, "\n")), nil
}

// failed is the verdict of a gate that did not pass, with summary cut to
// the length the hub takes and tail as the end of what failed.
func failed(summary, tail string) Verdict {
	return Verdict{Summary: cut(summary, summaryLength), Tail: tail}
}

// tailOf is the tail of a command in speca's answer, which is a text or
// the lines of one.
func tailOf(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimRight(text, "\n")
	}
	var lines []string
	if json.Unmarshal(raw, &lines) == nil {
		return strings.Join(lines, "\n")
	}
	return ""
}

// firstLine is the first line of text.
func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
}

// cut is text cut to its first n characters.
func cut(text string, n int) string {
	if r := []rune(text); len(r) > n {
		return string(r[:n])
	}
	return text
}
