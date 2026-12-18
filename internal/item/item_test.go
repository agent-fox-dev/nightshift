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
	"time"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/stats/statstest"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

// allowed is every move the states allow, by the state it starts from.
var allowed = map[string][]string{
	"new":               {"planning", "ready", "abandoned"},
	"planning":          {"awaiting_approval", "ready", "abandoned"},
	"awaiting_approval": {"planning", "ready", "abandoned"},
	"ready":             {"implementing", "abandoned"},
	"implementing":      {"reviewing", "abandoned"},
	"reviewing":         {"implementing", "landing", "abandoned"},
	"landing":           {"implementing", "verifying", "abandoned"},
	"verifying":         {"publishing", "awaiting_approval"},
	"publishing":        {"done"},
}

func TestTransition_MovesAlongEveryAllowedMove(t *testing.T) {
	t.Parallel()
	type row struct{ from, to, reason, text string }
	var rows []row
	for _, from := range states {
		for _, to := range allowed[from] {
			rows = append(rows, row{from, to, "because", from + " -> " + to + ": because"})
		}
	}
	if len(rows) != 22 {
		t.Fatalf("the table of allowed moves has %d rows, want 22", len(rows))
	}
	rows = append(rows, row{"new", "planning", "", "new -> planning"})
	for _, r := range rows {
		t.Run(r.from+"->"+r.to+"/"+r.reason, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, r.from)
			f.clock.Add(time.Minute)

			got, err := f.items.Transition(context.Background(), it.Number, r.to, r.reason)

			if err != nil {
				t.Fatalf("Transition(%s -> %s): %v", r.from, r.to, err)
			}
			if got.State != r.to || !got.StateSince.Equal(f.clock.Now()) {
				t.Errorf("Transition returned the state %s since %v, want %s since %v", got.State, got.StateSince, r.to, f.clock.Now())
			}
			if stored := f.get(t, it.Number); stored.State != r.to {
				t.Errorf("the item is stored in %s, want %s", stored.State, r.to)
			}
			if e := f.lastEntry(t, it.Thread); e.Kind != "state" || e.Text != r.text {
				t.Errorf("the thread's last entry is %s %q, want state %q", e.Kind, e.Text, r.text)
			}
			if unread, want := f.thread(t, it.Thread).Unread, r.to == "done" || r.to == "abandoned"; unread != want {
				t.Errorf("the thread is unread = %v, want %v", unread, want)
			}
			ev := f.lastEvent(t)
			var data map[string]any
			json.Unmarshal(ev.Data, &data)
			want := map[string]any{"item": float64(it.Number), "workspace": "demo", "state": r.to, "thread": "/api/v1/threads/" + itoa(it.Thread)}
			if ev.Type != "item.updated" || !reflect.DeepEqual(data, want) {
				t.Errorf("the last event is %s %s, want item.updated %v", ev.Type, ev.Data, want)
			}
			if c := f.lastChange(t); c.before.State != r.from || c.after.State != r.to || c.after.Number != it.Number {
				t.Errorf("the OnChange hook saw %s -> %s, want %s -> %s", c.before.State, c.after.State, r.from, r.to)
			}
		})
	}

	t.Run("a hook that fails", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.items.OnChange(func(context.Context, item.Item, item.Item) error { return errors.New("boom") })
		it := f.create(t, "demo", "a hook fails")

		got, err := f.items.Transition(context.Background(), it.Number, "ready", "")

		if err != nil || got.State != "ready" || f.get(t, it.Number).State != "ready" {
			t.Errorf("Transition with a failing hook = %s, %v; want ready and stored", got.State, err)
		}
		if logged := f.logged.String(); !strings.Contains(logged, "boom") {
			t.Errorf("the log is %q, want the hook's error", logged)
		}
	})
}

func TestTransition_RefusesAMoveTheStatesDoNotAllow(t *testing.T) {
	t.Parallel()
	type row struct {
		from, to string
		number   int64
		want     error
		text     string
	}
	var rows []row
	for _, from := range states {
		for _, to := range states {
			if !slices.Contains(allowed[from], to) {
				rows = append(rows, row{from: from, to: to, want: item.ErrTransition, text: "item 1: " + from + " -> " + to + " is not allowed"})
			}
		}
	}
	if len(rows) != 99 {
		t.Fatalf("the table of refused moves has %d rows, want 99", len(rows))
	}
	rows = append(rows,
		row{from: "new", to: "planning", number: 999, want: item.ErrNotFound},
		row{from: "new", to: "bogus", want: item.ErrTransition, text: "item 1: new -> bogus is not allowed"},
	)
	for _, r := range rows {
		t.Run(r.from+"->"+r.to+"/"+itoa(r.number), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, r.from)
			n := it.Number
			if r.number != 0 {
				n = r.number
			}
			entries, events := len(f.entries(t, it.Thread)), f.log.Newest()
			_, changes := f.hooks()

			_, err := f.items.Transition(context.Background(), n, r.to, "")

			if !errors.Is(err, r.want) {
				t.Fatalf("Transition(%d, %s) = %v, want %v", n, r.to, err, r.want)
			}
			if r.text != "" && err.Error() != r.text {
				t.Errorf("the error is %q, want %q", err, r.text)
			}
			if got := f.get(t, it.Number).State; got != r.from {
				t.Errorf("the item is %s after a refused move, want %s", got, r.from)
			}
			if got := len(f.entries(t, it.Thread)); got != entries {
				t.Errorf("the thread has %d entries after a refused move, want %d", got, entries)
			}
			if got := f.log.Newest(); got != events {
				t.Errorf("the log's newest seq is %d after a refused move, want %d", got, events)
			}
			if _, got := f.hooks(); got != changes {
				t.Errorf("the OnChange hook was called %d times after a refused move, want %d", got, changes)
			}
		})
	}
}

