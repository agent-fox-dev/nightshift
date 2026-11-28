// Package notify tells the person that something needs them, by running
// the command [notify].command names with one JSON document of the event on
// its standard input. The inbox calls it when a decision opens or a
// reminder is written and when the hub's outage is noted; other packages
// call Notify with their own events (workspace_red, workspace_held, brief).
//
// The command runs with sh -c as the daemon's user, not through
// internal/command, whose commands run as the session's user once a
// session identity is set.
package notify

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
)

// DefaultTimeout is how long a command may run unless WithTimeout says
// otherwise.
const DefaultTimeout = 30 * time.Second

// maxLineBytes is the length the first line of a command's error output is
// cut at.
const maxLineBytes = 4096

// waitDelay is how long a command's error output is read, once its process
// group has ended, for a process that left the group and still holds it.
const waitDelay = 2 * time.Second

// DecisionRef is the decision an event is about.
type DecisionRef struct {
	ID       int64    `json:"id"`
	Kind     string   `json:"kind"`
	Question string   `json:"question"`
	Options  []string `json:"options"`
}

// Event is what the command is told: the event's name and time, and the
// workspace, item, thread (its URL path) and decision it is about, each
// left out of the document where there is none.
type Event struct {
	Event     string       `json:"event"`
	Time      time.Time    `json:"time"`
	Workspace string       `json:"workspace,omitempty"`
	Item      int64        `json:"item,omitempty"`
	Thread    string       `json:"thread,omitempty"`
	Decision  *DecisionRef `json:"decision,omitempty"`
}

// Option configures a Notifier.
type Option func(*Notifier)

// WithTimeout makes d the time a command may run before its process group
// is ended, instead of DefaultTimeout.
func WithTimeout(d time.Duration) Option {
	return func(n *Notifier) {
		if d > 0 {
			n.timeout = d
		}
	}
}

// Notifier runs the notification command once for each event. Its methods
// are safe for concurrent use.
type Notifier struct {
	command string
	logger  io.Writer
	timeout time.Duration
	// started, when set, is called with the process id of each command
	// started; a test watches it.
	started func(pid int)

	// logMu makes the lines of concurrent commands whole.
	logMu sync.Mutex

	mu      sync.Mutex
	stopped bool
	// stop is closed by Stop, which ends every command still running.
	stop    chan struct{}
	running sync.WaitGroup
}

// New returns the notifier of command, which writes one line to logger for
// each command that fails. An empty command makes Notify do nothing.
func New(command string, logger io.Writer, opts ...Option) *Notifier {
	n := &Notifier{command: command, logger: logger, timeout: DefaultTimeout, stop: make(chan struct{})}
	if n.logger == nil {
		n.logger = io.Discard
	}
	for _, opt := range opts {
		opt(n)
	}
	return n
}

// Notify starts the command for ev and returns without waiting for it. An
// event without a time is given the current time. A command that exits
// with a code other than 0, cannot be started or is still running at the
// timeout is written to the log as one line, and is not run again for ev;
// a command still running at the timeout is ended with every process of
// its group. After Stop, Notify does nothing.
func (n *Notifier) Notify(ev Event) {
	if n.command == "" {
		return
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	ev.Time = ev.Time.UTC()
	doc, err := json.Marshal(ev)
	if err != nil {
		n.logf("notify: %s: %v", ev.Event, err)
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stopped {
		return
	}
	n.running.Add(1)
	go func() {
		defer n.running.Done()
		n.run(ev.Event, doc)
	}()
}

// Wait returns when no command started by Notify is running.
func (n *Notifier) Wait() { n.running.Wait() }

// Stop ends every command still running, with the processes it started,
// and returns once they have ended; Notify starts none after it. It is the
// daemon's shutdown step notify, since nothing waits for these commands.
func (n *Notifier) Stop() {
	n.mu.Lock()
	if !n.stopped {
		n.stopped = true
		close(n.stop)
	}
	n.mu.Unlock()
	n.running.Wait()
}

// run runs the command once with doc on its standard input and writes the
// line of a failure to the log.
func (n *Notifier) run(event string, doc []byte) {
	cmd := exec.Command("sh", "-c", n.command)
	cmd.Stdin = bytes.NewReader(doc)
	// A group of its own lets the timeout end every process the command
	// started, not only the shell.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pr, pw, err := os.Pipe()
	if err != nil {
		n.logf("notify: %s: %v", event, err)
		return
	}
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		n.logf("notify: %s: %v", event, err)
		return
	}
	pw.Close()
	if n.started != nil {
		n.started(cmd.Process.Pid)
	}
	first := make(chan string, 1)
	go func() { first <- firstLine(pr) }()
	// The shell is reaped only once its group has been signalled: until
	// then its process id, which is the group's, can name no other group.
	exited := make(chan error, 1)
	go func() { exited <- command.AwaitExit(cmd.Process.Pid) }()

	timer := time.NewTimer(n.timeout)
	defer timer.Stop()
	var timedOut, stopped bool
	var awaitErr error
	select {
	case awaitErr = <-exited:
	case <-timer.C:
		timedOut = true
		killGroup(cmd)
		awaitErr = <-exited
	case <-n.stop:
		stopped = true
		killGroup(cmd)
		awaitErr = <-exited
	}
	// What the command left running ends with it.
	killGroup(cmd)
	waitErr := cmd.Wait()
	var line string
	select {
	case line = <-first:
	case <-time.After(waitDelay):
		// A process that left the group still holds the pipe.
		pr.Close()
		line = <-first
	}
	pr.Close()

	var exitErr *exec.ExitError
	switch {
	case stopped:
	case awaitErr != nil:
		n.logf("notify: %s: cannot wait for sh: %v", event, awaitErr)
	case timedOut:
		n.logf("notify: %s: timed out after %v%s", event, n.timeout, suffix(line))
	case waitErr == nil:
	case errors.As(waitErr, &exitErr):
		n.logf("notify: %s: exit %d%s", event, exitCode(cmd.ProcessState), suffix(line))
	default:
		n.logf("notify: %s: %v", event, waitErr)
	}
}

// killGroup kills the command's process group. The group's id is the
// shell's process id, which no other group can take while the shell is
// not reaped.
func killGroup(cmd *exec.Cmd) { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }

func exitCode(state *os.ProcessState) int {
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return state.ExitCode()
}

// firstLine returns the first line r holds, cut at maxLineBytes, and reads
// the rest to its end, so that the command never blocks on a full pipe.
func firstLine(r io.Reader) string {
	br := bufio.NewReaderSize(r, maxLineBytes)
	line, _ := br.ReadSlice('\n')
	out := string(bytes.TrimRight(line, "\r\n"))
	io.Copy(io.Discard, br)
	return out
}

// suffix is ": line", or nothing for a command that wrote no error output.
func suffix(line string) string {
	if line == "" {
		return ""
	}
	return ": " + line
}

// logf writes one line to the log.
func (n *Notifier) logf(format string, args ...any) {
	n.logMu.Lock()
	defer n.logMu.Unlock()
	fmt.Fprintf(n.logger, format+"\n", args...)
}
