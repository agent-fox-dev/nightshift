// Package command runs a shell command line in a directory with a timeout,
// keeping the tail of its output. The health command, the gate and the
// sessions' commands all run foreign code in a checkout through it, so it
// bounds the time a command takes, the memory its output takes and the
// user it runs as.
package command

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// MaxLineBytes is the length a kept line of output is cut at.
const MaxLineBytes = 4096

// waitDelay is how long Run waits, once the command has ended, for the
// processes it started to let go of its output pipe.
const waitDelay = 2 * time.Second

// Spec is one command to run.
type Spec struct {
	// Dir is the directory the command runs in; it must exist.
	Dir string
	// Line is the command line, run with sh -c.
	Line string
	// Timeout is how long the command may run; greater than zero.
	Timeout time.Duration
	// TailLines is how many of the last lines of output are kept; greater
	// than zero.
	TailLines int
	// Env holds KEY=value entries added to the daemon's environment, or,
	// with an identity, the command's only variables beside PWD and those
	// the identity gives it.
	Env []string
	// StdoutBytes, when greater than zero, keeps standard output apart
	// from standard error: the Result's Stdout holds its first StdoutBytes
	// bytes, and its Tail standard error alone. The caller then reads what
	// the command itself printed from a pipe only the command's processes
	// hold, not from a file they could replace.
	StdoutBytes int
}

// Result is how a command that ran ended.
type Result struct {
	// ExitCode is the command's exit status; 128 plus the signal's number
	// for a command a signal ended.
	ExitCode int
	// TimedOut reports that the command was killed at its timeout.
	TimedOut bool
	// Tail is the last lines of standard output and standard error
	// together, in the order written, without line ends, each cut at
	// MaxLineBytes; of standard error alone with Spec.StdoutBytes.
	Tail []string
	// Stdout is the start of standard output, with Spec.StdoutBytes, and
	// StdoutCut reports that the command wrote more than was kept.
	Stdout    []byte
	StdoutCut bool
}

// Identity prepares a command to run as another operating-system user, for
// example by setting cmd.SysProcAttr.Credential, or by making the process
// started a helper that runs the command as that user. It is called with
// the command's Dir, Env and SysProcAttr set, before the command starts;
// Env then holds PWD and Spec.Env alone, never the daemon's environment,
// which the identity decides about. An error keeps it from starting.
//
// end, when not nil, ends the command: Run calls it in place of
// signalling the process group, at the timeout, at a cancel and once the
// process has exited, because the daemon cannot signal a process of
// another user.
type Identity func(cmd *exec.Cmd) (end func(), err error)

// Runner runs commands. The zero value is ready for use and runs them as
// the daemon's user; it is safe for concurrent use.
type Runner struct {
	mu       sync.Mutex
	identity Identity
	// timer, when set, gives the channel a command's timeout fires on.
	timer func(time.Duration) <-chan time.Time
	// beforeSignal, when set, is called with the group's id each time Run
	// is about to signal a command's process group; a test watches it.
	beforeSignal func(pgid int)
}

// SetIdentity applies id to every process Run starts from now on; nil
// runs them as the daemon's user again.
func (r *Runner) SetIdentity(id Identity) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.identity = id
}

// SetTimer makes Run wait for a command's timeout on the channel that
// timer, given the spec's Timeout, returns at the start, in place of a timer
// of the wall clock; nil restores that. A test sets it to time a command out
// once the command has reached a point of its choosing, so that the result
// does not depend on how soon a loaded machine runs the command.
func (r *Runner) SetTimer(timer func(time.Duration) <-chan time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.timer = timer
}

