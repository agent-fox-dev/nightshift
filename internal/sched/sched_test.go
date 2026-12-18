package sched_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/stats/statstest"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

func TestPass_CallsEachItemsStepInAGoroutineOfItsOwn(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 3)
	ctx := context.Background()
	var calls counter
	release := map[int64]chan struct{}{}
	for n := int64(1); n <= 6; n++ {
		release[n] = make(chan struct{}, 10)
	}
	f.sched.RegisterStep(item.StateImplementing, func(ctx context.Context, it item.Item) error {
		calls.add(it.Number)
		switch it.Number {
		case 5:
			panic("the step broke")
		case 6:
			return errors.New("the gate went wrong")
		}
		select {
		case <-release[it.Number]:
		case <-ctx.Done():
		}
		return nil
	})
	one, two := f.in(t, "implementing"), f.in(t, "implementing")
	landing := f.in(t, "landing")
	held := f.in(t, "implementing")
	if _, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: "test", Thread: held.Thread, Question: "go on?", Recommended: "yes"}); err != nil {
		t.Fatal(err)
	}

	f.sched.Pass(ctx)
	f.sched.Pass(ctx)
	waitFor(t, "the steps of items 1 and 2 are called", func() bool { return calls.get(one.Number) == 1 && calls.get(two.Number) == 1 })
	f.sched.Pass(ctx)
	if got := [4]int{calls.get(one.Number), calls.get(two.Number), calls.get(landing.Number), calls.get(held.Number)}; got != [4]int{1, 1, 0, 0} {
		t.Fatalf("calls of items 1 to 4 after three passes = %v, want [1 1 0 0]", got)
	}

	release[one.Number] <- struct{}{}
	waitFor(t, "the step of item 1 returns", func() bool { return !f.sched.Stepping(one.Number) })
	f.sched.Pass(ctx)
	waitFor(t, "the step of item 1 is called again", func() bool { return calls.get(one.Number) == 2 })
	if calls.get(two.Number) != 1 || !f.sched.Stepping(two.Number) {
		t.Errorf("item 2: %d calls, stepping %v; want its first call still running", calls.get(two.Number), f.sched.Stepping(two.Number))
	}

	for _, tc := range []struct {
		name string
		log  string
	}{
		{"a step that panics", "the step broke"},
		{"a step that returns an error", "the gate went wrong"},
	} {
		it := f.in(t, "implementing")
		f.sched.Pass(ctx)
		waitFor(t, tc.name+" returns", func() bool { return calls.get(it.Number) == 1 && !f.sched.Stepping(it.Number) })
		line := ""
		for l := range strings.Lines(f.logged.String()) {
			if strings.Contains(l, tc.log) {
				line = l
			}
		}
		if !strings.Contains(line, fmt.Sprintf("item %d", it.Number)) {
			t.Errorf("%s: the log %q has no line naming item %d with %q", tc.name, f.logged.String(), it.Number, tc.log)
		}
		f.sched.Pass(ctx)
		waitFor(t, tc.name+" is called again", func() bool { return calls.get(it.Number) == 2 })
	}

	release[one.Number] <- struct{}{}
	release[two.Number] <- struct{}{}
	f.passUntil(t, "items 1 and 2 are still served", func() bool { return calls.get(one.Number) == 3 && calls.get(two.Number) == 2 })
	if calls.get(landing.Number) != 0 || calls.get(held.Number) != 0 {
		t.Errorf("item 3 in landing was called %d times, item 4 with an open decision %d times; want neither", calls.get(landing.Number), calls.get(held.Number))
	}
}

