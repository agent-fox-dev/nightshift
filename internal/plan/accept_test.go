package plan_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

// greetingDir is the directory of the planner's package in the tree.
const greetingDir = ".specs/05_greeting"

// wantKept fails the test unless the text kept last for item n is the
// package of files under greetingDir, read at head.
func (f *fixture) wantKept(t *testing.T, n int64, head string, files map[string]string) {
	t.Helper()
	kept, err := f.svc.Kept(context.Background(), n)
	if err != nil {
		t.Fatalf("Kept(%d): %v", n, err)
	}
	if kept.Number != "05" || kept.Dir != greetingDir || kept.Head != head {
		t.Errorf("the kept package is %s in %s at %s, want 05 in %s at %s", kept.Number, kept.Dir, kept.Head, greetingDir, head)
	}
	want := map[string]string{}
	for path, content := range files {
		if name, ok := strings.CutPrefix(path, greetingDir+"/"); ok {
			want[name] = content
		}
	}
	if _, ok := want["prd.md"]; !ok {
		t.Fatalf("the pushed files %q hold no prd.md under %s", slices.Sorted(maps.Keys(files)), greetingDir)
	}
	if got, want := slices.Sorted(maps.Keys(kept.Files)), slices.Sorted(maps.Keys(want)); !slices.Equal(got, want) {
		t.Errorf("the kept files are %q, want every file of the package: %q", got, want)
	}
	for path, content := range kept.Files {
		if string(content) != want[path] {
			t.Errorf("the kept %s is\n%s\nwant the pushed\n%s", path, content, want[path])
		}
	}
}

// wantDraft fails the test unless the hub holds one change, the draft of
// item n's branch with the session's id, and returns it.
func (f *fixture) wantDraft(t *testing.T, n int64, intent, sessionID string) {
	t.Helper()
	changes := f.hub.Changes("demo")
	if len(changes) != 1 {
		t.Fatalf("the hub holds %d changes, want the item's one: %+v", len(changes), changes)
	}
	rec, err := f.changes.Get(context.Background(), n)
	if err != nil {
		t.Fatalf("the item's stored change: %v", err)
	}
	c := changes[0]
	want := hubtest.Change{WorkspaceSlug: "demo", Number: rec.Change, Ref: c.Ref, State: "draft", Title: f.get(t, n).Title, Intent: intent,
		Source: hubtest.ChangeSource{WorkspaceSlug: forkOf(n), Branch: fmt.Sprintf("item-%d", n)}, SessionID: sessionID,
		Version: c.Version, HeadSHA: c.HeadSHA}
	if c != want {
		t.Errorf("the hub's change is\n%+v, want\n%+v", c, want)
	}
}

func TestStepPlanning_AcceptsThePackageThePlannerPushed(t *testing.T) {
	t.Parallel()
	for _, pkg := range []string{pkgGreeting, pkgWarned} {
		t.Run(pkg, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, fromTheFork)
			it := f.planned(t, item.KindChangeRequest)
			files := plannerPackage(t, pkg)
			head := f.thenPlanner(t, it.Number, "s-1", files, written(`"package": {"spec_dir": ".specs/05_greeting"}`))

			if err := f.step(t, it.Number); err != nil {
				t.Fatalf("StepPlanning = %v, want nil", err)
			}

			if ended := f.sessions.ended(); len(ended) != 1 || ended[0].Outcome != session.Completed {
				t.Fatalf("the sessions ended as %+v, want the planner's accepted and completed", ended)
			}
			want := plan.Plan{Item: it.Number, Number: "05", PackageDir: greetingDir, Head: *head, Phase: plan.PhaseReview}
			if got := f.stored(t, it.Number); got.Number != want.Number || got.PackageDir != want.PackageDir || got.Head != want.Head || got.Phase != want.Phase {
				t.Errorf("the plan is %+v, want the package %+v", got, want)
			}
			if texts := f.entries(t, it.Number, "plan_written"); !slices.Equal(texts, []string{"package 05_greeting written"}) {
				t.Errorf("the thread's plan_written entries are %q, want the one of 05_greeting", texts)
			}
			// The package was read from nightshift's own clone of the fork,
			// which git fetched with a token of the fetch's own.
			if at, err := os.ReadFile(filepath.Join(f.cloneOf(it.Number), ".git", "HEAD")); err != nil || strings.TrimSpace(string(at)) != *head {
				t.Errorf("the clone %s is at %q (%v), want the pushed commit %s", f.cloneOf(it.Number), at, err, *head)
			}
			f.gitUsedItsOwnTokens(t, forkOf(it.Number))
			f.wantKept(t, it.Number, *head, files)
			f.wantDraft(t, it.Number, fixtureIntent, "s-1")
		})
	}
}

