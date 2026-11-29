package cli

import (
	"flag"
	"fmt"
	"net/http"
	"strings"
)

func init() {
	Register(Command{
		Name:     "brief",
		Synopsis: "brief",
		Summary:  "print the brief of the time since the last daily brief, storing nothing",
		Setup:    setupBrief,
	})
}

func setupBrief(*flag.FlagSet) func(*Call, []string) int {
	return func(c *Call, args []string) int {
		if len(args) > 0 {
			return c.UsageError("unexpected argument %q", args[0])
		}
		answer, code := c.Request(http.MethodGet, "/api/v1/brief", nil)
		if code != 0 {
			return code
		}
		var b struct {
			Text string `json:"text"`
		}
		if code, text := c.printAnswer(answer, &b, "a brief"); !text {
			return code
		}
		fmt.Fprintln(c.Stdout, strings.TrimSuffix(b.Text, "\n"))
		return 0
	}
}
