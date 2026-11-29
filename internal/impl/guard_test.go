package impl_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

func TestDependencyGuard_HoldsAReadyItemUntilItsDependenciesAreFinished(t *testing.T) {
	t.Parallel()
	sealed := beta
	sealed.Sealed = true
	cases := []struct {
		name string
		// item is the package the item implements, and main the packages
		// the default branch holds beside it.
		item pkg
		main []pkg
		// broken makes the dependency's tasks.json something that is no
		// JSON.
		broken bool
		// branch has the item planned, with its package on its change's
		// branch alone.
		branch bool
		// bare has the item planned with no package kept for it.
		bare bool
		// state is the state the item is in, ready when empty.
		state string
		// stopped stops the hub before the guard is asked.
		stopped bool

		allowed bool
		reason  string
		failed  bool
		// silent is a guard that asks the hub nothing.
		silent bool
	}{
		{name: "a dependency with a pending task", item: greeting.Needing("03"), main: []pkg{beta},
			reason: "package 03 on main"},
		{name: "a dependency with every task done", item: greeting.Needing("03"), main: []pkg{beta.Finished()},
			allowed: true},
		{name: "a sealed dependency", item: greeting.Needing("03"), main: []pkg{sealed}, allowed: true},
		{name: "a dependency the branch has no directory of", item: greeting.Needing("03"), main: []pkg{alpha.Finished()},
			reason: "package 03 on main"},
		{name: "a dependency that does not load", item: greeting.Needing("03"), main: []pkg{beta.Finished()}, broken: true,
			reason: "package 03 on main"},
		{name: "the first unfinished of several", item: greeting.Needing("02", "03", "04"),
			main: []pkg{alpha.Finished(), beta, gamma}, reason: "package 03 on main"},
		{name: "no dependency", item: greeting, main: []pkg{beta}, allowed: true},
		{name: "a package read from the item's change", item: greeting.Needing("03"), main: []pkg{beta}, branch: true,
			reason: "package 03 on main"},
		{name: "an item no package is known of", item: greeting, main: []pkg{beta}, bare: true, allowed: true, silent: true},
		{name: "an item that is not ready", item: greeting.Needing("03"), main: []pkg{beta}, state: item.StateImplementing,
			allowed: true, silent: true},
		{name: "a hub that gives no answer", item: greeting.Needing("03"), main: []pkg{beta.Finished()}, stopped: true,
			failed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			main := impltest.Tree(t, tc.main...)
			if tc.broken {
				main[beta.Dir()+"/tasks.json"] = "not JSON"
			}
			var it item.Item
			switch {
			case tc.bare:
				it = f.bare(t)
			case tc.branch:
				it = f.planned(t)
				f.drafted(t, it.Number, tc.item.Files(t))
			default:
				for name, content := range tc.item.Files(t) {
					main[name] = content
				}
				it = f.imported(t)
			}
			f.repo.AddCommit(t, main, "Add the packages")
			if tc.state != "" {
				it = f.move(t, it.Number, tc.state)
			}
			if tc.stopped {
				f.hub.Stop()
			}
			before := len(f.hub.Requests())

			guard := f.sessions.Guard(impl.GuardName)
			if guard == nil {
				t.Fatalf("the service registered no guard named %s", impl.GuardName)
			}
			allowed, reason, err := guard(context.Background(), it)

			if (err != nil) != tc.failed {
				t.Fatalf("the guard's error is %v, want an error: %v", err, tc.failed)
			}
			if !tc.failed && (allowed != tc.allowed || reason != tc.reason) {
				t.Errorf("the guard answered (%v, %q), want (%v, %q)", allowed, reason, tc.allowed, tc.reason)
			}
			if asked := len(f.hub.Requests()) - before; tc.silent && asked != 0 {
				t.Errorf("the guard sent the hub %d requests for an item that is not ready, want none", asked)
			}
		})
	}
}

func TestDependencyGuard_ReadsTheDefaultBranchOnceInThirtySeconds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	main := impltest.Tree(t, greeting.Needing("03"), beta)
	f.repo.AddCommit(t, main, "Add the packages")
	it := f.imported(t)
	ask := func() (bool, string) {
		t.Helper()
		allowed, reason, err := f.svc.DependencyGuard(context.Background(), it)
		if err != nil {
			t.Fatalf("DependencyGuard: %v", err)
		}
		return allowed, reason
	}
	if allowed, reason := ask(); allowed || reason != "package 03 on main" {
		t.Fatalf("the guard answered (%v, %q), want (false, %q)", allowed, reason, "package 03 on main")
	}
	// The dependency is finished on the default branch; the guard reads
	// the branch again only once the interval has passed.
	f.repo.AddCommit(t, beta.Finished().Files(t), "Finish the package 03")
	seen := len(f.hub.Requests())

	f.clock.advance(10 * time.Second)
	if allowed, reason := ask(); allowed || reason != "package 03 on main" {
		t.Errorf("after 10s the guard answered (%v, %q), want what it read before", allowed, reason)
	}
	if got := len(f.hub.Requests()) - seen; got != 0 {
		t.Errorf("after 10s the guard sent the hub %d requests, want none", got)
	}

	f.clock.advance(30 * time.Second)
	if allowed, reason := ask(); !allowed || reason != "" {
		t.Errorf("at the first read after the dependency is finished the guard answered (%v, %q), want (true, \"\")", allowed, reason)
	}
	if got := len(f.hub.Requests()) - seen; got == 0 {
		t.Error("after 40s the guard sent the hub no request, want it to read the default branch again")
	}
	// The same head is not read twice: one request says that it is the
	// head still.
	seen = len(f.hub.Requests())
	f.clock.advance(30 * time.Second)
	if allowed, _ := ask(); !allowed {
		t.Error("the guard refuses an item whose dependency is finished")
	}
	if got := len(f.hub.Requests()) - seen; got != 1 {
		t.Errorf("for a default branch that did not move the guard sent the hub %d requests, want 1", got)
	}
}

func TestDependencyGuard_IsNotDelayedByAReadForAnotherItemTheHubDoesNotAnswer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.repo.AddCommit(t, impltest.Tree(t, beta), "Add the package 03")
	slow := f.planned(t)
	held := f.drafted(t, slow.Number, greeting.Needing("03").Files(t))
	it := f.planned(t)
	f.drafted(t, it.Number, greeting.Needing("03").Files(t))
	f.holding(t, hubtest.RouteChange, http.MethodGet, fmt.Sprintf("/changes/%d", held.Change), func(ctx context.Context) {
		f.svc.DependencyGuard(ctx, slow)
	})

	answers(t, "DependencyGuard", func() {
		allowed, reason, err := f.svc.DependencyGuard(context.Background(), it)
		if err != nil || allowed || reason != "package 03 on main" {
			t.Errorf("the guard answered (%v, %q, %v), want (false, %q) and no error", allowed, reason, err, "package 03 on main")
		}
	})
}
