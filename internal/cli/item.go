package cli

import (
	"fmt"
	"slices"
	"strings"
)

// itemStates are the states of a work item, in the order an item goes
// through them.
var itemStates = []string{"new", "planning", "awaiting_approval", "ready", "implementing", "reviewing", "landing",
	"verifying", "publishing", "done", "abandoned"}

func init() {
	AddWorkspaceListColumn("items", openItems)
}

// openItems is the column items of `workspace list`: the workspace's open
// items, "<total> open (<count> <state>, …)" in the order of the states,
// or "0 open"; nothing when the object has no member items.
func openItems(obj map[string]any) string {
	counts, ok := obj["items"].(map[string]any)
	if !ok {
		return ""
	}
	states := make([]string, 0, len(counts))
	for state := range counts {
		states = append(states, state)
	}
	// A state this client does not know comes after the known ones.
	slices.SortFunc(states, func(a, b string) int {
		ia, ib := slices.Index(itemStates, a), slices.Index(itemStates, b)
		if ia < 0 {
			ia = len(itemStates)
		}
		if ib < 0 {
			ib = len(itemStates)
		}
		if ia != ib {
			return ia - ib
		}
		return strings.Compare(a, b)
	})
	total := 0
	var parts []string
	for _, state := range states {
		n, ok := counts[state].(float64)
		if !ok || n < 1 {
			continue
		}
		total += int(n)
		parts = append(parts, fmt.Sprintf("%d %s", int(n), state))
	}
	if total == 0 {
		return "0 open"
	}
	return fmt.Sprintf("%d open (%s)", total, strings.Join(parts, ", "))
}
