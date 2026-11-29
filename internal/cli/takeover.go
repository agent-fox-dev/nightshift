package cli

import (
	"flag"
	"fmt"
	"net/http"
	"strconv"
)

// setupItemTakeOver is nightshift item take-over <N>.
func setupItemTakeOver(*flag.FlagSet) func(*Call, []string) int {
	return func(c *Call, args []string) int {
		number, code := positiveID(c, args, "item number")
		if code != 0 {
			return code
		}
		answer, code := c.Request(http.MethodPost, "/api/v1/items/"+strconv.FormatInt(number, 10)+"/take-over", nil)
		if code != 0 {
			return code
		}
		var res struct {
			GitURL string `json:"git_url"`
			Branch string `json:"branch"`
		}
		if code, ok := c.printAnswer(answer, &res, "a take-over"); !ok {
			return code
		}
		fmt.Fprintf(c.Stdout, "item %d taken over\ngit %s\nbranch %s\n", number, res.GitURL, res.Branch)
		return 0
	}
}
