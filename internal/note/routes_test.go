package note_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/plan"
)

// notesOf is the note route of the item n.
func notesOf(n int64) string { return "/api/v1/items/" + strconv.FormatInt(n, 10) + "/notes" }

func TestNoteRoute_HandsTheNoteToThePackageThatRunsTheItemsNextSession(t *testing.T) {
	t.Parallel()
	const text = "Keep the old log line"
	tests := []struct {
		state string
		// planner is whether the note goes to the planner, else to the
		// implementer.
		planner bool
	}{
		{item.StateNew, true},
		{item.StatePlanning, true},
		{item.StateReady, false},
		{item.StateImplementing, false},
		{item.StateReviewing, false},
	}
	for _, tt := range tests {
		t.Run(tt.state, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, tt.state)
			d := f.openDecision(t, it.Thread)
			f.read(t, it.Thread)

			r := f.post(t, notesOf(it.Number), `{"text":"Keep the old log line"}`)

			want := map[string]any{"id": float64(1), "item": float64(it.Number), "text": text,
				"time": "2026-11-29T09:00:00Z", "delivered": nil}
			if r.status != 201 || !reflect.DeepEqual(r.body, want) {
				t.Fatalf("POST answered %d %s, want 201 with %v", r.status, r.raw, want)
			}
			adds, revised := f.planner.calls()
			reworks := f.implementer.calls()
			if tt.planner {
				if want := []added{{it.Number, text}}; !reflect.DeepEqual(adds, want) || len(reworks) != 0 {
					t.Errorf("the planner was given %v and the implementer %v, want the planner %v alone", adds, reworks, want)
				}
			} else {
				want := []rework{{it.Number, []impl.Finding{{ID: "note-1", Source: "person", Text: text}}}}
				if !reflect.DeepEqual(reworks, want) || len(adds) != 0 {
					t.Errorf("the implementer was given %v and the planner %v, want the implementer %v alone", reworks, adds, want)
				}
			}
			if len(revised) != 0 || f.lander.withdrawn.Load() != 0 {
				t.Errorf("the plan was revised %v and the landing withdrawn %d times, want neither", revised, f.lander.withdrawn.Load())
			}
			if got := f.lastEntry(t, it.Thread); got != "note "+text {
				t.Errorf("the thread's last entry is %q, want the note", got)
			}
			if f.unread(t, it.Thread) {
				t.Error("the note marked the thread unread")
			}
			if got, err := f.inbox.Decision(context.Background(), d.ID); err != nil || got.State != inbox.StateOpen {
				t.Errorf("the decision is %+v (%v), want it still open", got.State, err)
			}
		})
	}
}

func TestNoteRoute_KeepsTheNoteOfASpecItemForItsImplementation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	it := f.spec(t)
	f.planner.refuse = fmt.Errorf("item %d is a spec in new: %w", it.Number, plan.ErrNotPlanning)

	r := f.post(t, notesOf(it.Number), `{"text":"Keep the old log line"}`)

	if r.status != 201 {
		t.Fatalf("POST answered %d %s, want 201", r.status, r.raw)
	}
	if got := f.implementer.calls(); len(got) != 0 {
		t.Fatalf("the implementer was given %v before the item is ready, want nothing", got)
	}
	if got := f.lastEntry(t, it.Thread); got != "note Keep the old log line" {
		t.Errorf("the thread's last entry is %q, want the note", got)
	}
	for _, to := range []string{item.StateReady, item.StateImplementing} {
		if _, err := f.items.Transition(ctx, it.Number, to, ""); err != nil {
			t.Fatalf("Transition(%s): %v", to, err)
		}
	}
	want := []rework{{it.Number, []impl.Finding{{ID: "note-1", Source: "person", Text: "Keep the old log line"}}}}
	if got := f.implementer.calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("once the item was ready the implementer was given %v, want %v once", got, want)
	}
}