func TestStepPlanning_RefusesAResultWhosePackageIsNotAccepted(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// result is the planner's result file, empty for none, and pushed
		// the package it pushed, empty for none.
		result, pushed string
		// want is the first line of the refusal, or how it starts when it
		// ends in a space.
		want string
	}{
		{name: "no result", want: "planner: result has no outcome"},
		{name: "a result without an outcome", result: `{}`, want: "planner: result has no outcome"},
		{name: "another outcome with its reason", result: `{"outcome": "invalid", "reason": "C5 fails"}`, pushed: pkgGreeting, want: "planner: invalid: C5 fails"},
		{name: "another outcome without a reason", result: `{"outcome": "refused_dirty"}`, want: "planner: refused_dirty"},
		{name: "nothing pushed", result: written(), want: "branch item-%d is not on the fork"},
		{name: "a package of another number", result: written(), pushed: pkgOther, want: "no package 05 on the branch"},
		{name: "a package that does not load", result: written(), pushed: pkgCutOff, want: "package 05 does not load: "},
		{name: "a package that does not validate", result: written(), pushed: pkgUnknownCriterion, want: "package 05 does not validate: C4: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, fromTheFork)
			it := f.planned(t, item.KindChangeRequest)
			var files map[string]string
			if tt.pushed != "" {
				files = plannerPackage(t, tt.pushed)
			}
			f.thenPlanner(t, it.Number, "s-1", files, tt.result)

			if err := f.step(t, it.Number); err != nil {
				t.Fatalf("StepPlanning = %v, want nil", err)
			}

			ended := f.sessions.ended()
			if len(ended) != 1 || ended[0].Outcome != session.Failed {
				t.Fatalf("the sessions ended as %+v, want the planner's refused and failed", ended)
			}
			want := tt.want
			if strings.Contains(want, "%d") {
				want = fmt.Sprintf(want, it.Number)
			}
			if got := ended[0].Reason; got != want && !(strings.HasSuffix(want, " ") && strings.HasPrefix(got, want) && len(got) > len(want)) {
				t.Errorf("the acceptance refused with %q, want %q", got, want)
			}
			if _, err := f.svc.Kept(context.Background(), it.Number); !errors.Is(err, plan.ErrNotFound) {
				t.Errorf("Kept = %v, want plan.ErrNotFound", err)
			}
			if changes := f.hub.Changes("demo"); len(changes) != 0 {
				t.Errorf("the hub holds the changes %+v, want none", changes)
			}
			if p := f.stored(t, it.Number); p.Phase != plan.PhaseDraft || p.Head != "" || p.PackageDir != "" {
				t.Errorf("the plan is %+v, want it in draft without a package", p)
			}
			if kids := f.get(t, it.Number).Children; len(kids) != 0 {
				t.Errorf("the item has the children %v, want none", kids)
			}
		})
	}
}

