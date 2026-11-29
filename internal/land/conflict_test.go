package land_test

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
)

// conflictAnswer is a land answer of the hub that the commit commit did
// not apply onto the target head target, in the files, which the landed
// changes touched.
func conflictAnswer(target, commit string, files []hubtest.ConflictFile, landed ...hubtest.LandedChange) hubtest.LandAnswer {
	return hubtest.LandAnswer{
		Status: http.StatusConflict, Name: "land_conflict", Message: "a commit did not apply",
		Attempt: &hubtest.Attempt{Status: "conflict", Conflict: &hubtest.ConflictReport{
			TargetSHA: target, CommitSHA: commit, Files: files, LandedChanges: landed,
		}},
	}
}

// conflictIn is a land answer of a conflict in the file path, of the kind
// content, with the commit commit.
func conflictIn(commit, path string) hubtest.LandAnswer {
	return conflictAnswer(localSHA, commit, []hubtest.ConflictFile{{Path: path, Kind: "content"}})
}

// conflictsOf is the open conflict decisions of the item n.
func (f *fixture) conflictsOf(t *testing.T, n int64) []inbox.Decision {
	t.Helper()
	open, err := f.inbox.OpenDecisions(context.Background(), n)
	if err != nil {
		t.Fatalf("the open decisions of item %d: %v", n, err)
	}
	var out []inbox.Decision
	for _, d := range open {
		if d.Kind == land.KindConflict {
			out = append(out, d)
		}
	}
	return out
}

// reland gives the item n, which a rework sent back, what the
// implementation does before it is landing again: a new version of its
// change with nightshift-gate and nightshift-review passed on it. It
// returns the version.
func (f *fixture) reland(t *testing.T, n int64) int {
	t.Helper()
	ctx := context.Background()
	if f.get(t, n).State == item.StateLanding {
		// The stand-in's Rework moves nothing; the real one moves the item
		// to implementing.
		if _, err := f.items.Transition(ctx, n, item.StateImplementing, "rework"); err != nil {
			t.Fatal(err)
		}
	}
	for _, to := range []string{item.StateReviewing, item.StateLanding} {
		if _, err := f.items.Transition(ctx, n, to, ""); err != nil {
			t.Fatalf("moving item %d to %s: %v", n, to, err)
		}
	}
	rec, err := f.changes.Get(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	f.hub.Repository("acme", rec.Fork).AddCommitTo(t, rec.Branch,
		map[string]string{fmt.Sprintf("rework%d.go", time.Now().UnixNano()): "package main\n"}, "Rework")
	ch, err := f.client.Change(ctx, rec.Workspace, rec.Change)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []string{"nightshift-gate", "nightshift-review"} {
		if err := f.client.ReportCheck(ctx, rec.Workspace, rec.Change, check, hub.CheckPassed, ch.Version, ""); err != nil {
			t.Fatalf("reporting %s: %v", check, err)
		}
	}
	return ch.Version
}

// askConflict gives an item of demo in landing whose land conflicted
// twice in a row, and returns it with the conflict decision its step
// opened.
func (f *fixture) askConflict(t *testing.T) (int64, inbox.Decision) {
	t.Helper()
	n := f.landingItem(t, "demo").Number
	f.hub.ScriptLand("demo", f.change(t, n), conflictIn(originSHA, "greet.go"))
	f.step(t, n)
	f.reland(t, n)
	f.hub.ScriptLand("demo", f.change(t, n), conflictIn(originSHA, "greet.go"))
	f.step(t, n)
	open := f.conflictsOf(t, n)
	if len(open) != 1 {
		t.Fatalf("after two conflicts the open conflict decisions of item %d are %+v, want one", n, open)
	}
	return n, open[0]
}

func TestStep_SendsAFirstConflictBackToTheImplementer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	n := f.landingItem(t, "demo").Number
	f.hub.ScriptLand("demo", f.change(t, n), conflictAnswer(localSHA, originSHA, []hubtest.ConflictFile{
		{Path: "api/handler.go", Kind: "content", LandedBy: []int64{5}},
		{Path: "go.sum", Kind: "add_add"},
	}, hubtest.LandedChange{Number: 5, Title: "Add health route", LandedSHA: landedSHA}))

	f.step(t, n)
	reworks := f.impl.reworks()
	if len(reworks) != 1 || len(reworks[0]) != 1 {
		t.Fatalf("the reworks are %+v, want one with one finding", reworks)
	}
	if c := f.impl.called(); !slices.Contains(c, call{Fn: "Rework", Item: n}) {
		t.Errorf("Rework was not called for item %d: %+v", n, c)
	}
	finding := reworks[0][0]
	if finding.ID != "conflict-2" || finding.Source != impl.SourceConflict || !finding.Binding {
		t.Errorf("the finding is %+v, want the binding finding conflict-2 of the source %s", finding, impl.SourceConflict)
	}
	for _, want := range []string{localSHA, originSHA, "api/handler.go (content)", "go.sum (add_add)", "#5 Add health route"} {
		if !strings.Contains(finding.Text, want) {
			t.Errorf("the finding's text\n%s\nholds no %q", finding.Text, want)
		}
	}
	if got := lastEntry(f.entries(t, n, "land")); got != "land of version 2: conflict in 2 files" {
		t.Errorf("the last land entry is %q, want the conflict of version 2 in 2 files", got)
	}
	if open, err := f.inbox.OpenDecisions(ctx, n); err != nil || len(open) != 0 {
		t.Errorf("the open decisions of the item are %+v (%v), want none", open, err)
	}
	if got := f.landing(t, n).Conflicts; got != 1 {
		t.Errorf("Landing.Conflicts = %d, want 1", got)
	}
}

