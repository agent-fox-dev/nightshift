package change_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

func TestEnsureFork_CreatesTheForkOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()

	rec, err := f.svc.EnsureFork(ctx, 7)

	want := change.Record{Item: 7, Workspace: "demo", Fork: "demo--i7", GitURL: f.forkURL("demo--i7"), Branch: "item-7", Generation: 1}
	if err != nil || rec != want {
		t.Fatalf("EnsureFork(7) = %+v, %v; want %+v", rec, err, want)
	}
	posts := f.hub.Sent(http.MethodPost, "/workspaces/demo/forks")
	if len(posts) != 1 {
		t.Fatalf("the hub saw %d requests to create a fork, want 1", len(posts))
	}
	wantBody := map[string]any{"name": "i7", "auto_change": false, "purpose": "nightshift item 7: " + titleOf(7)}
	if got := posts[0].JSON(t); !reflect.DeepEqual(got, wantBody) || posts[0].Bearer != f.worker {
		t.Errorf("the fork was created with %v bearing %q, want %v bearing the worker token", got, posts[0].Bearer, wantBody)
	}
	if fork, ok := f.hub.Fork("demo--i7"); !ok || fork.Parent != "demo" || fork.AutoChange {
		t.Errorf("the hub's fork is %+v (%v), want a fork of demo that opens no change by itself", fork, ok)
	}
	if got := f.hub.Ref("demo--i7", "main"); got != f.repo.Head(t) {
		t.Errorf("the fork's main is at %q, want the workspace's head %q", got, f.repo.Head(t))
	}
	if kind, text := f.lastEntry(t, 7); kind != "fork_created" || text != "task fork demo--i7 created" {
		t.Errorf("the thread's last entry is %s %q, want fork_created \"task fork demo--i7 created\"", kind, text)
	}
	if f.unread(t, 7) {
		t.Error("the fork's entry marked the thread unread")
	}

	requests := len(f.hub.Requests())
	again, err := f.svc.EnsureFork(ctx, 7)
	if err != nil || again != rec {
		t.Errorf("a second EnsureFork(7) = %+v, %v; want the stored record %+v", again, err, rec)
	}
	if n := len(f.hub.Requests()); n != requests {
		t.Errorf("the second EnsureFork sent %d requests, want none", n-requests)
	}
	if got, err := f.svc.Get(ctx, 7); err != nil || got != rec {
		t.Errorf("Get(7) = %+v, %v; want %+v", got, err, rec)
	}
	if _, err := f.svc.Get(ctx, 8); !errors.Is(err, change.ErrNotFound) {
		t.Errorf("Get of an item without a fork = %v, want ErrNotFound", err)
	}
}

func TestEnsureFork_TakesAForkTheHubAlreadyHoldsAsTheItems(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	// A daemon that died between the hub's answer and its own store left
	// the fork behind.
	if _, err := f.client.CreateFork(ctx, "demo", "i9", "left behind"); err != nil {
		t.Fatalf("CreateFork: %v", err)
	}
	entries := len(f.entries(t, 9))

	rec, err := f.svc.EnsureFork(ctx, 9)

	want := change.Record{Item: 9, Workspace: "demo", Fork: "demo--i9", GitURL: f.forkURL("demo--i9"), Branch: "item-9", Generation: 1}
	if err != nil || rec != want {
		t.Fatalf("EnsureFork(9) = %+v, %v; want %+v", rec, err, want)
	}
	if posts := f.hub.Sent(http.MethodPost, "/workspaces/demo/forks"); len(posts) != 2 || posts[1].ErrorType != "conflict" {
		t.Errorf("the requests to create a fork are %+v, want the second answered 409 conflict", posts)
	}
	if gets := f.hub.Sent(http.MethodGet, "/workspaces/demo--i9"); len(gets) != 1 || gets[0].Bearer != f.worker {
		t.Errorf("the hub saw %d reads of the fork's workspace, want 1 with the worker token", len(gets))
	}
	if got, err := f.svc.Get(ctx, 9); err != nil || got != rec {
		t.Errorf("Get(9) = %+v, %v; want %+v", got, err, rec)
	}
	if kind, _ := f.lastEntry(t, 9); kind != "fork_created" || len(f.entries(t, 9)) != entries+1 {
		t.Errorf("the thread got %d entries, the last of the kind %s; want one fork_created", len(f.entries(t, 9))-entries, kind)
	}
}