func TestRunSession_RunsAtMostMaxParallelSessionsAtOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 2)
	ctx := context.Background()
	var asked counter
	f.sched.RegisterStep(item.StateImplementing, func(ctx context.Context, it item.Item) error {
		if asked.add(it.Number) > 1 {
			return nil
		}
		_, err := f.sched.RunSession(ctx, sched.Request{Spec: session.Spec{Item: it.Number, Role: session.RoleImplementer, Step: "implement"}})
		return err
	})
	var items []int64
	for range 5 {
		items = append(items, f.in(t, "implementing").Number)
	}
	sixth := f.in(t, "new")

	f.sched.Pass(ctx)
	// The pass that calls the steps may start the first requests already.
	waitFor(t, "five sessions are asked for", func() bool { return f.sched.Queued()+len(f.runner.started()) == 5 })
	f.sched.Pass(ctx)
	waitFor(t, "two sessions run", func() bool { return len(f.runner.started()) == 2 })
	f.sched.Pass(ctx)
	if got := len(f.runner.started()); got != 2 {
		t.Fatalf("%d sessions started with max_parallel 2, want 2", got)
	}

	waiting, cancel := context.WithCancel(ctx)
	errc := f.ask(t, waiting, sixth.Number, sched.ClassItem)
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Errorf("the cancelled request returned %v, want context.Canceled", err)
	}
	if got := f.sched.Queued(); got != 3 {
		t.Errorf("%d requests wait after the cancel, want 3", got)
	}

	for i := range 5 {
		f.runner.endSession(t, i)
		if i+2 < 5 {
			f.passUntil(t, fmt.Sprintf("session %d starts", i+3), func() bool { return len(f.runner.started()) == i+3 })
		}
	}
	waitFor(t, "every session has ended", func() bool { return f.runner.idle() })
	if got := f.runner.peak(); got != 2 {
		t.Errorf("at most %d sessions ran at once, want 2", got)
	}
	started := f.runner.started()
	if !slices.Equal(slices.Sorted(slices.Values(started)), items) {
		t.Errorf("the sessions of the items %v ran, want one of each of %v", started, items)
	}
}

func TestRunSession_StartsTheWaitingSessionsInTheirOrder(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 1)
	ctx := context.Background()
	create := func(when int, state string) item.Item {
		f.clock.Set(at(when))
		return f.in(t, state)
	}
	g := create(0, "planning")
	a := create(1, "new")
	c := create(2, "new")
	b := create(2, "new")
	f.clock.Set(at(3))
	f.walk(t, c.Number, "ready")
	f.clock.Set(at(5))
	f.walk(t, b.Number, "ready")
	d := create(6, "reviewing")
	e := create(6, "implementing")
	fix := create(6, "landing")
	first := create(7, "new")

	f.ask(t, ctx, first.Number, sched.ClassItem)
	f.sched.Pass(ctx)
	waitFor(t, "the first session runs", func() bool { return len(f.runner.started()) == 1 })
	for _, r := range []struct {
		it    item.Item
		when  int
		class sched.Class
	}{
		{a, 10, sched.ClassItem}, {b, 10, sched.ClassItem}, {c, 10, sched.ClassItem},
		{d, 9, sched.ClassItem}, {e, 8, sched.ClassItem}, {fix, 11, sched.ClassRepair}, {g, 12, sched.ClassItem},
	} {
		f.clock.Set(at(r.when))
		f.ask(t, ctx, r.it.Number, r.class)
	}
	for i := range 7 {
		f.runner.endSession(t, i)
		f.passUntil(t, fmt.Sprintf("session %d starts", i+2), func() bool { return len(f.runner.started()) == i+2 })
	}

	want := []int64{fix.Number, e.Number, d.Number, c.Number, b.Number, g.Number, a.Number}
	if got := f.runner.started()[1:]; !slices.Equal(got, want) {
		t.Errorf("the sessions started for the items %v, want %v (F, E, D, C, B, G, A)", got, want)
	}
}

func TestRunSession_HoldsAnItemItsGuardRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		refuse func() (bool, string, error)
		want   string
	}{
		{"a guard that refuses", func() (bool, string, error) { return false, "waits for package 03", nil }, "waits for package 03"},
		{"a guard that fails", func() (bool, string, error) { return false, "", errors.New("reading the packages failed\nat line 2") }, "reading the packages failed"},
		{"a guard that panics", func() (bool, string, error) { panic("the packages are gone") }, "the start guard dependency panicked: the packages are gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, 1)
			ctx := context.Background()
			f.clock.Set(at(1))
			b := f.in(t, "ready")
			f.clock.Set(at(2))
			c := f.in(t, "ready")
			var allowed atomic.Bool
			var asked counter
			f.sched.RegisterGuard("dependency", func(_ context.Context, it item.Item) (bool, string, error) {
				if it.Number != b.Number || allowed.Load() {
					return true, "", nil
				}
				asked.add(it.Number)
				return tc.refuse()
			})
			f.sched.RegisterGuard("second", func(_ context.Context, it item.Item) (bool, string, error) {
				if it.Number != b.Number || allowed.Load() {
					return true, "", nil
				}
				return false, "the second guard's reason", nil
			})

			f.ask(t, ctx, b.Number, sched.ClassItem)
			f.ask(t, ctx, c.Number, sched.ClassItem)
			for range 3 {
				f.sched.Pass(ctx)
			}
			waitFor(t, "a session starts", func() bool { return len(f.runner.started()) == 1 })
			if got := f.runner.started(); !slices.Equal(got, []int64{c.Number}) {
				t.Fatalf("the sessions of %v started, want only item C %d's", got, c.Number)
			}
			if got := f.sched.Waiting(b.Number); got != tc.want {
				t.Errorf("Waiting(B) = %q, want %q", got, tc.want)
			}
			if got := f.get(t, b.Number).WaitsFor; got != tc.want {
				t.Errorf("item B waits for %q, want %q", got, tc.want)
			}
			if got := f.get(t, c.Number).WaitsFor; got != "" {
				t.Errorf("item C, whose session runs, waits for %q, want nothing", got)
			}
			if got := asked.get(b.Number); got != 3 {
				t.Errorf("the guard was asked %d times about B in three passes, want 3", got)
			}

			allowed.Store(true)
			f.runner.endSession(t, 0)
			f.passUntil(t, "B's session starts", func() bool { return len(f.runner.started()) == 2 })
			if got := f.runner.started(); !slices.Equal(got, []int64{c.Number, b.Number}) {
				t.Errorf("the sessions of %v started, want C then B", got)
			}
		})
	}
}

func TestRunSession_StartsNothingWhileTheHubIsUnavailable(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 3)
	ctx := context.Background()
	x, y, z := f.in(t, "implementing"), f.in(t, "implementing"), f.in(t, "implementing")
	running := f.ask(t, ctx, x.Number, sched.ClassItem)
	f.sched.Pass(ctx)
	waitFor(t, "the first session runs", func() bool { return len(f.runner.started()) == 1 })

	f.hub.unavailable.Store(true)
	f.ask(t, ctx, y.Number, sched.ClassItem)
	f.ask(t, ctx, z.Number, sched.ClassRepair)
	for range 3 {
		f.sched.Pass(ctx)
	}
	if got := len(f.runner.started()); got != 1 {
		t.Errorf("%d sessions started while the hub was unavailable, want only the one before", got)
	}
	if err := f.runner.session(t, 0).ctx.Err(); err != nil {
		t.Errorf("the running session was ended: %v", err)
	}
	for _, n := range []int64{y.Number, z.Number} {
		if got := f.sched.Waiting(n); got != "the hub" {
			t.Errorf("Waiting(%d) = %q, want \"the hub\"", n, got)
		}
	}

	f.runner.endSession(t, 0)
	if err := <-running; err != nil {
		t.Errorf("the running session returned %v, want its own end", err)
	}
	f.hub.unavailable.Store(false)
	f.sched.Pass(ctx)
	waitFor(t, "the waiting sessions start", func() bool { return len(f.runner.started()) == 3 })
	if got := f.runner.started(); !slices.Equal(slices.Sorted(slices.Values(got[1:])), []int64{y.Number, z.Number}) {
		t.Errorf("the sessions of %v started, want X's, then Y's and Z's", got)
	}
}

// stalledItems is an item service whose next List, once stalled, reads the
// items and then waits until it is released before it answers.
type stalledItems struct {
	sched.Items
	mu              sync.Mutex
	listed, release chan struct{}
}

func (s *stalledItems) stallNext(listed, release chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listed, s.release = listed, release
}

