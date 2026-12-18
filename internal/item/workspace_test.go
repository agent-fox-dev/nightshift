package item_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sync"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/stats/statstest"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

func TestRemoveWorkspace_IsRefusedWhileAnItemIsOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wf := newWorkspaceFixture(t)
	for _, state := range []string{"done", "ready", "abandoned", "landing"} {
		wf.in(t, state)
	}
	items, threads, _ := wf.stored(t)
	const want = "workspace demo has open work items: 2 (ready), 4 (landing)"

	err := wf.items.RemoveGuard(ctx, "demo")

	if err == nil || err.Error() != want {
		t.Fatalf("RemoveGuard(demo) = %v, want %q", err, want)
	}
	a := wf.do(http.MethodDelete, "/api/v1/workspaces/demo")
	if a.status != http.StatusConflict || a.body["error_type"] != "conflict" || a.body["message"] != want {
		t.Errorf("DELETE /api/v1/workspaces/demo answered %d %s, want 409 conflict %q", a.status, a.raw, want)
	}
	if _, err := wf.workspaces.Get(ctx, "demo"); err != nil {
		t.Errorf("the refused removal removed the workspace: %v", err)
	}
	if i, th, _ := wf.stored(t); i != items || th != threads {
		t.Errorf("the store holds %d items and %d threads, want %d and %d", i, th, items, threads)
	}
	if err := wf.items.RemoveGuard(ctx, "other"); err != nil {
		t.Errorf("RemoveGuard(other), a workspace without items, = %v, want nil", err)
	}
	for _, n := range []int64{2, 4} {
		if _, err := wf.items.Abandon(ctx, n, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := wf.items.RemoveGuard(ctx, "demo"); err != nil {
		t.Errorf("RemoveGuard(demo) with every item finished = %v, want nil", err)
	}
}

func TestRemoveWorkspace_RemovesItsItemsAndThreads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wf := newWorkspaceFixture(t)
	done := wf.in(t, "done")
	abandoned := wf.in(t, "abandoned")
	ws, err := wf.inbox.WorkspaceThread(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	wf.open(t, ws.ID, "Push again?")
	kept := wf.create(t, "other", "Fix the greeting")
	wf.walk(t, kept.Number, "ready")
	keptDecision := wf.open(t, kept.Thread, "Plan it?")
	brief, err := wf.inbox.BriefThread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keptItem := wf.do(http.MethodGet, itemPath(kept.Number)).raw
	keptEntries := wf.entries(t, kept.Thread)
	removed := []int64{done.Thread, abandoned.Thread, ws.ID}
	asked := len(wf.hub.Requests())
	seq := wf.log.Newest()

	a := wf.do(http.MethodDelete, "/api/v1/workspaces/demo")

	if a.status != http.StatusNoContent {
		t.Fatalf("DELETE /api/v1/workspaces/demo answered %d %s, want 204", a.status, a.raw)
	}
	for _, path := range []string{itemPath(done.Number), itemPath(abandoned.Number), "/api/v1/items?workspace=demo",
		threadPath(removed[0]), threadPath(removed[1]), threadPath(removed[2])} {
		if a := wf.do(http.MethodGet, path); a.status != http.StatusNotFound {
			t.Errorf("GET %s answered %d %s, want 404", path, a.status, a.raw)
		}
	}
	events, err := wf.log.After(ctx, seq)
	if err != nil {
		t.Fatal(err)
	}
	var gone []int64
	for _, ev := range events {
		if ev.Type != "thread.removed" {
			continue
		}
		var data map[string]int64
		json.Unmarshal(ev.Data, &data)
		gone = append(gone, data["thread"])
	}
	if !sameSet(gone, removed) {
		t.Errorf("thread.removed was appended for the threads %v, want %v", gone, removed)
	}
	decisions, _ := wf.do(http.MethodGet, "/api/v1/decisions?state=all").body["items"].([]any)
	if len(decisions) != 1 || decisions[0].(map[string]any)["id"] != float64(keptDecision.ID) {
		t.Errorf("GET /api/v1/decisions?state=all answered %v, want only the decision of the other workspace", decisions)
	}
	if got := wf.do(http.MethodGet, itemPath(kept.Number)).raw; got != keptItem {
		t.Errorf("the other workspace's item reads\n%s\nwant\n%s", got, keptItem)
	}
	if got := wf.entries(t, kept.Thread); !reflect.DeepEqual(got, keptEntries) {
		t.Errorf("the other workspace's thread holds %+v, want %+v", got, keptEntries)
	}
	if _, err := wf.inbox.Thread(ctx, brief.ID); err != nil {
		t.Errorf("the brief thread is gone: %v", err)
	}
	if next := wf.create(t, "other", "Add a farewell"); next.Number != 4 {
		t.Errorf("the next item has the number %d, want 4", next.Number)
	}
	if n := len(wf.hub.Requests()) - asked; n != 0 {
		t.Errorf("the hub saw %d requests during the removal, want none", n)
	}
}

func TestWorkspaceObject_CountsTheOpenItems(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wf := newWorkspaceFixture(t)
	for _, state := range []string{"ready", "ready", "landing", "done"} {
		wf.in(t, state)
	}
	wf.walk(t, wf.create(t, "other", "Fix the greeting").Number, "abandoned")
	want := map[string]map[string]any{"demo": {"ready": 2.0, "landing": 1.0}, "other": {}}

	for slug, counts := range map[string]map[string]int{"demo": {"ready": 2, "landing": 1}, "other": {}} {
		if got, err := wf.items.OpenCounts(ctx, slug); err != nil || !reflect.DeepEqual(got, counts) {
			t.Errorf("OpenCounts(%s) = %v, %v, want %v", slug, got, err, counts)
		}
	}
	list := wf.do(http.MethodGet, "/api/v1/workspaces")
	var answered struct {
		Workspaces []struct {
			Slug  string         `json:"slug"`
			Items map[string]any `json:"items"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal([]byte(list.raw), &answered); err != nil || len(answered.Workspaces) != 2 {
		t.Fatalf("GET /api/v1/workspaces answered %d %s", list.status, list.raw)
	}
	for _, w := range answered.Workspaces {
		if w.Items == nil || !reflect.DeepEqual(w.Items, want[w.Slug]) {
			t.Errorf("GET /api/v1/workspaces answered %s with the items %v, want %v", w.Slug, w.Items, want[w.Slug])
		}
	}
	if got := wf.do(http.MethodGet, "/api/v1/workspaces/demo").body["items"]; !reflect.DeepEqual(got, any(want["demo"])) {
		t.Errorf("GET /api/v1/workspaces/demo answered the items %v, want %v", got, want["demo"])
	}
}

// removedOnFirstRead is a workspace source holding demo until its first
// read of demo, at which demo is removed as workspace remove removes it:
// the read answers that demo is registered, and the removal hook runs
// before the read returns.
type removedOnFirstRead struct {
	mu      sync.Mutex
	removed bool
	remove  func()
}

func (r *removedOnFirstRead) Get(_ context.Context, slug string) (workspace.Workspace, error) {
	r.mu.Lock()
	first := !r.removed && slug == "demo"
	gone := r.removed && slug == "demo"
	r.removed = r.removed || first
	r.mu.Unlock()
	if gone || (slug != "demo" && slug != "other") {
		return workspace.Workspace{}, fmt.Errorf("workspace %s: %w", slug, workspace.ErrNotFound)
	}
	if first {
		r.remove()
	}
	return workspace.Workspace{Slug: slug}, nil
}

func (r *removedOnFirstRead) List(context.Context) ([]workspace.Workspace, error) {
	return []workspace.Workspace{{Slug: "other"}}, nil
}

func TestCreate_RefusesAnItemOfAWorkspaceRemovedMeanwhile(t *testing.T) {
	t.Parallel()
	ws := &removedOnFirstRead{}
	f := buildFixture(t, storetest.Open(t), statstest.NewClock(t0), ws)
	ws.remove = func() {
		if err := f.items.RemoveWorkspace(context.Background(), "demo"); err != nil {
			t.Errorf("RemoveWorkspace: %v", err)
		}
	}

	_, err := f.items.Create(context.Background(), item.NewItem{Workspace: "demo", Text: "Add x"})

	if !errors.Is(err, item.ErrNotFound) {
		t.Errorf("Create in a workspace removed meanwhile = %v, want ErrNotFound", err)
	}
	if items, threads, _ := f.stored(t); items != 0 || threads != 0 {
		t.Errorf("the store holds %d items and %d threads, want none of a removed workspace", items, threads)
	}
}
