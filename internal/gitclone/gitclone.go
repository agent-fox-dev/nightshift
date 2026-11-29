// Package gitclone brings a clone of a hub repository to a commit: it
// clones the repository when the directory holds none, fetches into the
// clone when it does, and checks the commit out detached with nothing an
// earlier use left. Every git command, and every change to the clone's
// directory, runs through a command.Runner, as the daemon's user or the
// identity the runner was given.
package gitclone

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
)

// DefaultTimeout is how long one command of a Sync may run when Options
// names no timeout.
const DefaultTimeout = 10 * time.Minute

// tailLines is how much of a git command's output is kept: its last line
// is what an error reports.
const tailLines = 20

// Options says which repository to bring to which commit, where.
type Options struct {
	// URL is the repository's remote, the hub's hub_url; it carries no
	// credential.
	URL string
	// Token is the hub token git authenticates with, as the HTTP Basic
	// password.
	Token string
	// Dir is the clone's directory.
	Dir string
	// Commit is the full id of the commit to check out.
	Commit string
	// Runner runs every git command.
	Runner *command.Runner
	// Timeout bounds each command of a Sync; zero is DefaultTimeout.
	Timeout time.Duration
}

// Sync brings the clone in opts.Dir to opts.Commit. A missing or empty
// directory is cloned into, a clone whose origin is opts.URL is fetched
// into, and a directory holding anything else is removed and cloned anew.
// The commit is then checked out detached, with every change to tracked
// files discarded and every untracked and ignored file removed.
//
// The token reaches git only through the environment of its processes,
// never an argument, the remote's URL or the clone's configuration, and no
// error text holds it. A failed first clone leaves no directory behind.
func Sync(ctx context.Context, opts Options) error {
	if opts.URL == "" || opts.Dir == "" || opts.Commit == "" || opts.Runner == nil {
		return errors.New("gitclone: the URL, directory, commit and runner are required")
	}
	s := &syncer{opts: opts, header: "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x:"+opts.Token))}
	if s.opts.Timeout <= 0 {
		s.opts.Timeout = DefaultTimeout
	}
	fresh, err := s.prepare(ctx)
	if err != nil {
		return s.clean(err)
	}
	if err := s.bring(ctx, fresh); err != nil {
		if fresh {
			// Removed also when ctx ended the clone, so that no half-made
			// clone is left.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			opts.Runner.RemoveAll(cleanup, opts.Dir)
			cancel()
		}
		return s.clean(err)
	}
	return nil
}

// What the look at the directory exits with when it could not make the
// directory, or could not reset the clone it found; git and the shell exit
// with neither.
const (
	exitNotMade  = 71
	exitNotReset = 72
)

// exitNoCommit is what the check-out exits with for a commit the clone
// does not hold.
const exitNoCommit = 66

type syncer struct {
	opts   Options
	header string // the HTTP header that carries the token
}

// prepare leaves opts.Dir an existing directory that is either empty or a
// clone of opts.URL, and reports whether it is empty. The directory is
// looked at, made and removed through the runner, as the user git runs
// as, who owns it and may be another than the daemon's.
//
// The look makes a missing directory and resets a clone itself: every
// command of the runner is a process started as that user, and a Sync is
// run for every fetch of every clone.
func (s *syncer) prepare(ctx context.Context) (fresh bool, err error) {
	dir, url := command.Quote(s.opts.Dir), command.Quote(s.opts.URL)
	// Only a directory that is itself a clone, not one inside another,
	// is fetched into.
	probe := "if [ ! -e " + dir + " ]; then mkdir -p -- " + dir + " || exit " + strconv.Itoa(exitNotMade) + "; echo empty; " +
		"elif [ ! -d " + dir + " ]; then echo file; " +
		"elif [ -z \"$(ls -A " + dir + ")\" ]; then echo empty; " +
		"elif [ -d " + dir + "/.git ] && [ \"$(git -C " + dir + " remote get-url origin 2>/dev/null)\" = " + url + " ]; then " +
		"{ " + s.resetLine() + "; } || exit " + strconv.Itoa(exitNotReset) + "; echo clone; " +
		"else echo other; fi"
	spec := s.spec(probe)
	spec.Dir = "/"
	res, err := s.opts.Runner.Run(ctx, spec)
	if err != nil || res.TimedOut {
		// A look cut short may have made the directory already: an empty
		// one is removed, so that a failed first clone leaves none.
		s.removeIfEmpty(ctx)
	}
	if err != nil {
		return false, fmt.Errorf("gitclone: %w", err)
	}
	if res.TimedOut {
		return false, fmt.Errorf("gitclone: looking at %s timed out after %v", s.opts.Dir, s.opts.Timeout)
	}
	state := ""
	if len(res.Tail) > 0 {
		state = res.Tail[len(res.Tail)-1]
	}
	if state == "" {
		state = fmt.Sprintf("exited %d", res.ExitCode)
	}
	switch res.ExitCode {
	case exitNotMade:
		return false, fmt.Errorf("gitclone: making %s: %s", s.opts.Dir, state)
	case exitNotReset:
		return false, fmt.Errorf("gitclone: resetting the clone's hooks and configuration: %s", state)
	}
	switch state {
	case "empty":
		return true, nil
	case "clone":
		return false, nil
	case "other":
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := s.opts.Runner.RemoveAll(ctx, s.opts.Dir); err != nil {
			return false, fmt.Errorf("gitclone: %w", err)
		}
		return true, s.mkdir(ctx)
	case "file":
		return false, fmt.Errorf("gitclone: %s is not a directory", s.opts.Dir)
	}
	return false, fmt.Errorf("gitclone: cannot look at %s: %s", s.opts.Dir, state)
}