func TestNoteRoute_RefusesWhatItCannotTake(t *testing.T) {
	t.Parallel()
	const bounds = "text must be 1 to 20,000 characters"
	tests := []struct {
		name string
		// path is the route, with %d for the number of an item in new.
		path, body string
		status     int
		errorType  string
		message    string
	}{
		{name: "a body that is not JSON", path: "/api/v1/items/%d/notes", body: "x", status: 400, errorType: "invalid_request"},
		{name: "a body without a text", path: "/api/v1/items/%d/notes", body: "{}", status: 400, errorType: "invalid_request"},
		{name: "a text that is not a string", path: "/api/v1/items/%d/notes", body: `{"text":5}`, status: 400, errorType: "invalid_request"},
		{name: "an empty text", path: "/api/v1/items/%d/notes", body: `{"text":""}`, status: 400, errorType: "invalid_request",
			message: bounds},
		{name: "a text of 20,001 code points", path: "/api/v1/items/%d/notes",
			body: `{"text":"` + strings.Repeat("a", 20_001) + `"}`, status: 400, errorType: "invalid_request", message: bounds},
		{name: "a text of 20,000 two-byte code points", path: "/api/v1/items/%d/notes",
			body: `{"text":"` + strings.Repeat("é", 20_000) + `"}`, status: 201},
		{name: "a number that is not one", path: "/api/v1/items/abc/notes", body: `{"text":"x"}`, status: 400, errorType: "invalid_request"},
		{name: "the number 0", path: "/api/v1/items/0/notes", body: `{"text":"x"}`, status: 400, errorType: "invalid_request"},
		{name: "an unknown item", path: "/api/v1/items/999/notes", body: `{"text":"x"}`, status: 404, errorType: "not_found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, item.StateNew)
			path := tt.path
			if strings.Contains(path, "%d") {
				path = fmt.Sprintf(path, it.Number)
			}
			before := f.log.Newest()

			r := f.post(t, path, tt.body)

			if r.status != tt.status {
				t.Fatalf("POST %s answered %d %s, want %d", tt.name, r.status, r.raw, tt.status)
			}
			wantNotes := 0
			if tt.status == 201 {
				wantNotes = 1
				if after := f.log.Newest(); after == before {
					t.Error("the note that was taken wrote no event")
				}
			} else {
				if r.body["error_type"] != tt.errorType || (tt.message != "" && r.body["message"] != tt.message) {
					t.Errorf("the refusal is %v, want %s %q", r.body, tt.errorType, tt.message)
				}
				if after := f.log.Newest(); after != before {
					t.Errorf("the refusal wrote %d events, want none", after-before)
				}
			}
			if got := f.notes(t, it.Number); len(got) != wantNotes {
				t.Errorf("the item has %d notes, want %d", len(got), wantNotes)
			}
		})
	}
}

func TestNoteRoute_RefusesANoteToAnItemThatHasLanded(t *testing.T) {
	t.Parallel()
	for _, state := range []string{item.StateVerifying, item.StatePublishing, item.StateDone, item.StateAbandoned} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, state)
			entries, before := len(f.entries(t, it.Thread)), f.log.Newest()

			r := f.post(t, notesOf(it.Number), `{"text":"x"}`)

			want := map[string]any{"error_type": "conflict", "message": fmt.Sprintf("item %d has landed; create a new item", it.Number)}
			if r.status != 409 || !reflect.DeepEqual(r.body, want) {
				t.Fatalf("POST answered %d %s, want 409 with %v", r.status, r.raw, want)
			}
			if got := f.notes(t, it.Number); len(got) != 0 {
				t.Errorf("the item has the notes %+v, want none", got)
			}
			if got := len(f.entries(t, it.Thread)); got != entries || f.log.Newest() != before {
				t.Errorf("the refusal wrote %d entries and %d events, want none", got-entries, f.log.Newest()-before)
			}
			adds, revised := f.planner.calls()
			if len(adds) != 0 || len(revised) != 0 || len(f.implementer.calls()) != 0 || f.lander.withdrawn.Load() != 0 {
				t.Error("the refused note was handed to a stub")
			}
		})
	}
}

