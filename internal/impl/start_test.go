package impl_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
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
				rec := f.drafted(t, it.Number, greeting.Files(t))
				if tc.open {
					if _, err := f.client.SetChangeState(ctx, "demo", rec.Change, "open"); err != nil {
						t.Fatalf("setting the change open: %v", err)
					}
				}
			}
			// What the hub held when the session was asked for.
			var stateAtStart string
			f.sessions.Then(func(req sched.Request) (session.RunResult, error) {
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
			asked := f.sessions.Asked()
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
	if asked := f.sessions.Asked(); len(asked) != 0 {
		t.Errorf("the step asked for %d sessions, want none", len(asked))
	}
	if n := len(f.hub.Sent(http.MethodPost, "/forks")); n != 0 {
		t.Errorf("the step created %d forks, want none", n)
	}
}

func TestStep_ReworksTheParentsPackageForALinkedItemThatUsesIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	parent := f.planned(t)
	// The parent landed: the default branch, of which the linked item's
	// fork is a copy, holds its package finished.
	f.repo.AddCommit(t, implemented(t, greeting.Finished()), "Land the greeting")
	linked, err := f.items.CreateLinked(ctx, parent.Number, item.KindDefect, "Repair main after change demo#1")
	if err != nil {
		t.Fatalf("CreateLinked: %v", err)
	}
	linked = f.move(t, linked.Number, item.StateReady)
	if err := f.svc.UsePackageOf(ctx, linked.Number, parent.Number); err != nil {
		t.Fatalf("UsePackageOf: %v", err)
	}
	f.rework(t, linked.Number, impl.Finding{ID: "health-1", Source: impl.SourceHealth, Text: "health command failed", Output: "FAIL greet"})
	seen := f.evaluations()
	fixed := implemented(t, greeting.Finished())
	fixed["greet.go"] = "package greet\n\n// Greet greets the person.\nfunc Greet() string { return \"hello again\" }\n"
	f.sessions.Then(f.pushing(t, fixed, `{"outcome": "reworked", "replies": [{"id": "health-1", "action": "fixed", "text": "fixed"}]}`))

	f.step(t, linked.Number)

	asked := f.sessions.Asked()
	if len(asked) != 1 {
		t.Fatalf("the step asked for %d sessions, want 1: %+v", len(asked), asked)
	}
	rec, err := f.changes.Get(ctx, linked.Number)
	if err != nil {
		t.Fatalf("the linked item's fork: %v", err)
	}
	req, prompt := asked[0], "/af-impl .specs/12_greeting --unattended --rework {input:findings} --result {result}"
	if req.Item != linked.Number || req.Role != session.RoleImplementer || req.Fork != rec.Fork || req.Branch != rec.Branch || req.Prompt != prompt {
		t.Errorf("the step asked for %+v, want an implementer session of item %d on %s at %s with the prompt %q",
			req.Spec, linked.Number, rec.Fork, rec.Branch, prompt)
	}
	want := []map[string]any{{"id": "health-1", "source": "health", "text": "health command failed", "output": "FAIL greet"}}
	if got := findingsOf(t, req); !reflect.DeepEqual(got, want) {
		t.Errorf("the session's findings are %v, want %v", got, want)
	}
	if answers := f.sessions.Accepted(); len(answers) != 1 || answers[0] != nil {
		t.Fatalf("the accept function answered %v, want nil once", answers)
	}
	if rec.Change == 0 {
		t.Fatal("the linked item has no change after its session pushed its branch")
	}
	if got := ids(f.waiting(t, linked.Number)); len(got) != 0 {
		t.Errorf("the findings %q still wait, want none", got)
	}
	if got, want := seen(), []evaluated{{item: linked.Number, change: rec.Change, version: 1}}; !reflect.DeepEqual(got, want) {
		t.Errorf("the evaluation was asked for %+v, want %+v", got, want)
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

func TestAccept_TakesASessionThatPushedAFinishedPackage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// imported is an item made of an imported package, which has no
		// change when its session starts; otherwise the item is planned and
		// its change is at version 1.
		imported bool
		// result is the session's result file.
		result string
		// version is the version the change has after the session.
		version int
	}{
		{name: "a planned item whose session says it is complete", result: `{"outcome": "complete"}`, version: 2},
		{name: "a planned item whose session says its gate failed", result: `{"outcome": "gate_failed"}`, version: 2},
		{name: "an imported package without a change", imported: true, result: `{"outcome": "complete"}`, version: 1},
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
				f.drafted(t, it.Number, greeting.Files(t))
			}
			seen := f.evaluations()
			f.sessions.Then(f.pushing(t, implemented(t, greeting.Finished()), tc.result))

			if err := f.svc.Step(ctx, it); err != nil {
				t.Fatalf("Step: %v", err)
			}

			if answers := f.sessions.Accepted(); len(answers) != 1 || answers[0] != nil {
				t.Fatalf("the accept function answered %v, want nil once", answers)
			}
			rec, err := f.changes.Get(ctx, it.Number)
			if err != nil || rec.Change == 0 {
				t.Fatalf("the item's change after the session is %+v, %v, want one", rec, err)
			}
			c, _ := f.hub.Change("demo", rec.Change)
			if c.State != "open" || c.Version != tc.version {
				t.Errorf("the hub's change is %s at version %d, want open at version %d", c.State, c.Version, tc.version)
			}
			if tc.imported && (c.Title != it.Title || c.Intent != "Greet the person." || c.SessionID != "s-1") {
				t.Errorf("the change was opened with the title %q, the intent %q and the session %q, want %q, %q and s-1",
					c.Title, c.Intent, c.SessionID, it.Title, "Greet the person.")
			}
			want := []evaluated{{item: it.Number, change: rec.Change, version: tc.version}}
			if got := seen(); !reflect.DeepEqual(got, want) {
				t.Errorf("the evaluation was asked for %+v, want %+v", got, want)
			}
		})
	}
}

