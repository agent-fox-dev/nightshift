package plan_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/item"
)

func TestPlanRoute_StoresThatThePlanWasAskedForAndItsOption(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// bodies are the bodies of the requests, sent in order.
		bodies []string
		// wantApproval is whether the plan needs an approval after them.
		wantApproval bool
	}{
		{"no body", []string{""}, true},
		{"an empty object", []string{`{}`}, true},
		{"the option given as false", []string{`{"no_plan_approval": false}`}, true},
		{"the option given", []string{`{"no_plan_approval": true}`}, false},
		{"the option given, then left out", []string{`{"no_plan_approval": true}`, ""}, false},
		{"the option given, then given as false", []string{`{"no_plan_approval": true}`, `{"no_plan_approval": false}`}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.linked(t, item.KindDefect)

			for _, body := range tt.bodies {
				a := f.post(t, planPath(it.Number), body)

				if a.status != http.StatusOK || a.body["number"] != float64(it.Number) || a.body["state"] != "new" ||
					a.body["kind"] != "defect" || a.body["thread"] == nil {
					t.Fatalf("POST %s %q answered %d %s, want 200 with the item in new", planPath(it.Number), body, a.status, a.raw)
				}
			}

			if got := f.needsApproval(t, it.Number); got != tt.wantApproval {
				t.Errorf("NeedsApproval = %v, want %v", got, tt.wantApproval)
			}
			if p := f.stored(t, it.Number); !p.Requested || p.NoPlanApproval == tt.wantApproval {
				t.Errorf("the stored plan is %+v, want it asked for with no_plan_approval %v", p, !tt.wantApproval)
			}
		})
	}

	t.Run("an item created without plan approval needs none", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)

		a := f.post(t, "/api/v1/items", `{"workspace": "demo", "text": "Sort the list", "no_plan_approval": true}`)

		if a.status != http.StatusCreated {
			t.Fatalf("POST /api/v1/items answered %d %s, want 201", a.status, a.raw)
		}
		if f.needsApproval(t, int64(a.body["number"].(float64))) {
			t.Error("NeedsApproval = true for an item created with no_plan_approval, want false")
		}
	})
}

func TestPlanRoute_RefusesARequestAndStoresNothing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// make creates the item the request names; nil names item 999.
		make func(t *testing.T, f *fixture) item.Item
		body string
		// wantStatus, wantType and wantMessage are the refusal; in the
		// message, %d stands for the item's number, and an empty one is
		// not compared.
		wantStatus            int
		wantType, wantMessage string
	}{
		{name: "no such item", wantStatus: http.StatusNotFound, wantType: "not_found", wantMessage: "item %d not found"},
		{
			name: "an item that is ready",
			make: func(t *testing.T, f *fixture) item.Item {
				it := f.text(t, "demo", item.KindDefect)
				f.walk(t, it.Number, item.StateReady)
				return it
			},
			wantStatus: http.StatusConflict, wantType: "conflict", wantMessage: "item %d is ready, not new",
		},
		{
			name: "an item that is planning",
			make: func(t *testing.T, f *fixture) item.Item {
				it := f.text(t, "demo", item.KindChangeRequest)
				f.walk(t, it.Number, item.StatePlanning)
				return it
			},
			wantStatus: http.StatusConflict, wantType: "conflict", wantMessage: "item %d is planning, not new",
		},
		{
			name:       "an imported package in new",
			make:       func(t *testing.T, f *fixture) item.Item { return f.spec(t) },
			wantStatus: http.StatusConflict, wantType: "conflict", wantMessage: "item %d is a spec package and needs no plan",
		},
		{
			name: "a body that is an array",
			make: func(t *testing.T, f *fixture) item.Item { return f.linked(t, item.KindDefect) },
			body: `[1]`, wantStatus: http.StatusBadRequest, wantType: "invalid_request",
		},
		{
			name: "a body that is not JSON",
			make: func(t *testing.T, f *fixture) item.Item { return f.linked(t, item.KindDefect) },
			body: `{"no_plan_approval": tr`, wantStatus: http.StatusBadRequest, wantType: "invalid_request",
		},
		{
			name: "an option that is not a boolean",
			make: func(t *testing.T, f *fixture) item.Item { return f.linked(t, item.KindDefect) },
			body: `{"no_plan_approval": "yes"}`, wantStatus: http.StatusBadRequest, wantType: "invalid_request",
		},
		{
			name: "an option that is null",
			make: func(t *testing.T, f *fixture) item.Item { return f.linked(t, item.KindDefect) },
			body: `{"no_plan_approval": null}`, wantStatus: http.StatusBadRequest, wantType: "invalid_request",
		},
		{
			name: "an unknown member beside the option",
			make: func(t *testing.T, f *fixture) item.Item { return f.linked(t, item.KindDefect) },
			body: `{"no_plan_approval": true, "x": 1}`, wantStatus: http.StatusBadRequest, wantType: "invalid_request",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			number := int64(999)
			var before item.Item
			if tt.make != nil {
				before = f.get(t, tt.make(t, f).Number)
				number = before.Number
			}

			a := f.post(t, planPath(number), tt.body)

			if a.status != tt.wantStatus || a.body["error_type"] != tt.wantType {
				t.Fatalf("POST %s %q answered %d %s, want %d %s", planPath(number), tt.body, a.status, a.raw, tt.wantStatus, tt.wantType)
			}
			if tt.wantMessage != "" {
				if want := fmt.Sprintf(tt.wantMessage, number); a.body["message"] != want {
					t.Errorf("the refusal's message is %q, want %q", a.body["message"], want)
				}
			}
			if p := f.stored(t, number); p.Requested || p.NoPlanApproval {
				t.Errorf("the stored plan is %+v after a refusal, want nothing stored", p)
			}
			if tt.make == nil {
				return
			}
			if after := f.get(t, number); after.State != before.State {
				t.Errorf("the item is %s after a refusal, want it left %s", after.State, before.State)
			}
			if !f.needsApproval(t, number) {
				t.Error("NeedsApproval = false after a refusal, want true as before")
			}
		})
	}
}
