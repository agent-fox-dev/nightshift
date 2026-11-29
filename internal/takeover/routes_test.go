package takeover_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/takeover"
)

// takeOverOf is the take-over route of the item n.
func takeOverOf(n int64) string { return fmt.Sprintf("/api/v1/items/%d/take-over", n) }

func TestTakeOverRoute_HoldsTheItemAndTellsWhereToPush(t *testing.T) {
	t.Parallel()
	for _, state := range []string{item.StatePlanning, item.StateAwaitingApproval, item.StateReady, item.StateImplementing,
		item.StateReviewing, item.StateLanding} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, false)
			it := f.in(t, state)
			n := it.Number
			failed := f.openKind(t, it.Thread, sched.KindSessionFailed)
			other := f.openKind(t, it.Thread, "test")
			f.read(t, it.Thread)

			r := f.send(t, "POST", takeOverOf(n))

			gitURL := fmt.Sprintf("https://hub.example/git/acme/demo--i%d.git", n)
			branch := fmt.Sprintf("item-%d", n)
			if r.status != 200 || r.body["git_url"] != gitURL || r.body["branch"] != branch || r.body["version"] != float64(3) {
				t.Fatalf("POST answered %d %s, want 200 with git_url %s, branch %s and version 3", r.status, r.raw, gitURL, branch)
			}
			if got := markers(r.body["item"]); !slices.Contains(got, takeover.Marker) {
				t.Errorf("the item answered has the markers %v, want taken over among them", got)
			}
			if got := f.holder.calls(); !slices.Equal(got, []int64{n}) {
				t.Errorf("HoldItem was called for %v, want [%d] once", got, n)
			}
			if d := f.decision(t, failed.ID); d.State != inbox.StateClosed || d.ClosedReason != "taken over" {
				t.Errorf("the session_failed decision is %s (%q), want it closed as taken over", d.State, d.ClosedReason)
			}
			if d := f.decision(t, other.ID); d.State != inbox.StateOpen {
				t.Errorf("the decision of the kind test is %s, want it still open", d.State)
			}
			entries := f.entries(t, it.Thread)
			last := entries[len(entries)-1]
			want := fmt.Sprintf("taken over at version 3; push to branch %s of %s, then run nightshift item resume %d", branch, gitURL, n)
			if last.Kind != "taken_over" || last.Text != want {
				t.Errorf("the thread's last entry is %s %q, want taken_over %q", last.Kind, last.Text, want)
			}
			if f.unread(t, it.Thread) {
				t.Error("the take-over marked the thread unread")
			}
			if got := f.get(t, n).State; got != state {
				t.Errorf("the item is %s, want it still %s", got, state)
			}
			evs := f.events(t)
			if ev := evs[len(evs)-1]; ev.Type != "item.updated" || !strings.Contains(string(ev.Data), fmt.Sprintf(`"item":%d`, n)) {
				t.Errorf("the last event is %s %s, want item.updated of item %d", ev.Type, ev.Data, n)
			}
		})
	}
}