func (s *stalledItems) List(ctx context.Context, f item.Filter) ([]item.Item, error) {
	items, err := s.Items.List(ctx, f)
	s.mu.Lock()
	listed, release := s.listed, s.release
	s.listed, s.release = nil, nil
	s.mu.Unlock()
	if listed != nil {
		close(listed)
		<-release
	}
	return items, err
}

func TestPass_LeavesAnItemWhoseStepReturnedAfterTheListToTheNextPass(t *testing.T) {
	t.Parallel()
	var items *stalledItems
	f := newFixture(t, 1, func(c *sched.Config) {
		items = &stalledItems{Items: c.Items}
		c.Items = items
	})
	it := f.in(t, item.StateReady)
	var calls atomic.Int32
	moveOn := make(chan struct{})
	f.sched.RegisterStep(item.StateReady, func(ctx context.Context, got item.Item) error {
		calls.Add(1)
		<-moveOn
		_, err := f.items.Transition(ctx, got.Number, item.StateImplementing, "")
		return err
	})
	f.sched.Pass(t.Context())
	if calls.Load() == 0 {
		f.passUntil(t, "the step is called", func() bool { return calls.Load() == 1 })
	}

	// A pass lists the item as ready while its step runs; the step moves it
	// on and returns before that pass looks at the steps.
	listed, release := make(chan struct{}), make(chan struct{})
	items.stallNext(listed, release)
	passed := make(chan struct{})
	go func() {
		defer close(passed)
		f.sched.Pass(t.Context())
	}()
	<-listed
	close(moveOn)
	for deadline := time.Now().Add(5 * time.Second); f.sched.Stepping(it.Number); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the step did not return within 5s")
		}
	}
	close(release)
	<-passed
	f.sched.Pass(t.Context())

	if got := calls.Load(); got != 1 {
		t.Errorf("the step of ready was called %d times, want once: the item had moved on to implementing", got)
	}
	if state := f.get(t, it.Number).State; state != item.StateImplementing {
		t.Errorf("the item is %s, want implementing", state)
	}
}

func TestRunSession_StartsNothingForAnItemThatIsAbandonedOrDone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	abandon := func(t *testing.T, f *fixture, n int64) {
		if _, err := f.items.Abandon(ctx, n, "not wanted"); err != nil {
			t.Fatalf("Abandon: %v", err)
		}
	}
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, f *fixture, n int64)
		// restart builds a new scheduler over the store once the item
		// ended, which knows it only from the store.
		restart bool
	}{
		{name: "abandoned", end: abandon},
		{name: "done", end: func(t *testing.T, f *fixture, n int64) {
			for _, to := range []string{item.StateReviewing, item.StateLanding, item.StateVerifying, item.StatePublishing, item.StateDone} {
				if _, err := f.items.Transition(ctx, n, to, ""); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{name: "abandoned before a restart", end: abandon, restart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := storetest.Path(t)
			f := newFixtureAt(t, path, statstest.NewClock(t0), 1)
			other := f.in(t, item.StateNew).Number
			f.ask(t, ctx, other, sched.ClassItem)
			f.passUntil(t, "the other item's session runs", func() bool { return len(f.runner.started()) == 1 })
			n := f.in(t, item.StateImplementing).Number
			waiting := f.ask(t, ctx, n, sched.ClassItem)

			tc.end(t, f, n)

			if err := f.returns(t, "the waiting request of the ended item returns", waiting); !errors.Is(err, sched.ErrNotStarted) {
				t.Errorf("the request that waited returned %v, want sched.ErrNotStarted", err)
			}
			if tc.restart {
				f = f.reopen(t, path)
			} else {
				f.runner.endSession(t, 0)
				waitFor(t, "the other item's session ended", f.runner.idle)
			}
			sessions := len(f.runner.started())
			if err := f.returns(t, "a request asked for the ended item returns", f.request(ctx, n)); !errors.Is(err, sched.ErrNotStarted) {
				t.Errorf("a request asked for the ended item returned %v, want sched.ErrNotStarted", err)
			}
			for range 3 {
				f.sched.Pass(ctx)
			}
			if got := len(f.runner.started()); got != sessions {
				t.Errorf("%d sessions started for the ended item, want none", got-sessions)
			}
		})
	}
}

func TestAbandon_EndsTheItemsStepBeforeItsSessionsAreEnded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, 1)
	a := &asker{f: f}
	f.sched.RegisterStep(item.StateImplementing, a.step)
	other := f.in(t, item.StateNew).Number
	f.ask(t, ctx, other, sched.ClassItem)
	f.passUntil(t, "the other item's session runs", func() bool { return len(f.runner.started()) == 1 })
	n := f.in(t, item.StateImplementing).Number
	f.passUntil(t, "the item's step waits for a session", func() bool { return f.sched.QueuedFor(n) == 1 })
	// What the session service's hook finds when it ends the item's
	// sessions and removes its directory.
	var stepping atomic.Bool
	var queued atomic.Int32
	f.items.OnAbandon("sessions", func(_ context.Context, it item.Item) error {
		stepping.Store(f.sched.Stepping(it.Number))
		queued.Store(int32(f.sched.QueuedFor(it.Number)))
		// A pass between the hooks and the item's move.
		f.sched.Pass(ctx)
		return nil
	})

	if _, err := f.items.Abandon(ctx, n, "not wanted"); err != nil {
		t.Fatalf("Abandon: %v", err)
	}

	if stepping.Load() || queued.Load() != 0 {
		t.Errorf("when the item's sessions were ended, its step ran: %t, and %d of its requests waited; want neither", stepping.Load(), queued.Load())
	}
	calls := a.calls.get(n)
	f.runner.endSession(t, 0)
	for range 3 {
		f.sched.Pass(ctx)
	}
	if got := a.calls.get(n); got != calls || calls != 1 {
		t.Errorf("the step of the abandoned item was called %d times, %d of them after the abandon; want once, before it", got, got-calls)
	}
	if got := f.runner.started(); !slices.Equal(got, []int64{other}) {
		t.Errorf("sessions started for the items %v, want only the other item's", got)
	}
}

