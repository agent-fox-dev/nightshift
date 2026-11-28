// Package sessiontest lets the tests of every package start sessions: the
// test binary re-executed as the session helper, and fake executables on
// the helper's PATH.
package sessiontest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/session"
)

// FakeClaude is a claude that prints a version and exits 0.
const FakeClaude = "#!/bin/sh\necho '1.0.0 (Claude Code)'\n"

// IsHelper reports whether the test binary was started as the session
// helper.
func IsHelper() bool { return len(os.Args) > 1 && os.Args[1] == session.HelperArg }

// Main runs the session helper when the test binary was started as one,
// and m's tests otherwise. A package whose tests start the helper calls it
// from its TestMain.
func Main(m *testing.M) {
	if IsHelper() {
		os.Exit(session.HelperMain(os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// WriteBin writes each script of scripts, by name, into dir as an
// executable.
func WriteBin(dir string, scripts map[string]string) error {
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// Bin is WriteBin into a new directory of the test's own, which it
// returns.
func Bin(t testing.TB, scripts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := WriteBin(dir, scripts); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Env is the test process's environment with PATH set to path: the
// environment a helper is started with in a test.
func Env(path string) []string {
	env := []string{"PATH=" + path}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PATH=") {
			env = append(env, kv)
		}
	}
	return env
}

// PathWith is the test process's PATH with dirs in front of it.
func PathWith(dirs ...string) string {
	return strings.Join(append(dirs, os.Getenv("PATH")), string(os.PathListSeparator))
}