func TestTransitionFrom_MovesOnlyAnItemStillInTheStateGiven(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, from string
		want       error
		state      string
	}{
		{name: "the item is in the state", from: "reviewing", state: "implementing"},
		{name: "the item left the state", from: "implementing", want: item.ErrTransition, state: "reviewing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, "reviewing")
			entries := len(f.entries(t, it.Thread))

			_, err := f.items.TransitionFrom(context.Background(), it.Number, tc.from, "implementing", "")

			if !errors.Is(err, tc.want) {
				t.Fatalf("TransitionFrom(%s) = %v, want %v", tc.from, err, tc.want)
			}
			if got := f.get(t, it.Number).State; got != tc.state {
				t.Errorf("the item is %s, want %s", got, tc.state)
			}
			if got, moved := len(f.entries(t, it.Thread)), tc.want == nil; moved != (got == entries+1) || !moved && got != entries {
				t.Errorf("the thread has %d entries, want %d before and one more for a move", got, entries)
			}
		})
	}
}

func TestTransition_LetsOneOfConcurrentMovesThrough(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it := f.create(t, "demo", "moved twice")
	errs := make([]error, 8)
	var wg sync.WaitGroup
	for n := range errs {
		wg.Go(func() { _, errs[n] = f.items.Transition(context.Background(), it.Number, "planning", "") })
	}
	wg.Wait()

	ok, refused := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, item.ErrTransition):
			refused++
		default:
			t.Errorf("a concurrent Transition failed with %v", err)
		}
	}
	if ok != 1 || refused != 7 {
		t.Errorf("of 8 concurrent moves %d went through and %d were refused, want 1 and 7", ok, refused)
	}
	n := 0
	for _, e := range f.entries(t, it.Thread) {
		if e.Kind == "state" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the thread has %d state entries, want 1", n)
	}
}

func TestAbandon_CallsTheHooksClosesTheDecisionsAndAbandons(t *testing.T) {
	t.Parallel()
	type row struct {
		state    string
		failWith error
	}
	var rows []row
	for _, s := range []string{"new", "planning", "awaiting_approval", "ready", "implementing", "reviewing", "landing"} {
		rows = append(rows, row{state: s})
	}
	rows = append(rows, row{state: "implementing", failWith: errors.New("boom")})
	for _, r := range rows {
		t.Run(r.state+"/"+errText(r.failWith), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.in(t, r.state)
			d := f.open(t, it.Thread, "Go on?")
			var mu sync.Mutex
			var order, saw, reasons []string
			hook := func(name string, fail error) func(context.Context, item.Item) error {
				return func(ctx context.Context, got item.Item) error {
					now, err := f.items.Get(ctx, got.Number)
					if err != nil {
						t.Errorf("Get in the hook %s: %v", name, err)
					}
					mu.Lock()
					defer mu.Unlock()
					order, saw, reasons = append(order, name), append(saw, now.State), append(reasons, item.AbandonReason(ctx))
					return fail
				}
			}
			f.items.OnAbandon("sessions", hook("sessions", r.failWith))
			f.items.OnAbandon("change", hook("change", nil))

			got, err := f.items.Abandon(context.Background(), it.Number, "by the person")

			if err != nil {
				t.Fatalf("Abandon from %s: %v", r.state, err)
			}
			if got.State != "abandoned" || got.WaitingOn != nil {
				t.Errorf("Abandon returned the state %s waiting on %+v, want abandoned waiting on nothing", got.State, got.WaitingOn)
			}
			if !slices.Equal(order, []string{"sessions", "change"}) || !slices.Equal(saw, []string{r.state, r.state}) {
				t.Errorf("the hooks were called in the order %v and saw %v, want [sessions change] each seeing %s", order, saw, r.state)
			}
			if !slices.Equal(reasons, []string{"by the person", "by the person"}) || item.AbandonReason(context.Background()) != "" {
				t.Errorf("the hooks read the reasons %v and a context of no abandon %q, want the abandon's reason in each hook and none outside",
					reasons, item.AbandonReason(context.Background()))
			}
			closed, err := f.inbox.Decision(context.Background(), d.ID)
			if err != nil || closed.State != inbox.StateClosed || closed.ClosedReason != "item abandoned" {
				t.Errorf("the item's decision is %s (%q), %v; want closed with the reason item abandoned", closed.State, closed.ClosedReason, err)
			}
			if !f.thread(t, it.Thread).Unread {
				t.Error("the abandoned item's thread is read, want unread")
			}
			if e := f.lastEntry(t, it.Thread); e.Kind != "state" || e.Text != r.state+" -> abandoned: by the person" {
				t.Errorf("the thread's last entry is %s %q, want the move to abandoned", e.Kind, e.Text)
			}
			failed := slices.ContainsFunc(f.entries(t, it.Thread), func(e inbox.Entry) bool {
				return e.Kind == "abandon_hook_failed" && e.Text == "sessions: boom"
			})
			if failed != (r.failWith != nil) {
				t.Errorf("the thread holds the entry abandon_hook_failed \"sessions: boom\" = %v, want %v", failed, r.failWith != nil)
			}
		})
	}
}

