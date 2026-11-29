package plan_test

import (
	"context"
	"errors"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

func TestStepNew_StartsPlanningReadiesAPackageOrLeavesTheItem(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// make creates the item in new.
		make func(t *testing.T, f *fixture) item.Item
		// wantState is the item's state after the step, and wantEntry the
		// state entry the move wrote, empty for an item left as it is.
		wantState, wantEntry string
	}{
		{
			name:      "an imported package is ready",
			make:      func(t *testing.T, f *fixture) item.Item { return f.spec(t) },
			wantState: item.StateReady, wantEntry: "new -> ready: imported package",
		},
		{
			name:      "a change request from a text is planned",
			make:      func(t *testing.T, f *fixture) item.Item { return f.text(t, "demo", item.KindChangeRequest) },
			wantState: item.StatePlanning, wantEntry: "new -> planning: planning started",
		},
		{
			name:      "a defect from an issue is planned",
			make:      func(t *testing.T, f *fixture) item.Item { return f.issue(t) },
			wantState: item.StatePlanning, wantEntry: "new -> planning: planning started",
		},
		{
			name:      "a defect made from another item waits",
			make:      func(t *testing.T, f *fixture) item.Item { return f.linked(t, item.KindDefect) },
			wantState: item.StateNew,
		},
		{
			name:      "a change request made from another item waits",
			make:      func(t *testing.T, f *fixture) item.Item { return f.linked(t, item.KindChangeRequest) },
			wantState: item.StateNew,
		},
		{
			name: "a defect made from another item is planned once its plan was asked for",
			make: func(t *testing.T, f *fixture) item.Item {
				it := f.linked(t, item.KindDefect)
				if _, err := f.svc.Request(context.Background(), it.Number, false); err != nil {
					t.Fatalf("Request(%d): %v", it.Number, err)
				}
				return it
			},
			wantState: item.StatePlanning, wantEntry: "new -> planning: planning started",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			it := tt.make(t, f)
			before := len(f.hub.Requests())

			err := f.svc.StepNew(ctx, f.get(t, it.Number))

			if err != nil {
				t.Fatalf("StepNew = %v, want nil", err)
			}
			if got := f.get(t, it.Number).State; got != tt.wantState {
				t.Errorf("the item is %s after the step, want %s", got, tt.wantState)
			}
			kind, text := f.lastEntry(t, it.Number)
			if tt.wantEntry != "" && (kind != "state" || text != tt.wantEntry) {
				t.Errorf("the thread's last entry is %s %q, want state %q", kind, text, tt.wantEntry)
			}
			if tt.wantEntry == "" && kind == "state" {
				t.Errorf("the thread got the state entry %q, want none for an item left in new", text)
			}
			if asked := f.sessions.asked(); len(asked) != 0 {
				t.Errorf("the step asked for %d sessions, want none", len(asked))
			}
			if sent := f.hub.Requests()[before:]; len(sent) != 0 {
				t.Errorf("the step sent the hub %+v, want no request", sent)
			}
			if _, err := f.changes.Get(ctx, it.Number); !errors.Is(err, change.ErrNotFound) {
				t.Errorf("the item's fork: %v, want none", err)
			}
			if p := f.stored(t, it.Number); p.Number != "" {
				t.Errorf("the item holds the package number %q, want none", p.Number)
			}
		})
	}
}