func TestTakeOverRoute_RefusesWhatCannotBeTakenOver(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// setup makes the item it of the state refused, and gives the
		// route; "%d" in the message is the item's number.
		setup   func(t *testing.T, f *fixture, it item.Item) string
		state   string
		status  int
		errType string
		message string
	}{
		{"an item in new with no fork", func(t *testing.T, f *fixture, it item.Item) string {
			f.changes.fail(it.Number, change.ErrNotFound)
			return takeOverOf(it.Number)
		}, item.StateNew, 409, "conflict", "item %d has no change yet"},
		{"an item in planning whose fork has no change", func(t *testing.T, f *fixture, it item.Item) string {
			f.changes.noChange(it.Number)
			return takeOverOf(it.Number)
		}, item.StatePlanning, 409, "conflict", "item %d has no change yet"},
		{"a verifying item", nil, item.StateVerifying, 409, "conflict", "item %d is verifying"},
		{"a publishing item", nil, item.StatePublishing, 409, "conflict", "item %d is publishing"},
		{"a done item", nil, item.StateDone, 409, "conflict", "item %d is done"},
		{"an abandoned item", nil, item.StateAbandoned, 409, "conflict", "item %d is abandoned"},
		{"an item taken over before", func(t *testing.T, f *fixture, it item.Item) string {
			if r := f.send(t, "POST", takeOverOf(it.Number)); r.status != 200 {
				t.Fatalf("the first take-over answered %d %s", r.status, r.raw)
			}
			return takeOverOf(it.Number)
		}, item.StateImplementing, 409, "conflict", "item %d is already taken over"},
		{"a number that is not one", func(*testing.T, *fixture, item.Item) string {
			return "/api/v1/items/abc/take-over"
		}, item.StateImplementing, 400, "invalid_request", `the item number "abc" is not a positive integer`},
		{"an unknown item", func(*testing.T, *fixture, item.Item) string {
			return takeOverOf(999)
		}, item.StateImplementing, 404, "not_found", "item 999 does not exist"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, false)
			it := f.in(t, tt.state)
			path := takeOverOf(it.Number)
			if tt.setup != nil {
				path = tt.setup(t, f, it)
			}
			versions, held, stored := f.versions.count(), len(f.holder.calls()), f.takeOvers(t)
			entries := len(f.entries(t, it.Thread))

			r := f.send(t, "POST", path)

			message := tt.message
			if strings.Contains(message, "%d") {
				message = fmt.Sprintf(message, it.Number)
			}
			if r.status != tt.status || r.body["error_type"] != tt.errType || r.body["message"] != message {
				t.Errorf("POST %s answered %d %s, want %d %s %q", path, r.status, r.raw, tt.status, tt.errType, message)
			}
			if f.versions.count() != versions || len(f.holder.calls()) != held {
				t.Errorf("the refusal read the version %d times and held %d items, want neither", f.versions.count()-versions,
					len(f.holder.calls())-held)
			}
			if got := f.takeOvers(t); got != stored {
				t.Errorf("the refusal stored %d take-overs, want none", got-stored)
			}
			if got := len(f.entries(t, it.Thread)); got != entries {
				t.Errorf("the refusal wrote %d entries, want none", got-entries)
			}
			if got := f.get(t, it.Number).State; got != tt.state {
				t.Errorf("the item is %s, want it still %s", got, tt.state)
			}
		})
	}
}

func TestTakeOverRoute_RefusesWhileTheVersionCannotBeRead(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		down    bool
		err     error
		status  int
		errType string
		message string
	}{
		{"the hub is unavailable", true, errors.New("dial tcp: connection refused"), 503, "hub_unavailable", "hub unavailable"},
		{"the version read fails", false, errors.New("internal: boom\nmore"), 502, "hub_error", "internal: boom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, false)
			it := f.in(t, item.StateImplementing)
			failed := f.openKind(t, it.Thread, sched.KindSessionFailed)
			f.hub.down.Store(tt.down)
			f.versions.set(3, tt.err)
			entries := len(f.entries(t, it.Thread))

			r := f.send(t, "POST", takeOverOf(it.Number))

			if r.status != tt.status || r.body["error_type"] != tt.errType || r.body["message"] != tt.message {
				t.Errorf("POST answered %d %s, want %d %s %q", r.status, r.raw, tt.status, tt.errType, tt.message)
			}
			if got := f.holder.calls(); len(got) != 0 {
				t.Errorf("HoldItem was called for %v, want no call", got)
			}
			if got := f.takeOvers(t); got != 0 {
				t.Errorf("%d take-overs are stored, want none", got)
			}
			if d := f.decision(t, failed.ID); d.State != inbox.StateOpen {
				t.Errorf("the session_failed decision is %s, want it still open", d.State)
			}
			if got := len(f.entries(t, it.Thread)); got != entries {
				t.Errorf("the refusal wrote %d entries, want none", got-entries)
			}
		})
	}
}
