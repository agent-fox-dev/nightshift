package note_test

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/note"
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