func TestForget_TheNextForkIsOfTheNextGeneration(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.draft(t, 7)

	for g := 2; g <= 3; g++ {
		requests := len(f.hub.Requests())
		if err := f.svc.Forget(ctx, 7); err != nil {
			t.Fatalf("Forget(7): %v", err)
		}
		if n := len(f.hub.Requests()); n != requests {
			t.Errorf("Forget sent %d requests, want none", n-requests)
		}
		if _, err := f.svc.Get(ctx, 7); !errors.Is(err, change.ErrNotFound) {
			t.Errorf("Get after Forget = %v, want ErrNotFound", err)
		}

		rec, err := f.svc.EnsureFork(ctx, 7)

		slug := fmt.Sprintf("demo--i7-%d", g)
		want := change.Record{Item: 7, Workspace: "demo", Fork: slug, GitURL: f.forkURL(slug), Branch: "item-7", Generation: g}
		if err != nil || rec != want {
			t.Fatalf("EnsureFork after %d forks = %+v, %v; want %+v", g-1, rec, err, want)
		}
	}
	if err := f.svc.Forget(ctx, 99); err != nil {
		t.Errorf("Forget of an item without a fork = %v, want nil", err)
	}
}

func TestHead_ReadsTheItemsBranchOnTheFork(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// forked and pushed say whether the item has a fork, and its branch
		// a commit.
		forked, pushed bool
		want           error
	}{
		{name: "a pushed branch", forked: true, pushed: true},
		{name: "no such branch", forked: true, want: change.ErrNoBranch},
		{name: "an item without a fork", want: change.ErrNotFound},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			wantSHA := ""
			if r.forked {
				rec := f.fork(t, 7)
				if r.pushed {
					wantSHA = f.push(t, rec)
				}
			}
			requests := len(f.hub.Requests())

			sha, err := f.svc.Head(context.Background(), 7)

			if sha != wantSHA || !errors.Is(err, r.want) {
				t.Errorf("Head(7) = %q, %v; want %q, %v", sha, err, wantSHA, r.want)
			}
			gets := f.hub.Sent(http.MethodGet, "/workspaces/demo--i7/scm/refs/item-7")
			switch {
			case !r.forked && len(f.hub.Requests()) != requests:
				t.Errorf("Head of an item without a fork sent %d requests, want none", len(f.hub.Requests())-requests)
			case r.forked && (len(gets) != 1 || gets[0].Bearer != f.worker):
				t.Errorf("the hub saw %d reads of the branch on the fork, want 1 with the worker token", len(gets))
			}
		})
	}
}

func TestOpenDraft_OpensTheItemsDraftChangeOnce(t *testing.T) {
	t.Parallel()
	for _, sessionID := range []string{"sess-1", ""} {
		t.Run("session "+sessionID, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			head := f.push(t, f.fork(t, 7))

			rec, err := f.svc.OpenDraft(ctx, 7, strings.Repeat("t", 250), "Because y", sessionID)

			if err != nil {
				t.Fatalf("OpenDraft(7): %v", err)
			}
			c, ok := f.hub.Change("demo", rec.Change)
			if !ok || c.State != "draft" || c.Source != (hubtest.ChangeSource{WorkspaceSlug: "demo--i7", Branch: "item-7"}) ||
				c.Title != strings.Repeat("t", 200) || c.Intent != "Because y" || c.SessionID != sessionID || c.HeadSHA != head {
				t.Errorf("the hub's change is %+v (%v), want a draft of item-7 of demo--i7 with the title cut to 200", c, ok)
			}
			url := fmt.Sprintf("%s/api/v1/workspaces/demo/changes/%d", f.hub.URL(), rec.Change)
			if rec.ChangeRef != c.Ref || rec.ChangeRef == "" || rec.ChangeURL != url {
				t.Errorf("the record names the change %q at %q, want %q at %q", rec.ChangeRef, rec.ChangeURL, c.Ref, url)
			}
			posts := f.hub.Sent(http.MethodPost, "/workspaces/demo/changes")
			if len(posts) != 1 || posts[0].Bearer != f.worker {
				t.Fatalf("the hub saw %d requests to open a change, want 1 with the worker token", len(posts))
			}
			wantBody := map[string]any{
				"source": map[string]any{"workspace_slug": "demo--i7", "branch": "item-7"},
				"title":  strings.Repeat("t", 200), "intent": "Because y", "draft": true,
			}
			if sessionID != "" {
				wantBody["session_id"] = sessionID
			}
			if got := posts[0].JSON(t); !reflect.DeepEqual(got, wantBody) {
				t.Errorf("the change was opened with %v, want %v", got, wantBody)
			}
			if kind, text := f.lastEntry(t, 7); kind != "change_opened" || text != "draft change "+c.Ref+" opened: "+url {
				t.Errorf("the thread's last entry is %s %q, want change_opened naming %s and %s", kind, text, c.Ref, url)
			}
			if f.unread(t, 7) {
				t.Error("the change's entry marked the thread unread")
			}

			entries, requests := len(f.entries(t, 7)), len(f.hub.Requests())
			again, err := f.svc.OpenDraft(ctx, 7, "another title", "another intent", "sess-2")
			if err != nil || again != rec {
				t.Errorf("a second OpenDraft(7) = %+v, %v; want the stored record %+v", again, err, rec)
			}
			if got, err := f.svc.Get(ctx, 7); err != nil || got != rec {
				t.Errorf("Get(7) = %+v, %v; want %+v", got, err, rec)
			}
			if len(f.hub.Requests()) != requests || len(f.entries(t, 7)) != entries {
				t.Errorf("the second OpenDraft sent %d requests and wrote %d entries, want none",
					len(f.hub.Requests())-requests, len(f.entries(t, 7))-entries)
			}
		})
	}
}

