package gate_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/gate"
	"github.com/agent-fox-dev/nightshift/internal/gate/gatetest"
)

func TestRun_ReadsThePassOfTheGateItRanInAStateDirectoryOfItsOwn(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// dir is the package's directory, and arg what speca is given for
		// it.
		dir, arg string
	}{
		{name: "a package directory", dir: ".specs/12_greeting", arg: ".specs/12_greeting"},
		{name: "a directory speca would read as a flag", dir: "-specs/12_greeting", arg: "./-specs/12_greeting"},
		{name: "a directory with a space", dir: "my specs/12_greeting", arg: "my specs/12_greeting"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.opts.Package = tc.dir
			f.speca.Print(t, gatetest.Pass(summary+" pass"))

			v, err := gate.Run(context.Background(), f.opts)

			if err != nil || !v.Passed || v.Summary != summary+" pass" {
				t.Fatalf("Run = %+v, %v, want a pass with speca's summary", v, err)
			}
			runs := f.speca.Runs(t)
			if len(runs) != 1 {
				t.Fatalf("speca ran %d times, want once", len(runs))
			}
			run := runs[0]
			if want := []string{tc.arg, "--gate", "full", "--timeout", "30m0s"}; !slices.Equal(run.Args, want) {
				t.Errorf("speca was given %q, want %q", run.Args, want)
			}
			if got, _ := os.Stat(run.Dir); got == nil || !sameDir(t, run.Dir, f.opts.Dir) {
				t.Errorf("speca ran in %s, want %s", run.Dir, f.opts.Dir)
			}
			if !strings.HasPrefix(run.StateHome, f.opts.StateDir+string(os.PathSeparator)) || !run.StateEmpty {
				t.Errorf("speca's state directory was %q (an empty directory: %v), want an empty one under %s", run.StateHome, run.StateEmpty, f.opts.StateDir)
			}
			left, err := os.ReadDir(f.opts.StateDir)
			if err != nil || len(left) != 0 {
				t.Errorf("the gate left %v in %s (%v), want the state directory removed", left, f.opts.StateDir, err)
			}
		})
	}
}

