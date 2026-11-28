package notify_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/notify"
)

var t0 = time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)

// logBuffer is a log the notifier writes to while the test reads it.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// lines is the lines written so far.
func (b *logBuffer) lines() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := strings.TrimSuffix(b.buf.String(), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// starts records the processes a notifier starts.
type starts struct {
	mu   sync.Mutex
	pids []int
	next chan int
}

// watch makes n report every command it starts to the returned record.
func watch(n *notify.Notifier) *starts {
	s := &starts{next: make(chan int, 10)}
	notify.OnStart(n, func(pid int) {
		s.mu.Lock()
		s.pids = append(s.pids, pid)
		s.mu.Unlock()
		s.next <- pid
	})
	return s
}

func (s *starts) count() int { return len(s.all()) }

// all is the process ids of the commands started so far.
func (s *starts) all() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.pids...)
}

// wait returns the process id of the next command started, failing the
// test unless one starts within 5 seconds.
func (s *starts) wait(t *testing.T) int {
	t.Helper()
	select {
	case pid := <-s.next:
		return pid
	case <-time.After(5 * time.Second):
		t.Fatal("no command was started within 5 seconds")
		return 0
	}
}

// gone fails the test unless the process pid has ended within 5 seconds;
// a process the command left behind is reaped by init, not by the test.
func gone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("the process %d is still alive (%v)", pid, err)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// quote is path as one word of a shell command line.
func quote(path string) string { return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'" }

func TestNotify_WritesTheEventAsOneJSONDocument(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ev   notify.Event
		want map[string]any
	}{
		{
			name: "a decision with its workspace, item and thread",
			ev: notify.Event{
				Event: "decision_opened", Time: t0, Workspace: "demo", Item: 12, Thread: "/api/v1/threads/31",
				Decision: &notify.DecisionRef{ID: 5, Kind: "plan", Question: "Approve?", Options: []string{"approve", "revise"}},
			},
			want: map[string]any{
				"event": "decision_opened", "time": "2026-11-28T09:00:00Z", "workspace": "demo", "item": 12.0,
				"thread":   "/api/v1/threads/31",
				"decision": map[string]any{"id": 5.0, "kind": "plan", "question": "Approve?", "options": []any{"approve", "revise"}},
			},
		},
		{
			name: "an event of no workspace, its time in UTC",
			ev:   notify.Event{Event: "hub_unreachable", Time: t0.In(time.FixedZone("CET", 3600))},
			want: map[string]any{"event": "hub_unreachable", "time": "2026-11-28T09:00:00Z"},
		},
		{
			name: "a workspace's event without an item or a decision",
			ev:   notify.Event{Event: "workspace_red", Time: t0, Workspace: "demo", Thread: "/api/v1/threads/4"},
			want: map[string]any{"event": "workspace_red", "time": "2026-11-28T09:00:00Z", "workspace": "demo", "thread": "/api/v1/threads/4"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			doc := filepath.Join(t.TempDir(), "doc.json")
			var log logBuffer
			n := notify.New("cat > "+quote(doc), &log)
			started := watch(n)

			n.Notify(tt.ev)
			n.Wait()

			if c := started.count(); c != 1 {
				t.Errorf("the command was started %d times, want once", c)
			}
			if lines := log.lines(); len(lines) != 0 {
				t.Errorf("the log holds %q, want nothing", lines)
			}
			data, err := os.ReadFile(doc)
			if err != nil {
				t.Fatalf("the command wrote no document: %v", err)
			}
			dec := json.NewDecoder(bytes.NewReader(data))
			var got map[string]any
			if err := dec.Decode(&got); err != nil {
				t.Fatalf("the standard input %q is no JSON document: %v", data, err)
			}
			if err := dec.Decode(new(any)); err != io.EOF {
				t.Errorf("the standard input %q holds more than one document", data)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("the document is %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNotify_StartsTheCommandWithoutWaitingForIt(t *testing.T) {
	t.Parallel()
	var log logBuffer
	n := notify.New("sleep 2", &log)
	t.Cleanup(n.Stop)
	started := watch(n)

	begin := time.Now()
	n.Notify(notify.Event{Event: "brief", Time: t0})
	if took := time.Since(begin); took > 100*time.Millisecond {
		t.Errorf("Notify took %v, want it to return within 100ms", took)
	}
	started.wait(t)

	// Without a command nothing is started.
	none := notify.New("", &log)
	nothing := watch(none)
	none.Notify(notify.Event{Event: "brief", Time: t0})
	none.Wait()
	if c := nothing.count(); c != 0 {
		t.Errorf("without a command %d processes were started, want none", c)
	}
}

func TestNotify_LogsOneLineForACommandThatFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		command func(dir string) string
		timeout time.Duration
		// want is the log line, or its start with prefix.
		want   string
		prefix bool
		// leftPids names the file of the process ids the command left
		// running when it was ended.
		leftPids string
	}{
		{
			name:    "an exit code other than 0",
			command: func(string) string { return "echo boom >&2; echo more >&2; exit 3" },
			want:    "notify: decision_opened: exit 3: boom",
		},
		{
			name: "a command still running at the timeout, with what it started",
			command: func(dir string) string {
				pids := quote(filepath.Join(dir, "pids"))
				return "echo slow >&2; sleep 60 & echo $! > " + pids + "; sleep 60 & echo $! >> " + pids + "; wait"
			},
			timeout:  200 * time.Millisecond,
			want:     "notify: decision_opened: timed out after 200ms: slow",
			leftPids: "pids",
		},
		{
			name:    "a command that cannot be found",
			command: func(string) string { return "/nonexistent/x" },
			want:    "notify: decision_opened: exit 127: ",
			prefix:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var log logBuffer
			var opts []notify.Option
			if tt.timeout > 0 {
				opts = append(opts, notify.WithTimeout(tt.timeout))
			}
			n := notify.New(tt.command(dir), &log, opts...)
			t.Cleanup(n.Stop)
			started := watch(n)

			n.Notify(notify.Event{Event: "decision_opened", Time: t0})
			n.Wait()

			if c := started.count(); c != 1 {
				t.Errorf("the command was started %d times, want once", c)
			}
			lines := log.lines()
			if len(lines) != 1 {
				t.Fatalf("the log holds %q, want one line", lines)
			}
			if ok := lines[0] == tt.want || (tt.prefix && strings.HasPrefix(lines[0], tt.want)); !ok {
				t.Errorf("the log line is %q, want %q", lines[0], tt.want)
			}
			if tt.leftPids != "" {
				data, err := os.ReadFile(filepath.Join(dir, tt.leftPids))
				if err != nil {
					t.Fatalf("the command wrote no process ids: %v", err)
				}
				for _, field := range strings.Fields(string(data)) {
					pid, err := strconv.Atoi(field)
					if err != nil {
						t.Fatalf("process id %q: %v", field, err)
					}
					gone(t, pid)
				}
				for _, pid := range started.all() {
					gone(t, pid)
				}
			}

			// A later event runs the command again.
			n.Notify(notify.Event{Event: "workspace_red", Time: t0, Workspace: "demo"})
			n.Wait()
			if c := started.count(); c != 2 {
				t.Errorf("after a second event the command was started %d times, want twice", c)
			}
			if lines := log.lines(); len(lines) != 2 || !strings.HasPrefix(lines[1], "notify: workspace_red: ") {
				t.Errorf("after a second event the log holds %q, want a second line for it", lines)
			}
		})
	}
}

func TestStop_EndsTheRunningCommands(t *testing.T) {
	t.Parallel()
	var log logBuffer
	n := notify.New("sleep 60", &log)
	started := watch(n)
	n.Notify(notify.Event{Event: "brief", Time: t0})
	pid := started.wait(t)

	begin := time.Now()
	n.Stop()

	if took := time.Since(begin); took > time.Second {
		t.Errorf("Stop took %v, want it to return within a second", took)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("after Stop the command's process %d is still there (%v)", pid, err)
	}
	n.Notify(notify.Event{Event: "brief", Time: t0})
	n.Wait()
	if c := started.count(); c != 1 {
		t.Errorf("after Stop an event started a command; %d were started, want 1", c)
	}
}
