package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"strconv"
	"strings"
	"time"
)

// DefaultClaudeTimeout is how long the sessions check waits for claude
// --version, and for each of its other questions.
const DefaultClaudeTimeout = 30 * time.Second

// errTimeout is the reason of a question that was not answered in time.
var errTimeout = errors.New("timeout")

// UserCheckConfig is what the sessions start check asks about.
type UserCheckConfig struct {
	// User and Unisolated are the [sessions] keys of those names; a user
	// wins over Unisolated.
	User       string
	Unisolated bool
	// Files must not be readable by the session user, asked in their
	// order: the configuration, the client token and the store.
	Files []string
}

// CheckDeps is what the sessions start check runs with.
type CheckDeps struct {
	// Lookup looks a user up by name; nil is user.Lookup.
	Lookup func(name string) (*user.User, error)
	// Run runs a command as the session user, or as the daemon's user when
	// unisolated: UserRunner.Run.
	Run func(ctx context.Context, c Command) (Result, error)
	// Timeout bounds each command the check runs, claude --version and
	// the questions before it; zero is DefaultClaudeTimeout.
	Timeout time.Duration
}

// CheckUser is the sessions start check. With a session user it asks, in
// this order and reporting the first that fails: whether the user exists,
// whether it is another user than the daemon's, whether a probe runs as
// it, whether it can read none of cfg.Files (a file that does not exist
// counts as not readable), and whether claude --version exits 0 as it
// within the timeout. Unisolated without a user, only the last question
// is asked, as the daemon's user. Every question has the timeout to be
// answered in: a sudo that waits, or a file on a mount that hangs, fails
// the check with the reason "timeout" rather than holding the start. The
// error's text is the reason alone.
func CheckUser(ctx context.Context, cfg UserCheckConfig, deps CheckDeps) error {
	timeout := deps.Timeout
	if timeout <= 0 {
		timeout = DefaultClaudeTimeout
	}
	if cfg.User == "" {
		if !cfg.Unisolated {
			return errors.New("no user configured; set [sessions].user or [sessions].unisolated")
		}
		return checkClaude(ctx, deps.Run, daemonUser(), timeout)
	}

	lookup := deps.Lookup
	if lookup == nil {
		lookup = user.Lookup
	}
	u, err := lookup(cfg.User)
	if err != nil {
		var unknown user.UnknownUserError
		if errors.As(err, &unknown) {
			return fmt.Errorf("user %q does not exist", cfg.User)
		}
		return fmt.Errorf("cannot look up user %q: %v", cfg.User, err)
	}
	if u.Uid == strconv.Itoa(os.Getuid()) {
		return fmt.Errorf("user %q is the daemon's user", cfg.User)
	}

	res, err := ask(ctx, deps.Run, timeout, "true")
	if err != nil || res.ExitCode != 0 || res.Ended {
		return fmt.Errorf("cannot run as %q: %s", cfg.User, reason(res, err))
	}
	for _, path := range cfg.Files {
		res, err := ask(ctx, deps.Run, timeout, "test", "-r", path)
		if err != nil {
			return fmt.Errorf("cannot run as %q: %s", cfg.User, reason(res, err))
		}
		if res.ExitCode == 0 && !res.Ended {
			return fmt.Errorf("user %q can read %s", cfg.User, path)
		}
	}
	return checkClaude(ctx, deps.Run, cfg.User, timeout)
}

// checkClaude asks whether claude --version exits 0 within timeout, as
// name.
func checkClaude(ctx context.Context, run func(context.Context, Command) (Result, error), name string, timeout time.Duration) error {
	res, err := ask(ctx, run, timeout, "claude", "--version")
	if err != nil || res.ExitCode != 0 || res.Ended {
		return fmt.Errorf("claude is not available to %q: %s", name, reason(res, err))
	}
	return nil
}

// ask runs argv in "/" and gives it timeout to end; the error of a command
// that did not is errTimeout.
func ask(ctx context.Context, run func(context.Context, Command) (Result, error), timeout time.Duration, argv ...string) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := run(ctx, Command{Argv: argv, Dir: "/"})
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return res, errTimeout
	}
	return res, err
}

// reason is the first line of what explains a command that failed: the
// error of a run that could not happen, else the first line of its
// standard error, else of its output, else its exit code.
func reason(res Result, err error) string {
	if err != nil {
		return firstLine(err.Error())
	}
	for _, out := range [][]byte{res.Stderr, res.Stdout} {
		if line := firstLine(string(out)); line != "" {
			return line
		}
	}
	if res.Ended {
		return "ended"
	}
	return "exited " + strconv.Itoa(res.ExitCode)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(line)
}

// daemonUser is the name of the user the daemon runs as.
func daemonUser() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	if name := os.Getenv("USER"); name != "" {
		return name
	}
	return "uid " + strconv.Itoa(os.Getuid())
}
