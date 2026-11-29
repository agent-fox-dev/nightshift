package hubtest

import "testing"

// ExpireFork removes the task fork slug as the hub does at the end of a
// fork's lifetime: the fork and its repository are gone, so that its
// routes and its git endpoint answer 404, and its changes that were a
// draft or open are abandoned. The head of every version of those changes
// stays in the parent's repository, where a version is read from then.
func (h *Hub) ExpireFork(t testing.TB, slug string) {
	t.Helper()
	h.mu.Lock()
	fork, ok := h.workspaces[slug]
	if !ok || fork.Kind != "fork" {
		h.mu.Unlock()
		t.Fatalf("hubtest: the hub holds no fork %s", slug)
	}
	org, parent := fork.OrgSlug, fork.Parent
	var target Workspace
	if ws, known := h.workspaces[parent]; known {
		target = cloneWorkspace(*ws)
	}
	var numbers []int64
	for _, c := range h.changes[parent] {
		if c.Source.WorkspaceSlug == slug && (c.State == "draft" || c.State == "open") {
			numbers = append(numbers, c.Number)
		}
	}
	h.mu.Unlock()
	// The versions are kept while the fork's repository is still there.
	for _, number := range numbers {
		if err := h.keepVersions(target, number); err != nil {
			t.Fatalf("hubtest: keeping the versions of the change %d of %s: %v", number, parent, err)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, number := range numbers {
		if c := h.changeOf(parent, number); c != nil {
			c.State, c.AbandonReason = "abandoned", "fork expired"
		}
	}
	delete(h.workspaces, slug)
	delete(h.repos, "/git/"+org+"/"+slug+".git")
}