func TestOpenDraft_TakesAChangeTheHubAlreadyHoldsAsTheItems(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	// Another item's change comes first, so that the number is not 1.
	f.draft(t, 8)
	fork := f.fork(t, 7)
	f.push(t, fork)
	// A daemon that died between the hub's answer and its own store left
	// the change behind.
	left, err := f.client.OpenChange(ctx, "demo", hub.NewChange{
		Source: hub.ChangeSource{WorkspaceSlug: fork.Fork, Branch: fork.Branch}, Title: "left behind", Draft: true,
	})
	if err != nil {
		t.Fatalf("OpenChange: %v", err)
	}
	entries := len(f.entries(t, 7))

	rec, err := f.svc.OpenDraft(ctx, 7, "Sort the list", "Because y", "")

	if err != nil || rec.Change != left.Number || left.Number != 2 || rec.ChangeRef != "demo#2" {
		t.Fatalf("OpenDraft(7) = %+v, %v; want the change %d the hub holds, demo#2", rec, err, left.Number)
	}
	if posts := f.hub.Sent(http.MethodPost, "/workspaces/demo/changes"); posts[len(posts)-1].ErrorType != "change_exists" {
		t.Errorf("the last request to open a change was answered %q, want change_exists", posts[len(posts)-1].ErrorType)
	}
	if got, err := f.svc.Get(ctx, 7); err != nil || got != rec {
		t.Errorf("Get(7) = %+v, %v; want %+v", got, err, rec)
	}
	if kind, _ := f.lastEntry(t, 7); kind != "change_opened" || len(f.entries(t, 7)) != entries+1 {
		t.Errorf("the thread got %d entries, the last of the kind %s; want one change_opened", len(f.entries(t, 7))-entries, kind)
	}
	if n := len(f.hub.Changes("demo")); n != 2 {
		t.Errorf("the hub holds %d changes of demo, want 2", n)
	}
}

func TestAbandon_AbandonsTheChangeOfAnAbandonedItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	rec := f.draft(t, 7)

	it, err := f.items.Abandon(ctx, 7, "no longer wanted")

	if err != nil || it.State != item.StateAbandoned {
		t.Fatalf("Abandon(7) = %s, %v; want the item abandoned", it.State, err)
	}
	if c, _ := f.hub.Change("demo", rec.Change); c.State != "abandoned" || c.AbandonReason != "no longer wanted" {
		t.Errorf("the hub's change is %s for the reason %q, want abandoned for \"no longer wanted\"", c.State, c.AbandonReason)
	}
	posts := f.hub.Sent(http.MethodPost, fmt.Sprintf("/workspaces/demo/changes/%d/abandon", rec.Change))
	if len(posts) != 1 || posts[0].Bearer != f.worker || !reflect.DeepEqual(posts[0].JSON(t), map[string]any{"reason": "no longer wanted"}) {
		t.Errorf("the abandon requests are %+v, want one with the worker token and the reason alone", posts)
	}
	entries := f.entries(t, 7)
	if !slices.ContainsFunc(entries, func(e inbox.Entry) bool {
		return e.Kind == "change_abandoned" && e.Text == "change "+rec.ChangeRef+" abandoned"
	}) {
		t.Errorf("the thread holds %+v, want an entry change_abandoned naming %s", entries, rec.ChangeRef)
	}
	if slices.ContainsFunc(entries, func(e inbox.Entry) bool { return e.Kind == "abandon_hook_failed" }) {
		t.Errorf("the thread holds a failed abandon hook: %+v", entries)
	}
	if got, err := f.svc.Get(ctx, 7); err != nil || got != rec {
		t.Errorf("Get(7) after the abandon = %+v, %v; want the record kept, %+v", got, err, rec)
	}
}

