// Package brief writes the daily brief: once a day, one entry in the brief
// thread that says, per registered workspace, what reached done, what was
// reverted or abandoned, which decisions wait and for how long, which
// items wait and what for, what was spent against the daily limit, and
// the outcome numbers of the last 30 days.
package brief

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/publish"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/stats/statsfmt"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/takeover"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// DefaultAt is the time of day the brief is made when none is configured,
// and DefaultInterval how often the runner looks whether it is due.
const (
	DefaultAt       = "08:00"
	DefaultInterval = time.Minute
)

// Items is what the brief reads of the work items.
type Items interface {
	List(ctx context.Context, f item.Filter) ([]item.Item, error)
}

// Threads is what the brief reads of the inbox and writes to it.
type Threads interface {
	Entries(ctx context.Context, thread int64) ([]inbox.Entry, error)
	WorkspaceDecisions(ctx context.Context, slug string) ([]inbox.Decision, error)
	Decisions(ctx context.Context, q inbox.DecisionQuery) (inbox.DecisionPage, error)
	BriefThread(ctx context.Context) (inbox.Thread, error)
	AppendTx(tx *event.Tx, thread int64, e inbox.Entry) (inbox.Entry, error)
}

// Sessions is what the brief reads of the session records.
type Sessions interface {
	Records(ctx context.Context, f session.RecordFilter) ([]session.Record, error)
}

// Stats counts the outcome numbers of a workspace over days.
type Stats interface {
	Compute(ctx context.Context, slug string, days int) (statsfmt.Outcomes, error)
}

// Config is what New takes.
type Config struct {
	Store      *store.Store
	Log        *event.Log
	Workspaces inbox.Workspaces
	Items      Items
	Inbox      Threads
	Sessions   Sessions
	Stats      Stats
	// OutsidePlan gives the files of an item's last evaluated version
	// outside its plan.
	OutsidePlan func(ctx context.Context, item int64) ([]string, error)
	Notifier    inbox.Notifier
	// At is the time of day, HH:MM in the clock's zone, the brief is made
	// at; empty is DefaultAt.
	At string
	// Clock is the time, in the daemon's zone; nil is time.Now.
	Clock func() time.Time
	// Interval is how often Run looks whether the brief is due; zero is
	// DefaultInterval.
	Interval time.Duration
	// Logger takes the errors of Run's checks; nil drops them.
	Logger io.Writer
}

// Service makes the brief.
type Service struct {
	c Config
}

// New returns the service making the brief with c.
func New(c Config) *Service {
	if c.Clock == nil {
		c.Clock = time.Now
	}
	if c.At == "" {
		c.At = DefaultAt
	}
	if c.Interval <= 0 {
		c.Interval = DefaultInterval
	}
	if c.Logger == nil {
		c.Logger = io.Discard
	}
	return &Service{c: c}
}

// Brief is a brief: its period, its text and its content, as GET
// /api/v1/brief answers it.
type Brief struct {
	Since      time.Time   `json:"since"`
	Until      time.Time   `json:"until"`
	Text       string      `json:"text"`
	Workspaces []Workspace `json:"workspaces"`
}

// Workspace is the block of one workspace.
type Workspace struct {
	Workspace string            `json:"workspace"`
	Done      []Done            `json:"done"`
	Reverted  []Listed          `json:"reverted"`
	Abandoned []Listed          `json:"abandoned"`
	Decisions []Decision        `json:"decisions"`
	Waiting   []Waiting         `json:"waiting"`
	Tokens    Tokens            `json:"tokens"`
	Outcomes  statsfmt.Outcomes `json:"outcomes"`
}

// Done is an item that reached done in the period: the text of its
// published entry, empty for none, and its files outside the plan.
type Done struct {
	Item        int64    `json:"item"`
	Title       string   `json:"title"`
	Published   string   `json:"published"`
	OutsidePlan []string `json:"outside_plan"`
}

// Listed is an item reverted or abandoned in the period.
type Listed struct {
	Item  int64  `json:"item"`
	Title string `json:"title"`
}

// Decision is an open decision and its age at the end of the period.
type Decision struct {
	ID         int64     `json:"id"`
	Kind       string    `json:"kind"`
	Question   string    `json:"question"`
	OpenedAt   time.Time `json:"opened_at"`
	AgeSeconds int64     `json:"age_seconds"`
}

// Waiting is an item that waits, and what for.
type Waiting struct {
	Item     int64  `json:"item"`
	State    string `json:"state"`
	WaitsFor string `json:"waits_for"`
}

