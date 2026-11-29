// Package stats counts the outcome numbers of a workspace over a number of
// days: how many items finished or were abandoned, how many needed rework,
// a revert or the person's hands, how long decisions waited and what an
// item cost.
package stats

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/stats/statsfmt"
	"github.com/agent-fox-dev/nightshift/internal/takeover"
)

// Outcomes is the outcome numbers of one workspace, as statsfmt defines
// them for the client too.
type Outcomes = statsfmt.Outcomes

// Stats is the answer of GET /api/v1/stats.
type Stats = statsfmt.Stats

// DefaultDays is the days counted over when none are asked for, and
// MaxDays the most that can be.
const (
	DefaultDays = 30
	MaxDays     = 365
)

// Items is what the numbers read of the work items.
type Items interface {
	List(ctx context.Context, f item.Filter) ([]item.Item, error)
}

// Threads is what the numbers read of the inbox: a thread's entries and
// the decisions of a workspace's threads.
type Threads interface {
	Entries(ctx context.Context, thread int64) ([]inbox.Entry, error)
	WorkspaceDecisions(ctx context.Context, slug string) ([]inbox.Decision, error)
}

// Sessions is what the numbers read of the session records.
type Sessions interface {
	Records(ctx context.Context, f session.RecordFilter) ([]session.Record, error)
}

// Config is what New takes.
type Config struct {
	Workspaces inbox.Workspaces
	Items      Items
	Inbox      Threads
	Sessions   Sessions
	// Clock is the time the days are counted back from; nil is time.Now.
	Clock func() time.Time
}

// Service counts the outcome numbers.
type Service struct {
	c Config
}

// New returns the service counting with c.
func New(c Config) *Service {
	if c.Clock == nil {
		c.Clock = time.Now
	}
	return &Service{c: c}
}

// RevertEntry begins the text of the state entry of a revert: the items
// allow that move for the revert alone. The brief lists the reverts by it
// too.
const RevertEntry = item.StateVerifying + " -> " + item.StateAwaitingApproval

// Compute counts the outcome numbers of the workspace slug over the days
// times 24 hours before now. A workspace that is not registered is an
// error wrapping workspace.ErrNotFound.
func (s *Service) Compute(ctx context.Context, slug string, days int) (Outcomes, error) {
	if _, err := s.c.Workspaces.Get(ctx, slug); err != nil {
		return Outcomes{}, err
	}
	until := s.c.Clock()
	from := until.Add(-time.Duration(days) * 24 * time.Hour)
	in := func(t time.Time) bool { return !t.Before(from) && !t.After(until) }

	items, err := s.c.Items.List(ctx, item.Filter{Workspace: slug})
	if err != nil {
		return Outcomes{}, fmt.Errorf("the items of %s: %w", slug, err)
	}
	o := Outcomes{Workspace: slug}
	done := map[int64]bool{}
	var firstPass int
	var sessions, toDone, tokens []float64
	for _, it := range items {
		reverted, takenOver, err := s.marks(ctx, it, in)
		if err != nil {
			return Outcomes{}, err
		}
		if reverted {
			o.Reverted++
		}
		if takenOver {
			o.TakenOver++
		}
		if !in(it.StateSince) {
			continue
		}
		switch it.State {
		case item.StateAbandoned:
			o.Abandoned++
		case item.StateDone:
			o.Done++
			done[it.Number] = true
			records, err := s.c.Sessions.Records(ctx, session.RecordFilter{Item: it.Number})
			if err != nil {
				return Outcomes{}, err
			}
			if !reworked(records) {
				firstPass++
			}
			var spent int64
			for _, r := range records {
				spent += r.Tokens
			}
			sessions = append(sessions, float64(len(records)))
			tokens = append(tokens, float64(spent))
			toDone = append(toDone, it.StateSince.Sub(it.CreatedAt).Seconds())
		}
	}

	decisions, err := s.c.Inbox.WorkspaceDecisions(ctx, slug)
	if err != nil {
		return Outcomes{}, fmt.Errorf("the decisions of %s: %w", slug, err)
	}
	var ofDone int
	var waits []float64
	for _, d := range decisions {
		if d.Answer == nil {
			continue
		}
		if done[d.Item] {
			ofDone++
		}
		if in(d.Answer.Time) {
			waits = append(waits, d.Answer.Time.Sub(d.OpenedAt).Seconds())
		}
	}

	if o.Done > 0 {
		share := int(math.Round(100 * float64(firstPass) / float64(o.Done)))
		perItem := math.Round(10*float64(ofDone)/float64(o.Done)) / 10
		o.FirstPass, o.DecisionsPerDoneItem = &share, &perItem
	}
	o.SessionsPerItem, o.CreationToDoneSeconds, o.TokensPerDoneItem = median(sessions), median(toDone), median(tokens)
	o.DecisionWaitSeconds = median(waits)
	return o, nil
}

// marks reports whether the thread of it holds, with a time in, the state
// entry of a revert and an entry of a take-over.
func (s *Service) marks(ctx context.Context, it item.Item, in func(time.Time) bool) (reverted, takenOver bool, err error) {
	entries, err := s.c.Inbox.Entries(ctx, it.Thread)
	if err != nil {
		return false, false, fmt.Errorf("the thread of item %d: %w", it.Number, err)
	}
	for _, e := range entries {
		if !in(e.Time) {
			continue
		}
		switch {
		case e.Kind == "state" && strings.HasPrefix(e.Text, RevertEntry):
			reverted = true
		case e.Kind == takeover.EntryTakenOver:
			takenOver = true
		}
	}
	return reverted, takenOver, nil
}

// reworked reports whether an implementer session of records, oldest
// start first, started after the end of the first implementer session
// that completed. A session that failed and was asked again is no rework;
// rework sessions are asked with the step of first ones, so the order is
// what tells them apart.
func reworked(records []session.Record) bool {
	var firstEnd time.Time
	for _, r := range records {
		if r.Role != session.RoleImplementer {
			continue
		}
		if !firstEnd.IsZero() && r.StartedAt.After(firstEnd) {
			return true
		}
		if firstEnd.IsZero() && r.Outcome == session.Completed {
			firstEnd = r.EndedAt
		}
	}
	return false
}

// median is the value in the middle of values, the mean of the two in
// the middle of an even number of them; nil for none.
func median(values []float64) *float64 {
	if len(values) == 0 {
		return nil
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	m := sorted[len(sorted)/2]
	if len(sorted)%2 == 0 {
		m = (sorted[len(sorted)/2-1] + m) / 2
	}
	return &m
}
