// Package sessiontest lets the tests of every package start sessions: the
// test binary re-executed as the session helper, and fake executables on
// the helper's PATH.
package sessiontest

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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
// from its TestMain. A helper whose environment names a Faux's directory
// runs its reviews on that scripted provider.
func Main(m *testing.M) {
	if IsHelper() {
		opts, err := HelperOptions()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(session.HelperMain(os.Stdin, os.Stdout, os.Stderr, opts...))
	}
	os.Exit(m.Run())
}

// HelperOptions are the options of a helper started by a test: the
// scripted provider of the Faux whose directory its environment names, or
// none.
func HelperOptions() ([]session.HelperOption, error) {
	dir := os.Getenv(FauxEnv)
	if dir == "" {
		return nil, nil
	}
	client, err := fauxClient(dir)
	if err != nil {
		return nil, err
	}
	return []session.HelperOption{session.WithProviderClient(client)}, nil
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
// environment a helper is started with in a test. A helper built with the
// race detector exits at once rather than a second after its command, so
// that it does not look stalled.
func Env(path string) []string {
	env := []string{"PATH=" + path}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PATH=") && !strings.HasPrefix(kv, "GORACE=") {
			env = append(env, kv)
		}
	}
	return append(env, "GORACE=atexit_sleep_ms=0")
}

// PathWith is the test process's PATH with dirs in front of it.
func PathWith(dirs ...string) string {
	return strings.Join(append(dirs, os.Getenv("PATH")), string(os.PathListSeparator))
}

// Claude is a fake claude for the sessions of a test. It answers
// --version as FakeClaude does; any other call it records, with its
// arguments and its working directory, and then runs the test's script.
type Claude struct {
	dir string
}

// Call is one call of a fake claude.
type Call struct {
	Args []string
	// Dir is the working directory, as the process's PWD names it.
	Dir string
	// rec is the directory where the call's script may leave files.
	rec string
}

// Record is the file name the call's script wrote to "$rec/<name>", or
// empty.
func (c Call) Record(name string) string {
	data, _ := os.ReadFile(filepath.Join(c.rec, name))
	return string(data)
}

// claudeScript is the fake claude. Its script runs with "$rec", the
// call's own record directory, "$prompt", the argument after -p, and arg,
// which prints the word after "--<name>" in the prompt, so that a prompt
// "… --result {result}" gives the result file's path as "$(arg result)".
// A call takes its number by making its record directory, which only one
// of the calls started at the same time can: a counter in a file would
// give two of them one number, and the test one call for both.
// git commits without the machine's configuration.
const claudeScript = `#!/bin/sh
if [ "$1" = "--version" ]; then echo '1.0.0 (Claude Code)'; exit 0; fi
d=%q
mkdir -p "$d/calls"
n=1
while ! mkdir "$d/calls/$n" 2>/dev/null; do
	[ -d "$d/calls/$n" ] || { echo "fake claude: cannot record call $n" >&2; exit 1; }
	n=$((n + 1))
done
rec="$d/calls/$n"
pwd > "$rec/.dir"
for a in "$@"; do printf '%%s\0' "$a"; done > "$rec/.args"
prompt=$2
arg() {
	want="--$1"; next=
	for w in $prompt; do
		if [ -n "$next" ]; then printf '%%s\n' "$w"; return; fi
		[ "$w" = "$want" ] && next=1
	done
}
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=fake GIT_AUTHOR_EMAIL=fake@example.com GIT_COMMITTER_NAME=fake GIT_COMMITTER_EMAIL=fake@example.com
. "$d/script.sh"
`

// NewClaude writes a fake claude into a directory of the test's own; its
// script is empty, so that a call exits 0 having printed nothing.
func NewClaude(t testing.TB) *Claude {
	t.Helper()
	c := &Claude{dir: t.TempDir()}
	if err := os.MkdirAll(c.Bin(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteBin(c.Bin(), map[string]string{"claude": fmt.Sprintf(claudeScript, c.dir)}); err != nil {
		t.Fatal(err)
	}
	c.Script(t, "")
	return c
}

// Bin is the directory holding the fake claude, to put first on PATH.
func (c *Claude) Bin() string { return filepath.Join(c.dir, "bin") }

// Script sets the shell text the next calls run once they recorded
// themselves.
func (c *Claude) Script(t testing.TB, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, "script.sh"), []byte(script+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Calls is every call the fake claude recorded, in order.
func (c *Claude) Calls(t testing.TB) []Call {
	t.Helper()
	var calls []Call
	for n := 1; ; n++ {
		rec := filepath.Join(c.dir, "calls", strconv.Itoa(n))
		args, err := os.ReadFile(filepath.Join(rec, ".args"))
		if err != nil {
			return calls
		}
		dir, _ := os.ReadFile(filepath.Join(rec, ".dir"))
		call := Call{Dir: strings.TrimSpace(string(dir)), rec: rec}
		if len(args) > 0 {
			call.Args = strings.Split(strings.TrimSuffix(string(args), "\x00"), "\x00")
		}
		calls = append(calls, call)
	}
}
