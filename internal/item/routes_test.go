package item_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// body is the JSON of v.
func body(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestCreateItem_StoresTheItemWithItsThreadAndEvent(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 200)
	for _, r := range []struct {
		name         string
		req          map[string]any
		kind, title  string
		planApproval bool
	}{
		{"a text only", map[string]any{"text": "Add x"}, "change_request", "Add x", true},
		{"the kind defect", map[string]any{"text": "Fix y", "kind": "defect"}, "defect", "Fix y", true},
		{"no plan approval", map[string]any{"text": "Add z", "no_plan_approval": true}, "change_request", "Add z", false},
		{"a text of three lines", map[string]any{"text": "First line\r\nsecond\nthird"}, "change_request", "First line", true},
		{"a blank first line", map[string]any{"text": "\n  \nSecond line"}, "change_request", "Second line", true},
		{"a long first line", map[string]any{"text": long + "\nmore"}, "change_request", strings.Repeat("é", 80), true},
		{"the longest text", map[string]any{"text": strings.Repeat("a", item.MaxText)}, "change_request", strings.Repeat("a", 80), true},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			r.req["workspace"] = "demo"

			a := f.send(http.MethodPost, "/api/v1/items", body(r.req))

			if a.status != http.StatusCreated {
				t.Fatalf("POST /api/v1/items answered %d %s, want 201", a.status, a.raw)
			}
			got := decodeItem(t, []byte(a.raw))
			want := itemObject{Number: 1, Workspace: "demo", Kind: r.kind, Title: r.title, State: "new", StateSince: t0, CreatedAt: t0,
				PlanApproval: r.planApproval, Source: map[string]any{"type": "text", "text": r.req["text"]}, Children: []int64{},
				Thread: got.Thread, Markers: []string{}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("POST /api/v1/items answered\n%+v\nwant\n%+v", got, want)
			}
			th := f.do(http.MethodGet, got.Thread)
			entries, _ := th.body["entries"].([]any)
			if th.status != http.StatusOK || len(entries) != 1 || entries[0].(map[string]any)["kind"] != "created" ||
				entries[0].(map[string]any)["text"] != "item 1 created: "+r.title {
				t.Errorf("GET %s answered %d %s, want one entry created", got.Thread, th.status, th.raw)
			}
			ev := f.lastEvent(t)
			var data map[string]any
			json.Unmarshal(ev.Data, &data)
			if wantData := map[string]any{"item": 1.0, "workspace": "demo", "state": "new", "thread": got.Thread}; ev.Type != "item.created" || !reflect.DeepEqual(data, wantData) {
				t.Errorf("the last event is %s %s, want item.created %v", ev.Type, ev.Data, wantData)
			}
			f.mu.Lock()
			created := slices.Clone(f.created)
			f.mu.Unlock()
			if len(created) != 1 || created[0].Number != 1 || created[0].Title != r.title {
				t.Errorf("the creation hook saw %+v, want item 1", created)
			}
		})
	}

	t.Run("concurrent requests", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.create(t, "demo", "before")
		numbers := make([]int64, 20)
		var wg sync.WaitGroup
		for n := range numbers {
			ws := []string{"demo", "other"}[n%2]
			wg.Go(func() {
				a := f.send(http.MethodPost, "/api/v1/items", body(map[string]any{"workspace": ws, "text": "concurrent"}))
				if a.status != http.StatusCreated {
					t.Errorf("a concurrent POST answered %d %s", a.status, a.raw)
					return
				}
				numbers[n] = int64(a.body["number"].(float64))
			})
		}
		wg.Wait()
		slices.Sort(numbers)
		for n, got := range numbers {
			if got != int64(n+2) {
				t.Fatalf("20 concurrent creations got the numbers %v, want 2 to 21", numbers)
			}
		}
	})
}