func TestAbandon_OfAnItemByItsOwnStepGoesThrough(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 1)
	f.sched.RegisterStep(item.StateImplementing, func(ctx context.Context, it item.Item) error {
		_, err := f.items.Abandon(ctx, it.Number, "the step gave up")
		return err
	})
	n := f.in(t, item.StateImplementing).Number

	f.sched.Pass(context.Background())

	waitFor(t, "the item is abandoned", func() bool { return f.get(t, n).State == item.StateAbandoned })
	waitFor(t, "the step returned", func() bool { return !f.sched.Stepping(n) })
}

func TestAbandon_ThatIsRefusedAfterItsHooksLetsTheItemGoOn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, 1)
	var calls counter
	f.sched.RegisterStep(item.StateVerifying, func(_ context.Context, it item.Item) error {
		calls.add(it.Number)
		return nil
	})
	n := f.in(t, "landing").Number
	// The item moves on while its abandon hooks run, to a state that is
	// not abandoned.
	f.items.OnAbandon("moves on", func(ctx context.Context, it item.Item) error {
		_, err := f.items.Transition(ctx, it.Number, item.StateVerifying, "")
		return err
	})
	if _, err := f.items.Abandon(ctx, n, "not wanted"); err == nil {
		t.Fatal("the abandon of an item that became verifying went through")
	}

	f.sched.Pass(ctx)
	if got := calls.get(n); got != 0 {
		t.Errorf("the step was called %d times while the abandon may still go on, want none", got)
	}
	f.clock.Set(f.clock.Now().Add(sched.AbandonGrace))
	f.passUntil(t, "the step of the item is called again", func() bool { return calls.get(n) > 0 })
}

