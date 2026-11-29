// Package statsfmt is the outcome numbers of a workspace as the daemon's
// API answers them, and how they are printed. It imports nothing but the
// standard library, so that the client, which speaks only the daemon's
// API, prints them as the daemon's brief does.
package statsfmt

import (
	"fmt"
	"math"
	"strconv"
)

// Null is how a number that has no base is printed.
const Null = "-"

// Stats is the answer of GET /api/v1/stats: the days the numbers count
// over and the numbers of each workspace.
type Stats struct {
	Days       int        `json:"days"`
	Workspaces []Outcomes `json:"workspaces"`
}

// Outcomes is the outcome numbers of one workspace. The four counts are 0
// when nothing is counted; the members that are pointers are nil, null in
// JSON, when their base is empty.
type Outcomes struct {
	Workspace             string   `json:"workspace"`
	Done                  int      `json:"done"`
	Abandoned             int      `json:"abandoned"`
	FirstPass             *int     `json:"first_pass"`
	SessionsPerItem       *float64 `json:"sessions_per_item"`
	Reverted              int      `json:"reverted"`
	TakenOver             int      `json:"taken_over"`
	DecisionsPerDoneItem  *float64 `json:"decisions_per_done_item"`
	DecisionWaitSeconds   *float64 `json:"decision_wait_seconds"`
	CreationToDoneSeconds *float64 `json:"creation_to_done_seconds"`
	TokensPerDoneItem     *float64 `json:"tokens_per_done_item"`
}

// Duration prints seconds as "<d>d <h>h" from 24 hours on, "<h>h <m>m"
// from one hour on and "<m>m" below, each rounded down.
func Duration(seconds float64) string {
	s := int64(math.Floor(seconds))
	switch {
	case s >= 24*3600:
		return fmt.Sprintf("%dd %dh", s/(24*3600), s%(24*3600)/3600)
	case s >= 3600:
		return fmt.Sprintf("%dh %dm", s/3600, s%3600/60)
	default:
		return fmt.Sprintf("%dm", s/60)
	}
}

// Number prints v rounded to one decimal, without a decimal point when
// it has no fraction.
func Number(v float64) string {
	return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64)
}

// Lines are the six lines of o, without indentation: the counts, the
// first pass and sessions per item, the reverted and taken over, the
// decisions and their wait, the creation to done and the tokens. A null
// is printed as Null, without a unit.
func Lines(o Outcomes) []string {
	firstPass := Null
	if o.FirstPass != nil {
		firstPass = strconv.Itoa(*o.FirstPass) + "%"
	}
	return []string{
		fmt.Sprintf("done %d, abandoned %d", o.Done, o.Abandoned),
		fmt.Sprintf("first pass %s, sessions per item %s", firstPass, orNull(o.SessionsPerItem, Number)),
		fmt.Sprintf("reverted %d, taken over %d", o.Reverted, o.TakenOver),
		fmt.Sprintf("decisions per done item %s, decision wait %s", orNull(o.DecisionsPerDoneItem, Number),
			orNull(o.DecisionWaitSeconds, Duration)),
		"creation to done " + orNull(o.CreationToDoneSeconds, Duration),
		"tokens per done item " + orNull(o.TokensPerDoneItem, Number),
	}
}

// orNull is v printed with print, or Null for nil.
func orNull(v *float64, print func(float64) string) string {
	if v == nil {
		return Null
	}
	return print(*v)
}