func TestCreateItem_RefusesAndStoresNothing(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name      string
		body      string
		status    int
		errorType string
		member    string
	}{
		{"a body that is not JSON", "not json", 400, "invalid_request", "body"},
		{"no workspace", `{}`, 400, "invalid_request", "workspace"},
		{"an empty text", `{"workspace": "demo", "text": ""}`, 400, "invalid_request", "text"},
		{"no text", `{"workspace": "demo"}`, 400, "invalid_request", "text"},
		{"a text too long", body(map[string]any{"workspace": "demo", "text": strings.Repeat("a", item.MaxText+1)}), 400, "invalid_request", "text"},
		{"the kind spec", `{"workspace": "demo", "text": "t", "kind": "spec"}`, 400, "invalid_request", "kind"},
		{"an unknown kind", `{"workspace": "demo", "text": "t", "kind": "bogus"}`, 400, "invalid_request", "kind"},
		{"a workspace not registered", `{"workspace": "nope", "text": "t"}`, 404, "not_found", "nope"},
		{"the longest text of two-byte characters", body(map[string]any{"workspace": "demo", "text": strings.Repeat("é", item.MaxText)}), 201, "", ""},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.create(t, "demo", "before")
			items, threads, events := f.stored(t)

			a := f.send(http.MethodPost, "/api/v1/items", r.body)

			if a.status != r.status {
				t.Fatalf("POST /api/v1/items answered %d %s, want %d", a.status, a.raw, r.status)
			}
			next := int64(2)
			if r.status == http.StatusCreated {
				next = 3
			} else {
				if a.body["error_type"] != r.errorType || !strings.Contains(a.body["message"].(string), r.member) {
					t.Errorf("POST /api/v1/items answered %s, want %s naming %s", a.raw, r.errorType, r.member)
				}
				if i, th, ev := f.stored(t); i != items || th != threads || ev != events {
					t.Errorf("a refused creation left %d items, %d threads, seq %d; want %d, %d, %d", i, th, ev, items, threads, events)
				}
			}
			if it := f.create(t, "demo", "after"); it.Number != next {
				t.Errorf("the next item has the number %d, want %d", it.Number, next)
			}
		})
	}
}

func TestListItems_AnswersThemByNumber(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	one := f.create(t, "demo", "one")
	two := f.create(t, "demo", "two")
	three := f.create(t, "other", "three")
	f.walk(t, three.Number, "ready")
	four := f.create(t, "demo", "four")
	f.walk(t, four.Number, "done")
	five := f.create(t, "other", "five")
	f.walk(t, five.Number, "abandoned")
	answered := f.open(t, two.Thread, "Answered?")
	if _, err := f.inbox.Answer(ctx, answered.ID, inbox.Answer{Option: "yes"}); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(1)
	first := f.open(t, two.Thread, "First?")
	f.clock.Add(1)
	f.open(t, two.Thread, "Second?")
	f.items.RegisterMarker("paused", func(_ context.Context, it item.Item) bool { return it.Number == three.Number })
	f.items.RegisterMarker("never", func(context.Context, item.Item) bool { return false })

	for _, r := range []struct {
		query string
		want  []int64
	}{
		{"", []int64{1, 2, 3, 4, 5}},
		{"?workspace=demo", []int64{1, 2, 4}},
		{"?state=new", []int64{1, 2}},
		{"?workspace=demo&state=done", []int64{4}},
		{"?state=reviewing", []int64{}},
	} {
		t.Run(r.query, func(t *testing.T) {
			t.Parallel()
			a := f.do(http.MethodGet, "/api/v1/items"+r.query)
			if a.status != http.StatusOK {
				t.Fatalf("GET /api/v1/items%s answered %d %s", r.query, a.status, a.raw)
			}
			var list struct {
				Items []json.RawMessage `json:"items"`
			}
			if err := json.Unmarshal([]byte(a.raw), &list); err != nil || list.Items == nil {
				t.Fatalf("GET /api/v1/items%s answered %s, want a list of items", r.query, a.raw)
			}
			numbers := []int64{}
			for _, raw := range list.Items {
				obj := decodeItem(t, raw)
				numbers = append(numbers, obj.Number)
				if _, ok := obj.Source["text"]; ok || obj.Source["type"] != "text" {
					t.Errorf("item %d has the source %v in the list, want {type: text} alone", obj.Number, obj.Source)
				}
				switch obj.Number {
				case one.Number:
					if obj.WaitingOn != nil || len(obj.Markers) != 0 {
						t.Errorf("item 1 waits on %+v with the markers %v, want nothing", obj.WaitingOn, obj.Markers)
					}
				case two.Number:
					if obj.WaitingOn == nil || obj.WaitingOn.ID != first.ID || obj.WaitingOn.Question != "First?" || obj.WaitingOn.Kind != "test" {
						t.Errorf("item 2 waits on %+v, want decision %d, the oldest open one", obj.WaitingOn, first.ID)
					}
				case three.Number:
					if !slices.Equal(obj.Markers, []string{"paused"}) {
						t.Errorf("item 3 has the markers %v, want [paused]", obj.Markers)
					}
				}
			}
			if !slices.Equal(numbers, r.want) {
				t.Errorf("GET /api/v1/items%s answered the items %v, want %v", r.query, numbers, r.want)
			}
		})
	}
}