func TestNoteRoute_KeepsNothingOfANoteWhoseHandOverFailed(t *testing.T) {
	t.Parallel()
	const withdrawn = "checks: 500 boom\nmore"
	tests := []struct {
		name  string
		state string
		// refuse makes the stub that fails answer err.
		refuse  func(f *fixture, err error)
		err     string
		hubDown bool
		status  int
		// errorType and message are the refusal; an empty message is any.
		errorType, message string
		// id is the id of the note sent again: a note stored and removed
		// took one.
		id float64
	}{
		{name: "implementing, Rework fails", state: item.StateImplementing, refuse: refuseRework, err: "the store is gone",
			status: 500, errorType: "internal", id: 2},
		{name: "implementing, Rework fails without the hub", state: item.StateImplementing, refuse: refuseRework,
			err: "the store is gone", hubDown: true, status: 503, errorType: "hub_unavailable", id: 2},
		{name: "planning, AddFinding fails", state: item.StatePlanning, refuse: refusePlanner, err: "the store is gone",
			status: 500, errorType: "internal", id: 2},
		{name: "awaiting_approval, Revise fails", state: item.StateAwaitingApproval, refuse: refusePlanner,
			err: "prepare restore: no fork", status: 500, errorType: "internal", id: 2},
		{name: "awaiting_approval, Revise fails without the hub", state: item.StateAwaitingApproval, refuse: refusePlanner,
			err: "prepare restore: no fork", hubDown: true, status: 503, errorType: "hub_unavailable", id: 2},
		{name: "landing, Withdraw fails without the hub", state: item.StateLanding, refuse: refuseWithdraw, err: withdrawn,
			hubDown: true, status: 503, errorType: "hub_unavailable", id: 1},
		{name: "landing, Withdraw fails", state: item.StateLanding, refuse: refuseWithdraw, err: withdrawn,
			status: 502, errorType: "hub_error", message: "checks: 500 boom", id: 1},
		{name: "landing, Rework fails", state: item.StateLanding, refuse: refuseRework, err: "the store is gone",
			status: 500, errorType: "internal", id: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			it := f.in(t, tt.state)
			d := f.openDecision(t, it.Thread)
			entries := len(f.entries(t, it.Thread))
			tt.refuse(f, errors.New(tt.err))
			f.hub.down.Store(tt.hubDown)

			r := f.post(t, notesOf(it.Number), `{"text":"x"}`)

			if r.status != tt.status || r.body["error_type"] != tt.errorType || (tt.message != "" && r.body["message"] != tt.message) {
				t.Fatalf("POST answered %d %s, want %d %s %q", r.status, r.raw, tt.status, tt.errorType, tt.message)
			}
			if got := f.notes(t, it.Number); len(got) != 0 {
				t.Errorf("the item has the notes %+v, want none", got)
			}
			if got := f.pending(t, it.Number); len(got) != 0 {
				t.Errorf("Pending answers %q, want no note", got)
			}
			if got := len(f.entries(t, it.Thread)); got != entries {
				t.Errorf("the failed note wrote %d entries, want none", got-entries)
			}
			if got, err := f.inbox.Decision(ctx, d.ID); err != nil || got.State != inbox.StateOpen {
				t.Errorf("the decision is %s (%v), want it still open", got.State, err)
			}

			tt.refuse(f, nil)
			f.hub.down.Store(false)
			if r := f.post(t, notesOf(it.Number), `{"text":"y"}`); r.status != 201 || r.body["id"] != tt.id {
				t.Errorf("the note sent again answered %d %s, want 201 with the id %v, never given before", r.status, r.raw, tt.id)
			}
		})
	}
}

// refuseRework, refusePlanner and refuseWithdraw make the implementer's
// Rework, the planner's AddFinding and ReviseWith, or the lander's
// Withdraw answer err.
func refuseRework(f *fixture, err error)   { f.implementer.refuse = err }
func refusePlanner(f *fixture, err error)  { f.planner.refuse = err }
func refuseWithdraw(f *fixture, err error) { f.lander.refuse = err }