func TestAbandon_ReturnsNilWhereNoChangeIsOpen(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name  string
		setup func(t *testing.T, f *fixture)
		// sends is whether the hub is asked at all.
		sends bool
	}{
		{name: "a fork and no change", setup: func(t *testing.T, f *fixture) { f.fork(t, 7) }},
		{name: "no fork", setup: func(*testing.T, *fixture) {}},
		{name: "a change the hub holds closed", sends: true, setup: func(t *testing.T, f *fixture) {
			rec := f.draft(t, 7)
			if _, err := f.client.AbandonChange(context.Background(), "demo", rec.Change, "by hand"); err != nil {
				t.Fatalf("AbandonChange: %v", err)
			}
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			r.setup(t, f)
			requests, entries := len(f.hub.Requests()), len(f.entries(t, 7))

			err := f.svc.Abandon(context.Background(), 7, "r")

			if err != nil {
				t.Errorf("Abandon(7) = %v, want nil", err)
			}
			sent := len(f.hub.Requests()) - requests
			if !r.sends && (sent != 0 || len(f.entries(t, 7)) != entries) {
				t.Errorf("Abandon sent %d requests and wrote %d entries, want none", sent, len(f.entries(t, 7))-entries)
			}
			if posts := f.hub.Sent(http.MethodPost, "/abandon"); r.sends && (sent != 1 || posts[len(posts)-1].ErrorType != "change_closed") {
				t.Errorf("Abandon sent %d requests, the abandons being %+v; want one answered change_closed", sent, posts)
			}
			// A change that is closed may have landed: the thread is not
			// told that it was abandoned.
			if got := len(f.entries(t, 7)) - entries; got != 0 {
				t.Errorf("Abandon wrote %d entries, want none", got)
			}
		})
	}
}

func TestService_SendsNothingWhileTheHubIsNotAvailable(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	// Item 7 has a change to abandon and a branch to read, item 8 a fork
	// to open a change from, item 9 nothing.
	drafted := f.draft(t, 7)
	forked := f.fork(t, 8)
	f.push(t, forked)
	f.loseHub(t)
	requests := len(f.hub.Requests())
	entries := len(f.entries(t, 7)) + len(f.entries(t, 8)) + len(f.entries(t, 9))

	_, ensureErr := f.svc.EnsureFork(ctx, 9)
	_, headErr := f.svc.Head(ctx, 7)
	_, openErr := f.svc.OpenDraft(ctx, 8, "t", "i", "")
	abandonErr := f.svc.Abandon(ctx, 7, "r")

	for name, err := range map[string]error{"EnsureFork": ensureErr, "Head": headErr, "OpenDraft": openErr, "Abandon": abandonErr} {
		if !errors.Is(err, change.ErrHubUnavailable) {
			t.Errorf("%s = %v, want ErrHubUnavailable", name, err)
		}
	}
	if n := len(f.hub.Requests()); n != requests {
		t.Errorf("the hub saw %d requests while it was not available, want none", n-requests)
	}
	if n := len(f.entries(t, 7)) + len(f.entries(t, 8)) + len(f.entries(t, 9)); n != entries {
		t.Errorf("the threads got %d entries, want none", n-entries)
	}
	if got, err := f.svc.Get(ctx, 7); err != nil || got != drafted {
		t.Errorf("Get(7) = %+v, %v; want %+v", got, err, drafted)
	}
	if got, err := f.svc.Get(ctx, 8); err != nil || got != forked {
		t.Errorf("Get(8) = %+v, %v; want %+v", got, err, forked)
	}
	if _, err := f.svc.Get(ctx, 9); !errors.Is(err, change.ErrNotFound) {
		t.Errorf("Get(9) = %v, want ErrNotFound", err)
	}
}