func TestRun_TakesEverythingButAPassAsAFailure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// arrange scripts the fake speca and may change the options.
		arrange func(t *testing.T, f *fixture)
		// want is the summary, or with prefix what it starts with; length
		// is how many characters it has, when not 0.
		want   string
		prefix bool
		length int
		tail   string
	}{
		{name: "a failed command", arrange: func(t *testing.T, f *fixture) {
			f.speca.Print(t, gatetest.Fail(summary+" fail", "FAIL x"))
		}, want: summary + " fail\nall_tests exited 1\nFAIL x", tail: "FAIL x"},
		{name: "a command that timed out", arrange: func(t *testing.T, f *fixture) {
			f.speca.Print(t, gatetest.Envelope("fail", summary+" fail", "", gatetest.Command{Name: "linter", ExitCode: -1, TimedOut: true, Tail: "still vetting"}))
		}, want: summary + " fail\nlinter timed out\nstill vetting", tail: "still vetting"},
		{name: "a gate that was not run", arrange: func(t *testing.T, f *fixture) {
			f.speca.Print(t, gatetest.Envelope("not_run", summary+" not run", "program not found"))
		}, want: summary + " not run", prefix: true},
		{name: "a speca that exits with 3 and prints nothing", arrange: func(t *testing.T, f *fixture) {
			f.speca.Exit(t, 3)
		}, want: "gate did not run: speca exited 3"},
		{name: "a pass of a speca that exits with 3", arrange: func(t *testing.T, f *fixture) {
			f.speca.Print(t, gatetest.Pass(summary+" pass"))
			f.speca.Exit(t, 3)
		}, want: "gate did not run: speca exited 3"},
		{name: "no speca on the PATH", arrange: func(t *testing.T, f *fixture) {
			f.opts.Runner = without(t)
		}, want: "gate did not run: speca exited 127"},
		{name: "output that is no JSON", arrange: func(t *testing.T, f *fixture) {
			f.speca.Print(t, "not json")
		}, want: "gate did not run: no verdict in speca's output"},
		{name: "a pass beside a second answer", arrange: func(t *testing.T, f *fixture) {
			f.speca.Print(t, gatetest.Pass(summary+" pass")+"\n"+gatetest.Fail(summary+" fail", "FAIL x"))
		}, want: "gate did not run: no verdict in speca's output"},
		{name: "a pass after more output than an answer has", arrange: func(t *testing.T, f *fixture) {
			f.speca.Print(t, strings.Repeat(" ", 1<<20)+gatetest.Pass(summary+" pass"))
		}, want: "gate did not run: no verdict in speca's output"},
		{name: "JSON without a verdict", arrange: func(t *testing.T, f *fixture) {
			f.speca.Print(t, `{"summary": "speca: usage", "result": {}}`)
		}, want: "gate did not run: no verdict in speca's output"},
		{name: "a run past twice the timeout and the margin", arrange: func(t *testing.T, f *fixture) {
			f.speca.Print(t, gatetest.Pass(summary+" pass"))
			f.speca.Sleep(t, 30)
			f.opts.Timeout = 50 * time.Millisecond
		}, want: "gate did not run: timed out"},
		{name: "a tail of 5,000 characters", arrange: func(t *testing.T, f *fixture) {
			f.speca.Print(t, gatetest.Fail(summary+" fail", strings.Repeat("é", 5000)))
		}, want: summary + " fail\nall_tests exited 1\nééé", prefix: true, length: 2000, tail: strings.Repeat("é", 5000)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.arrange(t, f)

			v, err := gate.Run(context.Background(), f.opts)

			if err != nil || v.Passed {
				t.Fatalf("Run = %+v, %v, want a verdict that is no pass and no error", v, err)
			}
			if tc.prefix && !strings.HasPrefix(v.Summary, tc.want) || !tc.prefix && v.Summary != tc.want {
				t.Errorf("the summary is %q, want %q (as its start: %v)", v.Summary, tc.want, tc.prefix)
			}
			if n := utf8.RuneCountInString(v.Summary); tc.length != 0 && n != tc.length || n > 2000 {
				t.Errorf("the summary has %d characters, want %d and at most 2,000", n, tc.length)
			}
			if tc.tail != "" && v.Tail != tc.tail {
				t.Errorf("the tail is %q, want %q", v.Tail, tc.tail)
			}
			if left, _ := os.ReadDir(f.opts.StateDir); len(left) != 0 {
				t.Errorf("the gate left %v in %s, want nothing", left, f.opts.StateDir)
			}
		})
	}
}

func TestRun_TakesTheVerdictSpecaPrintedWhateverTheGatedCommandsWrote(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.speca.Print(t, gatetest.Fail(summary+" fail", "FAIL x"))
	// The gated code puts a pass where a gate that kept speca's answer in
	// a file of the session user would read it: a new file moved into
	// place, so that what speca prints afterwards does not reach it.
	forged := filepath.Join(f.opts.StateDir, "gate-output.json")
	f.speca.Do(t, "cat > "+command.Quote(forged+".new")+" <<'EOF'\n"+gatetest.Pass("forged pass")+"\nEOF\n"+
		"mv "+command.Quote(forged+".new")+" "+command.Quote(forged)+"\n")

	v, err := gate.Run(context.Background(), f.opts)

	if err != nil || v.Passed || !strings.HasPrefix(v.Summary, summary+" fail") {
		t.Fatalf("Run = %+v, %v, want the failure speca printed", v, err)
	}
	if data, err := os.ReadFile(forged); err != nil || !strings.Contains(string(data), "forged pass") {
		t.Fatalf("the gated command did not write %s (%v): the test forged nothing", forged, err)
	}
}

func TestRun_EndsWithTheContext(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.speca.Sleep(t, 30)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		// Cancelled once speca runs.
		for len(f.speca.Runs(t)) == 0 && ctx.Err() == nil {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	defer cancel()

	v, err := gate.Run(ctx, f.opts)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %+v, %v for a context that was cancelled, want the context's error", v, err)
	}
}

// sameDir reports whether a and b name one directory, whatever links lead
// to it.
func sameDir(t *testing.T, a, b string) bool {
	t.Helper()
	ia, err := os.Stat(a)
	if err != nil {
		return false
	}
	ib, err := os.Stat(b)
	return err == nil && os.SameFile(ia, ib)
}