func TestRunSession_GivesAPlaceFreedDuringAPassToTheNextPass(t *testing.T) {
	t.Parallel()
	f := newFixture(t, 1)
	ctx := context.Background()
	x := f.in(t, item.StateNew)
	f.clock.Set(at(1))
	b := f.in(t, item.StateReady)
	f.clock.Set(at(2))
	c := f.in(t, item.StateReady)
	running := f.ask(t, ctx, x.Number, sched.ClassItem)
	f.sched.Pass(ctx)
	waitFor(t, "the first session runs", func() bool { return len(f.runner.started()) == 1 })
	f.ask(t, ctx, b.Number, sched.ClassItem)
	f.ask(t, ctx, c.Number, sched.ClassItem)
	// The place becomes free once B, the first in the order, was looked
	// at, while the pass asks about C.
	var freed atomic.Bool
	f.sched.RegisterGuard("frees the place", func(_ context.Context, it item.Item) (bool, string, error) {
		if it.Number == c.Number && freed.CompareAndSwap(false, true) {
			f.runner.endSession(t, 0)
			<-running
		}
		return true, "", nil
	})

	f.sched.Pass(ctx)

	if got := f.runner.started(); len(got) != 1 {
		t.Fatalf("the sessions of %v started in the pass the place became free in, want only X %d's before it", got, x.Number)
	}
	f.passUntil(t, "the next session starts", func() bool { return len(f.runner.started()) == 2 })
	if got := f.runner.started(); !slices.Equal(got, []int64{x.Number, b.Number}) {
		t.Errorf("the sessions of %v started, want X %d's, then B %d's: B is before C in the order", got, x.Number, b.Number)
	}
}

func TestRunSession_HoldsARequestWhoseItemGotADecisionDuringThePass(t *testing.T) {
	t.Parallel()
	var items *stalledItems
	f := newFixture(t, 1, func(c *sched.Config) {
		items = &stalledItems{Items: c.Items}
		c.Items = items
	})
	ctx := context.Background()
	it := f.in(t, item.StateImplementing)
	f.ask(t, ctx, it.Number, sched.ClassItem)
	listed, release := make(chan struct{}), make(chan struct{})
	items.stallNext(listed, release)
	passed := make(chan struct{})
	go func() {
		defer close(passed)
		f.sched.Pass(ctx)
	}()
	<-listed
	d, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: "test", Thread: it.Thread, Question: "Go on?", Recommended: "yes", Blocks: "the item"})
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	<-passed

	if got := f.runner.started(); len(got) != 0 {
		t.Errorf("a session started for the item whose decision %d opened during the pass", d.ID)
	}
	if got, want := f.sched.Waiting(it.Number), fmt.Sprintf("the answer to decision %d", d.ID); got != want {
		t.Errorf("Waiting = %q, want %q", got, want)
	}
}

// gatedHub is a hub that says it is available once the test lets it.
type gatedHub struct {
	asked, release chan struct{}
	once           sync.Once
}

func (h *gatedHub) Available(hub.Credential) bool {
	h.once.Do(func() { close(h.asked) })
	<-h.release
	return true
}

func TestStop_RunsNothingOnceItsWaitReturned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	gate := &gatedHub{asked: make(chan struct{}), release: make(chan struct{})}
	var flushed atomic.Int32
	f := newFixture(t, 1, func(c *sched.Config) {
		c.Hub = gate
		c.Flush = func(context.Context) { flushed.Add(1) }
	})
	var calls counter
	f.sched.RegisterStep(item.StateImplementing, func(_ context.Context, it item.Item) error {
		calls.add(it.Number)
		return nil
	})
	n := f.in(t, item.StateImplementing).Number
	// A pass is under way when the daemon stops.
	passed := make(chan struct{})
	go func() {
		defer close(passed)
		f.sched.Pass(ctx)
	}()
	<-gate.asked

	f.sched.Stop()
	if err := f.sched.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	close(gate.release)
	<-passed
	// Whatever the pass started all the same has returned by now.
	if err := f.sched.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if flushed.Load() != 0 || calls.get(n) != 0 {
		t.Errorf("after the stop's wait returned, the pass flushed %d times and called the step %d times; want neither", flushed.Load(), calls.get(n))
	}
}

