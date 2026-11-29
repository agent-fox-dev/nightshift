package command_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
)

func TestRun_KeepsTheTailOfStandardOutputAndError(t *testing.T) {
	t.Parallel()
	seq := make([]string, 0, 50)
	for i := 451; i <= 500; i++ {
		seq = append(seq, strconv.Itoa(i))
	}
	dir := t.TempDir()
	tests := []struct {
		name      string
		line      string
		tailLines int
		env       []string
		wantCode  int
		wantTail  []string
	}{
		{name: "both streams in the order written", line: "echo out; echo err >&2; exit 0", wantTail: []string{"out", "err"}},
		{name: "an exit code other than zero is a result", line: "exit 7", wantCode: 7, wantTail: []string{}},
		{name: "only the last lines", line: "seq 1 500", tailLines: 50, wantTail: seq},
		{name: "in the directory", line: "pwd", wantTail: []string{dir}},
		{name: "with the variables added", line: "echo $FOO", env: []string{"FOO=bar"}, wantTail: []string{"bar"}},
		{name: "a long line is cut", line: `printf '%10000s\n' '' | tr ' ' a`, wantTail: []string{strings.Repeat("a", 4096)}},
		{name: "output without a line end is one cut line", line: `head -c 2000000 /dev/zero | tr '\0' b`, wantTail: []string{strings.Repeat("b", 4096)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tail := tt.tailLines
			if tail == 0 {
				tail = 10
			}
			var runner command.Runner
			res, err := runner.Run(t.Context(), command.Spec{
				Dir: dir, Line: tt.line, Timeout: 10 * time.Second, TailLines: tail, Env: tt.env,
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.ExitCode != tt.wantCode || res.TimedOut {
				t.Errorf("exit code %d, timed out %v; want %d, false", res.ExitCode, res.TimedOut, tt.wantCode)
			}
			if !slices.Equal(res.Tail, tt.wantTail) {
				t.Errorf("tail %q, want %q", shorten(res.Tail), shorten(tt.wantTail))
			}
		})
	}
}

func TestRun_KeepsTheStartOfStandardOutputApartFromTheTail(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		line     string
		want     string
		wantCut  bool
		wantTail []string
	}{
		{name: "standard output whole, standard error in the tail", line: "printf 'a\\nb'; echo err >&2", want: "a\nb", wantTail: []string{"err"}},
		{name: "nothing printed", line: "exit 0", want: "", wantTail: []string{}},
		{name: "exactly as much as is kept", line: "printf 12345678", want: "12345678", wantTail: []string{}},
		{name: "more than is kept, read to its end", line: `head -c 2000000 /dev/zero | tr '\0' c; echo done >&2`, want: "cccccccc", wantCut: true, wantTail: []string{"done"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var runner command.Runner
			res, err := runner.Run(t.Context(), command.Spec{
				Dir: t.TempDir(), Line: tt.line, Timeout: 10 * time.Second, TailLines: 10, StdoutBytes: 8,
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if string(res.Stdout) != tt.want || res.StdoutCut != tt.wantCut {
				t.Errorf("standard output %q, cut %v; want %q, %v", res.Stdout, res.StdoutCut, tt.want, tt.wantCut)
			}
			if !slices.Equal(res.Tail, tt.wantTail) {
				t.Errorf("tail %q, want %q", res.Tail, tt.wantTail)
			}
		})
	}
}

func TestRun_EndsTheProcessesTheCommandStarted(t *testing.T) {
	t.Parallel()
	const waits = "echo started; sleep 300 & echo $! > pid; wait"
	tests := []struct {
		name     string
		line     string
		timesOut bool
		cancel   bool
	}{
		{name: "timeout", line: waits, timesOut: true},
		{name: "cancelled context", line: waits, cancel: true},
		{name: "exit leaving a child", line: "echo started; sleep 300 & echo $! > pid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			pidFile := filepath.Join(dir, "pid")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// childStarted waits until the command has written its child's
			// pid, after its line, and reports whether it did before ctx ended.
			childStarted := func() bool {
				for ctx.Err() == nil {
					if data, _ := os.ReadFile(pidFile); strings.HasSuffix(string(data), "\n") {
						return true
					}
					time.Sleep(5 * time.Millisecond)
				}
				return false
			}
			if tt.cancel {
				// Cancel once the child has started, and 50ms after the start.
				go func() {
					time.Sleep(50 * time.Millisecond)
					if childStarted() {
						cancel()
					}
				}()
			}
			var runner command.Runner
			if tt.timesOut {
				// Time out once the child has started: a wall-clock timeout
				// can fire before a loaded machine has run the line at all.
				runner.SetTimer(func(time.Duration) <-chan time.Time {
					timeout := make(chan time.Time, 1)
					go func() {
						if childStarted() {
							timeout <- time.Now()
						}
					}()
					return timeout
				})
			}
			start := time.Now()
			res, err := runner.Run(ctx, command.Spec{Dir: dir, Line: tt.line, Timeout: time.Minute, TailLines: 10})
			elapsed := time.Since(start)
			switch {
			case tt.cancel:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("Run: %v, want the context's error", err)
				}
				if !slices.Equal(res.Tail, []string{"started"}) {
					t.Errorf("the tail of a cancelled command = %q, want what it wrote, [started]", res.Tail)
				}
			case err != nil:
				t.Fatalf("Run: %v", err)
			default:
				if res.TimedOut != tt.timesOut || !slices.Equal(res.Tail, []string{"started"}) {
					t.Errorf("result %+v, want timed out %v with the tail [started]", res, tt.timesOut)
				}
			}
			if elapsed >= 5*time.Second {
				t.Errorf("Run returned after %v, want under 5s", elapsed)
			}
			data, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatalf("the command wrote no pid: %v", err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatalf("pid file %q: %v", data, err)
			}
			// A killed child is gone once its new parent has reaped it.
			deadline := time.Now().Add(3 * time.Second)
			for syscall.Kill(pid, 0) == nil {
				if time.Now().After(deadline) {
					syscall.Kill(pid, syscall.SIGKILL)
					t.Fatalf("the command's child %d is still running", pid)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestRun_TimesOutWhenTheTimerSetFires(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var runner command.Runner
	var asked time.Duration
	runner.SetTimer(func(d time.Duration) <-chan time.Time {
		asked = d
		timeout := make(chan time.Time, 1)
		go func() {
			// Fire once the command has written its line, not at d.
			for {
				if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
					timeout <- time.Now()
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		return timeout
	})

	res, err := runner.Run(t.Context(), command.Spec{Dir: dir, Line: "echo started; touch ready; sleep 300", Timeout: time.Hour, TailLines: 10})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.TimedOut || !slices.Equal(res.Tail, []string{"started"}) {
		t.Errorf("result %+v, want timed out with the tail [started]", res)
	}
	if asked != time.Hour {
		t.Errorf("the timer was asked for %v, want the spec's timeout, 1h", asked)
	}

	runner.SetTimer(nil)
	res, err = runner.Run(t.Context(), command.Spec{Dir: dir, Line: "sleep 300", Timeout: 50 * time.Millisecond, TailLines: 1})
	if err != nil || !res.TimedOut {
		t.Errorf("Run with the timer unset = %+v, %v; want timed out at the spec's timeout", res, err)
	}
}

// Once the shell is reaped, its process id, which is the group's, is free
// for another process, and a signal to the group could reach a stranger.
func TestRun_SignalsTheGroupOnlyBeforeTheShellIsReaped(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		line    string
		timeout time.Duration
	}{
		{name: "exit", line: "true", timeout: time.Minute},
		{name: "failure", line: "exit 3", timeout: time.Minute},
		{name: "exit leaving a child", line: "sleep 300 &", timeout: time.Minute},
		{name: "timeout", line: "sleep 300", timeout: 100 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var runner command.Runner
			signals := 0
			command.OnGroupSignal(&runner, func(pgid int) {
				signals++
				// A shell that has exited but is not reaped yet still
				// answers; a reaped one does not.
				if err := syscall.Kill(pgid, 0); err != nil {
					t.Errorf("signal %d to group %d after its shell was reaped: %v", signals, pgid, err)
				}
			})
			if _, err := runner.Run(t.Context(), command.Spec{Dir: t.TempDir(), Line: tt.line, Timeout: tt.timeout, TailLines: 1}); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if signals == 0 {
				t.Errorf("Run never signalled the group, want the processes the command left behind ended")
			}
		})
	}
}

func TestRun_RefusesAnUnusableSpecWithoutStartingAProcess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	good := command.Spec{Dir: dir, Line: "touch ran", Timeout: time.Second, TailLines: 1}
	tests := []struct {
		name   string
		change func(*command.Spec)
	}{
		{name: "a directory that does not exist", change: func(s *command.Spec) { s.Dir = filepath.Join(dir, "missing") }},
		{name: "a file for a directory", change: func(s *command.Spec) { s.Dir = file }},
		{name: "an empty line", change: func(s *command.Spec) { s.Line = "" }},
		{name: "no timeout", change: func(s *command.Spec) { s.Timeout = 0 }},
		{name: "no tail", change: func(s *command.Spec) { s.TailLines = 0 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			spec := good
			tt.change(&spec)
			var runner command.Runner
			res, err := runner.Run(t.Context(), spec)
			if err == nil {
				t.Errorf("Run succeeded, want an error")
			}
			if !reflect.DeepEqual(res, command.Result{}) {
				t.Errorf("result %+v, want the zero result", res)
			}
			if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
				t.Errorf("a process ran")
			}
		})
	}
}

func TestRun_AppliesTheIdentityBeforeTheStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	spec := func(line string) command.Spec {
		return command.Spec{Dir: dir, Line: line, Timeout: 10 * time.Second, TailLines: 5}
	}

	var runner command.Runner
	calls := 0
	runner.SetIdentity(func(cmd *exec.Cmd) (func(), error) {
		cmd.Env = append(cmd.Env, "WHO=other")
		calls++
		return nil, nil
	})
	res, err := runner.Run(t.Context(), spec("echo $WHO"))
	if err != nil || !slices.Equal(res.Tail, []string{"other"}) || calls != 1 {
		t.Errorf("with an identity: %+v, %v, %d calls; want the tail [other] and one call", res, err, calls)
	}

	runner.SetIdentity(func(*exec.Cmd) (func(), error) { return nil, errors.New("no such user") })
	res, err = runner.Run(t.Context(), spec("touch ran"))
	if err == nil || !strings.Contains(err.Error(), "no such user") {
		t.Errorf("with a failing identity: %v, want the identity's error", err)
	}
	if !reflect.DeepEqual(res, command.Result{}) {
		t.Errorf("with a failing identity: %+v, want the zero result", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Errorf("with a failing identity a process ran")
	}

	var plain command.Runner
	res, err = plain.Run(t.Context(), spec("id -u"))
	if err != nil || !slices.Equal(res.Tail, []string{strconv.Itoa(os.Getuid())}) {
		t.Errorf("without an identity: %+v, %v; want the daemon's uid %d", res, err, os.Getuid())
	}
}

// shorten keeps a failure message readable when the tail holds long lines.
func shorten(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		if len(l) > 20 {
			l = l[:10] + "…(" + strconv.Itoa(len(l)) + " bytes)"
		}
		out[i] = l
	}
	return out
}

func TestRunner_MakesAndRemovesDirectoriesAsItsUser(t *testing.T) {
	t.Parallel()
	var runner command.Runner
	dir := filepath.Join(t.TempDir(), "it's", "deep")

	if err := runner.MkdirAll(t.Context(), dir); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("after MkdirAll stat %s: %v, want a directory", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runner.RemoveAll(t.Context(), filepath.Dir(dir)); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after RemoveAll the tree is there (stat %v)", err)
	}
	if err := runner.RemoveAll(t.Context(), filepath.Dir(dir)); err != nil {
		t.Errorf("RemoveAll of a path that does not exist: %v, want no error", err)
	}
}