func TestStepPlanning_MakesAnItemOfEachPartThePlannerLeftOutOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it := f.planned(t, item.KindDefect)
	f.thenPlanner(t, it.Number, "s-1", plannerPackage(t, pkgGreeting), written(`"remaining_scopes": [
		{"name": "audit_log", "summary": "s1", "text": "Log every greeting"},
		{"name": "rate_limit", "summary": "Limit greetings", "text": ""}]`))

	if err := f.step(t, it.Number); err != nil {
		t.Fatalf("StepPlanning = %v, want nil", err)
	}

	kids := f.get(t, it.Number).Children
	if len(kids) != 2 {
		t.Fatalf("the item has the children %v, want one for each of the two parts", kids)
	}
	for i, text := range []string{"Log every greeting", "Limit greetings"} {
		kid := f.get(t, kids[i])
		if kid.State != item.StateNew || kid.Kind != item.KindDefect || kid.Parent != it.Number || kid.Source.Text != text {
			t.Errorf("part %d is the item %+v, want a new defect of item %d from %q", i+1, kid, it.Number, text)
		}
	}
	parts := func() []string {
		var out []string
		for _, p := range f.stored(t, it.Number).Parts {
			out = append(out, fmt.Sprintf("%s=%d", p.Name, p.Item))
		}
		return out
	}
	if got, want := parts(), []string{fmt.Sprintf("audit_log=%d", kids[0]), fmt.Sprintf("rate_limit=%d", kids[1])}; !slices.Equal(got, want) {
		t.Errorf("the plan's parts are %q, want %q", got, want)
	}

	// A revision whose result lists a part again makes no second item of
	// it, and one of the part it lists first.
	f.thenReview(session.VerdictObject, session.Finding{Text: "the export is missing"})
	f.thenPlanner(t, it.Number, "s-2", plannerPackage(t, pkgRevised), written(`"remaining_scopes": [
		{"name": "audit_log", "summary": "s1", "text": "Log every greeting"},
		{"name": "export", "summary": "Export greetings", "text": "Export the greetings"}]`))
	f.steps(t, it.Number, 2)

	later := f.get(t, it.Number).Children
	if len(later) != 3 {
		t.Fatalf("the item has the children %v after the revision, want three", later)
	}
	if got, want := parts(), []string{fmt.Sprintf("audit_log=%d", kids[0]), fmt.Sprintf("rate_limit=%d", kids[1]), fmt.Sprintf("export=%d", later[2])}; !slices.Equal(got, want) {
		t.Errorf("the plan's parts are %q after the revision, want %q", got, want)
	}
}

func TestPlanned_KeepsALaterPackageBesideTheFirstAndOpensNoSecondChange(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it := f.planned(t, item.KindChangeRequest)
	first := f.thenPlanner(t, it.Number, "s-1", plannerPackage(t, pkgGreeting), written())
	if err := f.step(t, it.Number); err != nil {
		t.Fatalf("StepPlanning = %v, want nil", err)
	}
	// The review objects, and the planner's revision pushes another commit.
	revised := plannerPackage(t, pkgRevised)
	f.thenReview(session.VerdictObject, session.Finding{Text: "the name is missing"})
	head := f.thenPlanner(t, it.Number, "s-2", revised, written())

	f.steps(t, it.Number, 2)

	if *head == *first || *head == "" {
		t.Fatalf("the revision is the commit %q, want another than the first package's %s", *head, *first)
	}
	f.wantKept(t, it.Number, *head, revised)
	if n := f.keptCommits(t, it.Number); n != 2 {
		t.Errorf("the store keeps the package at %d commits, want the first beside the revision", n)
	}
	if p := f.stored(t, it.Number); p.Head != *head || p.PackageDir != greetingDir {
		t.Errorf("the plan is %+v, want the package at the revision %s", p, *head)
	}
	if texts := f.entries(t, it.Number, "plan_written"); len(texts) != 2 {
		t.Errorf("the thread's plan_written entries are %q, want one for each package", texts)
	}
	f.wantDraft(t, it.Number, fixtureIntent, "s-1")
}

func TestPlanned_RefusesALaterResultAndKeepsThePackageBefore(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it := f.planned(t, item.KindChangeRequest)
	files := plannerPackage(t, pkgGreeting)
	first := f.thenPlanner(t, it.Number, "s-1", files, written())
	if err := f.step(t, it.Number); err != nil {
		t.Fatalf("StepPlanning = %v, want nil", err)
	}
	f.thenReview(session.VerdictObject, session.Finding{Text: "the task names no criterion"})
	f.steps(t, it.Number, 1)
	before := f.stored(t, it.Number)
	// The planner's revision pushes a package that does not validate.
	f.thenPlanner(t, it.Number, "s-2", plannerPackage(t, pkgUnknownCriterion), written())

	f.steps(t, it.Number, 1)

	ended := f.sessions.ended()
	if last := ended[len(ended)-1]; last.Outcome != session.Failed || !strings.HasPrefix(last.Reason, "package 05 does not validate: C4: ") {
		t.Fatalf("the revision ended as %+v, want it failed by the refusal of a package that does not validate", last)
	}
	if got := f.stored(t, it.Number); !reflect.DeepEqual(got, before) {
		t.Errorf("the plan is\n%+v, want it as before the refused result:\n%+v", got, before)
	}
	f.wantKept(t, it.Number, *first, files)
}

