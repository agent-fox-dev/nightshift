package stats

import "github.com/agent-fox-dev/nightshift/internal/stats/statsfmt"

// Outcomes is the outcome numbers of one workspace, as statsfmt defines
// them for the client too.
type Outcomes = statsfmt.Outcomes

// Stats is the answer of GET /api/v1/stats.
type Stats = statsfmt.Stats

// Null is how a number that has no base is printed.
const Null = statsfmt.Null

// Duration prints seconds as nightshift stats prints a duration.
func Duration(seconds float64) string { return statsfmt.Duration(seconds) }

// Number prints v as nightshift stats prints a number.
func Number(v float64) string { return statsfmt.Number(v) }

// Lines are the six lines nightshift stats prints for a workspace.
func Lines(o Outcomes) []string { return statsfmt.Lines(o) }
