package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/agent-fox-dev/agentkit-go/core"
)

// HelperArg is the first argument that starts nightshiftd as the helper.
const HelperArg = "session-helper"

// DefaultGrace is how long the helper waits after SIGTERM before it kills
// what remains of the command's process group.
const DefaultGrace = 10 * time.Second

// startFailed is the helper's exit code when it cannot start the command,
// as a shell's for a command it cannot find.
const startFailed = 127

// groupPoll is how often the helper asks, after SIGTERM, whether the
// command's group still has a process.
const groupPoll = 10 * time.Millisecond

// outputDelay is how long the helper waits, once the command's group is
// gone, for a process that left the group to let go of its output.
const outputDelay = 2 * time.Second

// request is the one JSON document the helper reads from its standard
// input. The command, its directory and its variables travel here rather
// than as arguments, which any user of the machine can list.
type request struct {
	Argv []string `json:"argv"`
	Dir  string   `json:"dir"`
	Env  []string `json:"env"`
	// Input is the command's standard input; without it the command reads
	// nothing.
	Input []byte `json:"input,omitempty"`
	// GraceMS is the time between SIGTERM and SIGKILL, in milliseconds;
	// zero is DefaultGrace.
	GraceMS int64 `json:"grace_ms,omitempty"`
	// Review, when set, is run in Dir instead of Argv.
	Review *Review `json:"review,omitempty"`
	// Hold makes the helper the holder of a command's group id instead
	// (see holdGroup).
	Hold bool `json:"hold,omitempty"`
}

// HelperOption configures HelperMain.
type HelperOption func(*helperConfig)

// helperConfig is what the options of HelperMain set.
type helperConfig struct {
	client core.ProviderClient
}

// WithProviderClient makes a review call client instead of the provider
// its request names, as a test's scripted provider.
func WithProviderClient(client core.ProviderClient) HelperOption {
	return func(c *helperConfig) { c.client = client }
}

