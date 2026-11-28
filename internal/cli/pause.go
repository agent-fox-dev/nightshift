package cli

import (
	"flag"
	"fmt"
	"net/http"
	"strconv"
)

func init() {
	AddWorkspaceListColumn("paused", func(obj map[string]any) string {
		if obj["paused"] == true {
			return "paused"
		}
		return ""
	})
}

// setupItemPause is nightshift item pause <N>.
func setupItemPause(*flag.FlagSet) func(*Call, []string) int {
	return itemPauseCommand("pause", "paused")
}

// setupItemResume is nightshift item resume <N>.
func setupItemResume(*flag.FlagSet) func(*Call, []string) int {
	return itemPauseCommand("resume", "resumed")
}

// itemPauseCommand posts the item's route action and prints "<done> item
// <N>", or with --json the item answered.
func itemPauseCommand(action, done string) func(*Call, []string) int {
	return func(c *Call, args []string) int {
		number, code := positiveID(c, args, "item number")
		if code != 0 {
			return code
		}
		answer, code := c.Request(http.MethodPost, "/api/v1/items/"+strconv.FormatInt(number, 10)+"/"+action, nil)
		if code != 0 {
			return code
		}
		if c.JSON {
			c.Stdout.Write(answer)
			return 0
		}
		fmt.Fprintf(c.Stdout, "%s item %d\n", done, number)
		return 0
	}
}

// setupWorkspacePause is nightshift workspace pause <slug>.
func setupWorkspacePause(*flag.FlagSet) func(*Call, []string) int {
	return workspacePauseCommand("pause", "paused")
}

// setupWorkspaceResume is nightshift workspace resume <slug>.
func setupWorkspaceResume(*flag.FlagSet) func(*Call, []string) int {
	return workspacePauseCommand("resume", "resumed")
}

// workspacePauseCommand posts the workspace's route action and prints
// "<done> <slug>", or with --json the workspace answered.
func workspacePauseCommand(action, done string) func(*Call, []string) int {
	return func(c *Call, args []string) int {
		slug, code := slugOnly(c, args)
		if code != 0 {
			return code
		}
		answer, code := c.sendJSON(http.MethodPost, workspacePath(slug)+"/"+action, nil)
		if code != 0 {
			return code
		}
		if c.JSON {
			c.Stdout.Write(answer)
			return 0
		}
		fmt.Fprintf(c.Stdout, "%s %s\n", done, slug)
		return 0
	}
}
