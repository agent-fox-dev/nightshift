package plan

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/gitclone"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/spec/afspec"
)

// ActivateArg is the first argument that makes nightshiftd activate a
// package and end, in place of running as the daemon.
const ActivateArg = "activate-package"

const (
	// statusDraft and statusActive are the statuses of a package before
	// and after its activation.
	statusDraft  = "draft"
	statusActive = "active"
	// activateTimeout bounds the activation command and each git command
	// of an activation.
	activateTimeout = 10 * time.Minute
	// activateTail is how many of the last lines of a refused activation
	// the person is shown.
	activateTail = 50
	// labelActivationFailed is the label of the evidence that carries a
	// refused activation's output.
	labelActivationFailed = "activation failed"
	// authorName and authorEmail are who commits an activation.
	authorName  = "nightshift"
	authorEmail = "nightshift@localhost"
)

// ActivateMain is nightshiftd run as "nightshiftd activate-package
// <directory>", with args the arguments after the first: it moves the
// draft package in the directory to active, which writes the package's
// files, and returns the exit code. It reads no configuration and opens
// no store, since it runs in a clone as the user the clone belongs to. A
// package that cannot be activated is exit code 1 with one line on stderr
// and no file changed; anything but one argument is exit code 2 with the
// usage.
func ActivateMain(args []string, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintf(stderr, "usage: nightshiftd %s <directory>\n", ActivateArg)
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "%s: %s\n", ActivateArg, strings.Join(strings.Fields(err.Error()), " "))
		return 1
	}
	spec, err := afspec.LoadSpec(args[0])
	if err != nil {
		return fail(err)
	}
	if _, err := spec.Transition(statusActive, args[0]); err != nil {
		return fail(err)
	}
	return 0
}

// Activation is how the activation of a plan's package ended.
type Activation struct {
	// Package is the name of the package's directory, such as 05_greeting.
	Package string
	// Refused reports that the package cannot be activated as it is, which
	// only its planner can change, and Output is then the last lines the
	// activation printed. Nothing was pushed.
	Refused bool
	Output  []string
}

// Activator activates the accepted package of the plan p of it on the
// item's branch. A package that is active there already is left as it
// is. Its error is of something that ends by itself, a fetch, a push or a
// hub request that failed, and the caller tries again.
type Activator func(ctx context.Context, it item.Item, p Plan) (Activation, error)

// activateOnBranch is the Activator the daemon uses. It brings
// nightshift's clone of the item's fork to the head of the item's branch
// and, when the package there is a draft, has it activated in the clone
// by "<executable> activate-package <directory>", commits the directory's
// changes as nightshift and pushes the commit to the branch. All of it
// runs through the runner, as the user the clone belongs to (ADR 04).
// git is given a token minted for the one fetch and another for the one
// push, never the worker token (ADR 05).
//
// A package that is active already is neither activated nor committed nor
// pushed again: an answer may be carried out twice, and a daemon may die
// between the push and the item's move. The clone is reset to the
// branch's head at every call, so a commit whose push failed is made
// again from what the hub holds.
func (s *Service) activateOnBranch(ctx context.Context, it item.Item, p Plan) (Activation, error) {
	act := Activation{Package: path.Base(p.PackageDir)}
	rec, err := s.changes.Get(ctx, it.Number)
	if err != nil {
		return act, err
	}
	head, err := s.changes.Head(ctx, it.Number)
	if err != nil {
		return act, err
	}
	clone := s.cloneDir(rec.Fork)
	err = s.hub.WithFetchToken(ctx, rec.Fork, func(token string) error {
		return gitclone.Sync(ctx, gitclone.Options{URL: rec.GitURL, Token: token, Dir: clone, Commit: head, Runner: s.runner})
	})
	if err != nil {
		return act, fmt.Errorf("cannot fetch %s of %s: %w", rec.Branch, rec.Fork, err)
	}
	spec, err := afspec.LoadSpec(filepath.Join(clone, filepath.FromSlash(p.PackageDir)))
	if err != nil {
		return act, fmt.Errorf("item %d: the package %s at the head of %s: %w", it.Number, act.Package, rec.Branch, err)
	}
	if spec.Status != statusDraft {
		return act, nil
	}
	exe := s.executable
	if exe == "" {
		if exe, err = os.Executable(); err != nil {
			return act, fmt.Errorf("item %d: finding the program that activates a package: %w", it.Number, err)
		}
	}
	dir := command.Quote(p.PackageDir)
	res, err := s.runner.Run(ctx, command.Spec{Dir: clone, Line: command.Quote(exe) + " " + ActivateArg + " " + dir,
		Timeout: activateTimeout, TailLines: activateTail})
	if err != nil {
		return act, fmt.Errorf("item %d: activating the package %s: %w", it.Number, act.Package, err)
	}
	if res.TimedOut || res.ExitCode != 0 {
		act.Refused, act.Output = true, res.Tail
		if len(act.Output) == 0 {
			act.Output = []string{fmt.Sprintf("%s: exited %d with no output", ActivateArg, res.ExitCode)}
		}
		return act, nil
	}
	// The author and the committer are given in the environment: under the
	// session helper a command has no other variables, and the clone's
	// user may have no git identity.
	commit := "git add -A -- " + dir + " && git commit -q -m " + command.Quote("chore: activate package "+act.Package)
	if err := s.git(ctx, clone, commit, "", "GIT_AUTHOR_NAME="+authorName, "GIT_AUTHOR_EMAIL="+authorEmail,
		"GIT_COMMITTER_NAME="+authorName, "GIT_COMMITTER_EMAIL="+authorEmail); err != nil {
		return act, fmt.Errorf("item %d: committing the activated package %s: %w", it.Number, act.Package, err)
	}
	err = s.hub.WithPushToken(ctx, rec.Fork, func(token string) error {
		return s.git(ctx, clone, "git push -q "+command.Quote(rec.GitURL)+" "+command.Quote("HEAD:refs/heads/"+rec.Branch), token)
	})
	if err != nil {
		return act, fmt.Errorf("cannot push the activated package %s to %s of %s: %w", act.Package, rec.Branch, rec.Fork, err)
	}
	return act, nil
}