func TestGetItem_AnswersItWithItsWholeSource(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	text := f.create(t, "demo", "A text\nwith two lines")
	waiting := f.create(t, "demo", "waits")
	d := f.open(t, waiting.Thread, "Go on?")
	parent := f.create(t, "other", "parent")
	c1, err := f.items.CreateLinked(ctx, parent.Number, "defect", "child one")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := f.items.CreateLinked(ctx, parent.Number, "change_request", "child two")
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range []struct {
		name  string
		n     int64
		check func(t *testing.T, obj itemObject)
	}{
		{"a text item", text.Number, func(t *testing.T, obj itemObject) {
			if want := map[string]any{"type": "text", "text": "A text\nwith two lines"}; !reflect.DeepEqual(obj.Source, want) || obj.Parent != nil {
				t.Errorf("the item has the source %v and the parent %v, want %v and none", obj.Source, obj.Parent, want)
			}
		}},
		{"an item with an open decision", waiting.Number, func(t *testing.T, obj itemObject) {
			if w := obj.WaitingOn; w == nil || w.ID != d.ID || w.Kind != "test" || w.Question != "Go on?" {
				t.Errorf("the item waits on %+v, want decision %d", w, d.ID)
			}
		}},
		{"a parent", parent.Number, func(t *testing.T, obj itemObject) {
			if !slices.Equal(obj.Children, []int64{c1.Number, c2.Number}) {
				t.Errorf("the parent has the children %v, want [%d %d]", obj.Children, c1.Number, c2.Number)
			}
		}},
		{"a linked item", c2.Number, func(t *testing.T, obj itemObject) {
			want := map[string]any{"type": "item", "item": float64(parent.Number), "text": "child two"}
			if obj.Parent == nil || *obj.Parent != parent.Number || !reflect.DeepEqual(obj.Source, want) || obj.Workspace != "other" {
				t.Errorf("the linked item has the parent %v, the source %v in %s; want %d, %v in other", obj.Parent, obj.Source, obj.Workspace, parent.Number, want)
			}
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			a := f.do(http.MethodGet, itemPath(r.n))
			if a.status != http.StatusOK {
				t.Fatalf("GET %s answered %d %s", itemPath(r.n), a.status, a.raw)
			}
			r.check(t, decodeItem(t, []byte(a.raw)))
		})
	}
}

func TestItemRoutes_AnswerWhatAnItemsNextSessionWaitsFor(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	free := f.create(t, "demo", "free")
	held := f.create(t, "demo", "held")
	f.items.RegisterWaits(func(_ context.Context, it item.Item) string {
		if it.Number == held.Number {
			return "package 03 on main"
		}
		return ""
	})

	check := func(t *testing.T, obj itemObject) {
		t.Helper()
		switch {
		case obj.Number == held.Number && (obj.WaitsFor == nil || *obj.WaitsFor != "package 03 on main"):
			t.Errorf("the held item waits for %v, want package 03 on main", obj.WaitsFor)
		case obj.Number == free.Number && obj.WaitsFor != nil:
			t.Errorf("the free item waits for %q, want null", *obj.WaitsFor)
		}
	}
	for _, n := range []int64{free.Number, held.Number} {
		a := f.do(http.MethodGet, itemPath(n))
		if a.status != http.StatusOK {
			t.Fatalf("GET %s answered %d %s", itemPath(n), a.status, a.raw)
		}
		check(t, decodeItem(t, []byte(a.raw)))
	}
	a := f.do(http.MethodGet, "/api/v1/items")
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(a.raw), &list); err != nil || len(list.Items) != 2 {
		t.Fatalf("GET /api/v1/items answered %d %s, want the two items", a.status, a.raw)
	}
	for _, raw := range list.Items {
		check(t, decodeItem(t, raw))
	}
}

