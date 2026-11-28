package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
)

// readDelay is how long Run waits, once the helper has exited, for its
// output to reach its end.
const readDelay = 2 * time.Second

// notFound is the exit code with which ReadFile's command says that the
// file does not exist.
const notFound = 66

// Command is one command the helper runs.
type Command struct {
	// Argv is the command's argument list; its first element is looked up
	// in the helper's PATH.
	Argv []string
	// Dir is the directory the command runs in; empty is "/".
	Dir string
	// Env holds KEY=value entries the command gets beside HOME, USER,
	// LOGNAME, PATH and PWD.
	Env []string
	// Input is the command's standard input; nil gives it none.
	Input []byte
	// Review, when set, makes the helper run a review in Dir instead of
	// Argv.
	Review *Review
}

// Review is a reviewer's agent run: the provider and the model it runs on,
// its one prompt, and the variables its provider may read.
type Review struct {
	Provider string            `json:"provider"`
	Model    string            `json:"model"`
	Prompt   string            `json:"prompt"`
	Vars     map[string]string `json:"vars,omitempty"`
}

// Outcome is how a command run through the helper ended.
type Outcome struct {
	// ExitCode is the command's exit code, 128 plus the signal's number
	// for one a signal ended, or 127 for one the helper could not start.
	ExitCode int
	// Ended reports that the caller ended the command; ExitCode then
	// means nothing.
	Ended bool
}

// Result is a command that ran, with its output.
type Result struct {
	Outcome
	Stdout, Stderr []byte
}

// RunAs gives the argument list that starts the helper, the executable
// exe, as user; an empty user is the daemon's own.
type RunAs func(user, exe string) []string

// HelperArgv starts the helper with sudo as user, never asking for a
// password, or exe alone when user is empty.
func HelperArgv(user, exe string) []string {
	if user == "" {
		return []string{exe, HelperArg}
	}
	return []string{"sudo", "-n", "-H", "-u", user, "--", exe, HelperArg}
}

// Option configures a UserRunner.
type Option func(*UserRunner)

// WithGrace sets the time between SIGTERM and SIGKILL when a command is
// ended; zero or less is DefaultGrace.
func WithGrace(d time.Duration) Option { return func(u *UserRunner) { u.grace = d } }

// WithHelperEnv sets the environment the helper process itself is started
// with, whose HOME, USER, LOGNAME and PATH its commands get; nil is the
// daemon's own.
func WithHelperEnv(env []string) Option { return func(u *UserRunner) { u.env = env } }

// WithRunAs replaces HelperArgv as the way the helper is started.
func WithRunAs(f RunAs) Option { return func(u *UserRunner) { u.runAs = f } }

// UserRunner runs commands as the session user through the helper. It is
// safe for concurrent use.
type UserRunner struct {
	user, exe string
	grace     time.Duration
	env       []string
	runAs     RunAs
}

// NewUserRunner returns a runner of commands as user, or as the daemon's
// user when user is empty, through the helper exe, the path of the
// running nightshiftd.
func NewUserRunner(user, exe string, opts ...Option) *UserRunner {
	u := &UserRunner{user: user, exe: exe, runAs: HelperArgv}
	for _, opt := range opts {
		opt(u)
	}
	if u.runAs == nil {
		u.runAs = HelperArgv
	}
	return u
}

// User is the session user, empty when sessions are unisolated.
func (u *UserRunner) User() string { return u.user }

// helper is the helper's process, not started, with the request for c on
// its standard input still to be written.
func (u *UserRunner) helper(c Command) (*exec.Cmd, []byte, error) {
	if len(c.Argv) == 0 && c.Review == nil {
		return nil, nil, errors.New("session: the command is empty")
	}
	data, err := json.Marshal(request{Argv: c.Argv, Dir: c.Dir, Env: c.Env, Input: c.Input, GraceMS: u.grace.Milliseconds(),
		Review: c.Review})
	if err != nil {
		return nil, nil, fmt.Errorf("session: %w", err)
	}
	argv := u.runAs(u.user, u.exe)
	cmd := exec.Command(argv[0], argv[1:]...)
	if cmd.Err != nil {
		return nil, nil, fmt.Errorf("session: cannot start the helper: %w", cmd.Err)
	}
	u.prepare(cmd)
	return cmd, data, nil
}

