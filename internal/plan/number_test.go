package plan_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/item"
)

func TestNumber_IsOneAboveTheDefaultBranchAndTheOpenItemsOfTheWorkspace(t *testing.T) {
	t.Parallel()
	// holder is another item that got its number before the item asked
	// about: in workspace, while the default branch held specs, then moved
	// through walk.
	type holder struct {
		workspace string
		specs     []string
		want      string
		walk      []string
	}
	upTo04 := []string{"01_a", "02_b", "04_d"}
	tests := []struct {
		name    string
		holders []holder
		// specs are the directories of the default branch when the item
		// asks.
		specs []string
		want  string
	}{
		{name: "no .specs", want: "01"},
		{name: "the highest package", specs: []string{"01_a", "04_b"}, want: "05"},
		{name: "an archived package above", specs: []string{"03_a", "archive/09_old"}, want: "10"},
		{name: "an archive alone", specs: []string{"archive/02_old"}, want: "03"},
		{name: "a directory that holds no package", specs: []string{"02_a", "06_broken/"}, want: "07"},
		{name: "a directory that is no package's", specs: []string{"02_a", "notes/"}, want: "03"},
		{
			name:    "an item in planning holds the next number",
			holders: []holder{{workspace: "demo", specs: upTo04, want: "05"}},
			specs:   upTo04, want: "06",
		},
		{
			name:    "an abandoned item's number is free",
			holders: []holder{{workspace: "demo", specs: upTo04, want: "05", walk: []string{item.StateAbandoned}}},
			specs:   upTo04, want: "05",
		},
		{
			name:    "a done item's number is free when its package is not on the branch",
			holders: []holder{{workspace: "demo", specs: upTo04, want: "05", walk: toDone}},
			specs:   upTo04, want: "05",
		},
		{name: "past two digits", specs: []string{"98_a", "99_b"}, want: "100"},
		{
			name:    "another workspace's numbers do not count",
			holders: []holder{{workspace: "other", specs: []string{"19_s"}, want: "20"}},
			specs:   upTo04, want: "05",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			for _, h := range tt.holders {
				held := f.text(t, h.workspace, item.KindChangeRequest)
				f.walk(t, held.Number, item.StatePlanning)
				f.setSpecs(t, h.specs...)
				if got := f.number(t, held.Number); got != h.want {
					t.Fatalf("the item before got the number %q, want %q", got, h.want)
				}
				f.walk(t, held.Number, h.walk...)
			}
			it := f.text(t, "demo", item.KindDefect)
			f.walk(t, it.Number, item.StatePlanning)
			f.setSpecs(t, tt.specs...)
			reads := f.tree.count()

			got := f.number(t, it.Number)

			if got != tt.want {
				t.Errorf("Number = %q, want %q", got, tt.want)
			}
			if n := f.tree.count() - reads; n != 1 {
				t.Errorf("the default branch was read %d times for the number, want once", n)
			}
			// What the branch holds later does not change a number given.
			f.setSpecs(t, "50_later")
			if again := f.number(t, it.Number); again != got {
				t.Errorf("the second Number = %q, want the stored %q", again, got)
			}
			if n := f.tree.count() - reads; n != 1 {
				t.Errorf("the default branch was read %d times by two calls, want once", n)
			}
			if p := f.stored(t, it.Number); p.Number != got {
				t.Errorf("the stored plan holds the number %q, want %q", p.Number, got)
			}
		})
	}
}

func TestNumber_GivesItemsThatAskAtOnceDifferentNumbers(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.setSpecs(t, "01_a", "04_b")
	const n = 8
	var items []int64
	for range n {
		it := f.text(t, "demo", item.KindChangeRequest)
		f.walk(t, it.Number, item.StatePlanning)
		items = append(items, it.Number)
	}

	got := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, number := range items {
		wg.Go(func() { got[i], errs[i] = f.svc.Number(context.Background(), number) })
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("Number(%d): %v", items[i], err)
		}
	}
	slices.Sort(got)
	if want := []string{"05", "06", "07", "08", "09", "10", "11", "12"}; !slices.Equal(got, want) {
		t.Errorf("the eight items got the numbers %q, want %q", got, want)
	}
}

func TestNumber_ReadsTheDefaultBranchThroughTheItemsOwnCloneOfItsFork(t *testing.T) {
	t.Parallel()
	clones := filepath.Join(t.TempDir(), "clones")
	f := newFixture(t, throughTheHub(clones))
	head := f.repo.AddCommit(t, map[string]string{".specs/03_sorting/prd.md": "# Sorting\n", ".specs/archive/06_old/prd.md": "# Old\n"}, "Add packages")
	it := f.text(t, "demo", item.KindChangeRequest)
	f.walk(t, it.Number, item.StatePlanning)

	got := f.number(t, it.Number)

	if got != "07" {
		t.Errorf("Number = %q, want 07, one above the archived package of the default branch", got)
	}
	fork := fmt.Sprintf("demo--i%d", it.Number)
	clone := filepath.Join(clones, fork+".plan")
	if _, err := os.Stat(filepath.Join(clone, ".specs", "03_sorting", "prd.md")); err != nil {
		t.Errorf("the item's clone %s does not hold the default branch at %s: %v", clone, head, err)
	}
	var fetched int
	for _, fetch := range f.hub.Fetches() {
		if fetch.Repository != "/git/acme/"+fork+".git" {
			t.Errorf("git fetched %s, want the item's fork alone", fetch.Repository)
		}
		for _, req := range fetch.Requests {
			fetched++
			if req.Basic == "" || req.Basic == f.worker {
				t.Errorf("git sent %s %s with the credential %q, want a token of the fetch's own, not the worker token", req.Method, req.Path, req.Basic)
			}
		}
	}
	if fetched == 0 {
		t.Error("the hub saw no git request, want the fork fetched")
	}
	for _, tok := range f.hub.MintedTokens() {
		if !tok.Revoked {
			t.Errorf("the token %+v is still valid after the fetch, want it revoked", tok)
		}
	}
}