func TestCreateLinked_CreatesAnItemUnderItsParent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	p, err := f.items.Create(ctx, item.NewItem{Workspace: "other", Text: "Parent", Kind: "defect"})
	if err != nil {
		t.Fatal(err)
	}
	f.walk(t, p.Number, "implementing")

	it, err := f.items.CreateLinked(ctx, p.Number, "defect", "Missing log line\nmore")

	if err != nil {
		t.Fatalf("CreateLinked: %v", err)
	}
	want := item.Source{Type: "item", Item: p.Number, Text: "Missing log line\nmore"}
	if it.State != "new" || it.Kind != "defect" || it.Parent != p.Number || it.Workspace != "other" || it.Title != "Missing log line" ||
		!it.PlanApproval || !reflect.DeepEqual(it.Source, want) {
		t.Errorf("CreateLinked returned %+v, want a new defect of other titled Missing log line under %d", it, p.Number)
	}
	if children := f.get(t, p.Number).Children; !slices.Equal(children, []int64{it.Number}) {
		t.Errorf("the parent's children are %v, want [%d]", children, it.Number)
	}
	if s, listed := f.listedSource(t, it.Number), map[string]any{"type": "item", "item": float64(p.Number)}; !reflect.DeepEqual(s, listed) {
		t.Errorf("GET /api/v1/items lists the source %v, want %v", s, listed)
	}
	if e := f.lastEntry(t, p.Thread); e.Kind != "linked_item" || e.Text != "item "+itoa(it.Number)+" created: Missing log line" {
		t.Errorf("the parent's thread ends with %s %q, want the linked item", e.Kind, e.Text)
	}
	if f.thread(t, p.Thread).Unread {
		t.Error("the parent's thread is unread, want read")
	}
	if ev := f.lastEvent(t); ev.Type != "item.created" {
		t.Errorf("the last event is %s, want item.created", ev.Type)
	}
	f.mu.Lock()
	last := f.created[len(f.created)-1]
	f.mu.Unlock()
	if last.Number != it.Number || last.Parent != p.Number {
		t.Errorf("the creation hook last saw item %d under %d, want %d under %d", last.Number, last.Parent, it.Number, p.Number)
	}

	for _, r := range []struct {
		name   string
		parent int64
		kind   string
		text   string
		want   error
	}{
		{"an unknown parent", 999, "defect", "t", item.ErrNotFound},
		{"the kind spec", p.Number, "spec", "t", item.ErrInvalid},
		{"an empty text", p.Number, "defect", "", item.ErrInvalid},
		{"a text too long", p.Number, "defect", strings.Repeat("x", item.MaxText+1), item.ErrInvalid},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			items, threads, events := f.stored(t)
			if _, err := f.items.CreateLinked(ctx, r.parent, r.kind, r.text); !errors.Is(err, r.want) {
				t.Errorf("CreateLinked = %v, want %v", err, r.want)
			}
			if i, th, ev := f.stored(t); i != items || th != threads || ev != events {
				t.Errorf("a refused CreateLinked left %d items, %d threads, seq %d; want %d, %d, %d", i, th, ev, items, threads, events)
			}
		})
	}
}