func TestStep_AsksThePersonAfterASecondConflictInARow(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name    string
		between func(t *testing.T, f *fixture, n int64)
	}{
		{name: "nothing", between: func(*testing.T, *fixture, int64) {}},
		{name: "a land pending on an approval the person gave", between: func(t *testing.T, f *fixture, n int64) {
			f.hub.ScriptLand("demo", f.change(t, n), pendingApproval())
			f.step(t, n)
			f.answer(t, f.approvalOf(t, n), land.OptionApprove)
			if err := f.inbox.Dispatch(context.Background()); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
		}},
		{name: "a land that failed", between: func(t *testing.T, f *fixture, n int64) {
			f.landFails(t, n, 1)
			f.step(t, n)
			f.clock.advance(61 * time.Second)
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			n := f.landingItem(t, "demo").Number
			number := f.change(t, n)
			f.hub.ScriptLand("demo", number, conflictIn(originSHA, "greet.go"))
			f.step(t, n)
			if got := f.reland(t, n); got != 3 {
				t.Fatalf("the reworked version is %d, want 3", got)
			}
			r.between(t, f, n)
			f.hub.ScriptLand("demo", number, conflictAnswer(localSHA, landedSHA, []hubtest.ConflictFile{
				{Path: "api/routes.go", Kind: "modify_delete"},
			}))

			f.step(t, n)
			if got := f.impl.reworks(); len(got) != 1 {
				t.Errorf("the reworks are %+v, want the first conflict's alone", got)
			}
			open := f.conflictsOf(t, n)
			if len(open) != 1 {
				t.Fatalf("the open conflict decisions are %+v, want one", open)
			}
			d := open[0]
			var options []inbox.Option
			for _, o := range d.Options {
				options = append(options, inbox.Option{Key: o.Key, CommentRequired: o.CommentRequired})
			}
			if want := []inbox.Option{{Key: "retry"}, {Key: "abandon"}}; !reflect.DeepEqual(options, want) || d.Recommended != "retry" {
				t.Errorf("the options are %+v recommending %q, want %+v recommending retry", options, d.Recommended, want)
			}
			if want := fmt.Sprintf("Change demo#%d conflicted with the main branch twice in a row. Try once more?", number); d.Question != want {
				t.Errorf("the question is %q, want %q", d.Question, want)
			}
			evidence := ""
			for _, e := range d.Evidence {
				evidence += e.Text + "\n"
			}
			if !strings.Contains(evidence, "api/routes.go (modify_delete)") || !strings.Contains(evidence, landedSHA) {
				t.Errorf("the evidence is %+v, want the second report", d.Evidence)
			}
			if want := fmt.Sprintf("the landing of item %d", n); d.Blocks != want {
				t.Errorf("the decision blocks %q, want %q", d.Blocks, want)
			}
			it := f.get(t, n)
			if it.State != item.StateLanding {
				t.Errorf("the item is %s, want landing", it.State)
			}
			if it.WaitingOn == nil || it.WaitingOn.ID != d.ID {
				t.Errorf("the item waits on %+v, want the decision %d", it.WaitingOn, d.ID)
			}
			rec := f.landing(t, n)
			if rec.Conflicts != 2 || rec.LastConflict == nil || len(rec.LastConflict.Files) != 1 || rec.LastConflict.Files[0].Path != "api/routes.go" {
				t.Errorf("Landing = %d conflicts, the last %+v; want 2 with the second report", rec.Conflicts, rec.LastConflict)
			}
		})
	}
}

