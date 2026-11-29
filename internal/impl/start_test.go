package impl_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

func TestStep_StartsTheImplementerOfAReadyItem(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// imported is an item made of an imported package, which has
		// neither a fork nor a change; otherwise the item is planned and
		// has a draft change, which open sets open before the step.
		imported, open bool
		// run is the session the scheduler answers with; nil answers one
		// that was interrupted.
		run func(sched.Request) (session.RunResult, error)

		// patched is whether the step sets the change open.
		patched bool
	}{
		{name: "a planned item with a draft change", patched: true},
		{name: "a planned item whose change is open", open: true},
		{name: "an imported package without a fork", imported: true},
		{name: "a session that was not started", run: func(sched.Request) (session.RunResult, error) {
			return session.RunResult{}, sched.ErrNotStarted
		}, patched: true},
		{name: "a session that failed", run: func(sched.Request) (session.RunResult, error) {
			return session.RunResult{Outcome: session.Failed, Reason: "no result"}, nil
		}, patched: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			var it item.Item
			if tc.imported {
				it = f.imported(t)
			} else {
				it = f.planned(t)
				rec := f.drafted(t, it.Number, greeting.files(t))
				if tc.open {
					if _, err := f.client.SetChangeState(ctx, "demo", rec.Change, "open"); err != nil {
						t.Fatalf("setting the change open: %v", err)
					}
				}
			}
			// What the hub held when the session was asked for.
			var stateAtStart string
			f.sessions.then(func(req sched.Request) (session.RunResult, error) {
				if rec, err := f.changes.Get(ctx, it.Number); err == nil && rec.Change != 0 {
					c, _ := f.hub.Change("demo", rec.Change)
					stateAtStart = c.State
				}
				if tc.run != nil {
					return tc.run(req)
				}
				return session.RunResult{Outcome: session.Interrupted}, nil
			})
			forks := len(f.hub.Sent(http.MethodPost, "/forks"))
			patches := len(f.hub.Sent(http.MethodPatch, "/changes/1"))

			if err := f.svc.Step(ctx, it); err != nil {
				t.Fatalf("Step: %v", err)
			}

			rec, err := f.changes.Get(ctx, it.Number)
			if err != nil {
				t.Fatalf("the item's fork after the step: %v", err)
			}
			asked := f.sessions.asked()
			if len(asked) != 1 {
				t.Fatalf("the step asked for %d sessions, want 1: %+v", len(asked), asked)
			}
			got := asked[0]
			if got.Accept == nil {
				t.Error("the request has no accept function")
			}
			got.Accept = nil
			want := sched.Request{Spec: session.Spec{
				Item: it.Number, Role: session.RoleImplementer, Step: "implement", Fork: rec.Fork, Branch: rec.Branch,
				Prompt: "/af-impl .specs/12_greeting --unattended --no-merge --result {result}",
			}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the step asked for\n%+v, want\n%+v", got, want)
			}
			if state := f.get(t, it.Number).State; state != item.StateReady {
				t.Errorf("the item is %s after the step, want it left ready", state)
			}

			sent := f.hub.Sent(http.MethodPatch, "/changes/1")[patches:]
			switch {
			case tc.imported:
				if n := len(f.hub.Sent(http.MethodPost, "/forks")) - forks; n != 1 {
					t.Errorf("the step created %d forks, want 1", n)
				}
				if _, ok := f.hub.Fork(rec.Fork); !ok || len(f.entries(t, it.Number, "fork_created")) != 1 {
					t.Errorf("the hub holds the fork %s: %v, and the thread %d fork_created entries, want it and one",
						rec.Fork, ok, len(f.entries(t, it.Number, "fork_created")))
				}
				for _, r := range f.hub.Requests() {
					if strings.Contains(r.Path, "/changes") {
						t.Errorf("the step sent %s %s for an item without a change", r.Method, r.Path)
					}
				}
				if rec.Change != 0 {
					t.Errorf("the item has the change %d, want none", rec.Change)
				}
			case tc.patched:
				if len(sent) != 1 || sent[0].JSON(t)["state"] != "open" {
					t.Errorf("the step sent the change %+v, want one PATCH with the state open", sent)
				}
			default:
				if len(sent) != 0 {
					t.Errorf("the step sent %d PATCH for a change that is open, want none", len(sent))
				}
			}
			if !tc.imported {
				if stateAtStart != "open" {
					t.Errorf("the hub's change was %q when the session was asked for, want open", stateAtStart)
				}
				if n := len(f.hub.Sent(http.MethodPost, "/forks")) - forks; n != 0 {
					t.Errorf("the step created %d forks for an item that has one, want none", n)
				}
			}
		})
	}
}

func TestStep_AsksForNoSessionOfAnItemWithoutAPackage(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it := f.bare(t)

	err := f.svc.Step(context.Background(), it)

	if !errors.Is(err, impl.ErrNoPackage) || !strings.Contains(err.Error(), fmt.Sprintf("item %d", it.Number)) {
		t.Errorf("Step = %v, want ErrNoPackage naming the item", err)
	}
	if asked := f.sessions.asked(); len(asked) != 0 {
		t.Errorf("the step asked for %d sessions, want none", len(asked))
	}
	if n := len(f.hub.Sent(http.MethodPost, "/forks")); n != 0 {
		t.Errorf("the step created %d forks, want none", n)
	}
}

func TestFollower_MovesAReadyItemWhenItsImplementerStarts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// role is the role of the session that started, and state the
		// state its item is in.
		role, state string
		want        string
	}{
		{name: "an implementer session of a ready item", role: session.RoleImplementer, state: item.StateReady,
			want: item.StateImplementing},
		{name: "a reviewer session of a ready item", role: session.RoleReviewer, state: item.StateReady, want: item.StateReady},
		{name: "a planner session of a ready item", role: session.RolePlanner, state: item.StateReady, want: item.StateReady},
		{name: "an implementer session of an implementing item", role: session.RoleImplementer, state: item.StateImplementing,
			want: item.StateImplementing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx, stop := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				f.svc.Follow(ctx)
			}()
			t.Cleanup(func() {
				stop()
				<-done
			})
			it := f.planned(t)
			if tc.state != item.StateReady {
				it = f.move(t, it.Number, tc.state)
			}
			moves := len(f.entries(t, it.Number, "state"))
			started := func(n int64, role string) {
				t.Helper()
				data := map[string]any{"session": "s-1", "item": n, "workspace": "demo", "role": role, "model": "m", "step": "implement"}
				if _, err := f.log.Append(ctx, "session.started", data); err != nil {
					t.Fatalf("appending session.started: %v", err)
				}
			}

			started(it.Number, tc.role)
			// The follower reads the events in order: once the item of a
			// later event has moved, it has read the one before.
			marker := f.planned(t)
			started(marker.Number, session.RoleImplementer)
			eventually(t, "the item of a later implementer session is implementing", func() bool {
				return f.get(t, marker.Number).State == item.StateImplementing
			})

			if state := f.get(t, it.Number).State; state != tc.want {
				t.Fatalf("the item is %s, want %s", state, tc.want)
			}
			entries := f.entries(t, it.Number, "state")
			if tc.want == tc.state {
				if len(entries) != moves {
					t.Errorf("the thread has %d state entries, want the %d it had", len(entries), moves)
				}
			} else if want := "ready -> implementing: implementer session started"; len(entries) != moves+1 || entries[len(entries)-1].Text != want {
				t.Errorf("the thread's state entries are %+v, want one more: %q", entries, want)
			}
			if logged := f.logs.String(); logged != "" {
				t.Errorf("the follower logged %q, want nothing", logged)
			}
		})
	}
}
