package session_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/session/sessiontest"
)

// The helper of these tests is the test binary itself, started again with
// the helper's argument.
func TestMain(m *testing.M) { sessiontest.Main(m) }

// grace is the time between SIGTERM and SIGKILL in these tests.
const grace = 200 * time.Millisecond

// helperRunner is a runner that starts the test binary as the helper, as
// the daemon's user, with the test process's environment and extra.
func helperRunner(t *testing.T, extra ...string) *session.UserRunner {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return session.NewUserRunner("", exe, session.WithGrace(grace), session.WithHelperEnv(append(os.Environ(), extra...)))
}

func TestHelperArgv_StartsTheHelperThroughSudoForAUser(t *testing.T) {
	t.Parallel()
	tests := []struct {
		user string
		want []string
	}{
		{"agent", []string{"sudo", "-n", "-H", "-u", "agent", "--", "/usr/local/bin/nightshiftd", "session-helper"}},
		{"", []string{"/usr/local/bin/nightshiftd", "session-helper"}},
	}
	for _, tt := range tests {
		if got := session.HelperArgv(tt.user, "/usr/local/bin/nightshiftd"); !slices.Equal(got, tt.want) {
			t.Errorf("HelperArgv(%q) = %q, want %q", tt.user, got, tt.want)
		}
	}
}

func TestUserRunner_RunsTheCommandWithOnlyTheEnvironmentGiven(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var started [][]string
	runner := session.NewUserRunner("", exe, session.WithGrace(grace),
		session.WithHelperEnv(append(os.Environ(), "NIGHTSHIFT_TEST_SECRET=x")),
		session.WithRunAs(func(user, exe string) []string {
			argv := session.HelperArgv(user, exe)
			mu.Lock()
			started = append(started, argv)
			mu.Unlock()
			return argv
		}))
	dir := t.TempDir()

	res, err := runner.Run(t.Context(), session.Command{Argv: []string{"sh", "-c", "pwd; env"}, Dir: dir, Env: []string{"A=1"}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	lines := strings.Split(string(res.Stdout), "\n")
	if lines[0] != dir {
		t.Errorf("the command ran in %q, want %q", lines[0], dir)
	}
	if !slices.Contains(lines, "A=1") || !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "HOME=") }) {
		t.Errorf("the environment %q lacks A=1 or HOME", lines[1:])
	}
	if strings.Contains(string(res.Stdout), "NIGHTSHIFT_TEST_SECRET") {
		t.Errorf("the environment holds a variable of the helper's own: %q", lines[1:])
	}
	if res.ExitCode != 0 || res.Ended {
		t.Errorf("outcome %+v, want exit code 0", res.Outcome)
	}
	mu.Lock()
	for _, argv := range started {
		if !slices.Equal(argv, []string{exe, session.HelperArg}) {
			t.Errorf("the helper was started with %q, want only the executable and %s", argv, session.HelperArg)
		}
	}
	if len(started) != 1 {
		t.Errorf("the helper was started %d times, want once", len(started))
	}
	mu.Unlock()

	res, err = runner.Run(t.Context(), session.Command{Argv: []string{"sh", "-c", "echo oops >&2; exit 3"}, Dir: dir})
	if err != nil || res.ExitCode != 3 || string(res.Stderr) != "oops\n" || res.Ended {
		t.Errorf("exit 3: %+v (stdout %q, stderr %q), %v; want exit code 3 and oops on stderr", res.Outcome, res.Stdout, res.Stderr, err)
	}

	res, err = runner.Run(t.Context(), session.Command{Argv: []string{"nightshift-no-such-command"}, Dir: dir})
	if err != nil || res.ExitCode != 127 || len(res.Stderr) == 0 {
		t.Errorf("a command that does not exist: %+v (stderr %q), %v; want exit code 127 and a reason", res.Outcome, res.Stderr, err)
	}
}