func TestRetry_StartsTheImplementerOnceOnTheStoredConflict(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	n, d := f.askConflict(t)
	number := f.change(t, n)
	if got := len(f.impl.reworks()); got != 1 {
		t.Fatalf("before the answer the reworks are %d, want the first conflict's", got)
	}
	// The decision of the second conflict is answered; the stored report
	// is that conflict's.
	answered := f.answer(t, d, "retry")
	retry := f.impl.handler(t, land.KindConflict, "retry")

	if err := retry(ctx, answered); err != nil {
		t.Fatalf("the handler of retry: %v", err)
	}
	reworks := f.impl.reworks()
	if len(reworks) != 2 || len(reworks[1]) != 1 {
		t.Fatalf("the reworks are %+v, want a second with one finding", reworks)
	}
	if got := reworks[1][0]; got.ID != "conflict-3" || got.Source != impl.SourceConflict || !got.Binding || !strings.Contains(got.Text, originSHA) {
		t.Errorf("the retry's finding is %+v, want the binding conflict-3 with the commit %s of the second report", got, originSHA)
	}
	if got := f.landing(t, n).Conflicts; got != 0 {
		t.Errorf("after retry Landing.Conflicts = %d, want 0", got)
	}
	if err := retry(ctx, answered); err != nil {
		t.Fatalf("the handler called again: %v", err)
	}
	if got := len(f.impl.reworks()); got != 2 {
		t.Errorf("after a second call the reworks are %d, want 2", got)
	}

	f.reland(t, n)
	f.hub.ScriptLand("demo", number, conflictAnswer(localSHA, landedSHA, []hubtest.ConflictFile{{Path: "api/routes.go", Kind: "content"}}))
	f.step(t, n)
	if got := len(f.impl.reworks()); got != 3 {
		t.Errorf("the next conflict started %d reworks in all, want 3", got)
	}
	if open := f.conflictsOf(t, n); len(open) != 0 {
		t.Errorf("the next conflict opened %+v, want no decision", open)
	}
	f.reland(t, n)
	f.hub.ScriptLand("demo", number, conflictIn(originSHA, "greet.go"))
	f.step(t, n)
	if open := f.conflictsOf(t, n); len(open) != 1 || open[0].ID == d.ID {
		t.Errorf("the conflict after it opened %+v, want a new conflict decision", open)
	}
	if got := len(f.impl.reworks()); got != 3 {
		t.Errorf("the conflict after it started %d reworks in all, want 3", got)
	}
}

func TestStep_LandsNothingWhileTheAnswerToTheConflictIsNotCarriedOut(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		option string
		// conflicts is whether the hub answers the next land with a
		// conflict again; otherwise it lands the version.
		conflicts bool
		// lands is how many more land requests the step after the
		// answer's carrying out sends.
		lands int
		state string
	}{
		{option: land.OptionRetry, conflicts: true, lands: 1, state: item.StateLanding},
		{option: land.OptionAbandon, lands: 0, state: item.StateAbandoned},
	} {
		t.Run(r.option, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			n, d := f.askConflict(t)
			before := f.lands(t, n)
			if r.conflicts {
				f.hub.ScriptLand("demo", f.change(t, n), conflictIn(originSHA, "greet.go"))
			}
			answered := f.answer(t, d, r.option)

			// The scheduler calls the step as soon as the decision is
			// answered, which may be before the inbox carries the answer
			// out.
			f.step(t, n)
			if got := f.lands(t, n); got != before {
				t.Errorf("the hub saw %d land requests, want the %d before the answer", got, before)
			}
			if open := f.conflictsOf(t, n); len(open) != 0 {
				t.Errorf("the step opened %+v, want no conflict decision", open)
			}
			if got := f.landing(t, n).Conflicts; got != 2 {
				t.Errorf("Landing.Conflicts = %d, want the 2 the decision was opened for", got)
			}
			if it := f.get(t, n); it.State != item.StateLanding || it.WaitingOn != nil {
				t.Errorf("the item is %s waiting on %+v, want it landing and waiting on no decision", it.State, it.WaitingOn)
			}

			if err := f.impl.handler(t, land.KindConflict, r.option)(ctx, answered); err != nil {
				t.Fatalf("the handler of %s: %v", r.option, err)
			}
			f.step(t, n)
			if got := f.lands(t, n); got != before+r.lands {
				t.Errorf("once the answer was carried out the hub saw %d land requests, want %d", got, before+r.lands)
			}
			if got := f.get(t, n).State; got != r.state {
				t.Errorf("the item is %s, want %s", got, r.state)
			}
		})
	}
}
