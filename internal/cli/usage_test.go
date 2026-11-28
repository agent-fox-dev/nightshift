package cli_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestItemAndInboxCommands_RefuseAWrongCommandLine(t *testing.T) {
	t.Parallel()
	tooLong := strings.Repeat("é", 20_001)
	tests := []struct {
		name string
		args []string
		// wantUsage is the usage stderr holds: the command's, or that of
		// its group when no command of the group was recognised.
		wantUsage string
	}{
		{"item new without a slug", []string{"item", "new", "--text", "t"}, "usage: nightshift item new"},
		{"item new without a text", []string{"item", "new", "demo"}, "usage: nightshift item new"},
		{"item new with nothing", []string{"item", "new"}, "usage: nightshift item new"},
		{"item new with an empty text", []string{"item", "new", "demo", "--text", ""}, "usage: nightshift item new"},
		{"item new with a text too long", []string{"item", "new", "demo", "--text", tooLong}, "usage: nightshift item new"},
		{"item new with the kind spec", []string{"item", "new", "demo", "--text", "t", "--kind", "spec"}, "usage: nightshift item new"},
		{"item new with two slugs", []string{"item", "new", "demo", "other", "--text", "t"}, "usage: nightshift item new"},
		{"item import with neither issue nor spec", []string{"item", "import", "demo"}, "usage: nightshift item import"},
		{"item import with both issue and spec", []string{"item", "import", "demo", "--issue", "7", "--spec", "04"}, "usage: nightshift item import"},
		{"item import of issue 0", []string{"item", "import", "demo", "--issue", "0"}, "usage: nightshift item import"},
		{"item import of issue x", []string{"item", "import", "demo", "--issue", "x"}, "usage: nightshift item import"},
		{"item import of spec 4", []string{"item", "import", "demo", "--spec", "4"}, "usage: nightshift item import"},
		{"item import of a spec without plan approval", []string{"item", "import", "demo", "--spec", "04", "--no-plan-approval"}, "usage: nightshift item import"},
		{"item import without a slug", []string{"item", "import", "--issue", "7"}, "usage: nightshift item import"},
		{"item list in an unknown state", []string{"item", "list", "--state", "bogus"}, "usage: nightshift item list"},
		{"item list of two slugs", []string{"item", "list", "demo", "other"}, "usage: nightshift item list"},
		{"item show without a number", []string{"item", "show"}, "usage: nightshift item show"},
		{"item show of x", []string{"item", "show", "x"}, "usage: nightshift item show"},
		{"item show of 0", []string{"item", "show", "0"}, "usage: nightshift item show"},
		{"item show of two numbers", []string{"item", "show", "2", "3"}, "usage: nightshift item show"},
		{"item abandon without a number", []string{"item", "abandon"}, "usage: nightshift item abandon"},
		{"item abandon of x", []string{"item", "abandon", "x"}, "usage: nightshift item abandon"},
		{"item abandon of two numbers", []string{"item", "abandon", "2", "3"}, "usage: nightshift item abandon"},
		{"item pause without a number", []string{"item", "pause"}, "usage: nightshift item pause"},
		{"item pause of x", []string{"item", "pause", "x"}, "usage: nightshift item pause"},
		{"item pause of 0", []string{"item", "pause", "0"}, "usage: nightshift item pause"},
		{"item resume without a number", []string{"item", "resume"}, "usage: nightshift item resume"},
		{"item resume of -1", []string{"item", "resume", "-1"}, "usage: nightshift item resume"},
		{"thread show without an id", []string{"thread", "show"}, "usage: nightshift thread show"},
		{"thread show of x", []string{"thread", "show", "x"}, "usage: nightshift thread show"},
		{"thread show of two ids", []string{"thread", "show", "1", "2"}, "usage: nightshift thread show"},
		{"decision show without an id", []string{"decision", "show"}, "usage: nightshift decision show"},
		{"decision show of 0", []string{"decision", "show", "0"}, "usage: nightshift decision show"},
		{"decision show of two ids", []string{"decision", "show", "1", "2"}, "usage: nightshift decision show"},
		{"inbox with both views", []string{"inbox", "--unread", "--action"}, "usage: nightshift inbox"},
		{"inbox with an argument", []string{"inbox", "extra"}, "usage: nightshift inbox"},
		{"decide without an id", []string{"decide", "--option", "approve"}, "usage: nightshift decide"},
		{"decide without an option", []string{"decide", "5"}, "usage: nightshift decide"},
		{"decide of x", []string{"decide", "x", "--option", "approve"}, "usage: nightshift decide"},
		{"decide of two ids", []string{"decide", "5", "6", "--option", "approve"}, "usage: nightshift decide"},
		{"watch with an argument", []string{"watch", "extra"}, "usage: nightshift watch"},
		{"item with no command", []string{"item"}, "usage: nightshift item <command>"},
		{"item with an unknown command", []string{"item", "frob"}, "usage: nightshift item <command>"},
		{"thread with no command", []string{"thread"}, "usage: nightshift thread <command>"},
		{"thread with an unknown command", []string{"thread", "frob"}, "usage: nightshift thread <command>"},
		{"decision with no command", []string{"decision"}, "usage: nightshift decision <command>"},
		{"decision with an unknown command", []string{"decision", "frob"}, "usage: nightshift decision <command>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, http.StatusOK, `{}`)

			code, stdout, stderr := newClient(t).run(append(slices.Clone(tt.args), "--addr", d.addr())...)

			if code != 2 {
				t.Errorf("exit code = %d, want 2", code)
			}
			if !strings.Contains(stderr, tt.wantUsage) {
				t.Errorf("stderr = %q, want it to hold %q", stderr, tt.wantUsage)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
			if got := d.seen(); len(got) != 0 {
				t.Errorf("the daemon saw %+v, want no request", got)
			}
		})
	}
}