func TestStop_FailsTheRequestsAndEndsTheSessions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, 1)
	x, y := f.in(t, item.StateImplementing), f.in(t, item.StateImplementing)
	running := f.ask(t, ctx, x.Number, sched.ClassItem)
	f.passUntil(t, "the first session runs", func() bool { return f.running(t, x.Number) == 1 })
	waiting := f.ask(t, ctx, y.Number, sched.ClassItem)

	f.sched.Stop()
	if err := f.sched.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	if !f.runner.idle() || f.runner.outcome(t, 0) != session.Interrupted {
		t.Errorf("after the stop's wait returned the session is %s, want it ended as interrupted", f.runner.outcome(t, 0))
	}
	select {
	case <-running:
	case <-time.After(waitTimeout):
		t.Error("the request whose session ran has not returned once the stop's wait returned")
	}
	if err := <-waiting; !errors.Is(err, sched.ErrStopped) {
		t.Errorf("the request waiting at the stop returned %v, want sched.ErrStopped", err)
	}
	if err := <-f.request(ctx, y.Number); !errors.Is(err, sched.ErrStopped) {
		t.Errorf("a request asked after the stop returned %v, want sched.ErrStopped", err)
	}
	f.sched.Pass(ctx)
	if got := f.runner.started(); !slices.Equal(got, []int64{x.Number}) {
		t.Errorf("sessions started for the items %v, want none but the one before the stop", got)
	}
}

func TestRunSession_RunsAScopedRequestOnTheTermsOfItsWorkspace(t *testing.T) {
	t.Parallel()
	// Each row runs with one place for a session, the daily limits lim and
	// an implementing item of demo whose session holds the place.
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, ctx context.Context, f *fixture, lim *limits)
	}{
		{"it starts after the request of a ready item", scopeAfterReadyItem},
		{"two scoped requests start in the order asked", scopesInOrderAsked},
		{"the pause of its workspace holds it until the resume", func(t *testing.T, ctx context.Context, f *fixture, _ *limits) {
			if _, err := f.sched.PauseWorkspace(ctx, "demo"); err != nil {
				t.Fatal(err)
			}
			f.askScope(t, ctx, "demo", "rule-1")
			f.held(t, ctx)
			if _, err := f.sched.ResumeWorkspace(ctx, "demo"); err != nil {
				t.Fatal(err)
			}
			f.passUntil(t, "the scope's session starts after the resume", func() bool { return slices.Contains(f.runner.startedAs(), "scope rule-1") })
		}},
		{"its workspace's daily limit holds it", func(t *testing.T, ctx context.Context, f *fixture, lim *limits) {
			lim.set("demo", 1000)
			f.observe("demo", 1000)
			f.askScope(t, ctx, "demo", "rule-1")
			f.held(t, ctx)
			lim.set("demo", 2000)
			f.passUntil(t, "the scope's session starts below the limit", func() bool { return slices.Contains(f.runner.startedAs(), "scope rule-1") })
		}},
		{"a hub that is not available holds it", func(t *testing.T, ctx context.Context, f *fixture, _ *limits) {
			f.hub.unavailable.Store(true)
			f.askScope(t, ctx, "demo", "rule-1")
			f.held(t, ctx)
			f.hub.unavailable.Store(false)
			f.passUntil(t, "the scope's session starts once the hub is back", func() bool { return slices.Contains(f.runner.startedAs(), "scope rule-1") })
		}},
		{"no start guard is asked about it", func(t *testing.T, ctx context.Context, f *fixture, _ *limits) {
			f.sched.RegisterGuard("dependency", func(context.Context, item.Item) (bool, string, error) {
				return false, "refuses every item", nil
			})
			f.askScope(t, ctx, "demo", "rule-1")
			f.runner.endSession(t, 0)
			f.passUntil(t, "the scope's session starts", func() bool { return slices.Contains(f.runner.startedAs(), "scope rule-1") })
		}},
		{"its failures are not counted", scopeFailuresUncounted},
		{"its tokens count toward its workspace's day", scopeTokensCounted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			lim := &limits{}
			f := newFixture(t, 1, func(c *sched.Config) { c.Workspaces = lim })
			busy := f.in(t, "implementing")
			f.ask(t, ctx, busy.Number, sched.ClassItem)
			f.passUntil(t, "the busy item's session starts", func() bool { return len(f.runner.started()) == 1 })
			tc.run(t, ctx, f, lim)
		})
	}
}