func TestStepPlanning_TakesAPackageTheBranchAlreadyHolds(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fromTheFork)
	it := f.planned(t, item.KindChangeRequest)
	// The fork and the number are the item's, and the session's push is
	// there, but not its record: what a daemon that died in between left.
	if _, err := f.changes.EnsureFork(context.Background(), it.Number); err != nil {
		t.Fatalf("EnsureFork: %v", err)
	}
	f.number(t, it.Number)
	files := plannerPackage(t, pkgGreeting)
	head := f.push(t, it.Number, files)

	if err := f.step(t, it.Number); err != nil {
		t.Fatalf("StepPlanning = %v, want nil", err)
	}

	if asked := f.sessions.asked(); len(asked) != 0 {
		t.Errorf("the step asked for the sessions %+v, want none for a package that is there", asked)
	}
	if p := f.stored(t, it.Number); p.Phase != plan.PhaseReview || p.Head != head || p.PackageDir != greetingDir || len(p.Parts) != 0 {
		t.Errorf("the plan is %+v, want the package at %s in review without parts", p, head)
	}
	if texts := f.entries(t, it.Number, "plan_written"); !slices.Equal(texts, []string{"package 05_greeting written"}) {
		t.Errorf("the thread's plan_written entries are %q, want the one of 05_greeting", texts)
	}
	f.wantKept(t, it.Number, head, files)
	f.wantDraft(t, it.Number, fixtureIntent, "")
}

func TestStepPlanning_AsksForThePlannerWhenTheBranchHoldsNoPackageToTake(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it := f.planned(t, item.KindChangeRequest)
	// A first session pushed a package that was refused.
	f.thenPlanner(t, it.Number, "s-1", plannerPackage(t, pkgUnknownCriterion), written())
	if err := f.step(t, it.Number); err != nil {
		t.Fatalf("the first StepPlanning = %v, want nil", err)
	}
	f.sessions.thenResult(session.RunResult{Outcome: session.Interrupted})

	if err := f.step(t, it.Number); err != nil {
		t.Fatalf("StepPlanning = %v, want nil", err)
	}

	asked := f.sessions.asked()
	if len(asked) != 2 || asked[1].Role != session.RolePlanner || asked[1].Prompt != asked[0].Prompt {
		t.Errorf("the steps asked for %+v, want the planner session again", asked)
	}
	if p := f.stored(t, it.Number); p.Phase != plan.PhaseDraft || p.Head != "" {
		t.Errorf("the plan is %+v, want it in draft without a package", p)
	}
}

func TestStepPlanning_OpensTheDraftChangeAtALaterCallWhenTheHubRefusedIt(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, pkg, wantIntent string }{
		{name: "the hub failed", pkg: pkgGreeting, wantIntent: fixtureIntent},
		{name: "a package without an intent", pkg: pkgNoIntent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.planned(t, item.KindChangeRequest)
			files := plannerPackage(t, tt.pkg)
			head := f.thenPlanner(t, it.Number, "s-1", files, written())
			f.hub.SetError(hubtest.RouteOpenChange, &hubtest.ErrorAnswer{Status: http.StatusInternalServerError, Name: "internal", Message: "try later"})

			if err := f.step(t, it.Number); err == nil {
				t.Fatal("StepPlanning = nil, want the hub's error, so that the step is called again")
			}

			// The package is the item's all the same.
			if p := f.stored(t, it.Number); p.Phase != plan.PhaseReview || p.Head != *head {
				t.Errorf("the plan is %+v, want the package at %s in review", p, *head)
			}
			f.wantKept(t, it.Number, *head, files)
			f.hub.SetError(hubtest.RouteOpenChange, nil)
			if err := f.step(t, it.Number); err != nil {
				t.Fatalf("the next StepPlanning = %v, want nil", err)
			}
			// The change opened late names the planner's session all the same.
			f.wantDraft(t, it.Number, tt.wantIntent, "s-1")
			if asked := f.sessions.asked(); len(asked) != 1 {
				t.Errorf("the steps asked for %d sessions, want the planner's one", len(asked))
			}
		})
	}
}

