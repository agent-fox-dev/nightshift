package cli

import (
	"flag"
	"fmt"
	"strconv"
	"unicode/utf8"
)

// setupItemNote is nightshift item note <N> "<text>".
func setupItemNote(*flag.FlagSet) func(*Call, []string) int {
	return func(c *Call, args []string) int {
		switch {
		case len(args) == 0:
			return c.UsageError("no item number given")
		case len(args) == 1:
			return c.UsageError("no text given")
		case len(args) > 2:
			return c.UsageError("unexpected argument %q", args[2])
		}
		number, ok := parsePositive(args[0])
		if !ok {
			return c.UsageError("the item number %q is not a positive integer", args[0])
		}
		text := args[1]
		if count := utf8.RuneCountInString(text); count < 1 || count > maxText {
			return c.UsageError("the text has %d characters; a note has 1 to %d", count, maxText)
		}
		answer, code := c.post("/api/v1/items/"+strconv.FormatInt(number, 10)+"/notes", map[string]string{"text": text})
		if code != 0 {
			return code
		}
		var nt struct {
			ID int64 `json:"id"`
		}
		if code, ok := c.printAnswer(answer, &nt, "a note"); !ok {
			return code
		}
		fmt.Fprintf(c.Stdout, "note %d added to item %d\n", nt.ID, number)
		return 0
	}
}
