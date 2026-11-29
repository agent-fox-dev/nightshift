// Package gatetest gives tests a fake speca: a script in a directory of
// its own that records how it was run and prints what the test gives it,
// for the tests of the gate and of everything that runs one.
package gatetest

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/command"
)

// script is the fake speca. It notes its arguments, its working directory
// with the commit checked out there, and the state directory it was given
// with whether that is an empty directory, then sleeps, runs the commands
// it was given as a gate runs a package's own, prints and exits as the
// files beside it say.
const script = `#!/bin/sh
here=${0%/*}
mkdir -p "$here/runs"
n=$(ls "$here/runs" | wc -l | tr -d ' ')
run="$here/runs/$(printf '%04d' "$n")"
mkdir "$run"
for a in "$@"; do printf '%s\n' "$a"; done > "$run/args"
pwd > "$run/dir"
printf '%s' "${XDG_STATE_HOME-}" > "$run/state"
if [ -d "${XDG_STATE_HOME-}" ] && [ -z "$(ls -A "$XDG_STATE_HOME")" ]; then : > "$run/state-empty"; fi
git rev-parse HEAD > "$run/head" 2>/dev/null
if [ -f "$here/sleep" ]; then sleep "$(cat "$here/sleep")"; fi
if [ -f "$here/do" ]; then sh "$here/do" > /dev/null 2>&1; fi
out="$here/output.$n"
if [ ! -f "$out" ]; then out="$here/output.last"; fi
if [ -f "$out" ]; then cat "$out"; fi
if [ -f "$here/exit" ]; then exit "$(cat "$here/exit")"; fi
exit 0
`

// Speca is a fake speca in a directory of its own.
type Speca struct {
	dir string
}

// Run is one run of a fake speca.
type Run struct {
	// Args are its arguments, Dir its working directory and Head the
	// commit that was checked out there, empty outside a repository.
	Args []string
	Dir  string
	Head string
	// StateHome is its XDG_STATE_HOME, and StateEmpty whether that was an
	// existing empty directory when it ran.
	StateHome  string
	StateEmpty bool
}

// WriteSpeca writes a fake speca into the directory dir, which is to hold
// nothing else, and returns it. Until Print says otherwise it prints
// nothing and exits with 0.
func WriteSpeca(t testing.TB, dir string) *Speca {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("gatetest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "speca"), []byte(script), 0o755); err != nil {
		t.Fatalf("gatetest: writing the fake speca: %v", err)
	}
	return &Speca{dir: dir}
}

// Dir is the directory the fake speca is in: first on a command's PATH, it
// is the speca the command finds.
func (s *Speca) Dir() string { return s.dir }

// Path is a PATH with the fake speca's directory before the test
// process's own.
func (s *Speca) Path() string { return s.dir + string(os.PathListSeparator) + os.Getenv("PATH") }

// Runner is a runner whose commands find the fake speca first on their
// PATH and have a home directory of the test's own, as the session helper
// gives a command its variables.
func (s *Speca) Runner(t testing.TB) *command.Runner {
	t.Helper()
	home := t.TempDir()
	runner := &command.Runner{}
	runner.SetIdentity(func(cmd *exec.Cmd) (func(), error) {
		cmd.Env = append(cmd.Env, "PATH="+s.Path(), "HOME="+home)
		return nil, nil
	})
	return runner
}

// Print makes the next runs print outputs to standard output, one each,
// and every run after them the last one.
func (s *Speca) Print(t testing.TB, outputs ...string) {
	t.Helper()
	old, _ := filepath.Glob(filepath.Join(s.dir, "output.*"))
	for _, name := range old {
		os.Remove(name)
	}
	from := len(s.Runs(t))
	for i, out := range outputs {
		s.write(t, "output."+strconv.Itoa(from+i), out)
		if i == len(outputs)-1 {
			s.write(t, "output.last", out)
		}
	}
}

// Exit makes every run exit with code after it printed.
func (s *Speca) Exit(t testing.TB, code int) {
	t.Helper()
	s.write(t, "exit", strconv.Itoa(code))
}

// Do makes every run run the shell commands in script before it prints,
// as speca runs the linter and the tests of the package it gates: as its
// user, with its variables, and with their output kept from its own.
func (s *Speca) Do(t testing.TB, script string) {
	t.Helper()
	s.write(t, "do", script)
}

// Sleep makes every run wait for seconds before it prints.
func (s *Speca) Sleep(t testing.TB, seconds int) {
	t.Helper()
	s.write(t, "sleep", strconv.Itoa(seconds))
}

// write writes one of the files the script reads.
func (s *Speca) write(t testing.TB, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("gatetest: %v", err)
	}
}

// Runs is the runs of the fake speca so far, in order.
func (s *Speca) Runs(t testing.TB) []Run {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.dir, "runs"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("gatetest: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	var runs []Run
	for _, name := range names {
		read := func(file string) (string, bool) {
			data, err := os.ReadFile(filepath.Join(s.dir, "runs", name, file))
			return strings.TrimRight(string(data), "\n"), err == nil
		}
		var run Run
		if args, _ := read("args"); args != "" {
			run.Args = strings.Split(args, "\n")
		}
		run.Dir, _ = read("dir")
		run.Head, _ = read("head")
		run.StateHome, _ = read("state")
		_, run.StateEmpty = read("state-empty")
		runs = append(runs, run)
	}
	return runs
}

// Command is one command of a gate as speca reports it: its name, the
// code it exited with, and the end of its output.
type Command struct {
	Name     string
	ExitCode int
	Tail     string
	TimedOut bool
}

// Envelope is what speca prints for a full gate that ended with verdict,
// one of pass, fail and not_run: its summary, the reason of a gate that
// did not run, and its commands.
func Envelope(verdict, summary, reason string, commands ...Command) string {
	list := []map[string]any{}
	for _, c := range commands {
		entry := map[string]any{"name": c.Name, "exit_code": c.ExitCode, "seconds": 1.5, "log": "/tmp/" + c.Name + ".log"}
		if c.Tail != "" {
			entry["tail"] = c.Tail
		}
		if c.TimedOut {
			entry["timed_out"] = true
		}
		list = append(list, entry)
	}
	gate := map[string]any{"level": "full", "verdict": verdict, "commands": list, "seconds": 3.0}
	if reason != "" {
		gate["reason"] = reason
	}
	data, err := json.Marshal(map[string]any{"tool": "speca", "ok": true, "status": "ok", "exit_code": 0, "summary": summary,
		"result": map[string]any{"gate": gate}})
	if err != nil {
		panic(fmt.Sprintf("gatetest: %v", err))
	}
	return string(data)
}

// Pass is what speca prints for a full gate that passed.
func Pass(summary string) string {
	return Envelope("pass", summary, "", Command{Name: "linter"}, Command{Name: "all_tests"})
}

// Fail is what speca prints for a full gate whose all_tests exited with 1
// and ended its output with tail.
func Fail(summary, tail string) string {
	return Envelope("fail", summary, "", Command{Name: "linter"}, Command{Name: "all_tests", ExitCode: 1, Tail: tail})
}
