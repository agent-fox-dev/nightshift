package impl_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// actions records, in order, what a step did: the sessions it asked for,
// and its calls of the evaluation, the gate and the check reports, each of
// which is replaced by a stand-in that does what the real one leaves in
// the store: the evaluation notes the version as evaluated, the gate
// stores that it passed, and the report is taken by the hub.
type actions struct {
	mu   sync.Mutex
	done []string
}

// note records the action what.
func (a *actions) note(what string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.done = append(a.done, what)
}

// all is the actions recorded.
func (a *actions) all() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string{}, a.done...)
}

// recorded replaces what the service of f does to a version by stand-ins
// that record it.
func (f *fixture) recorded(t *testing.T) *actions {
	t.Helper()
	a := &actions{}
	f.sessions.mu.Lock()
	f.sessions.seen = func(req sched.Request) {
		mode := "another"
		for _, m := range []string{"--no-merge", "--rework"} {
			if strings.Contains(req.Prompt, m) {
				mode = m
			}
		}
		a.note("session " + mode)
	}
	f.sessions.mu.Unlock()
	impl.SetEvaluation(f.svc, func(ctx context.Context, n int64, ch hub.Change) error {
		a.note(fmt.Sprintf("evaluation of version %d", ch.Version))
		return impl.MarkEvaluated(ctx, f.svc, n, ch)
	})
	impl.SetGate(f.svc, func(ctx context.Context, n int64, ch hub.Change) error {
		a.note(fmt.Sprintf("gate on version %d", ch.Version))
		return impl.StoreGate(ctx, f.svc, n, ch, true)
	})
	impl.SetReport(f.svc, func(ctx context.Context, n int64) error {
		a.note("report")
		return impl.SettleReports(ctx, f.svc, n)
	})
	return a
}

// current is the hub's change of rec as the client reads it.
func (f *fixture) current(t *testing.T, rec change.Record) hub.Change {
	t.Helper()
	ch, err := f.client.Change(context.Background(), rec.Workspace, rec.Change)
	if err != nil {
		t.Fatalf("reading the change %d of %s: %v", rec.Change, rec.Workspace, err)
	}
	return ch
}