func TestService_ReturnsTheHubsErrorAndStoresNothing(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// setup prepares item 7 and scripts the hub; call is what fails.
		setup  func(t *testing.T, f *fixture)
		call   func(f *fixture) error
		status int
		want   string
	}{
		{
			name: "no fork is left to create",
			setup: func(_ *testing.T, f *fixture) {
				f.hub.SetError(hubtest.RouteCreateFork, &hubtest.ErrorAnswer{Status: 429, Name: "fork_limit_reached", Message: "too many forks"})
			},
			call: func(f *fixture) error {
				_, err := f.svc.EnsureFork(context.Background(), 7)
				return err
			},
			status: 429, want: "fork_limit_reached",
		},
		{
			name:  "the fork lacks the branch to open a change from",
			setup: func(t *testing.T, f *fixture) { f.fork(t, 7) },
			call: func(f *fixture) error {
				_, err := f.svc.OpenDraft(context.Background(), 7, "t", "i", "")
				return err
			},
			status: 400, want: "source_not_found",
		},
		{
			name: "the hub fails to read the branch",
			setup: func(t *testing.T, f *fixture) {
				f.fork(t, 7)
				f.hub.SetError(hubtest.RouteRef, &hubtest.ErrorAnswer{Status: 500, Name: "internal", Message: "no"})
			},
			call: func(f *fixture) error {
				_, err := f.svc.Head(context.Background(), 7)
				return err
			},
			status: 500, want: "internal",
		},
		{
			name: "the hub fails to abandon the change",
			setup: func(t *testing.T, f *fixture) {
				f.draft(t, 7)
				f.hub.SetError(hubtest.RouteAbandonChange, &hubtest.ErrorAnswer{Status: 502, Name: "bad_gateway", Message: "no"})
			},
			call:   func(f *fixture) error { return f.svc.Abandon(context.Background(), 7, "r") },
			status: 502, want: "bad_gateway",
		},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			r.setup(t, f)
			before, beforeErr := f.svc.Get(context.Background(), 7)
			entries := len(f.entries(t, 7))

			err := r.call(f)

			var he *hub.Error
			if !errors.As(err, &he) || he.Status != r.status || he.ErrorType != r.want {
				t.Errorf("the call returned %v, want the hub's error %d %s", err, r.status, r.want)
			}
			if errors.Is(err, change.ErrNoBranch) || errors.Is(err, change.ErrNotFound) || errors.Is(err, change.ErrHubUnavailable) {
				t.Errorf("the call returned %v, which is one of the service's own errors", err)
			}
			after, afterErr := f.svc.Get(context.Background(), 7)
			if after != before || errors.Is(afterErr, change.ErrNotFound) != errors.Is(beforeErr, change.ErrNotFound) {
				t.Errorf("the record is %+v (%v) after the call, want it as before: %+v (%v)", after, afterErr, before, beforeErr)
			}
			if n := len(f.entries(t, 7)); n != entries {
				t.Errorf("the thread got %d entries, want none", n-entries)
			}
		})
	}
}

func TestAbandon_AChangeTheHubDoesNotAbandonLeavesTheItemAbandoned(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rec := f.draft(t, 7)
	f.hub.SetError(hubtest.RouteAbandonChange, &hubtest.ErrorAnswer{Status: 502, Name: "bad_gateway", Message: "no"})

	it, err := f.items.Abandon(context.Background(), 7, "r")

	if err != nil || it.State != item.StateAbandoned {
		t.Fatalf("Abandon(7) = %s, %v; want the item abandoned", it.State, err)
	}
	entries := f.entries(t, 7)
	if !slices.ContainsFunc(entries, func(e inbox.Entry) bool {
		return e.Kind == "abandon_hook_failed" && strings.HasPrefix(e.Text, "change: ") && strings.Contains(e.Text, "502")
	}) {
		t.Errorf("the thread holds %+v, want an entry abandon_hook_failed starting \"change: \" with the hub's 502", entries)
	}
	if slices.ContainsFunc(entries, func(e inbox.Entry) bool { return e.Kind == "change_abandoned" }) {
		t.Errorf("the thread says the change was abandoned: %+v", entries)
	}
	if c, _ := f.hub.Change("demo", rec.Change); c.State != "draft" {
		t.Errorf("the hub's change is %s, want it still a draft", c.State)
	}
}