// HelperMain is the helper: nightshiftd started with HelperArg, as the
// session user (through sudo) or as the daemon's user when sessions are
// unisolated. It reads one request from stdin and runs its command in the
// directory given, in a process group of its own, with HOME, USER, LOGNAME
// and PATH as the helper has them, PWD, the variables given and nothing
// else. The group's id is the process id of a holder, a second helper
// that left the group: the system gives the id to no other group until the
// helper reaps the holder, so a signal to the group reaches only the
// command's processes (docs/adr/04). The command's output goes to stdout and stderr, and the helper
// exits with the command's exit code (128 plus the signal's number for a
// command a signal ended), or 127 when it cannot start it. A request that
// carries a review is run by the helper itself instead (see runReview).
//
// When stdin reaches its end before the command has exited, because the
// daemon ended the command or the daemon itself ended, the helper sends
// SIGTERM to the command's group, waits until the group is empty, sends
// SIGKILL to what remains of it after the grace, and exits: a daemon cannot
// signal a process of another user, and no command outlives the daemon.
// When the command exits by itself, what it left running in its group is
// killed before the helper exits.
func HelperMain(stdin io.Reader, stdout, stderr io.Writer, opts ...HelperOption) int {
	// A daemon that ended closed the helper's output too; a write there
	// must fail rather than kill the helper before it ends the command.
	// A signal that is handled, unlike one that is ignored, is not passed
	// on to the command.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)

	dec := json.NewDecoder(stdin)
	var req request
	if err := dec.Decode(&req); err != nil {
		fmt.Fprintf(stderr, "%s: reading the command: %v\n", HelperArg, err)
		return startFailed
	}
	var cfg helperConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	grace := DefaultGrace
	if req.GraceMS > 0 {
		grace = time.Duration(req.GraceMS) * time.Millisecond
	}
	if req.Hold {
		return leaveGroup(io.MultiReader(dec.Buffered(), stdin), stdout, stderr)
	}
	if req.Review != nil {
		return runReview(req, io.MultiReader(dec.Buffered(), stdin), stdout, stderr, grace, cfg.client)
	}
	if len(req.Argv) == 0 {
		fmt.Fprintf(stderr, "%s: the command is empty\n", HelperArg)
		return startFailed
	}
	dir := req.Dir
	if dir == "" {
		dir = "/"
	}

	path, err := lookPath(req.Argv[0])
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", HelperArg, err)
		return startFailed
	}
	cmd := exec.Command(path, req.Argv[1:]...)
	cmd.Args[0] = req.Argv[0]
	cmd.Dir = dir
	cmd.Env = commandEnv(dir, req.Env)
	hold, err := holdGroup()
	if err != nil {
		fmt.Fprintf(stderr, "%s: holding the command's process group: %v\n", HelperArg, err)
		return startFailed
	}
	defer hold.release()
	pgid := hold.pgid()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	if req.Input != nil {
		cmd.Stdin = bytes.NewReader(req.Input)
	}
	// Pipes of the helper's own, rather than its output passed on, show
	// when every process of the command has let go of them.
	copied, outputs, err := passOutput(cmd, stdout, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", HelperArg, err)
		return startFailed
	}
	if err := cmd.Start(); err != nil {
		for _, f := range outputs {
			f.Close()
		}
		fmt.Fprintf(stderr, "%s: %v\n", HelperArg, err)
		return startFailed
	}
	closeWriteEnds(cmd)
	exited := make(chan struct{})
	go func() {
		cmd.Wait()
		close(exited)
	}()
	if err := hold.leave(); err != nil {
		syscall.Kill(-pgid, syscall.SIGKILL)
		<-exited
		for _, f := range outputs {
			f.Close()
		}
		fmt.Fprintf(stderr, "%s: holding the command's process group: %v\n", HelperArg, err)
		return startFailed
	}

	ended := make(chan struct{})
	go func() {
		io.Copy(io.Discard, io.MultiReader(dec.Buffered(), stdin))
		close(ended)
	}()
	select {
	case <-exited:
		syscall.Kill(-pgid, syscall.SIGKILL)
	case <-ended:
		syscall.Kill(-pgid, syscall.SIGTERM)
		endGroup(pgid, exited, grace)
	}
	select {
	case <-copied:
	case <-time.After(outputDelay):
	}
	for _, f := range outputs {
		f.Close()
	}
	return exitCode(cmd.ProcessState)
}

// endGroup waits, once the command's group was sent SIGTERM, until the
// group is empty, and sends SIGKILL to what remains of it when grace has
// passed; it returns once the command is reaped. That the command has
// exited and let go of its output does not show the group empty: a process
// of it that ignores SIGTERM and writes elsewhere is still there, and has
// the grace to end. A group counts as having a process until the command
// is reaped, so it is asked only after that; its id stays the holder's
// meanwhile, and names no other group when the SIGKILL is sent.
func endGroup(pgid int, exited <-chan struct{}, grace time.Duration) {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	poll := time.NewTicker(groupPoll)
	defer poll.Stop()
	reaped := exited
	gone := false
	for {
		select {
		case <-reaped:
			gone, reaped = true, nil
		case <-poll.C:
		case <-timer.C:
			syscall.Kill(-pgid, syscall.SIGKILL)
			<-exited
			return
		}
		if gone && errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
			return
		}
	}
}

// groupHold is the holder of a command's group id: a second helper, a
// child of this one, whose process id is the group's.
type groupHold struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   io.Reader
}

// left is what the holder writes once it has left its group.
const left = "left\n"

// holdGroup starts the holder as the leader of a new process group, for
// the command to join. A group's id can be taken again only by a process
// with that process id, and a process id is given to no new process while
// one that has it is not reaped. The command itself cannot hold it: the
// group is known to be empty only once the command is reaped, and with
// the command as its leader its id would be free from then on, for
// another group to take before the SIGKILL at the grace.
func holdGroup() (*groupHold, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, HelperArg)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	h := &groupHold{cmd: cmd, stdin: stdin, out: out}
	if err := json.NewEncoder(stdin).Encode(request{Hold: true}); err != nil {
		h.release()
		return nil, err
	}
	return h, nil
}