func TestItemEnd_RemovesTheKeptTextAndTheClone(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// end moves the item, which is in planning, to its end.
		end func(t *testing.T, f *fixture, n int64)
	}{
		{name: "abandoned", end: func(t *testing.T, f *fixture, n int64) {
			if _, err := f.items.Abandon(context.Background(), n, "not needed"); err != nil {
				t.Fatalf("Abandon: %v", err)
			}
		}},
		{name: "done", end: func(t *testing.T, f *fixture, n int64) { f.walk(t, n, toDone...) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, fromTheFork)
			it := f.planned(t, item.KindChangeRequest)
			files := plannerPackage(t, pkgGreeting)
			head := f.thenPlanner(t, it.Number, "s-1", files, written())
			if err := f.step(t, it.Number); err != nil {
				t.Fatalf("StepPlanning = %v, want nil", err)
			}
			f.wantKept(t, it.Number, *head, files)
			// Until its end the item keeps its text.
			f.walk(t, it.Number, item.StateAwaitingApproval, item.StatePlanning)
			f.wantKept(t, it.Number, *head, files)

			tt.end(t, f, it.Number)

			if _, err := f.svc.Kept(context.Background(), it.Number); !errors.Is(err, plan.ErrNotFound) {
				t.Errorf("Kept = %v after the item's end, want plan.ErrNotFound", err)
			}
			if n := f.keptCommits(t, it.Number); n != 0 {
				t.Errorf("the store keeps the package at %d commits after the item's end, want none", n)
			}
			if _, err := os.Stat(f.cloneOf(it.Number)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the clone %s after the item's end: %v, want it gone", f.cloneOf(it.Number), err)
			}
		})
	}
}

func TestStepPlanning_ComparesThePackagesPrefixWithTheNumberAsANumber(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// specs is what the default branch holds, which gives the item its
		// number, and pushed the package the planner pushes.
		specs  []string
		pushed string
		// wantDir is the directory of the accepted package, empty for a
		// result refused with wantRefusal.
		wantNumber, wantDir, wantRefusal string
	}{
		{name: "a prefix with more digits than the number", specs: []string{"06_f"}, pushed: pkgLongPrefix,
			wantNumber: "07", wantDir: ".specs/007_greeting"},
		{name: "a prefix the number starts with", specs: []string{"99_z"}, pushed: pkgTen,
			wantNumber: "100", wantRefusal: "no package 100 on the branch"},
		{name: "a prefix of three digits", specs: []string{"99_z"}, pushed: pkgHundred,
			wantNumber: "100", wantDir: ".specs/100_greeting"},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.setSpecs(t, r.specs...)
			it := f.text(t, "demo", item.KindChangeRequest)
			f.walk(t, it.Number, item.StatePlanning)
			f.thenPlanner(t, it.Number, "s-1", plannerPackage(t, r.pushed), written())

			if err := f.step(t, it.Number); err != nil {
				t.Fatalf("StepPlanning = %v, want nil", err)
			}

			p := f.stored(t, it.Number)
			if p.Number != r.wantNumber || p.PackageDir != r.wantDir {
				t.Errorf("the plan has the number %s and the package %q, want %s and %q", p.Number, p.PackageDir, r.wantNumber, r.wantDir)
			}
			ended := f.sessions.ended()
			if r.wantRefusal == "" {
				if len(ended) != 1 || ended[0].Outcome != session.Completed || p.Phase != plan.PhaseReview {
					t.Errorf("the planner ended as %+v and the plan is in %s, want its package accepted", ended, p.Phase)
				}
				return
			}
			if len(ended) != 1 || ended[0].Outcome != session.Failed || ended[0].Reason != r.wantRefusal {
				t.Errorf("the planner ended as %+v, want it refused with %q", ended, r.wantRefusal)
			}
		})
	}
}

func TestStepPlanning_MakesNoSecondItemOfAPartAfterAStop(t *testing.T) {
	t.Parallel()
	a := newFixture(t)
	it := a.planned(t, item.KindDefect)
	a.thenPlanner(t, it.Number, "s-1", plannerPackage(t, pkgGreeting), written(`"remaining_scopes": [
		{"name": "audit_log", "summary": "s1", "text": "Log every greeting"},
		{"name": "rate_limit", "summary": "Limit greetings", "text": ""}]`))
	// The daemon stops after it made the item of the first part and before
	// the plan recorded it.
	recorded := storetest.StopAt(t, a.store, "UPDATE OF parts ON plans", `NEW.parts LIKE '%"item":%'`)
	if err := a.step(t, it.Number); err == nil {
		t.Fatal("StepPlanning = nil while the store refuses the plan's record of a part's item, want the store's error")
	}
	recorded()
	if kids := a.get(t, it.Number).Children; len(kids) != 1 {
		t.Fatalf("the item has the children %v at the stop, want the first part's alone", kids)
	}
	f := a.restarted(t)

	if err := f.step(t, it.Number); err != nil {
		t.Fatalf("StepPlanning after the stop = %v, want nil", err)
	}

	kids := f.get(t, it.Number).Children
	if len(kids) != 2 {
		t.Fatalf("the item has the children %v, want one for each of the two parts and no second of the first", kids)
	}
	var parts []string
	for _, p := range f.stored(t, it.Number).Parts {
		parts = append(parts, fmt.Sprintf("%s=%d", p.Name, p.Item))
	}
	if want := []string{fmt.Sprintf("audit_log=%d", kids[0]), fmt.Sprintf("rate_limit=%d", kids[1])}; !slices.Equal(parts, want) {
		t.Errorf("the plan's parts are %q, want %q", parts, want)
	}
	if got := f.get(t, kids[0]).Source.Text; got != "Log every greeting" {
		t.Errorf("the first part's item was made from %q, want the part's text", got)
	}
}