func TestStep_SetsOpenTheDraftChangeOfAnImplementingItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	it := f.imported(t)
	// The session pushes the finished package and its accept function opens
	// the item's change, a draft, which the hub then refuses to set open.
	f.hub.SetError(hubtest.RouteSetChange, &hubtest.ErrorAnswer{Status: http.StatusServiceUnavailable, Name: "unavailable", Message: "try again"})
	f.sessions.Then(f.pushing(t, implemented(t, greeting.Finished()), `{"outcome": "complete"}`))
	if err := f.svc.Step(ctx, it); err != nil {
		t.Fatalf("Step: %v", err)
	}
	if answers := f.sessions.Accepted(); len(answers) != 1 || answers[0] == nil {
		t.Fatalf("the accept function answered %v, want one error while the hub sets no change open", answers)
	}
	rec := f.record(t, it.Number)
	if c, _ := f.hub.Change("demo", rec.Change); rec.Change == 0 || c.State != "draft" {
		t.Fatalf("the item's change after the refused session is %+v in the state %q, want a draft", rec, c.State)
	}
	f.hub.SetError(hubtest.RouteSetChange, nil)
	// The item's session had started.
	f.move(t, it.Number, item.StateImplementing)
	seen := f.evaluations()

	f.step(t, it.Number)

	if c, _ := f.hub.Change("demo", rec.Change); c.State != "open" {
		t.Errorf("the hub's change is %s after the step of the implementing item, want it open", c.State)
	}
	if got, want := seen(), []evaluated{{item: it.Number, change: rec.Change, version: 1}}; !reflect.DeepEqual(got, want) {
		t.Errorf("the evaluation was asked for %+v, want %+v", got, want)
	}
	if asked := f.sessions.Asked(); len(asked) != 1 {
		t.Errorf("%d sessions were asked for, want the one that was refused: the package at the change's head is finished", len(asked))
	}
}

func TestAccept_RefusesASessionTheHubDoesNotConfirm(t *testing.T) {
	t.Parallel()
	notJSON := func(t *testing.T) map[string]string {
		files := implemented(t, greeting.Finished())
		files[greetingDir+"/tasks.json"] = "not json"
		return files
	}
	cases := []struct {
		name string
		// imported is an item made of an imported package, which has no
		// change; otherwise the item is planned and its change is at
		// version 1.
		imported bool
		// push is the tree the session pushes; nil pushes nothing.
		push func(t *testing.T) map[string]string
		// want is the accept function's error, or with prefix what it
		// starts with.
		want   string
		prefix bool
	}{
		{name: "no push during the session", want: "no new version"},
		{name: "an imported package whose branch is not on the fork", imported: true, want: "no new version"},
		{name: "a push with a task pending", push: func(t *testing.T) map[string]string { return implemented(t, greeting) },
			want: "tasks still open"},
		{name: "a push with a task in progress", push: func(t *testing.T) map[string]string { return implemented(t, greeting.Begun()) },
			want: "tasks still open"},
		{name: "a push whose tasks.json is not JSON", push: notJSON, want: "package does not load: ", prefix: true},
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
				f.drafted(t, it.Number, greeting.Files(t))
			}
			seen := f.evaluations()
			var files map[string]string
			if tc.push != nil {
				files = tc.push(t)
			}
			f.sessions.Then(f.pushing(t, files,
				`{"outcome": "complete", "open_items": [{"kind": "defect", "title": "Log line missing"}]}`))
			before, err := f.items.List(ctx, item.Filter{})
			if err != nil {
				t.Fatalf("List: %v", err)
			}

			if err := f.svc.Step(ctx, it); err != nil {
				t.Fatalf("Step: %v", err)
			}

			answers := f.sessions.Accepted()
			if len(answers) != 1 || answers[0] == nil {
				t.Fatalf("the accept function answered %v, want one error", answers)
			}
			got := answers[0].Error()
			if tc.prefix {
				if !strings.HasPrefix(got, tc.want) || strings.TrimPrefix(got, tc.want) == "" || strings.Contains(got, "\n") {
					t.Errorf("the accept function's error is %q, want one line starting with %q and a reason", got, tc.want)
				}
			} else if got != tc.want {
				t.Errorf("the accept function's error is %q, want %q", got, tc.want)
			}
			after, err := f.items.List(ctx, item.Filter{})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if len(after) != len(before) {
				t.Errorf("there are %d items after the refused session, want the %d there were", len(after), len(before))
			}
			if state := f.get(t, it.Number).State; state != item.StateReady {
				t.Errorf("the item is %s after the refused session, want it left ready", state)
			}
			if got := seen(); len(got) != 0 {
				t.Errorf("the evaluation was asked for %+v, want nothing evaluated", got)
			}
			for _, r := range f.hub.Requests() {
				if strings.Contains(r.Path, "/checks/") {
					t.Errorf("the refused session sent the check report %s %s", r.Method, r.Path)
				}
			}
		})
	}
}