// prepare gives the helper's process its directory, environment and
// process group.
func (u *UserRunner) prepare(cmd *exec.Cmd) {
	// The daemon's working directory may be closed to the session user.
	cmd.Dir = "/"
	cmd.Env = u.env
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	// A group of its own keeps a signal to the daemon's group, a Ctrl-C,
	// from killing the helper before it ends its command.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// Process is a command started through the helper.
type Process struct {
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	stdout, stderr *os.File
	ended          atomic.Bool
	endOnce        sync.Once
	done           chan struct{}
}

// Stdout is the command's standard output. It reaches its end once the
// helper has exited; the caller reads it and closes it.
func (p *Process) Stdout() io.ReadCloser { return p.stdout }

// Stderr is the command's standard error, as Stdout.
func (p *Process) Stderr() io.ReadCloser { return p.stderr }

// End ends the command: it closes the helper's standard input, upon which
// the helper ends the command's group and exits. A daemon that dies closes
// that input as well.
func (p *Process) End() {
	p.endOnce.Do(func() {
		select {
		case <-p.done:
		default:
			p.ended.Store(true)
		}
		p.stdin.Close()
	})
}

// Wait waits for the helper to exit and gives the command's exit code, or
// the outcome Ended when End was called first.
func (p *Process) Wait() (Outcome, error) {
	err := p.cmd.Wait()
	close(p.done)
	if p.ended.Load() {
		return Outcome{Ended: true}, nil
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return Outcome{}, fmt.Errorf("session: helper: %w", err)
	}
	return Outcome{ExitCode: exitCode(p.cmd.ProcessState)}, nil
}

// Start starts c through the helper and returns once the helper holds the
// command. Cancelling ctx ends the command, as End does.
func (u *UserRunner) Start(ctx context.Context, c Command) (*Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd, data, err := u.helper(c)
	if err != nil {
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("session: %w", err)
	}
	var reads, writes []*os.File
	for range 2 {
		r, w, err := os.Pipe()
		if err != nil {
			for _, f := range append(reads, writes...) {
				f.Close()
			}
			return nil, fmt.Errorf("session: %w", err)
		}
		reads, writes = append(reads, r), append(writes, w)
	}
	cmd.Stdout, cmd.Stderr = writes[0], writes[1]
	err = cmd.Start()
	for _, w := range writes {
		w.Close()
	}
	if err != nil {
		for _, r := range reads {
			r.Close()
		}
		return nil, fmt.Errorf("session: cannot start the helper: %w", err)
	}
	p := &Process{cmd: cmd, stdin: stdin, stdout: reads[0], stderr: reads[1], done: make(chan struct{})}
	// The helper reads the whole request before anything else, so this
	// write cannot wait on the helper's output; a helper that died already
	// shows in Wait.
	stdin.Write(data)
	go func() {
		select {
		case <-ctx.Done():
			p.End()
		case <-p.done:
		}
	}()
	return p, nil
}

// Run runs c through the helper and waits for it, collecting its output.
// A command that ran is a Result and a nil error, whatever its exit code;
// when ctx is cancelled the command is ended and ctx's error returned with
// the Result.
func (u *UserRunner) Run(ctx context.Context, c Command) (Result, error) {
	p, err := u.Start(ctx, c)
	if err != nil {
		return Result{}, err
	}
	var stdout, stderr bytes.Buffer
	var reading sync.WaitGroup
	reading.Go(func() { io.Copy(&stdout, p.stdout) })
	reading.Go(func() { io.Copy(&stderr, p.stderr) })
	outcome, err := p.Wait()
	read := make(chan struct{})
	go func() {
		reading.Wait()
		close(read)
	}()
	select {
	case <-read:
	case <-time.After(readDelay):
		// A process that left the command's group still holds the output.
	}
	p.stdout.Close()
	p.stderr.Close()
	<-read
	if err != nil {
		return Result{}, err
	}
	res := Result{Outcome: outcome, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if outcome.Ended && ctx.Err() != nil {
		return res, ctx.Err()
	}
	return res, nil
}

// ReadFile reads the file at path as the session user. A file that does
// not exist is an error wrapping fs.ErrNotExist.
func (u *UserRunner) ReadFile(ctx context.Context, path string) ([]byte, error) {
	res, err := u.Run(ctx, Command{Argv: []string{"sh", "-c", `test -e "$1" || exit 66; exec cat -- "$1"`, "sh", path}})
	if err != nil {
		return nil, err
	}
	switch res.ExitCode {
	case 0:
		return res.Stdout, nil
	case notFound:
		return nil, fmt.Errorf("%s: %w", path, fs.ErrNotExist)
	}
	return nil, fmt.Errorf("reading %s: %s", path, reason(res, nil))
}

// WriteFile writes data to the file at path as the session user, making
// its directory first.
func (u *UserRunner) WriteFile(ctx context.Context, path string, data []byte) error {
	if data == nil {
		data = []byte{}
	}
	res, err := u.Run(ctx, Command{Argv: []string{"sh", "-c", `mkdir -p -- "$(dirname -- "$1")" && cat > "$1"`, "sh", path}, Input: data})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("writing %s: %s", path, reason(res, nil))
	}
	return nil
}

// RemoveAll removes path and everything under it as the session user; a
// path that does not exist is no error.
func (u *UserRunner) RemoveAll(ctx context.Context, path string) error {
	res, err := u.Run(ctx, Command{Argv: []string{"rm", "-rf", "--", path}})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("removing %s: %s", path, reason(res, nil))
	}
	return nil
}

// Identity is the identity that makes a command.Runner run its commands
// through the helper: the process it starts becomes the helper, and the
// command line, its directory and its variables travel on the helper's
// standard input, which stays open until the Runner ends the command.
func (u *UserRunner) Identity() command.Identity {
	return func(cmd *exec.Cmd) (func(), error) {
		data, err := json.Marshal(request{Argv: cmd.Args, Dir: cmd.Dir, Env: cmd.Env, GraceMS: u.grace.Milliseconds()})
		if err != nil {
			return nil, err
		}
		argv := u.runAs(u.user, u.exe)
		path, err := exec.LookPath(argv[0])
		if err != nil {
			return nil, fmt.Errorf("cannot start the helper: %w", err)
		}
		cmd.Path, cmd.Args = path, argv
		u.prepare(cmd)
		in := &heldInput{data: data, closed: make(chan struct{})}
		cmd.Stdin = in
		return in.close, nil
	}
}

// heldInput gives its data, then holds the reader until it is closed, upon
// which the reader sees the end.
type heldInput struct {
	data      []byte
	closed    chan struct{}
	closeOnce sync.Once
}

func (h *heldInput) Read(p []byte) (int, error) {
	if len(h.data) > 0 {
		n := copy(p, h.data)
		h.data = h.data[n:]
		return n, nil
	}
	<-h.closed
	return 0, io.EOF
}

func (h *heldInput) close() { h.closeOnce.Do(func() { close(h.closed) }) }