func TestStepPlanning_NamesAPartWithoutANameAndSaysWhichHasNoText(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	it := f.planned(t, item.KindChangeRequest)
	f.thenPlanner(t, it.Number, "s-1", plannerPackage(t, pkgGreeting), written(`"remaining_scopes": [
		{"name": "", "summary": "", "text": "Log every greeting"},
		{"name": "export", "summary": " ", "text": ""},
		{"summary": "Limit greetings"}]`))

	if err := f.step(t, it.Number); err != nil {
		t.Fatalf("StepPlanning = %v, want nil", err)
	}

	kids := f.get(t, it.Number).Children
	if len(kids) != 2 {
		t.Fatalf("the item has the children %v, want one for each of the two parts that have a text", kids)
	}
	var parts []string
	for _, p := range f.stored(t, it.Number).Parts {
		parts = append(parts, fmt.Sprintf("%s=%d", p.Name, p.Item))
	}
	if want := []string{fmt.Sprintf("part-1=%d", kids[0]), fmt.Sprintf("part-3=%d", kids[1])}; !slices.Equal(parts, want) {
		t.Errorf("the plan's parts are %q, want the parts without a name named by their place: %q", parts, want)
	}
	for i, text := range []string{"Log every greeting", "Limit greetings"} {
		if got := f.get(t, kids[i]).Source.Text; got != text {
			t.Errorf("the item of part %d was made from %q, want %q", i+1, got, text)
		}
	}
	var dropped []inbox.Entry
	for _, e := range f.all(t, it.Number) {
		if e.Kind == "plan_part_dropped" {
			dropped = append(dropped, e)
		}
	}
	if len(dropped) != 1 || !strings.Contains(dropped[0].Text, "export") || dropped[0].Unread {
		t.Errorf("the entries plan_part_dropped are %+v, want one that names export and does not mark the thread unread", dropped)
	}
}

func TestItemEnd_RemovesTheCloneOfAForkTheItemHoldsNoLonger(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name string
		// then is what happens to the item after its fork was forgotten.
		then func(t *testing.T, f *fixture, n int64)
	}{
		{name: "the item is abandoned", then: func(t *testing.T, f *fixture, n int64) {
			if _, err := f.items.Abandon(context.Background(), n, "not needed"); err != nil {
				t.Fatalf("Abandon: %v", err)
			}
		}},
		{name: "the item's next fork is read", then: func(t *testing.T, f *fixture, n int64) {
			f.sessions.thenResult(session.RunResult{Outcome: session.Interrupted})
			if err := f.step(t, n); err != nil {
				t.Fatalf("StepPlanning with the next fork = %v, want nil", err)
			}
			if rec, err := f.changes.Get(context.Background(), n); err != nil || rec.Fork == forkOf(n) {
				t.Fatalf("the item's fork is %+v, %v; want one of the next generation", rec, err)
			}
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, fromTheFork)
			it := f.planned(t, item.KindChangeRequest)
			n := it.Number
			// A planner whose package is refused leaves the clone and no
			// accepted package.
			f.thenPlanner(t, n, "s-1", plannerPackage(t, pkgUnknownCriterion), written())
			if err := f.step(t, n); err != nil {
				t.Fatalf("StepPlanning = %v, want nil", err)
			}
			clone := f.cloneOf(n)
			if _, err := os.Stat(clone); err != nil {
				t.Fatalf("the clone %s after the fork was read: %v, want it there", clone, err)
			}
			if err := f.changes.Forget(context.Background(), n); err != nil {
				t.Fatalf("Forget: %v", err)
			}

			r.then(t, f, n)

			if _, err := os.Stat(clone); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the clone %s of the forgotten fork: %v, want it gone", clone, err)
			}
		})
	}
}
