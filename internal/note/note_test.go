package note_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/note"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

func TestPending_AnswersTheUndeliveredNotesOfTheItemInTheirOrder(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	a, b, none := f.in(t, item.StateImplementing), f.in(t, item.StateImplementing), f.in(t, item.StateImplementing)
	f.add(t, a.Number, "first")
	f.add(t, b.Number, "other")
	f.add(t, a.Number, "second")

	if got := f.pending(t, a.Number); !slices.Equal(got, []string{"first", "second"}) {
		t.Errorf("Pending = %q, want the item's two notes in their order", got)
	}
	texts, through, err := f.svc.Source().Pending(ctx, a.Number)
	if err != nil || !slices.Equal(texts, []string{"first", "second"}) || through != 3 {
		t.Errorf("Source().Pending = %q, %d, %v; want the two texts through note 3", texts, through, err)
	}
	if texts, through, err := f.svc.Source().Pending(ctx, none.Number); err != nil || len(texts) != 0 || through != 0 {
		t.Errorf("Source().Pending of an item without notes = %q, %d, %v; want nothing through 0", texts, through, err)
	}

	f.open(t)

	if got := f.pending(t, a.Number); !slices.Equal(got, []string{"first", "second"}) {
		t.Errorf("after a restart Pending = %q, want the item's two notes in their order", got)
	}
}

func TestDelivery_MarksTheNotesACompletedImplementerSessionWasGiven(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("given", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		it := f.in(t, item.StateImplementing)
		f.add(t, it.Number, "one")
		f.add(t, it.Number, "two")
		f.add(t, it.Number, "late")
		f.implementer.given(it.Number, "note-1", "note-2")
		f.read(t, it.Thread)
		f.clock.Add(time.Hour)

		f.svc.HandleEvent(ctx, ended(t, "s-1", it.Number, session.RoleImplementer, session.Completed))

		if got := f.pending(t, it.Number); !slices.Equal(got, []string{"late"}) {
			t.Errorf("Pending = %q, want the note given later alone", got)
		}
		if got := f.lastEntry(t, it.Thread); got != "note_delivered note 1, 2 given to session s-1" {
			t.Errorf("the thread's last entry is %q, want the delivery of notes 1 and 2", got)
		}
		if f.unread(t, it.Thread) {
			t.Error("the delivery marked the thread unread")
		}
		delivered := &note.Delivery{Session: "s-1", Time: t0.Add(time.Hour)}
		for _, nt := range f.notes(t, it.Number) {
			want := delivered
			if nt.ID == 3 {
				want = nil
			}
			if !reflect.DeepEqual(nt.Delivered, want) {
				t.Errorf("note %d is delivered %+v, want %+v", nt.ID, nt.Delivered, want)
			}
		}

		entries := len(f.entries(t, it.Thread))
		for _, call := range []struct {
			n, through int64
			session    string
		}{{it.Number, 2, "s-1"}, {it.Number, 0, "s-2"}, {999, 5, "s-3"}} {
			if err := f.svc.MarkDelivered(ctx, call.n, call.through, call.session); err != nil {
				t.Errorf("MarkDelivered(%d, %d, %s) = %v, want nil", call.n, call.through, call.session, err)
			}
		}
		if got := len(f.entries(t, it.Thread)); got != entries {
			t.Errorf("MarkDelivered with nothing to mark wrote %d entries, want none", got-entries)
		}
		if got := f.pending(t, it.Number); !slices.Equal(got, []string{"late"}) {
			t.Errorf("after the calls with nothing to mark Pending = %q, want the late note still", got)
		}
	})
	tests := []struct {
		name          string
		role, outcome string
		// history is what History answers.
		history []string
	}{
		{"a failed session", session.RoleImplementer, session.Failed, []string{"note-1", "note-2"}},
		{"an interrupted session", session.RoleImplementer, session.Interrupted, []string{"note-1", "note-2"}},
		{"a reviewer's session", session.RoleReviewer, session.Completed, []string{"note-1", "note-2"}},
		{"a session given none of them", session.RoleImplementer, session.Completed, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, item.StateImplementing)
			f.add(t, it.Number, "one")
			f.add(t, it.Number, "two")
			f.implementer.given(it.Number, tt.history...)
			entries := len(f.entries(t, it.Thread))

			f.svc.HandleEvent(ctx, ended(t, "s-1", it.Number, tt.role, tt.outcome))

			if got := f.pending(t, it.Number); !slices.Equal(got, []string{"one", "two"}) {
				t.Errorf("Pending = %q, want both notes still", got)
			}
			if got := len(f.entries(t, it.Thread)); got != entries {
				t.Errorf("the event wrote %d entries, want none", got-entries)
			}
		})
	}
}