// Tokens is the tokens of the sessions that ended in the period, by role,
// and the workspace's daily limit.
type Tokens struct {
	Planner     int64 `json:"planner"`
	Implementer int64 `json:"implementer"`
	Reviewer    int64 `json:"reviewer"`
	Total       int64 `json:"total"`
	DailyLimit  int64 `json:"daily_limit"`
}

// OutcomeDays is the days the closing numbers of a block count over.
const OutcomeDays = 30

// revertEntry begins the text of the state entry of a revert: package 03
// allows that move for the revert alone.
const revertEntry = item.StateVerifying + " -> " + item.StateAwaitingApproval

// Build makes the brief of the period from since to until: a block for
// each registered workspace, in order of slug. An item counts in the
// period when the time it concerns is after since and not after until.
// The closing numbers count the OutcomeDays before the clock of Stats,
// which is until for the daily brief and the route, both made now.
func (s *Service) Build(ctx context.Context, since, until time.Time) (Brief, error) {
	list, err := s.c.Workspaces.List(ctx)
	if err != nil {
		return Brief{}, fmt.Errorf("the workspaces: %w", err)
	}
	slices.SortFunc(list, func(a, b workspace.Workspace) int { return strings.Compare(a.Slug, b.Slug) })
	items, err := s.c.Items.List(ctx, item.Filter{})
	if err != nil {
		return Brief{}, fmt.Errorf("the items: %w", err)
	}
	b := Brief{Since: since.UTC(), Until: until.UTC(), Workspaces: []Workspace{}}
	for _, ws := range list {
		block, err := s.block(ctx, ws, items, since, until)
		if err != nil {
			return Brief{}, err
		}
		b.Workspaces = append(b.Workspaces, block)
	}
	b.Text = render(b)
	return b, nil
}

// block is the block of the workspace ws, of whose items items holds
// those of every workspace, ascending by number.
func (s *Service) block(ctx context.Context, ws workspace.Workspace, items []item.Item, since, until time.Time) (Workspace, error) {
	in := func(t time.Time) bool { return t.After(since) && !t.After(until) }
	w := Workspace{Workspace: ws.Slug, Done: []Done{}, Reverted: []Listed{}, Abandoned: []Listed{}, Decisions: []Decision{},
		Waiting: []Waiting{}, Tokens: Tokens{DailyLimit: ws.DailyTokens}}
	for _, it := range items {
		if it.Workspace != ws.Slug {
			continue
		}
		// A revert moves the item, so only an item that moved in the
		// period, or later, can hold one in it.
		var entries []inbox.Entry
		if it.StateSince.After(since) {
			var err error
			if entries, err = s.c.Inbox.Entries(ctx, it.Thread); err != nil {
				return Workspace{}, fmt.Errorf("the thread of item %d: %w", it.Number, err)
			}
		}
		if slices.ContainsFunc(entries, func(e inbox.Entry) bool {
			return e.Kind == "state" && strings.HasPrefix(e.Text, revertEntry) && in(e.Time)
		}) {
			w.Reverted = append(w.Reverted, Listed{Item: it.Number, Title: it.Title})
		}
		switch {
		case it.State == item.StateDone && in(it.StateSince):
			d := Done{Item: it.Number, Title: it.Title}
			for _, e := range entries {
				if e.Kind == publish.EntryPublished {
					d.Published = e.Text
				}
			}
			files, err := s.c.OutsidePlan(ctx, it.Number)
			if err != nil {
				return Workspace{}, fmt.Errorf("the files outside the plan of item %d: %w", it.Number, err)
			}
			d.OutsidePlan = append([]string{}, files...)
			w.Done = append(w.Done, d)
		case it.State == item.StateAbandoned && in(it.StateSince):
			w.Abandoned = append(w.Abandoned, Listed{Item: it.Number, Title: it.Title})
		case it.State != item.StateDone && it.State != item.StateAbandoned:
			if why := waitsFor(it); why != "" {
				w.Waiting = append(w.Waiting, Waiting{Item: it.Number, State: it.State, WaitsFor: why})
			}
		}
	}

	decisions, err := s.c.Inbox.WorkspaceDecisions(ctx, ws.Slug)
	if err != nil {
		return Workspace{}, fmt.Errorf("the decisions of %s: %w", ws.Slug, err)
	}
	for _, d := range decisions {
		if d.State != inbox.StateOpen {
			continue
		}
		w.Decisions = append(w.Decisions, Decision{ID: d.ID, Kind: d.Kind, Question: d.Question, OpenedAt: d.OpenedAt.UTC(),
			AgeSeconds: int64(until.Sub(d.OpenedAt) / time.Second)})
	}

	// The records keep the sessions that ended from EndedFrom on and
	// before EndedTo; the period leaves its start out and holds its end.
	records, err := s.c.Sessions.Records(ctx, session.RecordFilter{Workspace: ws.Slug, EndedFrom: since.Add(time.Nanosecond),
		EndedTo: until.Add(time.Nanosecond)})
	if err != nil {
		return Workspace{}, err
	}
	for _, r := range records {
		switch r.Role {
		case session.RolePlanner:
			w.Tokens.Planner += r.Tokens
		case session.RoleImplementer:
			w.Tokens.Implementer += r.Tokens
		case session.RoleReviewer:
			w.Tokens.Reviewer += r.Tokens
		}
		w.Tokens.Total += r.Tokens
	}

	if w.Outcomes, err = s.c.Stats.Compute(ctx, ws.Slug, OutcomeDays); err != nil {
		return Workspace{}, fmt.Errorf("the outcome numbers of %s: %w", ws.Slug, err)
	}
	return w, nil
}

