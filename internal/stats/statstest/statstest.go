// Package statstest seeds what the outcome numbers and the brief count:
// work items walked through their states, entries, decisions and session
// records, each at a time the test gives, over a store the test opened.
// The tests of internal/stats and internal/brief share it.
package statstest

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

// Clock is a time the test moves by hand, safe for concurrent use. The
// tests of other packages share it as their settable clock.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock is a clock at t.
func NewClock(t time.Time) *Clock { return &Clock{now: t} }

// Now is the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Set moves the clock to t.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

// Add moves the clock on by d.
func (c *Clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// Seed is the real item service, inbox and session records over a store,
// all on Clock, which each seeding sets to the time it is given.
type Seed struct {
	Clock    *Clock
	Log      *event.Log
	Inbox    *inbox.Inbox
	Items    *item.Service
	Sessions *session.Service

	mu sync.Mutex
	// seq numbers the sessions recorded.
	seq int
}

// New is the seed over st with the workspaces ws, its clock at start, and
// the decision kind test, whose one option is yes, declared.
func New(t *testing.T, st *store.Store, ws inbox.Workspaces, start time.Time) *Seed {
	t.Helper()
	c := NewClock(start)
	log, err := event.Open(st, c.Now)
	if err != nil {
		t.Fatal(err)
	}
	s := &Seed{Clock: c, Log: log, Inbox: inbox.New(st, log, c.Now, ws), Sessions: session.NewService(session.Deps{Store: st})}
	s.Items = item.New(st, s.Inbox, log, ws, c.Now, io.Discard)
	if err := s.Inbox.RegisterKind(inbox.Kind{Name: "test", Options: []inbox.Option{{Key: "yes", Does: "goes on"}}}); err != nil {
		t.Fatal(err)
	}
	return s
}

// chain is the states an item goes through on its way from ready to done.
var chain = []string{
	item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding,
	item.StateVerifying, item.StatePublishing, item.StateDone,
}

// Create creates an item in the workspace demo at when.
func (s *Seed) Create(t *testing.T, title string, when time.Time) item.Item {
	t.Helper()
	s.Clock.Set(when)
	it, err := s.Items.Create(context.Background(), item.NewItem{Workspace: "demo", Text: title})
	if err != nil {
		t.Fatalf("Create(%q): %v", title, err)
	}
	return it
}

// Walk moves the item n to state through allowed transitions at when:
// to awaiting_approval through planning and to abandoned at once, from
// new; to a state of the way from ready to done along it, from new or
// awaiting_approval, where a revert leaves an item, through ready, and
// from a state on the way from the next one.
func (s *Seed) Walk(t *testing.T, n int64, state string, when time.Time) {
	t.Helper()
	ctx := context.Background()
	s.Clock.Set(when)
	var moves []string
	switch state {
	case item.StateAwaitingApproval:
		moves = []string{item.StatePlanning, item.StateAwaitingApproval}
	case item.StateAbandoned:
		moves = []string{item.StateAbandoned}
	default:
		it, err := s.Items.Get(ctx, n)
		if err != nil {
			t.Fatalf("walking item %d to %s: %v", n, state, err)
		}
		from := slices.Index(chain, it.State) + 1
		to := slices.Index(chain, state)
		if to < 0 || to < from {
			t.Fatalf("walking item %d from %s to %s: no way there", n, it.State, state)
		}
		moves = chain[from : to+1]
	}
	for _, to := range moves {
		if _, err := s.Items.Transition(ctx, n, to, ""); err != nil {
			t.Fatalf("walking item %d to %s: Transition(%s): %v", n, state, to, err)
		}
	}
}

// Move makes the one move of the item n to state with the reason at when.
func (s *Seed) Move(t *testing.T, n int64, to, reason string, when time.Time) {
	t.Helper()
	s.Clock.Set(when)
	if _, err := s.Items.Transition(context.Background(), n, to, reason); err != nil {
		t.Fatalf("Transition(%d, %s): %v", n, to, err)
	}
}

// Entry appends an entry of kind with text to the thread at when.
func (s *Seed) Entry(t *testing.T, thread int64, kind, text string, when time.Time) {
	t.Helper()
	s.Clock.Set(when)
	if _, err := s.Inbox.Append(context.Background(), thread, inbox.Entry{Kind: kind, Text: text}); err != nil {
		t.Fatalf("Append(%s): %v", kind, err)
	}
}

// Open opens a decision of kind, recommending yes, in the thread at when.
func (s *Seed) Open(t *testing.T, kind string, thread int64, question string, when time.Time) inbox.Decision {
	t.Helper()
	s.Clock.Set(when)
	d, err := s.Inbox.Open(context.Background(), inbox.OpenRequest{Kind: kind, Thread: thread, Question: question, Recommended: "yes"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return d
}

// Answer answers the decision id with yes at when.
func (s *Seed) Answer(t *testing.T, id int64, when time.Time) {
	t.Helper()
	s.Clock.Set(when)
	if _, err := s.Inbox.Answer(context.Background(), id, inbox.Answer{Option: "yes"}); err != nil {
		t.Fatalf("Answer(%d): %v", id, err)
	}
}

// Session records a finished session of it: its role, outcome and
// tokens, started at start and ended an hour later.
func (s *Seed) Session(t *testing.T, it item.Item, role, outcome string, tokens int64, start time.Time) {
	t.Helper()
	s.mu.Lock()
	s.seq++
	id := fmt.Sprintf("s-%d", s.seq)
	s.mu.Unlock()
	err := s.Sessions.RecordEnded(context.Background(), session.Record{
		ID: id, Item: it.Number, Workspace: it.Workspace, Role: role, Step: role,
		Outcome: outcome, Tokens: tokens, StartedAt: start, EndedAt: start.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("RecordEnded: %v", err)
	}
}
