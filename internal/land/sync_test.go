package land_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
)

const (
	localSHA  = "1111111111111111111111111111111111111111"
	originSHA = "2222222222222222222222222222222222222222"
)

// syncAnswers makes every sync of demo report the default branch with
// result, at localSHA and originSHA.
func (f *fixture) syncAnswers(result string) {
	f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) {
		w.SyncError = nil
		w.Branches = []hubtest.SyncBranch{{Name: "main", Result: result, LocalSHA: localSHA, OriginSHA: originSHA}}
	})
}

// syncFails makes every sync of demo answer 502 upstream_error.
func (f *fixture) syncFails() {
	f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) {
		w.SyncError = &hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "upstream_error", Message: "origin is down"}
	})
}

// order is the position in the hub's log of the first request with
// method for a path that ends in suffix, -1 for none.
func (f *fixture) order(method, suffix string) int {
	return slices.IndexFunc(f.hub.Requests(), func(r hubtest.Request) bool {
		return r.Method == method && strings.HasSuffix(r.Path, suffix)
	})
}

// syncs records the results a function registered with OnSyncResult is
// given, and what had been reported by then.
type syncs struct {
	mu      sync.Mutex
	results []land.SyncResult
	// reported is how many reports of nightshift-release there were at
	// each call.
	reported []int
}

func (s *syncs) seen() ([]land.SyncResult, []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.results), slices.Clone(s.reported)
}

// recording registers with the service a function that records each
// result and answers what answer returns.
func (f *fixture) recording(answer func(land.SyncResult) error) *syncs {
	s := &syncs{}
	f.svc.OnSyncResult(func(_ context.Context, res land.SyncResult) error {
		s.mu.Lock()
		s.results = append(s.results, res)
		s.reported = append(s.reported, len(f.released()))
		s.mu.Unlock()
		return answer(res)
	})
	return s
}

func TestStep_LandsAfterASyncThatPasses(t *testing.T) {
	t.Parallel()
	for _, result := range []string{"up_to_date", "ahead", "fast_forward"} {
		t.Run(result, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			f.syncAnswers(result)

			f.step(t, n)
			if got := f.syncs("demo"); got != 1 {
				t.Errorf("the step sent %d syncs, want 1", got)
			}
			synced := f.order(http.MethodPost, "/workspaces/demo/sync")
			released := f.order(http.MethodPut, "/checks/"+land.ReleaseCheck)
			landed := f.order(http.MethodPost, "/land")
			if synced < 0 || released < synced || landed < released {
				t.Errorf("the hub saw the sync at %d, the release at %d and the land at %d; want them in that order", synced, released, landed)
			}
			if got := f.get(t, n).State; got != item.StateVerifying {
				t.Errorf("the item is %s, want verifying", got)
			}

			res, err := f.svc.SyncOrigin(context.Background(), "demo")
			want := land.SyncResult{Workspace: "demo", Branch: "main", Result: result, LocalSHA: localSHA, OriginSHA: originSHA}
			if err != nil || res != want {
				t.Errorf("SyncOrigin = %+v, %v; want %+v", res, err, want)
			}
			s := f.recording(func(land.SyncResult) error { return nil })
			if _, err := f.svc.SyncOrigin(context.Background(), "demo"); err != nil {
				t.Fatalf("SyncOrigin: %v", err)
			}
			if got, _ := s.seen(); len(got) != 0 {
				t.Errorf("SyncOrigin gave the registered function %+v, want nothing", got)
			}
		})
	}
	t.Run("a default branch the sync leaves out", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) {
			w.Branches = []hubtest.SyncBranch{{Name: "develop", Result: "up_to_date"}}
		})
		res, err := f.svc.SyncOrigin(context.Background(), "demo")
		if want := (land.SyncResult{Workspace: "demo", Branch: "main"}); err != nil || res != want {
			t.Errorf("SyncOrigin = %+v, %v; want %+v", res, err, want)
		}
	})
}

func TestStep_HandsEverySyncToTheRegisteredFunction(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name   string
		answer func(f *fixture)
		result string
		err    bool
	}{
		{name: "up_to_date", answer: func(f *fixture) { f.syncAnswers("up_to_date") }, result: "up_to_date"},
		{name: "fast_forward", answer: func(f *fixture) { f.syncAnswers("fast_forward") }, result: "fast_forward"},
		{name: "diverged", answer: func(f *fixture) { f.syncAnswers("diverged") }, result: "diverged"},
		{name: "502 upstream_error", answer: func(f *fixture) { f.syncFails() }, err: true},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			r.answer(f)
			s := f.recording(func(land.SyncResult) error { return nil })

			f.step(t, n)
			results, reported := s.seen()
			if len(results) != 1 {
				t.Fatalf("the function was given %+v, want one result", results)
			}
			res := results[0]
			if res.Workspace != "demo" || res.Result != r.result || (res.Err != nil) != r.err {
				t.Errorf("the function was given %+v, want the result %q with an error %t", res, r.result, r.err)
			}
			if r.result != "" && (res.Branch != "main" || res.LocalSHA != localSHA || res.OriginSHA != originSHA) {
				t.Errorf("the function was given %+v, want main at %s from %s", res, localSHA, originSHA)
			}
			if reported[0] != 0 {
				t.Errorf("the function was called after %d reports of the release, want before any", reported[0])
			}
			if got := f.lands(t, n); got != 1 {
				t.Errorf("the step sent %d land requests, want 1", got)
			}
		})
	}
	t.Run("a function that takes its time", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := f.landingItem(t, "demo").Number
		f.syncAnswers("fast_forward")
		called, release := make(chan struct{}), make(chan struct{})
		f.recording(func(land.SyncResult) error {
			close(called)
			<-release
			return nil
		})
		step := f.landingStep(t)
		it := f.get(t, n)
		done := make(chan error, 1)
		go func() { done <- step(context.Background(), it) }()

		select {
		case <-called:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("the function was not called within 5s")
		}
		time.Sleep(10 * time.Millisecond)
		if got, lands := f.released(), f.lands(t, n); len(got) != 0 || lands != 0 {
			t.Errorf("before the function returned the step reported %+v and sent %d land requests, want neither", got, lands)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("the step: %v", err)
		}
		if got, lands := f.released(), f.lands(t, n); len(got) != 1 || lands != 1 {
			t.Errorf("after the function returned the step reported %+v and sent %d land requests, want one each", got, lands)
		}
	})
}