func TestRestart_KeepsItemsThreadsAndDecisions(t *testing.T) {
	t.Parallel()
	path := storetest.Path(t)
	c := statstest.NewClock(t0)
	f := openFixture(t, path, c)
	one := f.create(t, "demo", "first")
	two := f.create(t, "other", "second")
	f.walk(t, one.Number, "ready")
	d := f.open(t, two.Thread, "Go on?")
	if r := f.do(http.MethodPost, "/api/v1/threads/"+itoa(one.Thread)+"/read"); r.status != http.StatusOK {
		t.Fatalf("marking thread %d read answered %d %s", one.Thread, r.status, r.raw)
	}
	// A thread's GET marks it read, so its answer is compared at a second
	// restart with that of a second GET before it.
	threadGets := func(f *fixture) []string {
		var out []string
		for _, th := range []int64{one.Thread, two.Thread} {
			out = append(out, f.do(http.MethodGet, "/api/v1/threads/"+itoa(th)).raw)
		}
		return out
	}
	lists := []string{"/api/v1/items", "/api/v1/threads", "/api/v1/decisions?state=all", "/api/v1/threads?view=action"}
	answers := func(f *fixture) []string {
		var out []string
		for _, path := range lists {
			r := f.do(http.MethodGet, path)
			if r.status != http.StatusOK {
				t.Fatalf("GET %s answered %d %s", path, r.status, r.raw)
			}
			out = append(out, r.raw)
		}
		return out
	}
	before := answers(f)
	if !strings.Contains(before[1], `"unread":true`) || !strings.Contains(before[3], `"id":`+itoa(two.Thread)) {
		t.Fatalf("before the restart the threads were %s and view=action %s, want the open decision's thread unread and in action",
			before[1], before[3])
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}

	g := openFixture(t, path, c)

	for n, got := range answers(g) {
		if got != before[n] {
			t.Errorf("after a restart GET %s answered\n%s\nwant\n%s", lists[n], got, before[n])
		}
	}
	threadGets(g)
	read := threadGets(g)
	if err := g.store.Close(); err != nil {
		t.Fatal(err)
	}
	g = openFixture(t, path, c)
	if got := threadGets(g); !slices.Equal(got, read) {
		t.Errorf("after a restart the threads answered\n%v\nwant\n%v", got, read)
	}
	if three := g.create(t, "demo", "third"); three.Number != 3 {
		t.Errorf("after a restart a new item has the number %d, want 3", three.Number)
	}
	if next := g.open(t, one.Thread, "Again?"); next.ID != d.ID+1 {
		t.Errorf("after a restart a new decision has the id %d, want %d", next.ID, d.ID+1)
	}
	c.Add(25 * time.Hour)
	if err := g.inbox.Dispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := g.inbox.RemindDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range g.entries(t, two.Thread) {
		if e.Kind == "decision_reminder" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("after a restart and 25 hours the open decision's thread has %d reminders, want 1", n)
	}
}

func errText(err error) string {
	if err == nil {
		return "hooks succeed"
	}
	return "a hook fails"
}

// A caller that goes away, as a client interrupted while a hook runs,
// does not leave an abandon or a creation half done: what follows the
// hooks, and the hooks after the one it went away in, still run.
func TestHooks_RunToTheEndWhenTheCallerGoesAway(t *testing.T) {
	t.Parallel()
	t.Run("abandon", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		it := f.in(t, "implementing")
		d := f.open(t, it.Thread, "Go on?")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.items.OnAbandon("sessions", func(context.Context, item.Item) error {
			cancel()
			return nil
		})
		var later error
		f.items.OnAbandon("change", func(ctx context.Context, _ item.Item) error {
			later = ctx.Err()
			return nil
		})

		got, err := f.items.Abandon(ctx, it.Number, "")

		if err != nil || got.State != "abandoned" {
			t.Fatalf("Abandon after the caller went away = %v, %v; want the item abandoned", got.State, err)
		}
		if later != nil {
			t.Errorf("the hook after the caller went away saw %v, want a context that is not done", later)
		}
		if dec, err := f.inbox.Decision(context.Background(), d.ID); err != nil || dec.State != "closed" {
			t.Errorf("the item's decision = %v, %v; want it closed", dec.State, err)
		}
	})
	t.Run("creation", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.items.OnCreated(func(context.Context, item.Item) error {
			cancel()
			return nil
		})
		var later error
		f.items.OnCreated(func(ctx context.Context, _ item.Item) error {
			later = ctx.Err()
			return nil
		})

		if _, err := f.items.Create(ctx, item.NewItem{Workspace: "demo", Text: "Add x"}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if later != nil {
			t.Errorf("the creation hook after the caller went away saw %v, want a context that is not done", later)
		}
	})
}

func TestList_LeavesOutTheEndedItemsWhenAskedForTheOpenOnes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	open := f.in(t, "ready")
	f.in(t, "done")
	f.in(t, "abandoned")

	got, err := f.items.List(context.Background(), item.Filter{Open: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Number != open.Number {
		t.Errorf("List of the open items = %+v, want item %d alone", got, open.Number)
	}
}
