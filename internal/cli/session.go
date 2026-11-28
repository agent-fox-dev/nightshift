package cli

import (
	"flag"
	"net/http"
	"net/url"
)

func init() {
	registerGroup("session", "read what the agent sessions wrote", sessionCommands)
}

// sessionCommands are the commands of nightshift session, in the order its
// usage lists them.
var sessionCommands = []subcommand{
	{
		name:     "log",
		synopsis: "log <session-id>",
		summary:  "print the stream of a session, its JSON lines as the session wrote them",
		setup:    setupSessionLog,
	},
}

// setupSessionLog prints the stream unchanged, with and without --json:
// it is JSON lines already.
func setupSessionLog(*flag.FlagSet) func(*Call, []string) int {
	return func(c *Call, args []string) int {
		switch {
		case len(args) == 0:
			return c.UsageError("no session id given")
		case len(args) > 1:
			return c.UsageError("unexpected argument %q", args[1])
		}
		answer, code := c.Request(http.MethodGet, "/api/v1/sessions/"+url.PathEscape(args[0])+"/log", nil)
		if code != 0 {
			return code
		}
		c.Stdout.Write(answer)
		return 0
	}
}
