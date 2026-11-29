package cli

import (
	"flag"
	"fmt"
	"net/http"
	"net/url"

	"github.com/agent-fox-dev/nightshift/internal/stats/statsfmt"
)

func init() {
	Register(Command{
		Name:     "stats",
		Synopsis: "stats [<slug>] [--days <N>]",
		Summary:  "print the outcome numbers of each workspace, or of one, over the last days",
		Setup:    setupStats,
	})
}

// statsFlags are the flags of stats.
type statsFlags struct {
	// days is nil unless --days was given.
	days *string
}

// define declares the flags on fs, again for the flags after the slug.
func (f *statsFlags) define(fs *flag.FlagSet) {
	fs.Func("days", "count over the last `N` days, 1 to 365 (default 30)", func(v string) error {
		f.days = &v
		return nil
	})
}

func setupStats(fs *flag.FlagSet) func(*Call, []string) int {
	f := &statsFlags{}
	f.define(fs)
	return func(c *Call, args []string) int {
		args, err := c.parseRest(args, f.define)
		if err != nil {
			return usageExit(err)
		}
		query := url.Values{}
		switch {
		case len(args) > 1:
			return c.UsageError("unexpected argument %q", args[1])
		case len(args) == 1:
			query.Set("workspace", args[0])
		}
		if f.days != nil {
			if n, ok := parsePositive(*f.days); !ok || n > 365 {
				return c.UsageError("the days %q are not a whole number from 1 to 365", *f.days)
			}
			query.Set("days", *f.days)
		}
		path := "/api/v1/stats"
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		answer, code := c.Request(http.MethodGet, path, nil)
		if code != 0 {
			return code
		}
		var res statsfmt.Stats
		if code, text := c.printAnswer(answer, &res, "the outcome numbers"); !text {
			return code
		}
		for _, o := range res.Workspaces {
			fmt.Fprintf(c.Stdout, "%s, last %d days\n", o.Workspace, res.Days)
			for _, line := range statsfmt.Lines(o) {
				fmt.Fprintf(c.Stdout, "  %s\n", line)
			}
		}
		return 0
	}
}