func TestStep_WaitsAMinuteAfterASyncThatDoesNotPass(t *testing.T) {
	t.Parallel()
	refuse := errors.New("origin moved")
	for _, r := range []struct {
		name   string
		answer func(f *fixture)
		// refuses is whether a function registered refuses the result
		// until the test lets it.
		refuses bool
	}{
		{name: "diverged", answer: func(f *fixture) { f.syncAnswers("diverged") }},
		{name: "reset", answer: func(f *fixture) { f.syncAnswers("reset") }},
		{name: "a default branch the sync leaves out", answer: func(f *fixture) {
			f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) {
				w.Branches = []hubtest.SyncBranch{{Name: "develop", Result: "up_to_date"}}
			})
		}},
		{name: "502 upstream_error", answer: func(f *fixture) { f.syncFails() }},
		{name: "a function refusing fast_forward", answer: func(f *fixture) { f.syncAnswers("fast_forward") }, refuses: true},
		{name: "a function refusing up_to_date", answer: func(f *fixture) { f.syncAnswers("up_to_date") }, refuses: true},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			a, b := f.landingItem(t, "demo").Number, f.landingItem(t, "demo").Number
			r.answer(f)
			var refusing atomic.Bool
			if r.refuses {
				refusing.Store(true)
				f.recording(func(land.SyncResult) error {
					if refusing.Load() {
						return refuse
					}
					return nil
				})
			}

			f.step(t, a)
			if got := f.conditions(t, a); got != land.CondOriginSync {
				t.Errorf("Conditions = %q, want %q", got, land.CondOriginSync)
			}
			if got := threeMarkers(f.markers(t, a)); !reflect.DeepEqual(got, []string{"origin sync"}) {
				t.Errorf("the item's markers of the landing conditions are %q, want origin sync", got)
			}
			if got := f.get(t, a).State; got != item.StateLanding {
				t.Errorf("the item is %s, want landing", got)
			}
			if got := f.released(); len(got) != 0 {
				t.Errorf("the step reported %+v, want no check", got)
			}
			if got := f.lands(t, a); got != 0 {
				t.Errorf("the step sent %d land requests, want none", got)
			}

			f.clock.advance(59 * time.Second)
			f.step(t, b)
			if got := f.syncs("demo"); got != 1 {
				t.Errorf("after a step of another item 59s later the hub saw %d syncs, want 1", got)
			}

			f.clock.advance(2 * time.Second)
			f.syncAnswers("up_to_date")
			refusing.Store(false)
			f.step(t, a)
			if got := f.syncs("demo"); got != 2 {
				t.Errorf("after a step 61s later the hub saw %d syncs, want 2", got)
			}
			if got := f.lands(t, a); got != 1 {
				t.Errorf("a step 61s later sent %d land requests, want 1", got)
			}
		})
	}
}

func TestStep_LandsOneItemOfAWorkspaceAtATime(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	a, b := f.landingItem(t, "demo").Number, f.landingItem(t, "demo").Number
	c := f.landingItem(t, "other").Number
	release := make(chan struct{})
	var once sync.Once
	let := func() { once.Do(func() { close(release) }) }
	t.Cleanup(let)
	f.hub.ScriptLand("demo", f.change(t, a), hubtest.LandAnswer{
		Status: http.StatusOK, Attempt: &hubtest.Attempt{Status: "landed"}, Hold: release,
	})
	step := f.landingStep(t)
	done := make(chan error, 3)
	run := func(n int64) {
		it := f.get(t, n)
		go func() { done <- step(context.Background(), it) }()
	}

	run(a)
	eventually(t, "the hub holds the land of the first item", func() bool { return f.lands(t, a) == 1 })
	run(b)
	run(c)
	eventually(t, "the item of other lands", func() bool { return f.get(t, c).State == item.StateVerifying })
	time.Sleep(10 * time.Millisecond)
	if got := f.landingOf("demo"); !reflect.DeepEqual(got, []string{"sync", "land"}) {
		t.Errorf("while the first land is answered the hub saw %q of demo, want one sync and one land", got)
	}

	let()
	for range 3 {
		if err := <-done; err != nil {
			t.Errorf("a step: %v", err)
		}
	}
	for _, n := range []int64{a, b} {
		if got := f.get(t, n).State; got != item.StateVerifying {
			t.Errorf("item %d is %s, want verifying", n, got)
		}
	}
	if got := f.landingOf("demo"); !reflect.DeepEqual(got, []string{"sync", "land", "sync", "land"}) {
		t.Errorf("the hub saw %q of demo, want sync, land, sync, land", got)
	}
}