// Run runs spec.Line with sh -c in spec.Dir and waits for it. A command
// that ran is a Result and a nil error, whatever its exit code. At the
// timeout the command's process group is killed and the Result says
// TimedOut; when ctx is cancelled the group is killed too and ctx's error
// is returned. Once the shell has exited, and before it is reaped, the
// group is killed whatever the way it ended, so that nothing the command
// left behind runs on. A spec that cannot run, a process that cannot
// start, or a system where Run cannot wait for the shell without reaping
// it (other than Linux, macOS and the BSDs) is an error with the zero
// Result.
func (r *Runner) Run(ctx context.Context, spec Spec) (Result, error) {
	r.mu.Lock()
	identity, setTimer := r.identity, r.timer
	r.mu.Unlock()
	if err := validate(spec, identity == nil); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	dir, err := filepath.Abs(spec.Dir)
	if err != nil {
		return Result{}, fmt.Errorf("command: directory %s: %w", spec.Dir, err)
	}

	cmd := exec.Command("sh", "-c", spec.Line)
	cmd.Dir = dir
	// PWD is the directory, as os/exec sets it for a command with no Env of
	// its own, so that the shell's pwd names Dir as given.
	base := os.Environ()
	if identity != nil {
		base = nil
	}
	cmd.Env = append(append(base, "PWD="+dir), spec.Env...)
	// A group of its own lets a timeout kill every process the command
	// started, not only the shell.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var end func()
	if identity != nil {
		if end, err = identity(cmd); err != nil {
			return Result{}, fmt.Errorf("command: identity: %w", err)
		}
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.Setpgid = true
	}

	// One pipe for both streams keeps their lines in the order written.
	pr, pw, err := os.Pipe()
	if err != nil {
		return Result{}, fmt.Errorf("command: %w", err)
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	// Standard output that is kept has a pipe of its own.
	var outR, outW *os.File
	if spec.StdoutBytes > 0 {
		if outR, outW, err = os.Pipe(); err != nil {
			pr.Close()
			pw.Close()
			return Result{}, fmt.Errorf("command: %w", err)
		}
		cmd.Stdout = outW
	}
	if err := cmd.Start(); err != nil {
		for _, f := range []*os.File{pr, pw, outR, outW} {
			if f != nil {
				f.Close()
			}
		}
		return Result{}, fmt.Errorf("command: cannot start sh: %w", err)
	}
	// The command holds the write end now; with the parent's closed, the
	// reader sees the end of output once every process of the command has
	// closed its own.
	pw.Close()
	tail := newRing(spec.TailLines)
	var stdout []byte
	var stdoutCut bool
	read := make(chan struct{})
	go func() {
		defer close(read)
		kept := make(chan struct{})
		go func() {
			defer close(kept)
			if outR != nil {
				stdout, stdoutCut = readStart(outR, spec.StdoutBytes)
			}
		}()
		readLines(pr, tail)
		<-kept
	}()
	if outW != nil {
		outW.Close()
		defer outR.Close()
	}
	// The shell is reaped only once its group has been signalled: until
	// then its process id, which is the group's, can name no other group.
	exited := make(chan error, 1)
	go func() { exited <- AwaitExit(cmd.Process.Pid) }()

	var timeout <-chan time.Time
	if setTimer != nil {
		timeout = setTimer(spec.Timeout)
	} else {
		timer := time.NewTimer(spec.Timeout)
		defer timer.Stop()
		timeout = timer.C
	}
	var timedOut bool
	var awaitErr, ctxErr error
	select {
	case awaitErr = <-exited:
	case <-timeout:
		timedOut = true
		r.killGroup(cmd, end)
		awaitErr = <-exited
	case <-ctx.Done():
		ctxErr = ctx.Err()
		r.killGroup(cmd, end)
		awaitErr = <-exited
	}
	// The processes the command left behind end with it, so that none runs
	// on in the checkout or holds the pipe.
	r.killGroup(cmd, end)
	waitErr := cmd.Wait()
	select {
	case <-read:
	case <-time.After(waitDelay):
		// A process that left the group still holds the pipe; stop reading.
		pr.Close()
		if outR != nil {
			outR.Close()
		}
		<-read
	}
	pr.Close()

	if awaitErr != nil {
		return Result{}, fmt.Errorf("command: cannot wait for sh: %w", awaitErr)
	}
	res := Result{TimedOut: timedOut, Tail: tail.lines(), Stdout: stdout, StdoutCut: stdoutCut}
	if ctxErr != nil {
		return res, ctxErr
	}
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		return Result{}, fmt.Errorf("command: %w", waitErr)
	}
	res.ExitCode = ExitCode(cmd.ProcessState)
	return res, nil
}

