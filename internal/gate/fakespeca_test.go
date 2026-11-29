package gate_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/command"
	"github.com/agent-fox-dev/nightshift/internal/gate"
	"github.com/agent-fox-dev/nightshift/internal/gate/gatetest"
)

// TestMain shortens the time a run may take beyond twice its timeout, so
// that the run that is ended for it does not take a minute.
func TestMain(m *testing.M) {
	gate.SetMargin(200 * time.Millisecond)
	os.Exit(m.Run())
}

// summary is the summary the fake speca's envelopes carry.
const summary = "speca: 12_greeting full gate"

// fixture is a directory to gate in, a fake speca, and the options of a
// gate that runs it there.
type fixture struct {
	speca *gatetest.Speca
	opts  gate.Options
}

// newFixture gives a test its fake speca and the options of its gate.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	speca := gatetest.WriteSpeca(t, t.TempDir())
	return &fixture{speca: speca, opts: gate.Options{
		Runner: speca.Runner(t), Dir: t.TempDir(), Package: ".specs/12_greeting", Timeout: 30 * time.Minute,
		StateDir: filepath.Join(t.TempDir(), "items", "12"),
		ReadFile: func(_ context.Context, path string) ([]byte, error) { return os.ReadFile(path) },
	}}
}

// without is a runner whose commands find no speca: their PATH holds one
// directory with the programs the gate's own file operations need.
func without(t *testing.T) *command.Runner {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{"rm", "mkdir"} {
		program, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(program, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	runner := &command.Runner{}
	runner.SetIdentity(func(cmd *exec.Cmd) (func(), error) {
		cmd.Env = append(cmd.Env, "PATH="+bin)
		return nil, nil
	})
	return runner
}