func TestHandleResult_MakesALinkedDefectOfEachOpenItem(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", item.MaxText)
	cases := []struct {
		name string
		// result is the result document of an accepted session.
		result string
		// want is the texts of the linked items it makes, in order.
		want []string
	}{
		{name: "two open items of different kinds", result: `{"outcome": "complete_with_open_items", "open_items": [
			{"kind": "defect", "title": "Log line missing", "missing": "m", "why": "w", "closes": "c"},
			{"kind": "awaits", "title": "Waits for 09"}]}`,
			want: []string{"Log line missing\n\nm\n\nw\n\ncloses: c", "Waits for 09"}},
		{name: "a text longer than an item's", result: `{"open_items": [{"title": "Too long", "missing": "` + long + `"}]}`,
			want: []string{"Too long\n\n" + long[:len("é")*(item.MaxText-len("Too long\n\n"))]}},
		{name: "two open items with one title", result: `{"open_items": [{"title": "Twice", "why": "a"}, {"title": "Twice", "why": "b"}]}`,
			want: []string{"Twice\n\na"}},
		{name: "no open items", result: `{"outcome": "complete"}`},
		{name: "an empty list of open items", result: `{"outcome": "complete", "open_items": []}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			parent := f.planned(t)

			// A result handled twice makes each item once.
			for round := 1; round <= 2; round++ {
				if err := f.svc.HandleResult(ctx, parent.Number, []byte(tc.result)); err != nil {
					t.Fatalf("HandleResult, round %d: %v", round, err)
				}
				kids := f.children(t, parent.Number)
				var texts []string
				for _, kid := range kids {
					texts = append(texts, kid.Source.Text)
					if kid.Kind != item.KindDefect || kid.State != item.StateNew || kid.Parent != parent.Number {
						t.Errorf("round %d: the linked item %d is a %s in %s with the parent %d, want a defect in new of item %d",
							round, kid.Number, kid.Kind, kid.State, kid.Parent, parent.Number)
					}
				}
				if !reflect.DeepEqual(texts, tc.want) {
					t.Fatalf("round %d: the linked items' texts are %s, want %s", round, brief(texts), brief(tc.want))
				}
				if n := len(f.entries(t, parent.Number, "linked_item")); n != len(tc.want) {
					t.Errorf("round %d: the parent's thread has %d linked_item entries, want %d", round, n, len(tc.want))
				}
			}
			if asked := f.sessions.Asked(); len(asked) != 0 {
				t.Errorf("%d sessions were asked for, want none for a linked item", len(asked))
			}
		})
	}
}

func TestStep_TakesARefusalToSetTheChangeOpenToThePersonOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it := f.planned(t)
	rec := f.drafted(t, it.Number, implemented(t, greeting.Finished()))
	f.move(t, it.Number, item.StateImplementing)
	f.hub.SetError(hubtest.RouteSetChange, &hubtest.ErrorAnswer{Status: http.StatusBadRequest, Name: "validation_error", Message: "intent is empty"})

	// The scheduler calls no step of an item with an open decision; a step
	// called all the same sends nothing.
	for range 3 {
		f.step(t, it.Number)
	}

	if sent := f.hub.Sent(http.MethodPatch, fmt.Sprintf("/changes/%d", rec.Change)); len(sent) != 1 {
		t.Errorf("the hub was asked %d times to set the change open, want once: its answer will not change", len(sent))
	}
	failures, opened := f.sessions.Recorded()
	if len(failures) != 0 || len(opened) != 1 || len(opened[0].Reasons) != 1 || !strings.Contains(opened[0].Reasons[0], "400 validation_error") {
		t.Fatalf("the scheduler was given the failures %+v and the decisions %+v, want one decision whose reason names 400 validation_error",
			failures, opened)
	}
	if open := f.decisions(t, it.Number); len(open) != 1 || open[0].Kind != sched.KindSessionFailed {
		t.Errorf("the item's open decisions are %+v, want one session_failed", open)
	}
	if asked := f.sessions.Asked(); len(asked) != 0 {
		t.Errorf("%d sessions were asked for, want none while the change is a draft", len(asked))
	}
}