// scopeAfterReadyItem checks that a scoped request starts after the
// request of a ready item asked after it.
func scopeAfterReadyItem(t *testing.T, ctx context.Context, f *fixture, _ *limits) {
	f.clock.Set(at(1))
	f.askScope(t, ctx, "demo", "rule-1")
	ready := f.in(t, "ready")
	f.clock.Set(at(2))
	f.ask(t, ctx, ready.Number, sched.ClassItem)
	f.runner.endSession(t, 0)
	f.passUntil(t, "the second session starts", func() bool { return len(f.runner.started()) == 2 })
	f.runner.endSession(t, 1)
	f.passUntil(t, "the third session starts", func() bool { return len(f.runner.started()) == 3 })
	if got := f.runner.startedAs()[1:]; !slices.Equal(got, []string{fmt.Sprintf("item %d", ready.Number), "scope rule-1"}) {
		t.Errorf("the sessions started for %q, want the ready item's before the scope's", got)
	}
}

// scopesInOrderAsked checks that two scoped requests start in the order
// they were asked.
func scopesInOrderAsked(t *testing.T, ctx context.Context, f *fixture, _ *limits) {
	f.clock.Set(at(1))
	f.askScope(t, ctx, "demo", "rule-2")
	f.clock.Set(at(2))
	f.askScope(t, ctx, "demo", "rule-1")
	f.runner.endSession(t, 0)
	f.passUntil(t, "the second session starts", func() bool { return len(f.runner.started()) == 2 })
	f.runner.endSession(t, 1)
	f.passUntil(t, "the third session starts", func() bool { return len(f.runner.started()) == 3 })
	if got := f.runner.startedAs()[1:]; !slices.Equal(got, []string{"scope rule-2", "scope rule-1"}) {
		t.Errorf("the sessions started for %q, want the scope asked first first", got)
	}
}

// scopeFailuresUncounted checks that the failed sessions of a scope count no
// failure and open no decision.
func scopeFailuresUncounted(t *testing.T, ctx context.Context, f *fixture, _ *limits) {
	f.runner.mu.Lock()
	f.runner.script = []session.RunResult{{Outcome: session.Failed, Reason: "stalled"}, {Outcome: session.Failed, Reason: "stalled"}}
	f.runner.mu.Unlock()
	f.runner.endSession(t, 0)
	for range 2 {
		if err := f.returns(t, "the scope's session returns", f.askScope(t, ctx, "demo", "rule-1")); err != nil {
			t.Fatalf("RunSession: %v", err)
		}
	}
	if got := f.sched.Failures(0, "rule"); got != 0 {
		t.Errorf("the scheduler counts %d failures of the scope's step, want none", got)
	}
	page, err := f.inbox.Decisions(ctx, inbox.DecisionQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Decisions) != 0 {
		t.Errorf("open decisions = %+v, want none", page.Decisions)
	}
}

// scopeTokensCounted checks that a scope's tokens count toward its
// workspace's day.
func scopeTokensCounted(t *testing.T, ctx context.Context, f *fixture, _ *limits) {
	f.runner.observe = f.sched.ObserveUsage
	before := f.sched.TokensToday("demo")
	f.runner.mu.Lock()
	f.runner.script = []session.RunResult{{Outcome: session.Completed, Usage: session.Usage{OutputTokens: 500}}}
	f.runner.mu.Unlock()
	f.runner.endSession(t, 0)
	if err := f.returns(t, "the scope's session returns", f.askScope(t, ctx, "demo", "rule-1")); err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	if got := f.sched.TokensToday("demo") - before; got != 500 {
		t.Errorf("TokensToday(demo) grew by %d, want the scope's 500", got)
	}
}

// held ends the session that holds the one place, runs passes and checks
// that no other session started.
func (f *fixture) held(t *testing.T, ctx context.Context) {
	t.Helper()
	f.runner.endSession(t, 0)
	waitFor(t, "the busy item's session ends", func() bool { return f.runner.idle() })
	for range 3 {
		f.sched.Pass(ctx)
	}
	time.Sleep(20 * time.Millisecond)
	if got := f.runner.startedAs(); len(got) != 1 {
		t.Fatalf("the sessions started for %q, want the scope's held", got)
	}
}