func TestNoteRoute_SendsBackThePlanOfAnItemAwaitingApprovalWithTheNote(t *testing.T) {
	t.Parallel()
	const text = "Use the existing config key"
	ctx := context.Background()
	f := newFixture(t)
	it := f.in(t, item.StateAwaitingApproval)
	asked := f.openKind(t, it.Thread, "plan")
	other := f.openDecision(t, it.Thread)

	r := f.post(t, notesOf(it.Number), `{"text":"Use the existing config key"}`)

	if r.status != 201 || r.body["text"] != text {
		t.Fatalf("POST answered %d %s, want 201 with the note", r.status, r.raw)
	}
	adds, revised := f.planner.calls()
	if want := []revision{{it.Number, text, "superseded by a note"}}; !reflect.DeepEqual(revised, want) || len(adds) != 0 {
		t.Errorf("the planner was asked to revise %v and to add %v, want the revision %v alone", revised, adds, want)
	}
	if got, err := f.inbox.Decision(ctx, asked.ID); err != nil || got.State != inbox.StateClosed || got.ClosedReason != "superseded by a note" {
		t.Errorf("the plan decision is %s closed as %q (%v), want it closed as superseded by a note", got.State, got.ClosedReason, err)
	}
	if got, err := f.inbox.Decision(ctx, other.ID); err != nil || got.State != inbox.StateOpen {
		t.Errorf("the decision of another kind is %s (%v), want it still open", got.State, err)
	}
	entries := f.entries(t, it.Thread)
	if n := len(entries); n < 2 || entries[n-2].Kind != "decision_closed" || entries[n-1].Kind != "note" || entries[n-1].Text != text {
		t.Errorf("the thread ends with %+v, want decision_closed and then the note", entries[max(0, n-2):])
	}
}

func TestNoteRoute_WithdrawsTheLandingBeforeTheNoteStartsARework(t *testing.T) {
	t.Parallel()
	const text = "Keep the old log line"
	ctx := context.Background()
	f := newFixture(t)
	it := f.in(t, item.StateLanding)
	decisions := []inbox.Decision{f.openKind(t, it.Thread, "approval"), f.openDecision(t, it.Thread)}

	r := f.post(t, notesOf(it.Number), `{"text":"Keep the old log line"}`)

	if r.status != 201 || r.body["id"] != float64(1) || r.body["text"] != text {
		t.Fatalf("POST answered %d %s, want 201 with the note 1", r.status, r.raw)
	}
	want := []string{
		fmt.Sprintf(`Withdraw(%d, "note from the owner") with 0 stored`, it.Number),
		fmt.Sprintf(`Rework(%d, [note-1 person %q]) with 1 stored`, it.Number, text),
	}
	if got := f.trace.calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("the calls were\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, d := range decisions {
		if got, err := f.inbox.Decision(ctx, d.ID); err != nil || got.State != inbox.StateClosed || got.ClosedReason != "superseded by a note" {
			t.Errorf("the %s decision is %s closed as %q (%v), want it closed as superseded by a note", d.Kind, got.State, got.ClosedReason, err)
		}
	}
	if got := f.lastEntry(t, it.Thread); got != "note "+text {
		t.Errorf("the thread's last entry is %q, want the note", got)
	}
}

func TestNoteRoute_RefusesANoteToALandingItemWhoseChangeLanded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	it := f.in(t, item.StateLanding)
	d := f.openKind(t, it.Thread, "approval")
	entries := len(f.entries(t, it.Thread))
	f.lander.refuse = fmt.Errorf("item %d landed as abc123: %w", it.Number, land.ErrLanded)

	r := f.post(t, notesOf(it.Number), `{"text":"x"}`)

	want := map[string]any{"error_type": "conflict", "message": fmt.Sprintf("item %d has landed; create a new item", it.Number)}
	if r.status != 409 || !reflect.DeepEqual(r.body, want) {
		t.Fatalf("POST answered %d %s, want 409 with %v", r.status, r.raw, want)
	}
	if got := f.notes(t, it.Number); len(got) != 0 {
		t.Errorf("the item has the notes %+v, want none", got)
	}
	if got := len(f.entries(t, it.Thread)); got != entries {
		t.Errorf("the refusal wrote %d entries, want none", got-entries)
	}
	if got, err := f.inbox.Decision(ctx, d.ID); err != nil || got.State != inbox.StateOpen {
		t.Errorf("the decision is %s (%v), want it still open", got.State, err)
	}
	if got := f.implementer.calls(); len(got) != 0 {
		t.Errorf("the implementer was given %v, want nothing", got)
	}
}