func TestStep_DoesWhatAnImplementingItemNeedsNext(t *testing.T) {
	t.Parallel()
	finding := impl.Finding{Source: "gate", Text: "tests fail"}
	// gated stores the gate's verdict on the current version of the item's
	// change, which was evaluated.
	gated := func(t *testing.T, f *fixture, it item.Item, passed bool) hub.Change {
		t.Helper()
		ctx := context.Background()
		rec, err := f.changes.Get(ctx, it.Number)
		if err != nil {
			t.Fatal(err)
		}
		ch := f.current(t, rec)
		if err := impl.MarkEvaluated(ctx, f.svc, it.Number, ch); err != nil {
			t.Fatal(err)
		}
		if err := impl.StoreGate(ctx, f.svc, it.Number, ch, passed); err != nil {
			t.Fatal(err)
		}
		return ch
	}
	cases := []struct {
		name string
		// arrange makes the item and what the hub and the store hold of it.
		arrange func(t *testing.T, f *fixture) item.Item
		// want is what the step does, in order, and state the state the
		// item is in after it; a session the step asks for is interrupted.
		want  []string
		state string
	}{
		{name: "no change", arrange: func(t *testing.T, f *fixture) item.Item {
			return f.move(t, f.imported(t).Number, item.StateImplementing)
		}, want: []string{"session --no-merge"}, state: item.StateImplementing},
		{name: "a task to do at the change's head", arrange: func(t *testing.T, f *fixture) item.Item {
			it, _ := f.working(t, false)
			return it
		}, want: []string{"session --no-merge"}, state: item.StateImplementing},
		{name: "every task done and a finding waiting", arrange: func(t *testing.T, f *fixture) item.Item {
			it, _ := f.working(t, true)
			f.rework(t, it.Number, finding)
			return it
		}, want: []string{"session --rework"}, state: item.StateImplementing},
		{name: "a task to do and a finding waiting", arrange: func(t *testing.T, f *fixture) item.Item {
			it, _ := f.working(t, false)
			f.rework(t, it.Number, finding)
			return it
		}, want: []string{"session --no-merge"}, state: item.StateImplementing},
		{name: "a version that is not evaluated", arrange: func(t *testing.T, f *fixture) item.Item {
			it, _ := f.working(t, true)
			return it
		}, want: []string{"evaluation of version 2", "gate on version 2"}, state: item.StateReviewing},
		{name: "an evaluated version without a gate verdict", arrange: func(t *testing.T, f *fixture) item.Item {
			it, rec := f.working(t, true)
			if err := impl.MarkEvaluated(context.Background(), f.svc, it.Number, f.current(t, rec)); err != nil {
				t.Fatal(err)
			}
			return it
		}, want: []string{"gate on version 2"}, state: item.StateReviewing},
		{name: "a version a person pushed after the gate passed", arrange: func(t *testing.T, f *fixture) item.Item {
			it, rec := f.working(t, true)
			gated(t, f, it, true)
			f.push(t, rec, "good day")
			return it
		}, want: []string{"evaluation of version 3", "gate on version 3"}, state: item.StateReviewing},
		{name: "a failed gate whose report the hub has not taken, and a finding waiting",
			arrange: func(t *testing.T, f *fixture) item.Item {
				it, _ := f.working(t, true)
				ch := gated(t, f, it, false)
				if err := impl.AddReport(context.Background(), f.svc, it.Number, ch, "nightshift-gate", "failed"); err != nil {
					t.Fatal(err)
				}
				f.rework(t, it.Number, finding)
				return it
			}, want: []string{"report", "session --rework"}, state: item.StateImplementing},
		{name: "a failed gate and nothing waiting", arrange: func(t *testing.T, f *fixture) item.Item {
			it, _ := f.working(t, true)
			gated(t, f, it, false)
			return it
		}, state: item.StateImplementing},
		{name: "a gate that passed on the current version", arrange: func(t *testing.T, f *fixture) item.Item {
			it, _ := f.working(t, true)
			gated(t, f, it, true)
			return it
		}, state: item.StateReviewing},
		{name: "an open decision of the item", arrange: func(t *testing.T, f *fixture) item.Item {
			it, _ := f.working(t, true)
			f.rework(t, it.Number, finding)
			if err := f.inbox.RegisterKind(inbox.Kind{Name: "test", Options: []inbox.Option{{Key: "yes", Does: "goes on"}}}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.inbox.Open(context.Background(), inbox.OpenRequest{Kind: "test", Thread: it.Thread,
				Question: "Go on?", Recommended: "yes", Blocks: "the item"}); err != nil {
				t.Fatal(err)
			}
			return it
		}, state: item.StateImplementing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := tc.arrange(t, f)
			did := f.recorded(t)

			f.step(t, it.Number)

			if got := did.all(); !slices.Equal(got, tc.want) {
				t.Errorf("the step did %q, want %q", got, tc.want)
			}
			if state := f.get(t, it.Number).State; state != tc.state {
				t.Errorf("the item is %s after the step, want %s", state, tc.state)
			}

			// A service started again decides from the hub and the store
			// alone: for an item the step left implementing, the same.
			if tc.state != item.StateImplementing || slices.Contains(tc.want, "report") {
				return
			}
			f.restart(t)
			again := f.recorded(t)
			f.step(t, it.Number)
			if got := again.all(); !slices.Equal(got, tc.want) {
				t.Errorf("the step after a restart did %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStep_AsksForSessionsWithTheClassSetForTheItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	repair, _ := f.working(t, true)
	if err := f.svc.SetClass(ctx, repair.Number, sched.ClassRepair); err != nil {
		t.Fatalf("SetClass: %v", err)
	}
	f.rework(t, repair.Number, impl.Finding{Source: "health", Text: "the health command fails"})
	plain, _ := f.working(t, true)
	f.rework(t, plain.Number, impl.Finding{Source: "gate", Text: "tests fail"})
	first, _ := f.working(t, false)
	if err := f.svc.SetClass(ctx, first.Number, sched.ClassRepair); err != nil {
		t.Fatalf("SetClass: %v", err)
	}

	f.step(t, repair.Number)
	f.step(t, plain.Number)
	f.step(t, first.Number)
	f.restart(t)
	f.step(t, repair.Number)

	type asked struct {
		item  int64
		class sched.Class
	}
	var got []asked
	for _, req := range f.sessions.asked() {
		got = append(got, asked{req.Item, req.Class})
	}
	want := []asked{{repair.Number, sched.ClassRepair}, {plain.Number, sched.ClassItem}, {first.Number, sched.ClassRepair},
		{repair.Number, sched.ClassRepair}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the sessions were asked for with the classes %+v, want %+v", got, want)
	}
	if class, err := f.svc.Class(ctx, repair.Number); err != nil || class != sched.ClassRepair {
		t.Errorf("Class = %v, %v after a restart, want the repair class", class, err)
	}
}

func TestStep_LinksTheOpenItemsOfASessionAcceptedBeforeTheDaemonStopped(t *testing.T) {
	t.Parallel()
	const result = `{"outcome": "complete", "replies": [{"id": "f1", "action": "fixed", "text": "done"}],
		"open_items": [{"title": "Follow-up", "missing": "a test"}]}`
	cases := []struct {
		name string
		// arrange gives the item whose next step asks for a session, and
		// the files that session pushes.
		arrange func(t *testing.T, f *fixture) (item.Item, map[string]string)
	}{
		{name: "the first session of an item that is still ready", arrange: func(t *testing.T, f *fixture) (item.Item, map[string]string) {
			it := f.planned(t)
			f.drafted(t, it.Number, greeting.files(t))
			return it, implemented(t, greeting.finished())
		}},
		{name: "the first session of an implementing item", arrange: func(t *testing.T, f *fixture) (item.Item, map[string]string) {
			it, _ := f.working(t, false)
			return it, implemented(t, greeting.finished())
		}},
		{name: "a rework", arrange: func(t *testing.T, f *fixture) (item.Item, map[string]string) {
			it, _ := f.working(t, true)
			f.rework(t, it.Number, impl.Finding{Source: "review", Text: "no test"})
			files := implemented(t, greeting.finished())
			files["greet_test.go"] = "package greet\n"
			return it, files
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, files := tc.arrange(t, f)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			// The daemon stops once the session was accepted, before the
			// step that asked for it goes on.
			f.sessions.then(func(req sched.Request) (session.RunResult, error) {
				res, err := f.pushing(t, files, result)(req)
				if err != nil {
					return res, err
				}
				if err := req.Accept(ctx, res); err != nil {
					t.Errorf("the accept function answered %v, want the session accepted", err)
				}
				stop()
				return session.RunResult{}, ctx.Err()
			})
			step := f.sessions.step(it.State)
			if err := step(ctx, it); !errors.Is(err, context.Canceled) {
				t.Fatalf("the step that was stopped returned %v, want %v", err, context.Canceled)
			}
			if kids := f.children(t, it.Number); len(kids) != 0 {
				t.Fatalf("the stopped step made %d linked items, want none before the restart", len(kids))
			}

			f.restart(t)
			// A step repeated makes each item once.
			for range 2 {
				f.step(t, it.Number)
			}

			kids := f.children(t, it.Number)
			if len(kids) != 1 || kids[0].Title != "Follow-up" || kids[0].Kind != item.KindDefect {
				t.Errorf("the linked items after the restart are %+v, want one defect titled Follow-up", kids)
			}
			if asked := f.sessions.asked(); len(asked) != 1 {
				t.Errorf("%d sessions were asked for, want the accepted one alone", len(asked))
			}
			if state := f.get(t, it.Number).State; state != item.StateImplementing {
				t.Errorf("the item is %s after the restart, want it implementing", state)
			}
		})
	}
}

func TestStep_IsNotHeldUpByAResultWhoseOpenItemsCannotBeRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	it, _ := f.working(t, false)
	f.sessions.then(f.pushing(t, implemented(t, greeting.finished()), `{"outcome": "complete", "open_items": "none"}`))

	if err := f.svc.Step(ctx, it); err == nil || !strings.Contains(err.Error(), "reading the open items") {
		t.Fatalf("the step of the accepted session returned %v, want the error of its open items", err)
	}
	f.restart(t)
	f.step(t, it.Number)

	if kids := f.children(t, it.Number); len(kids) != 0 {
		t.Errorf("the result made %d linked items, want none", len(kids))
	}
	if asked := f.sessions.asked(); len(asked) != 1 {
		t.Errorf("%d sessions were asked for, want the accepted one alone", len(asked))
	}
}