// removeIfEmpty removes opts.Dir when it is an empty directory, through
// the runner, also when ctx has ended; any other directory, or none, is
// left as it is.
func (s *syncer) removeIfEmpty(ctx context.Context) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	line := "rmdir -- " + command.Quote(s.opts.Dir) + " 2>/dev/null; true"
	s.opts.Runner.Run(cleanup, command.Spec{Dir: "/", Line: line, Timeout: time.Minute, TailLines: 1})
}

func (s *syncer) mkdir(ctx context.Context) error {
	if err := s.opts.Runner.MkdirAll(ctx, s.opts.Dir); err != nil {
		return fmt.Errorf("gitclone: %w", err)
	}
	return nil
}

// resetLine is the shell line that gives a kept clone back the
// configuration a fresh one has and no hooks. A command that ran in the
// clone (a health command) may have written into its .git: a hook, a
// filter, a proxy or a URL rewrite there would run with, or send away,
// the credential the next git command carries.
func (s *syncer) resetLine() string {
	gitDir := filepath.Join(s.opts.Dir, ".git")
	config := "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n" +
		"[remote \"origin\"]\n\turl = " + s.opts.URL + "\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n"
	return "rm -rf -- " + command.Quote(filepath.Join(gitDir, "hooks")) +
		" && printf '%s' " + command.Quote(config) + " > " + command.Quote(filepath.Join(gitDir, "config"))
}

// bring fetches into the clone, making one first in an empty directory,
// and checks the commit out. What git does without the hub is one command
// of the runner before the fetch and one after it, not one for each git
// command: a failure is named after the first of them, and git's last
// line says which it was.
func (s *syncer) bring(ctx context.Context, fresh bool) error {
	steps := []string{}
	if fresh {
		// No template: nothing of the machine's git templates, hooks
		// among them, comes into the clone.
		steps = append(steps, "git init -q --template= && git remote add origin "+command.Quote(s.opts.URL))
	}
	steps = append(steps, "git fetch -q --prune --tags origin")
	commit := command.Quote(s.opts.Commit + "^{commit}")
	steps = append(steps, "git cat-file -e "+commit+" || exit "+strconv.Itoa(exitNoCommit)+
		"; git checkout -q -f --detach "+commit+" && git reset -q --hard && git clean -q -ffdx")
	for i, line := range steps {
		name := strings.Join(strings.Fields(line)[:2], " ")
		checkout := i == len(steps)-1
		if checkout {
			name = "git checkout"
		}
		res, err := s.opts.Runner.Run(ctx, s.spec(line))
		if err != nil {
			return fmt.Errorf("gitclone: %s: %w", name, err)
		}
		last := ""
		if len(res.Tail) > 0 {
			last = ": " + res.Tail[len(res.Tail)-1]
		}
		switch {
		case res.TimedOut:
			return fmt.Errorf("gitclone: %s timed out after %v%s", name, s.opts.Timeout, last)
		case checkout && res.ExitCode == exitNoCommit:
			return fmt.Errorf("gitclone: commit %s not found", s.opts.Commit)
		case res.ExitCode != 0:
			return fmt.Errorf("gitclone: %s exited %d%s", name, res.ExitCode, last)
		}
	}
	return nil
}

// spec is a git command line in the clone, with the credential in the
// environment as an extra HTTP header, no credential helper that could
// store or replace it, no hook and no file-system monitor that could run
// with it, and no prompt that could wait for a person. These variables
// take precedence over every configuration file.
func (s *syncer) spec(line string) command.Spec {
	return command.Spec{
		Dir:       s.opts.Dir,
		Line:      line,
		Timeout:   s.opts.Timeout,
		TailLines: tailLines,
		Env: []string{
			"GIT_CONFIG_COUNT=4",
			"GIT_CONFIG_KEY_0=http.extraHeader",
			"GIT_CONFIG_VALUE_0=" + s.header,
			"GIT_CONFIG_KEY_1=credential.helper",
			"GIT_CONFIG_VALUE_1=",
			"GIT_CONFIG_KEY_2=core.hooksPath",
			"GIT_CONFIG_VALUE_2=" + os.DevNull,
			"GIT_CONFIG_KEY_3=core.fsmonitor",
			"GIT_CONFIG_VALUE_3=false",
			"GIT_TERMINAL_PROMPT=0",
			"GIT_ASKPASS=",
		},
	}
}

// clean takes the token, and the header that carries it, out of an error's
// text.
func (s *syncer) clean(err error) error {
	text := err.Error()
	cleaned := text
	for _, secret := range []string{s.header, strings.TrimPrefix(s.header, "Authorization: Basic "), s.opts.Token} {
		if secret != "" {
			cleaned = strings.ReplaceAll(cleaned, secret, "<redacted>")
		}
	}
	if cleaned == text {
		return err
	}
	var cause error
	for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, ctxErr) {
			cause = ctxErr
		}
	}
	return redacted{text: cleaned, cause: cause}
}

// redacted is an error whose text had the credential taken out. It unwraps
// to a context's error only, never to the error that held the credential.
type redacted struct {
	text  string
	cause error
}

func (r redacted) Error() string { return r.text }
func (r redacted) Unwrap() error { return r.cause }
