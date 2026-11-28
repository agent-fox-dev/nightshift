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

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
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