// waitsFor is what the item it waits for: its oldest open decision; else
// the person, for an item taken over or paused, the take-over first, since
// a taken-over item is paused too; else what the scheduler reports, which
// is the resume for a paused item and so comes after the markers. Empty
// for nothing.
func waitsFor(it item.Item) string {
	switch {
	case it.WaitingOn != nil:
		return fmt.Sprintf("decision %d (%s)", it.WaitingOn.ID, it.WaitingOn.Kind)
	case slices.Contains(it.Markers, takeover.Marker):
		return takeover.Marker
	case slices.Contains(it.Markers, sched.MarkerPaused):
		return sched.MarkerPaused
	}
	return it.WaitsFor
}

// render is the text of b: the period in RFC 3339 UTC, then, after an
// empty line each, the blocks; a list with nothing in it is left out with
// its heading.
func render(b Brief) string {
	lines := []string{"brief " + b.Since.Format(time.RFC3339) + " to " + b.Until.Format(time.RFC3339)}
	for _, w := range b.Workspaces {
		lines = append(lines, "", w.Workspace)
		lines = appendList(lines, "done", w.Done, func(d Done) []string {
			line := fmt.Sprintf("#%d %s", d.Item, d.Title)
			if d.Published != "" {
				line += ": " + d.Published
			}
			if len(d.OutsidePlan) == 0 {
				return []string{line}
			}
			return []string{line, "  outside the plan: " + strings.Join(d.OutsidePlan, ", ")}
		})
		listed := func(l Listed) []string { return []string{fmt.Sprintf("#%d %s", l.Item, l.Title)} }
		lines = appendList(lines, "reverted", w.Reverted, listed)
		lines = appendList(lines, "abandoned", w.Abandoned, listed)
		lines = appendList(lines, "decisions open", w.Decisions, func(d Decision) []string {
			return []string{fmt.Sprintf("%d %s %s: %s", d.ID, d.Kind, statsfmt.Duration(float64(d.AgeSeconds)), d.Question)}
		})
		lines = appendList(lines, "waiting", w.Waiting, func(it Waiting) []string {
			return []string{fmt.Sprintf("#%d %s: %s", it.Item, it.State, it.WaitsFor)}
		})
		t := w.Tokens
		lines = append(lines, fmt.Sprintf("  tokens: planner %d, implementer %d, reviewer %d, total %d of %d a day",
			t.Planner, t.Implementer, t.Reviewer, t.Total, t.DailyLimit))
		lines = append(lines, fmt.Sprintf("  last %d days:", OutcomeDays))
		for _, l := range statsfmt.Lines(w.Outcomes) {
			lines = append(lines, "    "+l)
		}
	}
	return strings.Join(lines, "\n")
}

// appendList appends to lines the heading and, indented under it, the
// lines of each of list, or nothing for an empty list.
func appendList[T any](lines []string, heading string, list []T, of func(T) []string) []string {
	if len(list) == 0 {
		return lines
	}
	lines = append(lines, "  "+heading+":")
	for _, v := range list {
		for _, l := range of(v) {
			lines = append(lines, "    "+l)
		}
	}
	return lines
}