func TestDelivery_MarksThePlannersNotesOnceNoneOfItsFindingsWaits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := []struct {
		name string
		// id and role are the session that ends once the planner holds no
		// finding as waiting, and session the one the notes reached.
		id, role, session string
	}{
		{"at the next completed planner session", "s-3", session.RolePlanner, "s-3"},
		{"at a reviewer's session after it", "s-4", session.RoleReviewer, "s-2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, item.StatePlanning)
			f.add(t, it.Number, "four")
			f.add(t, it.Number, "five")
			f.planner.setPending(1)
			entries := len(f.entries(t, it.Thread))

			f.svc.HandleEvent(ctx, ended(t, "s-2", it.Number, session.RolePlanner, session.Completed))

			if got := f.pending(t, it.Number); !slices.Equal(got, []string{"four", "five"}) || len(f.entries(t, it.Thread)) != entries {
				t.Fatalf("while the planner holds a finding Pending = %q and the thread grew, want both notes pending and no entry", got)
			}

			f.planner.setPending(0)
			f.svc.HandleEvent(ctx, ended(t, tt.id, it.Number, tt.role, session.Completed))

			if got := f.pending(t, it.Number); len(got) != 0 {
				t.Errorf("Pending = %q, want no note", got)
			}
			if got, want := f.lastEntry(t, it.Thread), "note_delivered note 1, 2 given to session "+tt.session; got != want {
				t.Errorf("the thread's last entry is %q, want %q", got, want)
			}
		})
	}
	t.Run("at an update of the item", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		it := f.in(t, item.StatePlanning)
		f.add(t, it.Number, "four")
		f.planner.setPending(1)
		f.svc.HandleEvent(ctx, ended(t, "s-2", it.Number, session.RolePlanner, session.Completed))
		f.planner.setPending(0)

		f.svc.HandleEvent(ctx, updated(t, it))

		if got, want := f.lastEntry(t, it.Thread), "note_delivered note 1 given to session s-2"; got != want {
			t.Errorf("the thread's last entry is %q, want %q", got, want)
		}
	})
}