// pgid is the id of the group the holder leads.
func (h *groupHold) pgid() int { return h.cmd.Process.Pid }

// leave makes the holder leave its group, once the command has joined it,
// and exit. A holder that stayed, running or exited, would make the group
// look as if it still had a process of the command's.
func (h *groupHold) leave() error {
	h.stdin.Close()
	answer, err := io.ReadAll(h.out)
	if err != nil {
		return err
	}
	if string(answer) != left {
		return errors.New("the holder did not leave the group")
	}
	return nil
}

// release reaps the holder, which frees the group's id: nothing is sent
// to the group after it.
func (h *groupHold) release() {
	h.stdin.Close()
	h.cmd.Wait()
}

// leaveGroup is the holder: it waits for the end of its input, which says
// that the command has joined its group, moves to the group of the helper
// that started it, says so and exits. Its process id stays the group's
// until that helper reaps it.
func leaveGroup(stdin io.Reader, stdout, stderr io.Writer) int {
	io.Copy(io.Discard, stdin)
	pgid, err := syscall.Getpgid(os.Getppid())
	if err == nil {
		err = syscall.Setpgid(0, pgid)
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s: leaving the command's process group: %v\n", HelperArg, err)
		return 1
	}
	io.WriteString(stdout, left)
	return 0
}

// lookPath finds the executable name in the absolute directories of the
// helper's PATH. A relative one would name a directory under the
// command's, which the command's user may have written.
func lookPath(name string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("exec: %q: executable file not found in $PATH", name)
}

// commandEnv is the command's environment: HOME, USER, LOGNAME and PATH of
// the helper's own, PWD, and the variables given, which win.
func commandEnv(dir string, given []string) []string {
	var env []string
	for _, key := range []string{"HOME", "USER", "LOGNAME", "PATH"} {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	// PWD names the directory as given, as os/exec sets it for a command
	// without an environment of its own.
	env = append(env, "PWD="+dir)
	return append(env, given...)
}

// passOutput gives cmd a pipe for each of its two streams and copies them
// to stdout and stderr. copied is closed once both reached their end; the
// read ends are returned for the caller to close.
func passOutput(cmd *exec.Cmd, stdout, stderr io.Writer) (copied chan struct{}, readEnds []*os.File, err error) {
	copied = make(chan struct{})
	var writeEnds []*os.File
	for range 2 {
		r, w, err := os.Pipe()
		if err != nil {
			for _, f := range append(readEnds, writeEnds...) {
				f.Close()
			}
			return nil, nil, err
		}
		readEnds, writeEnds = append(readEnds, r), append(writeEnds, w)
	}
	cmd.Stdout, cmd.Stderr = writeEnds[0], writeEnds[1]
	done := make(chan struct{}, 2)
	for i, to := range []io.Writer{stdout, stderr} {
		go func() {
			// Once the daemon stopped reading, the output is still read,
			// so that the command does not block on a full pipe.
			if _, err := io.Copy(to, readEnds[i]); err != nil {
				io.Copy(io.Discard, readEnds[i])
			}
			done <- struct{}{}
		}()
	}
	go func() {
		<-done
		<-done
		close(copied)
	}()
	return copied, readEnds, nil
}

// closeWriteEnds closes the helper's copy of the write ends of the
// command's output pipes, so that their reader sees the end once every
// process of the command has closed its own.
func closeWriteEnds(cmd *exec.Cmd) {
	for _, w := range []io.Writer{cmd.Stdout, cmd.Stderr} {
		if f, ok := w.(*os.File); ok {
			f.Close()
		}
	}
}

// exitCode is the exit code of a process that ended, 128 plus the signal's
// number for one a signal ended.
func exitCode(state *os.ProcessState) int {
	if state == nil {
		return startFailed
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return state.ExitCode()
}
