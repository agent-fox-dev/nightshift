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
	"strings"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
)

// DefaultTimeout is how long one git command may run when Options names no
// timeout.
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
	// Timeout bounds each git command; zero is DefaultTimeout.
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

type syncer struct {
	opts   Options
	header string // the HTTP header that carries the token
}

// prepare leaves opts.Dir an existing directory that is either empty or a
// clone of opts.URL, and reports whether it is empty. The directory is
// looked at, made and removed through the runner, as the user git runs
// as, who owns it and may be another than the daemon's.
func (s *syncer) prepare(ctx context.Context) (fresh bool, err error) {
	dir, url := command.Quote(s.opts.Dir), command.Quote(s.opts.URL)
	// Only a directory that is itself a clone, not one inside another,
	// is fetched into.
	probe := "if [ ! -e " + dir + " ]; then echo missing; " +
		"elif [ ! -d " + dir + " ]; then echo file; " +
		"elif [ -z \"$(ls -A " + dir + ")\" ]; then echo empty; " +
		"elif [ -d " + dir + "/.git ] && [ \"$(git -C " + dir + " remote get-url origin 2>/dev/null)\" = " + url + " ]; then echo clone; " +
		"else echo other; fi"
	spec := s.spec(probe)
	spec.Dir = "/"
	res, err := s.opts.Runner.Run(ctx, spec)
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
	switch state {
	case "missing":
		return true, s.mkdir(ctx)
	case "empty":
		return true, nil
	case "clone":
		return false, s.reset(ctx)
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

func (s *syncer) mkdir(ctx context.Context) error {
	if err := s.opts.Runner.MkdirAll(ctx, s.opts.Dir); err != nil {
		return fmt.Errorf("gitclone: %w", err)
	}
	return nil
}

// reset gives a kept clone back the configuration a fresh one has and no
// hooks. A command that ran in the clone (a health command) may have
// written into its .git: a hook, a filter, a proxy or a URL rewrite there
// would run with, or send away, the credential the next git command
// carries.
func (s *syncer) reset(ctx context.Context) error {
	gitDir := filepath.Join(s.opts.Dir, ".git")
	config := "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n" +
		"[remote \"origin\"]\n\turl = " + s.opts.URL + "\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n"
	line := "rm -rf -- " + command.Quote(filepath.Join(gitDir, "hooks")) +
		" && printf '%s' " + command.Quote(config) + " > " + command.Quote(filepath.Join(gitDir, "config"))
	res, err := s.opts.Runner.Run(ctx, command.Spec{Dir: "/", Line: line, Timeout: s.opts.Timeout, TailLines: tailLines})
	if err == nil && (res.TimedOut || res.ExitCode != 0) {
		err = fmt.Errorf("exited %d", res.ExitCode)
		if len(res.Tail) > 0 {
			err = errors.New(res.Tail[len(res.Tail)-1])
		}
	}
	if err != nil {
		return fmt.Errorf("gitclone: resetting the clone's hooks and configuration: %w", err)
	}
	return nil
}

// bring fetches into the clone, making one first in an empty directory,
// and checks the commit out.
func (s *syncer) bring(ctx context.Context, fresh bool) error {
	steps := []string{}
	if fresh {
		// No template: nothing of the machine's git templates, hooks
		// among them, comes into the clone.
		steps = append(steps, "git init -q --template=", "git remote add origin "+command.Quote(s.opts.URL))
	}
	steps = append(steps, "git fetch -q --prune --tags origin")
	for _, line := range steps {
		if err := s.git(ctx, line); err != nil {
			return err
		}
	}
	commit := command.Quote(s.opts.Commit + "^{commit}")
	res, err := s.opts.Runner.Run(ctx, s.spec("git cat-file -e "+commit))
	if err != nil {
		return fmt.Errorf("gitclone: git cat-file: %w", err)
	}
	if res.TimedOut || res.ExitCode != 0 {
		return fmt.Errorf("gitclone: commit %s not found", s.opts.Commit)
	}
	for _, line := range []string{
		"git checkout -q -f --detach " + commit,
		"git reset -q --hard",
		"git clean -q -ffdx",
	} {
		if err := s.git(ctx, line); err != nil {
			return err
		}
	}
	return nil
}

// git runs one git command line in the clone and turns its failure into an
// error holding git's last line of output.
func (s *syncer) git(ctx context.Context, line string) error {
	name := strings.Join(strings.Fields(line)[:2], " ")
	res, err := s.opts.Runner.Run(ctx, s.spec(line))
	if err != nil {
		return fmt.Errorf("gitclone: %s: %w", name, err)
	}
	last := ""
	if len(res.Tail) > 0 {
		last = ": " + res.Tail[len(res.Tail)-1]
	}
	if res.TimedOut {
		return fmt.Errorf("gitclone: %s timed out after %v%s", name, s.opts.Timeout, last)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("gitclone: %s exited %d%s", name, res.ExitCode, last)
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