func TestItemRoutes_RefuseWhatTheyCannotServe(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.create(t, "demo", "one")
	for _, r := range []struct {
		method, path string
		status       int
		errorType    string
	}{
		{http.MethodGet, "/api/v1/items/999", 404, "not_found"},
		{http.MethodGet, "/api/v1/items/abc", 400, "invalid_request"},
		{http.MethodGet, "/api/v1/items/0", 400, "invalid_request"},
		{http.MethodGet, "/api/v1/items/-1", 400, "invalid_request"},
		{http.MethodGet, "/api/v1/items/+1", 400, "invalid_request"},
		{http.MethodPost, "/api/v1/items/999/abandon", 404, "not_found"},
		{http.MethodPost, "/api/v1/items/abc/abandon", 400, "invalid_request"},
		{http.MethodGet, "/api/v1/items?state=bogus", 400, "invalid_request"},
		{http.MethodGet, "/api/v1/items?workspace=nope", 404, "not_found"},
	} {
		t.Run(r.method+" "+r.path, func(t *testing.T) {
			t.Parallel()
			events := f.log.Newest()
			a := f.do(r.method, r.path)
			if a.status != r.status || a.body["error_type"] != r.errorType || len(a.body) != 2 {
				t.Errorf("%s %s answered %d %s, want %d with the error_type %s and a message", r.method, r.path, a.status, a.raw, r.status, r.errorType)
			}
			if got := f.log.Newest(); got != events {
				t.Errorf("a refused request moved the log to seq %d, want %d", got, events)
			}
		})
	}
}

func TestAbandonItem_AnswersTheAbandonedItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it := f.in(t, "reviewing")
	f.open(t, it.Thread, "Go on?")

	a := f.send(http.MethodPost, itemPath(it.Number)+"/abandon", `{"reason": "not needed"}`)

	if a.status != http.StatusOK {
		t.Fatalf("POST %s/abandon answered %d %s", itemPath(it.Number), a.status, a.raw)
	}
	if obj := decodeItem(t, []byte(a.raw)); obj.State != "abandoned" || obj.WaitingOn != nil {
		t.Errorf("the abandon answered the state %s waiting on %+v, want abandoned waiting on nothing", obj.State, obj.WaitingOn)
	}
	if e := f.lastEntry(t, it.Thread); e.Text != "reviewing -> abandoned: not needed" {
		t.Errorf("the thread ends with %q, want the move to abandoned with its reason", e.Text)
	}
	if again := f.do(http.MethodPost, itemPath(f.create(t, "demo", "no body").Number)+"/abandon"); again.status != http.StatusOK {
		t.Errorf("an abandon without a body answered %d %s, want 200", again.status, again.raw)
	}
}

func TestAbandonItem_RefusesAnItemThatCannotBeAbandoned(t *testing.T) {
	t.Parallel()
	for _, r := range []struct{ state, message string }{
		{"verifying", "item 1 is verifying and cannot be abandoned"},
		{"publishing", "item 1 is publishing and cannot be abandoned"},
		{"done", "item 1 is done and cannot be abandoned"},
		{"abandoned", "item 1 is already abandoned"},
	} {
		t.Run(r.state, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, r.state)
			d := f.open(t, it.Thread, "Still open?")
			called := false
			f.items.OnAbandon("sessions", func(context.Context, item.Item) error { called = true; return nil })
			entries, events := len(f.entries(t, it.Thread)), f.log.Newest()

			a := f.do(http.MethodPost, itemPath(it.Number)+"/abandon")

			if a.status != http.StatusConflict || a.body["error_type"] != "conflict" || a.body["message"] != r.message {
				t.Errorf("the abandon answered %d %s, want 409 conflict %q", a.status, a.raw, r.message)
			}
			if called {
				t.Error("a refused abandon called its hook")
			}
			if got := len(f.entries(t, it.Thread)); got != entries || f.log.Newest() != events {
				t.Errorf("a refused abandon left %d entries and seq %d, want %d and %d", got, f.log.Newest(), entries, events)
			}
			if got, err := f.inbox.Decision(context.Background(), d.ID); err != nil || got.State != inbox.StateOpen || f.get(t, it.Number).State != r.state {
				t.Errorf("after a refused abandon the decision is %s (%v) and the item %s, want open and %s", got.State, err, f.get(t, it.Number).State, r.state)
			}
			_, err := f.items.Abandon(context.Background(), it.Number, "")
			if !errors.Is(err, item.ErrTransition) || err.Error() != r.message {
				t.Errorf("Abandon = %v, want ErrTransition %q", err, r.message)
			}
		})
	}
}