func TestUserRunner_EndsTheCommandsProcessGroup(t *testing.T) {
	t.Parallel()
	ends := []struct {
		name string
		end  func(cancel context.CancelFunc, p *session.Process)
	}{
		{"the caller cancels its context", func(cancel context.CancelFunc, _ *session.Process) { cancel() }},
		{"the caller's end of the helper's input closes", func(_ context.CancelFunc, p *session.Process) { p.End() }},
	}
	commands := []struct {
		name, line string
		// graced is set when a member of the group outlives SIGTERM, so
		// that the helper waits the grace before it kills.
		graced bool
	}{
		{name: "children that end at SIGTERM", line: "sleep 600 & echo $!; sleep 600 & echo $!; echo $$; wait"},
		{name: "children that ignore SIGTERM", line: "trap '' TERM; sleep 600 & echo $!; sleep 600 & echo $!; echo $$; wait", graced: true},
		// The command and the output's holders end at once; only the
		// group itself shows that the member is still there. The process
		// ids are printed once the member ignores the signal.
		{name: "a member that ignores SIGTERM and writes nowhere",
			line: "(trap '' TERM; : > ready; exec sleep 600) >/dev/null 2>&1 & member=$!; sleep 600 & " +
				"while [ ! -e ready ]; do sleep 0.01; done; echo $member; echo $!; echo $$; wait",
			graced: true},
	}
	for _, e := range ends {
		for _, c := range commands {
			t.Run(e.name+", "+c.name, func(t *testing.T) {
				t.Parallel()
				runner := helperRunner(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				p, err := runner.Start(ctx, session.Command{Argv: []string{"sh", "-c", c.line}, Dir: t.TempDir()})
				if err != nil {
					t.Fatalf("Start: %v", err)
				}
				go io.Copy(io.Discard, p.Stderr())
				out := bufio.NewScanner(p.Stdout())
				var pids []int
				for len(pids) < 3 && out.Scan() {
					pid, err := strconv.Atoi(out.Text())
					if err != nil {
						t.Fatalf("the command printed %q, want a process id", out.Text())
					}
					pids = append(pids, pid)
				}
				if len(pids) != 3 {
					t.Fatalf("the command printed %d process ids, want 3", len(pids))
				}

				start := time.Now()
				e.end(cancel, p)
				go io.Copy(io.Discard, p.Stdout())
				waited := make(chan struct{})
				var outcome session.Outcome
				var waitErr error
				go func() {
					defer close(waited)
					outcome, waitErr = p.Wait()
				}()
				select {
				case <-waited:
				case <-time.After(grace + time.Second):
					t.Fatalf("Wait did not return within %v", grace+time.Second)
				}
				elapsed := time.Since(start)
				if waitErr != nil || !outcome.Ended {
					t.Errorf("Wait = %+v, %v after %v; want the outcome ended", outcome, waitErr, elapsed)
				}
				if c.graced && elapsed < grace {
					t.Errorf("the helper ended the group after %v, want it to give what ignores SIGTERM the grace of %v", elapsed, grace)
				}
				for _, pid := range pids {
					assertGone(t, pid)
				}
			})
		}
	}
}

func TestUserRunner_KeepsTheGroupsIdFromReuseWhileItWaitsOutTheGrace(t *testing.T) {
	t.Parallel()
	// A grace long enough to look at the helper in the middle of it.
	const grace = time.Second
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runner := session.NewUserRunner("", exe, session.WithGrace(grace), session.WithHelperEnv(os.Environ()))
	// The command ends at SIGTERM and a member of its group does not, so
	// the helper waits out the grace with the command gone.
	line := "(trap '' TERM; : > ready; exec sleep 600) >/dev/null 2>&1 & " +
		"while [ ! -e ready ]; do sleep 0.01; done; echo $!; wait"
	p, err := runner.Start(t.Context(), session.Command{Argv: []string{"sh", "-c", line}, Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	go io.Copy(io.Discard, p.Stderr())
	out := bufio.NewScanner(p.Stdout())
	if !out.Scan() {
		t.Fatal("the command printed nothing, want its member's process id")
	}
	member, err := strconv.Atoi(out.Text())
	if err != nil {
		t.Fatalf("the command printed %q, want a process id", out.Text())
	}
	pgid, err := syscall.Getpgid(member)
	if err != nil {
		t.Fatalf("the group of the member %d: %v", member, err)
	}

	p.End()
	go io.Copy(io.Discard, p.Stdout())
	time.Sleep(grace / 2)
	// The system gives a group's id to no new process, and so to no new
	// group, while a process, even one that has exited, still has it as
	// its process id.
	held := syscall.Kill(pgid, 0)
	if err := syscall.Kill(member, 0); err != nil {
		t.Fatalf("the member was gone %v into a grace of %v (kill 0: %v), too early to tell", grace/2, grace, err)
	}
	if held != nil {
		t.Errorf("%v into the grace no process holds the group's id %d (kill 0: %v), so the SIGKILL at the grace could reach another group", grace/2, pgid, held)
	}

	if outcome, err := p.Wait(); err != nil || !outcome.Ended {
		t.Errorf("Wait = %+v, %v; want the outcome ended", outcome, err)
	}
	assertGone(t, member)
}

// assertGone fails the test when the process pid is still there a moment
// after its helper ended; an orphan that was killed may take that moment
// to be reaped by the system.
func assertGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("process %d is still there (kill 0: %v)", pid, err)
			syscall.Kill(pid, syscall.SIGKILL)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestUserRunner_ReadsWritesAndRemovesFiles(t *testing.T) {
	t.Parallel()
	runner := helperRunner(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "run", "input.json")

	if err := runner.WriteFile(t.Context(), path, []byte("{\"a\": 1}\n")); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	data, err := runner.ReadFile(t.Context(), path)
	if err != nil || string(data) != "{\"a\": 1}\n" {
		t.Errorf("ReadFile = %q, %v; want what was written", data, err)
	}
	if _, err := runner.ReadFile(t.Context(), filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ReadFile of a missing file: %v, want one that is fs.ErrNotExist", err)
	}
	if err := runner.RemoveAll(t.Context(), filepath.Join(dir, "run")); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "run")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after RemoveAll the tree is there (stat %v)", err)
	}
}

func TestUserRunner_IdentityRunsTheCommandsOfACommandRunnerThroughTheHelper(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	starts := 0
	users := session.NewUserRunner("agent", exe, session.WithGrace(grace),
		session.WithHelperEnv(append(os.Environ(), "NIGHTSHIFT_TEST_SECRET=x")),
		session.WithRunAs(func(user, exe string) []string {
			mu.Lock()
			starts++
			mu.Unlock()
			return []string{exe, session.HelperArg}
		}))
	var runner command.Runner
	runner.SetIdentity(users.Identity())
	dir := t.TempDir()
	spec := func(line string, timeout time.Duration) command.Spec {
		return command.Spec{Dir: dir, Line: line, Timeout: timeout, TailLines: 200, Env: []string{"A=1"}}
	}

	res, err := runner.Run(t.Context(), spec("pwd; env; exit 4", 10*time.Second))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.Tail) == 0 || res.Tail[0] != dir {
		t.Errorf("the command printed %q, want its directory %s first", res.Tail, dir)
	}
	if !slices.Contains(res.Tail, "A=1") || res.ExitCode != 4 {
		t.Errorf("result %+v, want A=1 in the environment and exit code 4", res)
	}
	for _, line := range res.Tail {
		if strings.HasPrefix(line, "NIGHTSHIFT_TEST_SECRET=") {
			t.Errorf("the environment holds a variable of the helper's own: %q", line)
		}
		// A variable of the daemon's own reaches the command neither.
		if name, _, ok := strings.Cut(line, "="); ok && os.Getenv(name) != "" && !slices.Contains(allowed, name) {
			t.Errorf("the environment holds the daemon's variable %s", name)
		}
	}
	mu.Lock()
	if starts != 1 {
		t.Errorf("the helper was started %d times, want once", starts)
	}
	mu.Unlock()

	start := time.Now()
	res, err = runner.Run(t.Context(), spec("trap '' TERM; sleep 600", 100*time.Millisecond))
	if err != nil || !res.TimedOut {
		t.Errorf("a command past its timeout: %+v, %v; want it timed out", res, err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond+grace+time.Second {
		t.Errorf("a command past its timeout ended after %v, want within the timeout and the grace", elapsed)
	}
}

// allowed are the variables a command gets from the helper's environment;
// sh may add a few of its own.
var allowed = []string{"HOME", "USER", "LOGNAME", "PATH", "PWD", "SHLVL", "_", "OLDPWD", "A"}

// The two variables that opt a machine in to the test of the real sudo.
const (
	// sudoUserEnv names the session user.
	sudoUserEnv = "NIGHTSHIFT_TEST_SESSION_USER"
	// sudoHelperEnv names the path the test installs its helper at.
	sudoHelperEnv = "NIGHTSHIFT_TEST_SESSION_HELPER"
)

// sudoRunner is a runner that starts the helper as a real session user
// through sudo, and a directory that user can enter but not write to. The
// helper is this test binary, copied to the path sudoers names: the one go
// test built lies where no other user can reach it. The test is skipped
// unless the machine was set up for it:
//
//   - a user to run sessions as, named by NIGHTSHIFT_TEST_SESSION_USER;
//   - NIGHTSHIFT_TEST_SESSION_HELPER, a path in a directory the user who
//     runs the tests can write to and the session user can enter;
//   - the sudoers line of docs/configuration.md for that path:
//     <tester> ALL=(<session user>) NOPASSWD: <path> session-helper
func sudoRunner(t *testing.T) (runner *session.UserRunner, name, dir string) {
	t.Helper()
	name, helper := os.Getenv(sudoUserEnv), os.Getenv(sudoHelperEnv)
	if name == "" || helper == "" {
		t.Skipf("%s and %s are not both set: no session user to run sudo as", sudoUserEnv, sudoHelperEnv)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	// Written beside the path and renamed, so that a helper of an earlier
	// run that is still executing is not written into.
	staged := helper + ".new"
	if err := os.WriteFile(staged, binary, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(staged, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staged, helper); err != nil {
		t.Fatal(err)
	}
	dir, err = os.MkdirTemp(filepath.Dir(helper), "nightshift-sudo-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// HelperArgv is not replaced: sudo is what starts the helper.
	runner = session.NewUserRunner(name, helper, session.WithGrace(grace),
		session.WithHelperEnv(append(os.Environ(), "NIGHTSHIFT_TEST_SECRET=x")))
	return runner, name, dir
}

func TestUserRunner_RunsAsARealSessionUserThroughSudo(t *testing.T) {
	runner, name, dir := sudoRunner(t)
	account, err := user.Lookup(name)
	if err != nil {
		t.Fatalf("the session user %q: %v", name, err)
	}

	t.Run("the command runs as the user, in its home's environment", func(t *testing.T) {
		res, err := runner.Run(t.Context(), session.Command{Argv: []string{"sh", "-c", "id -un; pwd; env"}, Dir: dir, Env: []string{"A=1"}})
		if err != nil || res.ExitCode != 0 || res.Ended {
			t.Fatalf("Run = %+v (stderr %q), %v; want exit code 0", res.Outcome, res.Stderr, err)
		}
		lines := strings.Split(string(res.Stdout), "\n")
		if lines[0] != name {
			t.Errorf("the command ran as %q, want %q", lines[0], name)
		}
		if len(lines) < 2 || lines[1] != dir {
			t.Errorf("the command ran in %q, want %q", lines[1:2], dir)
		}
		for _, want := range []string{"A=1", "HOME=" + account.HomeDir, "USER=" + name, "LOGNAME=" + name} {
			if !slices.Contains(lines, want) {
				t.Errorf("the environment %q lacks %s", lines[2:], want)
			}
		}
		if strings.Contains(string(res.Stdout), "NIGHTSHIFT_TEST_SECRET") {
			t.Errorf("the environment holds a variable of the daemon's own: %q", lines[2:])
		}

		res, err = runner.Run(t.Context(), session.Command{Argv: []string{"sh", "-c", "echo oops >&2; exit 3"}, Dir: dir})
		if err != nil || res.ExitCode != 3 || string(res.Stderr) != "oops\n" || res.Ended {
			t.Errorf("exit 3: %+v (stdout %q, stderr %q), %v; want exit code 3 and oops on stderr", res.Outcome, res.Stdout, res.Stderr, err)
		}
	})

	t.Run("the start check refuses a file the user can read", func(t *testing.T) {
		files := []string{filepath.Join(dir, "config.toml"), filepath.Join(dir, "token"), filepath.Join(dir, "store.db")}
		for _, path := range files {
			if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		check := func() error {
			return session.CheckUser(t.Context(), session.UserCheckConfig{User: name, Files: files}, session.CheckDeps{Run: runner.Run})
		}
		// With the three files closed, the questions about the user and
		// its files pass; whether the machine gives that user a claude is
		// not this test's.
		if err := check(); err != nil && !strings.HasPrefix(err.Error(), "claude is not available to ") {
			t.Errorf("CheckUser with the files closed to the user = %q, want no error before the question about claude", err)
		}
		for _, path := range files {
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("user %q can read %s", name, path)
			if err := check(); err == nil || err.Error() != want {
				t.Errorf("CheckUser with %s open to the user = %v, want %q", path, err, want)
			}
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	})

	// The time sudo itself takes to pass the end on comes on top of the
	// grace.
	const ended = grace + 5*time.Second
	ends := []struct {
		name string
		end  func(cancel context.CancelFunc, p *session.Process)
	}{
		{"the caller cancels its context", func(cancel context.CancelFunc, _ *session.Process) { cancel() }},
		{"the caller's end of the helper's input closes", func(_ context.CancelFunc, p *session.Process) { p.End() }},
	}
	commands := []struct {
		name, line string
	}{
		{"children that end at SIGTERM", "sleep 600 & echo $!; sleep 600 & echo $!; echo $$; wait"},
		{"children that ignore SIGTERM", "trap '' TERM; sleep 600 & echo $!; sleep 600 & echo $!; echo $$; wait"},
	}
	for _, e := range ends {
		for _, c := range commands {
			t.Run("ending ends the user's group: "+e.name+", "+c.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				p, err := runner.Start(ctx, session.Command{Argv: []string{"sh", "-c", c.line}, Dir: dir})
				if err != nil {
					t.Fatalf("Start: %v", err)
				}
				var stderr bytes.Buffer
				copied := make(chan struct{})
				go func() {
					defer close(copied)
					io.Copy(&stderr, p.Stderr())
				}()
				out := bufio.NewScanner(p.Stdout())
				var pids []int
				for len(pids) < 3 && out.Scan() {
					pid, err := strconv.Atoi(out.Text())
					if err != nil {
						t.Fatalf("the command printed %q, want a process id", out.Text())
					}
					pids = append(pids, pid)
				}
				if len(pids) != 3 {
					p.End()
					p.Wait()
					<-copied
					t.Fatalf("the command printed %d process ids, want 3; stderr %q", len(pids), stderr.String())
				}

				e.end(cancel, p)
				go io.Copy(io.Discard, p.Stdout())
				waited := make(chan struct{})
				var outcome session.Outcome
				var waitErr error
				go func() {
					defer close(waited)
					outcome, waitErr = p.Wait()
				}()
				select {
				case <-waited:
				case <-time.After(ended):
					t.Fatalf("Wait did not return within %v", ended)
				}
				if waitErr != nil || !outcome.Ended {
					t.Errorf("Wait = %+v, %v; want the outcome ended", outcome, waitErr)
				}
				// The processes are another user's: only "no such
				// process" says that one is gone.
				for _, pid := range pids {
					assertGone(t, pid)
				}
			})
		}
	}
}