// validate refuses a spec that cannot run. Its directory is checked only
// for a command run as the daemon's user: one run as another user is in a
// directory of that user's, which the helper checks as that user.
func validate(spec Spec, checkDir bool) error {
	if spec.Line == "" {
		return errors.New("command: the command line is empty")
	}
	if spec.Timeout <= 0 {
		return fmt.Errorf("command: the timeout %v is not greater than zero", spec.Timeout)
	}
	if spec.TailLines <= 0 {
		return fmt.Errorf("command: the tail of %d lines is not greater than zero", spec.TailLines)
	}
	if !checkDir {
		return nil
	}
	info, err := os.Stat(spec.Dir)
	if err != nil {
		return fmt.Errorf("command: directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("command: %s is not a directory", spec.Dir)
	}
	return nil
}

// killGroup kills the command's process group, or ends the command through
// end when the identity gave one. The group's id is the shell's process
// id, which no other group can take while the shell is not reaped.
func (r *Runner) killGroup(cmd *exec.Cmd, end func()) {
	if end != nil {
		end()
		return
	}
	if r.beforeSignal != nil {
		r.beforeSignal(cmd.Process.Pid)
	}
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// ExitCode is the exit code of a process that ended, 128 plus the
// signal's number for one a signal ended, as a shell reports it.
func ExitCode(state *os.ProcessState) int {
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return state.ExitCode()
}

// readLines reads r to its end into tail, cutting each line at
// MaxLineBytes as it reads, so that memory stays bounded for output of any
// size, a line without an end included.
func readLines(r io.Reader, tail *ring) {
	br := bufio.NewReaderSize(r, MaxLineBytes)
	line := make([]byte, 0, MaxLineBytes)
	pending := false // line holds bytes of a line not yet ended
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			pending = true
			ended := chunk[len(chunk)-1] == '\n'
			if ended {
				chunk = chunk[:len(chunk)-1]
			}
			if room := MaxLineBytes - len(line); len(chunk) > room {
				chunk = chunk[:room]
			}
			line = append(line, chunk...)
			if ended {
				tail.add(string(line))
				line, pending = line[:0], false
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if pending {
				tail.add(string(line))
			}
			return
		}
	}
}

// readStart reads r to its end and returns its first n bytes, and whether
// there were more: the rest is read and dropped, so that memory stays
// bounded and the command does not block on a full pipe.
func readStart(r io.Reader, n int) (start []byte, cut bool) {
	start, _ = io.ReadAll(io.LimitReader(r, int64(n)))
	rest, _ := io.Copy(io.Discard, r)
	return start, rest > 0
}

// ring keeps the last size lines added to it. It grows as lines come, so
// that a large size costs nothing for a command that writes little.
type ring struct {
	buf   []string
	size  int
	start int // the oldest line once the ring is full
}

func newRing(size int) *ring { return &ring{size: size} }

func (r *ring) add(line string) {
	if len(r.buf) < r.size {
		r.buf = append(r.buf, line)
		return
	}
	r.buf[r.start] = line
	r.start = (r.start + 1) % r.size
}

// lines is the kept lines, oldest first; never nil.
func (r *ring) lines() []string {
	out := make([]string, 0, len(r.buf))
	out = append(out, r.buf[r.start:]...)
	return append(out, r.buf[:r.start]...)
}

// fileTimeout bounds a file operation the Runner runs.
const fileTimeout = 5 * time.Minute

// MkdirAll makes the directory path and its parents as the runner's user,
// so that it is that user's to write in.
func (r *Runner) MkdirAll(ctx context.Context, path string) error {
	return r.file(ctx, "mkdir -p -- "+Quote(path), "making "+path)
}

// RemoveAll removes path and everything under it as the runner's user,
// who can remove what its commands wrote; a path that does not exist is no
// error.
func (r *Runner) RemoveAll(ctx context.Context, path string) error {
	return r.file(ctx, "rm -rf -- "+Quote(path), "removing "+path)
}

func (r *Runner) file(ctx context.Context, line, what string) error {
	res, err := r.Run(ctx, Spec{Dir: "/", Line: line, Timeout: fileTimeout, TailLines: 1})
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if res.TimedOut || res.ExitCode != 0 {
		last := fmt.Sprintf("exited %d", res.ExitCode)
		if len(res.Tail) > 0 {
			last = res.Tail[0]
		}
		return fmt.Errorf("%s: %s", what, last)
	}
	return nil
}

// Quote quotes s for sh, so that no character of it is the shell's.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
