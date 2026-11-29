package sessiontest_test

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/session/sessiontest"
)

func TestClaude_RecordsEveryCallStartedAtTheSameTime(t *testing.T) {
	t.Parallel()
	c := sessiontest.NewClaude(t)
	c.Script(t, `echo "$prompt" > "$rec/prompt"`)
	const calls = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range calls {
		wg.Go(func() {
			<-start
			cmd := exec.Command(filepath.Join(c.Bin(), "claude"), "-p", strconv.Itoa(i))
			cmd.Dir = t.TempDir()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("call %d: %v: %s", i, err, out)
			}
		})
	}
	close(start)
	wg.Wait()

	var got, want []string
	for _, call := range c.Calls(t) {
		if len(call.Args) != 2 || call.Record("prompt") != call.Args[1]+"\n" {
			t.Errorf("a call recorded the arguments %q and its script the prompt %q, want the same call's", call.Args, call.Record("prompt"))
			continue
		}
		got = append(got, call.Args[1])
	}
	for i := range calls {
		want = append(want, strconv.Itoa(i))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the fake claude recorded the calls %v, want one for each of %v", got, want)
	}
}