func TestHandOver_ReworksTheNotesNoSessionWillCarry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := []struct {
		name string
		// pending is what PendingFindings answers once the note is handed
		// to the planner, and walk the moves that take the item to ready.
		pending int
		walk    []string
		want    []rework
	}{
		{name: "a planner's note no revision was given, at ready", pending: 1, walk: []string{item.StateReady},
			want: []rework{{1, []impl.Finding{{ID: "note-1", Source: "person", Text: "Keep the old log line"}}}}},
		{name: "a planner's note no revision was given, after the approval", pending: 1,
			walk: []string{item.StateAwaitingApproval, item.StateReady},
			want: []rework{{1, []impl.Finding{{ID: "note-1", Source: "person", Text: "Keep the old log line"}}}}},
		{name: "a planner's note a revision was given", walk: []string{item.StateReady}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, item.StatePlanning)
			f.add(t, it.Number, "Keep the old log line")
			f.planner.setPending(tt.pending)

			for _, to := range tt.walk {
				if it, _ = f.items.Transition(ctx, it.Number, to, ""); it.State != to {
					t.Fatalf("Transition(%s) left the item %s", to, it.State)
				}
			}
			f.svc.HandleEvent(ctx, updated(t, it))

			if got := f.implementer.calls(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("the implementer was given %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHandOver_TriesAgainAtTheNextUpdateOfTheItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	it := f.spec(t)
	f.planner.refuse = fmt.Errorf("item %d is a spec in new: %w", it.Number, plan.ErrNotPlanning)
	f.add(t, it.Number, "Keep the old log line")
	f.implementer.setRefuse(errors.New("database is locked"))
	if _, err := f.items.Transition(ctx, it.Number, item.StateReady, ""); err != nil {
		t.Fatalf("Transition(ready): %v", err)
	}
	f.implementer.setRefuse(nil)
	it, err := f.items.Transition(ctx, it.Number, item.StateImplementing, "")
	if err != nil {
		t.Fatalf("Transition(implementing): %v", err)
	}

	f.svc.HandleEvent(ctx, updated(t, it))
	f.svc.HandleEvent(ctx, updated(t, it))

	note1 := []impl.Finding{{ID: "note-1", Source: "person", Text: "Keep the old log line"}}
	if got, want := f.implementer.calls(), []rework{{it.Number, note1}, {it.Number, note1}}; !reflect.DeepEqual(got, want) {
		t.Errorf("the implementer was given %v, want the note at the failed hook and once more at the update", got)
	}
}

func TestRecover_HandsTheNotesADaemonLeftForNobody(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	it := f.spec(t)
	other := f.in(t, item.StateImplementing)
	f.planner.refuse = fmt.Errorf("item %d is a spec in new: %w", it.Number, plan.ErrNotPlanning)
	f.add(t, it.Number, "Keep the old log line")
	f.add(t, other.Number, "handed already")
	f.implementer.setRefuse(errors.New("database is locked"))
	if _, err := f.items.Transition(ctx, it.Number, item.StateReady, ""); err != nil {
		t.Fatalf("Transition(ready): %v", err)
	}
	f.implementer.setRefuse(nil)
	before := len(f.implementer.calls())
	f.open(t)

	if err := f.svc.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if err := f.svc.Recover(ctx); err != nil {
		t.Fatalf("Recover called again: %v", err)
	}

	want := []rework{{it.Number, []impl.Finding{{ID: "note-1", Source: "person", Text: "Keep the old log line"}}}}
	if got := f.implementer.calls()[before:]; !reflect.DeepEqual(got, want) {
		t.Errorf("at the start the implementer was given %v, want %v once", got, want)
	}
}

func TestAdd_WithdrawsALandingTheItemReachedWhileTheNoteWasHanded(t *testing.T) {
	t.Parallel()
	const text = "Keep the old log line"
	ctx := context.Background()
	tests := []struct {
		name string
		// to is the state the item reaches meanwhile, and answer what the
		// implementer answers then; withdraw is what Withdraw answers.
		to       string
		answer   error
		withdraw error
		// want is the error of Add, nil for the note, and calls the calls
		// after the first.
		want  error
		calls []string
	}{
		{name: "the item is landing", to: item.StateLanding, answer: impl.ErrLanding, calls: []string{
			`Withdraw(1, "note from the owner") with 1 stored`, `Rework(1, [note-1 person "Keep the old log line"]) with 1 stored`}},
		{name: "the item is landing and lands", to: item.StateLanding, answer: impl.ErrLanding, withdraw: land.ErrLanded,
			want: note.ErrLanded, calls: []string{`Withdraw(1, "note from the owner") with 1 stored`}},
		{name: "the item landed", to: item.StateVerifying, answer: impl.ErrState, want: note.ErrLanded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, item.StateReviewing)
			f.lander.refuse = tt.withdraw
			f.implementer.setLands(func(n int64) error {
				f.implementer.setLands(nil)
				for _, to := range walks[tt.to][len(walks[item.StateReviewing]):] {
					if _, err := f.items.Transition(ctx, n, to, ""); err != nil {
						t.Errorf("Transition(%s): %v", to, err)
					}
				}
				return fmt.Errorf("item %d: %w", n, tt.answer)
			})

			nt, err := f.svc.Add(ctx, it.Number, text)

			if !errors.Is(err, tt.want) || tt.want == nil && nt.ID != 1 {
				t.Fatalf("Add = %+v, %v; want note 1 or an error that is %v", nt, err, tt.want)
			}
			want := append([]string{`ReworkUnlessLanding(1, [note-1 person "Keep the old log line"]) with 1 stored`}, tt.calls...)
			if got := f.trace.calls(); !reflect.DeepEqual(got, want) {
				t.Errorf("the calls were\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if got := len(f.notes(t, it.Number)); (got == 1) != (tt.want == nil) {
				t.Errorf("the item has %d notes, want the note only when it was taken", got)
			}
		})
	}
}

func TestAdd_ClosesTheDecisionsItLeftOpenAtTheNextUpdateOrStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tests := []struct {
		name string
		// state is the item's state, kinds the kinds of the decisions
		// open before the note, which it closes, and kept one of a kind it
		// leaves open.
		state string
		kinds []string
		kept  string
		// restart is whether the close is tried again at a start rather
		// than at the item's next update.
		restart bool
	}{
		{name: "a withdrawn landing at the next update", state: item.StateLanding, kinds: []string{"approval", "test"}},
		{name: "a withdrawn landing at the start", state: item.StateLanding, kinds: []string{"approval", "test"}, restart: true},
		{name: "a plan sent back at the next update", state: item.StateAwaitingApproval, kinds: []string{"plan"}, kept: "test"},
		{name: "a plan sent back at the start", state: item.StateAwaitingApproval, kinds: []string{"plan"}, kept: "test",
			restart: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, tt.state)
			var closed []inbox.Decision
			for _, kind := range tt.kinds {
				closed = append(closed, f.openKind(t, it.Thread, kind))
			}
			open := []inbox.Decision{}
			if tt.kept != "" {
				open = append(open, f.openKind(t, it.Thread, tt.kept))
			}
			// Every close fails once, as on an error of the store.
			if _, err := f.store.DB().Exec(`CREATE TRIGGER failing_close BEFORE UPDATE OF state ON decisions
				WHEN NEW.state = 'closed' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`); err != nil {
				t.Fatal(err)
			}
			f.add(t, it.Number, "Keep the old log line")
			if _, err := f.store.DB().Exec(`DROP TRIGGER failing_close`); err != nil {
				t.Fatal(err)
			}
			// A decision opened after the note asks about what the note
			// led to.
			open = append(open, f.openKind(t, it.Thread, tt.kinds[0]))

			if tt.restart {
				f.open(t)
				if err := f.svc.Recover(ctx); err != nil {
					t.Fatalf("Recover: %v", err)
				}
			} else {
				f.svc.HandleEvent(ctx, updated(t, it))
			}

			for _, d := range closed {
				if got, err := f.inbox.Decision(ctx, d.ID); err != nil || got.State != inbox.StateClosed ||
					got.ClosedReason != "superseded by a note" {
					t.Errorf("the %s decision %d is %s closed as %q (%v), want it closed as superseded by a note",
						d.Kind, d.ID, got.State, got.ClosedReason, err)
				}
			}
			for _, d := range open {
				if got, err := f.inbox.Decision(ctx, d.ID); err != nil || got.State != inbox.StateOpen {
					t.Errorf("the %s decision %d is %s (%v), want it still open", d.Kind, d.ID, got.State, err)
				}
			}
		})
	}
}