// git runs one git command line in the clone through the runner, with env
// added to its environment. The token, when there is one, reaches git as
// internal/gitclone gives it: an HTTP header in the environment of the
// process, never an argument, the remote's URL or the clone's
// configuration; and git is given no credential helper that could store
// it, no hook and no file-system monitor that could run with it, no key
// to sign a commit with and no prompt that could wait for a person. A
// failure is an error with git's last line, without the token.
func (s *Service) git(ctx context.Context, clone, line, token string, env ...string) error {
	header := ""
	if token != "" {
		header = "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+token))
	}
	settings := [][2]string{
		{"credential.helper", ""}, {"core.hooksPath", os.DevNull}, {"core.fsmonitor", "false"}, {"commit.gpgsign", "false"},
	}
	if header != "" {
		settings = append(settings, [2]string{"http.extraHeader", header})
	}
	env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(settings)), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=")
	for i, kv := range settings {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	res, err := s.runner.Run(ctx, command.Spec{Dir: clone, Line: line, Timeout: activateTimeout, TailLines: 20, Env: env})
	if err != nil {
		return err
	}
	if !res.TimedOut && res.ExitCode == 0 {
		return nil
	}
	last := fmt.Sprintf("exited %d", res.ExitCode)
	if res.TimedOut {
		last = fmt.Sprintf("timed out after %v", activateTimeout)
	}
	if len(res.Tail) > 0 {
		last += ": " + res.Tail[len(res.Tail)-1]
	}
	if token != "" {
		for _, secret := range []string{header, strings.TrimPrefix(header, "Authorization: Basic "), token} {
			last = strings.ReplaceAll(last, secret, "<redacted>")
		}
	}
	return errors.New("git " + last)
}

// activationFailed records that the package of it could not be activated
// as it is, with output the last lines the activation printed: the thread
// says so with the first of them, the plan keeps them as the evidence
// activation failed, in place of an earlier failure's, and neither an
// answer nor a decision is left with the plan, so that the step of
// awaiting_approval opens a decision that shows the failure and
// recommends revise. An item that is not in awaiting_approval is moved
// there.
func (s *Service) activationFailed(ctx context.Context, it item.Item, output []string) error {
	first := ActivateArg + ": failed"
	if len(output) > 0 {
		first = output[0]
	}
	_, err := s.update(ctx, it, func(tx *event.Tx, p *Plan) error {
		kept := p.Evidence[:0:0]
		for _, e := range p.Evidence {
			if e.Label != labelActivationFailed {
				kept = append(kept, e)
			}
		}
		p.Evidence = append(kept, Evidence{Label: labelActivationFailed, Text: strings.Join(output, "\n")})
		p.Answer, p.Decision = nil, 0
		_, err := s.inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: "activation_failed", Text: first})
		return err
	})
	if err != nil {
		return fmt.Errorf("item %d: recording the failed activation of its package: %w", it.Number, err)
	}
	if it.State == item.StateAwaitingApproval {
		return nil
	}
	_, err = s.items.Transition(ctx, it.Number, item.StateAwaitingApproval, "activation failed")
	return err
}
