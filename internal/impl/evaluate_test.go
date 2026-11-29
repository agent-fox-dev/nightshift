package impl_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/gate/gatetest"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// The summaries of the fake speca's gates.
const (
	gatePass = "speca: 12_greeting full gate pass"
	gateFail = "speca: 12_greeting full gate fail"
)

// blocking is a policy whose rule nightshift-1 blocks every file under
// secrets.
var blocking = hubtest.Policy{Rules: []hubtest.Rule{
	{Name: "nightshift-1", Paths: []string{"secrets/**"}, Require: hubtest.Requirement{Block: true}}}}

// pushes numbers the versions the tests push, so that each differs from
// the one before.
var pushes atomic.Int64

// add pushes a version of the change rec names: the finished package p,
// and a file at each of paths.
func (f *fixture) add(t *testing.T, rec change.Record, p pkg, paths ...string) {
	t.Helper()
	files := tree(t, p.finished())
	// A file of the package's own directory is inside every plan.
	files[p.dir()+"/notes.md"] = "push " + strconv.FormatInt(pushes.Add(1), 10) + "\n"
	for _, path := range paths {
		files[path] = "content\n"
	}
	f.hub.Repository("acme", rec.Fork).AddCommitTo(t, rec.Branch, files, "Implement the package")
}

// versioned gives a planned item its change with the package p, pushes
// the finished package with a file at each of paths as the change's
// version 2, and moves the item to implementing.
func (f *fixture) versioned(t *testing.T, p pkg, paths ...string) (item.Item, change.Record) {
	t.Helper()
	it := f.planned(t)
	rec := f.drafted(t, it.Number, p.files(t))
	f.add(t, rec, p, paths...)
	return f.move(t, it.Number, item.StateImplementing), rec
}

// decisions is the open decisions of the item n.
func (f *fixture) decisions(t *testing.T, n int64) []inbox.Decision {
	t.Helper()
	open, err := f.inbox.OpenDecisions(context.Background(), n)
	if err != nil {
		t.Fatalf("OpenDecisions(%d): %v", n, err)
	}
	return open
}

// answer answers the decision d, has the inbox carry the answer out, and
// returns the decision with its answer.
func (f *fixture) answer(t *testing.T, d inbox.Decision, option, comment string) inbox.Decision {
	t.Helper()
	ctx := context.Background()
	if _, err := f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: option, Comment: comment}); err != nil {
		t.Fatalf("answering the decision %d with %s: %v", d.ID, option, err)
	}
	if err := f.inbox.Dispatch(ctx); err != nil {
		t.Fatalf("carrying out the answer %s of the decision %d: %v", option, d.ID, err)
	}
	answered, err := f.inbox.Decision(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	return answered
}

// blocked gives an implementing item a version on a blocked path, steps it
// and returns it with the blocked decision the step opened.
func (f *fixture) blocked(t *testing.T) (item.Item, change.Record, inbox.Decision) {
	t.Helper()
	f.hub.SetPolicy("demo", blocking)
	it, rec := f.versioned(t, greeting, "secrets/key.pem", "api/greet.go")
	f.step(t, it.Number)
	open := f.decisions(t, it.Number)
	if len(open) != 1 || open[0].Kind != impl.KindBlocked {
		t.Fatalf("the open decisions of the item are %+v, want one of the kind blocked", open)
	}
	return it, rec, open[0]
}

// outsidePlan is the files outside the plan stored for the item n.
func (f *fixture) outsidePlan(t *testing.T, n int64) []string {
	t.Helper()
	list, err := f.svc.OutsidePlan(context.Background(), n)
	if err != nil {
		t.Fatalf("OutsidePlan(%d): %v", n, err)
	}
	return list
}

// reworks is how many rework sessions were asked for.
func (f *fixture) reworks() int {
	var count int
	for _, req := range f.sessions.asked() {
		if strings.Contains(req.Prompt, "--rework") {
			count++
		}
	}
	return count
}

// thenPushing scripts the next session as one that pushes a version of
// the change rec names and completes.
func (f *fixture) thenPushing(t *testing.T, rec change.Record) {
	f.sessions.then(func(sched.Request) (session.RunResult, error) {
		f.add(t, rec, greeting)
		return session.RunResult{ID: "s-rework", Outcome: session.Completed, ResultFile: []byte(`{"replies": []}`)}, nil
	})
}

// check is the result the hub holds of the check name for the change rec
// names, which the test fails without.
func (f *fixture) check(t *testing.T, rec change.Record, name string) hubtest.Check {
	t.Helper()
	c, ok := f.hub.Check(rec.Workspace, rec.Change, name)
	if !ok {
		t.Fatalf("the hub holds no result of %s for the change %d, want one; it holds %+v", name, rec.Change,
			f.hub.Checks(rec.Workspace, rec.Change))
	}
	return c
}

func TestEvaluation_OpensOneBlockedDecisionForAVersionOnABlockedPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.hub.SetPolicy("demo", blocking)
	it, rec := f.versioned(t, greeting, "secrets/key.pem", "api/greet.go")

	f.step(t, it.Number)
	f.step(t, it.Number)

	kind, _ := f.inbox.Kind("blocked")
	wantOptions := []inbox.Option{
		{Key: "revise", Does: "starts the implementer with your comment", CommentRequired: true},
		{Key: "abandon", Does: "ends the item without landing"},
	}
	if !reflect.DeepEqual(kind.Options, wantOptions) {
		t.Errorf("the kind blocked has the options %+v, want %+v", kind.Options, wantOptions)
	}
	open := f.decisions(t, it.Number)
	if len(open) != 1 || open[0].Kind != "blocked" {
		t.Fatalf("the item's open decisions after two steps are %+v, want one of the kind blocked", open)
	}
	d := open[0]
	if want := fmt.Sprintf("Version 2 of item %d touches paths that rule nightshift-1 blocks. Revise it or abandon the item?", it.Number); d.Question != want {
		t.Errorf("the question is %q, want %q", d.Question, want)
	}
	if d.Recommended != "revise" || d.Blocks != fmt.Sprintf("item %d", it.Number) {
		t.Errorf("the decision recommends %q and blocks %q, want revise and item %d", d.Recommended, d.Blocks, it.Number)
	}
	var url, rule bool
	for _, e := range d.Evidence {
		text := e.Label + " " + e.Text
		url = url || (rec.ChangeURL != "" && e.URL == rec.ChangeURL)
		rule = rule || (strings.Contains(text, "nightshift-1") && strings.Contains(text, "secrets/key.pem"))
		if strings.Contains(text, "api/greet.go") {
			t.Errorf("the evidence %+v names api/greet.go, which no rule blocks", e)
		}
	}
	if !url || !rule {
		t.Errorf("the evidence is %+v, want the change's URL %s and the rule nightshift-1 with secrets/key.pem", d.Evidence, rec.ChangeURL)
	}
	now := f.get(t, it.Number)
	if now.State != item.StateImplementing || now.WaitingOn == nil || now.WaitingOn.Kind != "blocked" {
		t.Errorf("the item is %s and waits on %+v, want implementing and waiting on the blocked decision", now.State, now.WaitingOn)
	}
	if checks := f.hub.Checks(rec.Workspace, rec.Change); len(checks) != 0 {
		t.Errorf("the hub holds the checks %+v of a blocked version, want none", checks)
	}
	if got := f.gates.Load(); got != 0 {
		t.Errorf("the gate was called %d times for a blocked version, want never", got)
	}

	// The version has its decision, however often it is asked for.
	again, err := f.svc.OpenBlocked(ctx, it.Number, []impl.Requirement{{Rule: "nightshift-1", Paths: []string{"secrets/key.pem"}, Block: true}})
	if err != nil || again.ID != d.ID {
		t.Errorf("OpenBlocked for the same version = decision %d, %v, want the decision %d again", again.ID, err, d.ID)
	}
	if open := f.decisions(t, it.Number); len(open) != 1 {
		t.Errorf("the item has %d open decisions after OpenBlocked was called again, want one", len(open))
	}
}

func TestBlocked_CarriesOutTheAnswer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// landing opens the decision for an item that is landing, as a
		// land the hub refused does.
		landing bool
		option  string
		comment string
		state   string
	}{
		{name: "revise", option: "revise", comment: "drop the key file", state: item.StateImplementing},
		{name: "revise for an item that is landing", landing: true, option: "revise", comment: "drop the key file", state: item.StateImplementing},
		{name: "abandon", option: "abandon", state: item.StateAbandoned},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			var it item.Item
			var d inbox.Decision
			if tc.landing {
				it, _ = f.versioned(t, greeting, "secrets/key.pem")
				f.move(t, it.Number, item.StateReviewing)
				f.move(t, it.Number, item.StateLanding)
				var err error
				d, err = f.svc.OpenBlocked(ctx, it.Number, []impl.Requirement{{Rule: "nightshift-1", Paths: []string{"secrets/key.pem"}, Block: true}})
				if err != nil || d.Kind != "blocked" {
					t.Fatalf("OpenBlocked = %+v, %v, want a decision of the kind blocked", d, err)
				}
			} else {
				it, _, d = f.blocked(t)
			}

			answered := f.answer(t, d, tc.option, tc.comment)
			// The inbox may call a handler twice for one answer.
			if err := impl.CarryOut(ctx, f.svc, answered); err != nil {
				t.Errorf("the handler called a second time: %v, want nil", err)
			}

			if state := f.get(t, it.Number).State; state != tc.state {
				t.Errorf("the item is %s after %s, want %s", state, tc.option, tc.state)
			}
			waiting := f.waiting(t, it.Number)
			if tc.option == "abandon" {
				if len(waiting) != 0 {
					t.Errorf("the findings %+v wait for an abandoned item, want none", waiting)
				}
				if states := texts(f.entries(t, it.Number, "state")); !strings.Contains(states[len(states)-1], "blocked: abandoned by the person") {
					t.Errorf("the item's last move is %q, want one for the reason blocked: abandoned by the person", states[len(states)-1])
				}
				return
			}
			want := []impl.Finding{{ID: fmt.Sprintf("blocked-%d", d.ID), Source: "person", Text: tc.comment, Binding: true}}
			if !reflect.DeepEqual(waiting, want) {
				t.Errorf("the findings waiting are %+v, want %+v", waiting, want)
			}
			// The person's finding starts a rework; the version it blocks is
			// not gated.
			f.step(t, it.Number)
			if f.reworks() != 1 || f.gates.Load() != 0 {
				t.Errorf("the step after revise asked for %d reworks and called the gate %d times, want one rework and no gate",
					f.reworks(), f.gates.Load())
			}
		})
	}
}

func TestAnswer_OfAPausedItemIsCarriedOutAtItsResume(t *testing.T) {
	t.Parallel()
	t.Run("blocked", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			option, comment string
			state           string
			waiting         int
		}{
			{option: "revise", comment: "drop the key file", state: item.StateImplementing, waiting: 1},
			{option: "abandon", state: item.StateAbandoned},
		}
		for _, tc := range cases {
			t.Run(tc.option, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				f := newFixture(t)
				it, rec, d := f.blocked(t)
				before, _ := f.hub.Change(rec.Workspace, rec.Change)
				f.sessions.pause(it.Number, true)

				answered := f.answer(t, d, tc.option, tc.comment)
				if err := impl.CarryOut(ctx, f.svc, answered); err != nil {
					t.Errorf("the handler of a paused item's answer: %v, want nil", err)
				}

				if state, waiting := f.get(t, it.Number).State, f.waiting(t, it.Number); state != item.StateImplementing || len(waiting) != 0 {
					t.Errorf("the paused item is %s with the findings %+v after the answer, want it implementing with none", state, waiting)
				}
				if c, _ := f.hub.Change(rec.Workspace, rec.Change); c.State != before.State {
					t.Errorf("the change of the paused item is %s after the answer, want it %s as before", c.State, before.State)
				}

				if err := f.sessions.resume(ctx, f.get(t, it.Number)); err != nil {
					t.Fatalf("the resume: %v", err)
				}

				state, waiting := f.get(t, it.Number).State, f.waiting(t, it.Number)
				if state != tc.state || len(waiting) != tc.waiting {
					t.Fatalf("the resumed item is %s with the findings %+v, want %s with %d", state, waiting, tc.state, tc.waiting)
				}
				if tc.waiting == 1 && (waiting[0].ID != fmt.Sprintf("blocked-%d", d.ID) || !waiting[0].Binding || waiting[0].Text != tc.comment) {
					t.Errorf("the finding waiting is %+v, want the binding finding of the decision %d with the comment", waiting[0], d.ID)
				}
			})
		}
	})
	t.Run("two answers of another kind", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		f := newFixture(t)
		it, _ := f.versioned(t, greeting)
		if err := f.inbox.RegisterKind(inbox.Kind{Name: "probe", Options: []inbox.Option{{Key: "yes", Does: "goes on"}, {Key: "no", Does: "stops"}}}); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var carried []string
		record := func(_ context.Context, d inbox.Decision) error {
			mu.Lock()
			defer mu.Unlock()
			carried = append(carried, fmt.Sprintf("%d %s", d.ID, d.Answer.Option))
			return nil
		}
		f.svc.OnAnswer("probe", "yes", record)
		f.svc.OnAnswer("probe", "no", record)
		seen := func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(carried)
		}
		var open []inbox.Decision
		for range 2 {
			d, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: "probe", Thread: it.Thread, Question: "Go on?", Recommended: "yes", Blocks: "the item"})
			if err != nil {
				t.Fatal(err)
			}
			open = append(open, d)
		}
		f.sessions.pause(it.Number, true)

		// The second decision is answered first.
		f.answer(t, open[1], "no", "")
		f.answer(t, open[0], "yes", "")
		if got := seen(); len(got) != 0 {
			t.Errorf("the handlers of a paused item's answers were called with %q, want none before the resume", got)
		}

		for range 2 {
			if err := f.sessions.resume(ctx, f.get(t, it.Number)); err != nil {
				t.Fatalf("the resume: %v", err)
			}
		}

		want := []string{fmt.Sprintf("%d no", open[1].ID), fmt.Sprintf("%d yes", open[0].ID)}
		if got := seen(); !slices.Equal(got, want) {
			t.Errorf("the resumes carried out %q, want %q: each answer once, in the order of the answers", got, want)
		}
	})
}

// probe is a kind of decisions of a test's own, whose answers are carried
// out by a handler that records its calls.
type probe struct {
	mu      sync.Mutex
	carried []string
	// failing is what the handler's next call returns, once.
	failing error
}

// probed declares the kind probe with the inbox of f and registers the
// handler of its answers yes and no through the service.
func (f *fixture) probed(t *testing.T) *probe {
	t.Helper()
	p := &probe{}
	if err := f.inbox.RegisterKind(inbox.Kind{Name: "probe", Options: []inbox.Option{{Key: "yes", Does: "goes on"}, {Key: "no", Does: "stops"}}}); err != nil {
		t.Fatal(err)
	}
	handle := func(_ context.Context, d inbox.Decision) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.carried = append(p.carried, fmt.Sprintf("%d %s", d.ID, d.Answer.Option))
		err := p.failing
		p.failing = nil
		return err
	}
	f.svc.OnAnswer("probe", "yes", handle)
	f.svc.OnAnswer("probe", "no", handle)
	return p
}

// fail makes the handler's next call return err.
func (p *probe) fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failing = err
}

// calls is the answers the handler was called with, in order.
func (p *probe) calls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.carried)
}

// ask opens a decision of the kind probe on the thread of the item it.
func (f *fixture) ask(t *testing.T, it item.Item) inbox.Decision {
	t.Helper()
	d, err := f.inbox.Open(context.Background(), inbox.OpenRequest{Kind: "probe", Thread: it.Thread, Question: "Go on?", Recommended: "yes", Blocks: "the item"})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestAnswer_KeptForAPausedItemIsCarriedOutThoughItsResumeDidNot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// arrange answers the decision d of the paused item it and lets the
		// item go, in the way of the case.
		arrange func(t *testing.T, f *fixture, p *probe, it item.Item, d inbox.Decision)
		// before is how often the handler was called before a step of the
		// item, and after how often once a step was made, and another.
		before, after int
	}{
		{name: "the item is resumed while the answer is being kept", before: 1, after: 1,
			arrange: func(t *testing.T, f *fixture, _ *probe, it item.Item, d inbox.Decision) {
				// The resume finds no answer kept; the handler is asked right
				// after it.
				f.sessions.mu.Lock()
				f.sessions.asking = func(n int64) {
					if err := f.sessions.resume(context.Background(), it); err != nil {
						t.Errorf("the resume: %v", err)
					}
					f.sessions.mu.Lock()
					f.sessions.asking = nil
					f.sessions.mu.Unlock()
				}
				f.sessions.mu.Unlock()
				f.answer(t, d, "yes", "")
			}},
		{name: "the handler fails at the resume", before: 1, after: 2,
			arrange: func(t *testing.T, f *fixture, p *probe, it item.Item, d inbox.Decision) {
				f.answer(t, d, "yes", "")
				p.fail(errors.New("the hub is away"))
				if err := f.sessions.resume(context.Background(), it); err == nil {
					t.Error("the resume = nil for an answer whose handler failed, want its error")
				}
			}},
		{name: "the daemon stops before the resume carries the answer out", before: 0, after: 1,
			arrange: func(t *testing.T, f *fixture, _ *probe, it item.Item, d inbox.Decision) {
				f.answer(t, d, "yes", "")
				// A step of an item that is paused carries nothing out.
				f.step(t, it.Number)
				f.sessions.pause(it.Number, false)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, _ := f.versioned(t, greeting)
			p := f.probed(t)
			d := f.ask(t, it)
			f.sessions.pause(it.Number, true)

			tc.arrange(t, f, p, it, d)

			if got := p.calls(); len(got) != tc.before {
				t.Fatalf("the handler was called with %q before a step of the item, want %d calls", got, tc.before)
			}
			for range 2 {
				f.step(t, it.Number)
			}
			want := fmt.Sprintf("%d yes", d.ID)
			if got := p.calls(); len(got) != tc.after || got[len(got)-1] != want {
				t.Errorf("the handler was called with %q after two steps of the item, want %d calls with %q", got, tc.after, want)
			}
		})
	}
}

func TestEvaluation_NotesTheFilesOutsideThePlan(t *testing.T) {
	t.Parallel()
	planned := greeting.touching("api/greet.go", "internal/greet", "docs/")
	inside := []string{"api/greet.go", "internal/greet/a.go", "docs/api.md"}
	var many, first, more []string
	for i := range 60 {
		many = append(many, fmt.Sprintf("extra/f%02d.txt", i))
	}
	first = many[:50]
	// More files than the hub lists of a version, each sorting before the
	// package's own.
	for i := range 2050 {
		more = append(more, fmt.Sprintf("+extra/f%04d.txt", i))
	}
	cases := []struct {
		name string
		// versions are the files each version adds to the ones before, the
		// first being the change's version 2.
		versions [][]string
		// entries are the outside_plan entries of the thread after the last
		// version, outside the list stored then.
		entries []string
		outside []string
	}{
		{name: "every file inside the plan", versions: [][]string{inside}, outside: []string{}},
		{name: "two files outside", versions: [][]string{append([]string{"api/other.go", "README.md"}, inside...)},
			entries: []string{"outside the plan: README.md, api/other.go"}, outside: []string{"README.md", "api/other.go"}},
		{name: "a name that only starts like a touched directory", versions: [][]string{{"internal/greeting/x.go", "docs.md", "api/greet.go.orig"}},
			entries: []string{"outside the plan: api/greet.go.orig, docs.md, internal/greeting/x.go"},
			outside: []string{"api/greet.go.orig", "docs.md", "internal/greeting/x.go"}},
		{name: "60 files outside", versions: [][]string{many},
			entries: []string{"outside the plan: " + strings.Join(first, ", ") + " and 10 more"}, outside: many},
		{name: "more files than the hub lists", versions: [][]string{more},
			entries: []string{"outside the plan: " + strings.Join(more[:50], ", ") + " and 1950 more (the hub listed the first 2000 files)"},
			outside: more[:2000]},
		{name: "a later version with the same list, then one with a file more",
			versions: [][]string{{"README.md", "api/other.go"}, {"docs/more.md"}, {"Makefile"}},
			entries:  []string{"outside the plan: README.md, api/other.go", "outside the plan: Makefile, README.md, api/other.go"},
			outside:  []string{"Makefile", "README.md", "api/other.go"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, rec := f.versioned(t, planned, tc.versions[0]...)
			f.step(t, it.Number)
			for _, files := range tc.versions[1:] {
				f.add(t, rec, planned, files...)
				f.step(t, it.Number)
			}

			noted := f.entries(t, it.Number, "outside_plan")
			if got := texts(noted); !slices.Equal(got, tc.entries) {
				t.Errorf("the thread's outside_plan entries are %s, want %s", brief(got), brief(tc.entries))
			}
			for _, e := range noted {
				if e.Unread {
					t.Errorf("the entry %q marks the thread unread, want it not to", e.Text)
				}
			}
			if got := f.outsidePlan(t, it.Number); !slices.Equal(got, tc.outside) {
				t.Errorf("OutsidePlan = %s, want %s", brief(got), brief(tc.outside))
			}
			// A file outside the plan holds nothing: every version goes on
			// to its gate.
			if got := f.gates.Load(); got != int64(len(tc.versions)) {
				t.Errorf("the gate was called %d times for %d versions, want once for each", got, len(tc.versions))
			}
		})
	}
}

func TestGate_PassesAVersionOnACloneAtItsHead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gating()
	f.speca.Print(t, gatetest.Pass(gatePass))
	it, rec := f.working(t, true)
	head := f.current(t, rec).HeadSHA

	f.step(t, it.Number)

	runs := f.speca.Runs(t)
	if len(runs) != 1 {
		t.Fatalf("speca ran %d times, want once", len(runs))
	}
	run := runs[0]
	if want := []string{".specs/12_greeting", "--gate", "full", "--timeout", "30m0s"}; !slices.Equal(run.Args, want) {
		t.Errorf("speca was given %q, want %q", run.Args, want)
	}
	clone := filepath.Join(f.dir, "items", strconv.FormatInt(it.Number, 10), "gate")
	if got, err := filepath.EvalSymlinks(run.Dir); err != nil || got != resolved(t, clone) {
		t.Errorf("speca ran in %s (%v), want the item's clone %s", run.Dir, err, clone)
	}
	if run.Head != head {
		t.Errorf("speca ran on the commit %s, want the version's head %s", run.Head, head)
	}
	if run.StateHome == "" || !run.StateEmpty {
		t.Errorf("speca's state directory was %q (an empty directory: %v), want an empty one of this run", run.StateHome, run.StateEmpty)
	}
	if _, err := os.Stat(run.StateHome); !os.IsNotExist(err) {
		t.Errorf("the state directory %s is there after the gate (%v), want it removed", run.StateHome, err)
	}
	if got, want := f.check(t, rec, "nightshift-gate"), (hubtest.Check{Name: "nightshift-gate", Status: "passed", Version: 2, Summary: gatePass}); got != want {
		t.Errorf("the hub holds the check %+v, want %+v", got, want)
	}
	checks := texts(f.entries(t, it.Number, "check"))
	if want := "nightshift-gate passed on version 2: " + gatePass; len(checks) != 1 || checks[0] != want {
		t.Errorf("the thread's check entries are %q, want %q alone", checks, want)
	}
	if state := f.get(t, it.Number).State; state != item.StateReviewing {
		t.Errorf("the item is %s after a gate that passed, want reviewing", state)
	}
	if noted := texts(f.entries(t, it.Number, "overlap")); len(noted) != 0 {
		t.Errorf("the thread has the overlap entries %q for a change that overlaps none, want none", noted)
	}
	// git is given a token of the fetch's own, never the worker token
	// (ADR 05).
	var fetched int
	for _, fetch := range f.hub.Fetches() {
		for _, req := range fetch.Requests {
			fetched++
			if fetch.Repository != "/git/acme/"+rec.Fork+".git" || req.Basic == "" || req.Basic == f.worker {
				t.Errorf("git sent %s %s with the credential %q, want the fork fetched with a token of the fetch's own", req.Method, req.Path, req.Basic)
			}
		}
	}
	if fetched == 0 {
		t.Error("the hub saw no git request, want the fork fetched for the gate")
	}
	for _, tok := range f.hub.MintedTokens() {
		if !tok.Revoked {
			t.Errorf("the token %+v is still valid after the gate, want it revoked", tok)
		}
	}

	// The version has its verdict: a later step runs no gate on it.
	f.move(t, it.Number, item.StateImplementing)
	f.step(t, it.Number)
	if runs := f.speca.Runs(t); len(runs) != 1 {
		t.Errorf("speca ran %d times after a second step for the same version, want once", len(runs))
	}
	if state := f.get(t, it.Number).State; state != item.StateReviewing {
		t.Errorf("the item is %s after the second step, want reviewing", state)
	}
}

func TestGate_SendsAFailedVersionBackAndCountsTheFailuresInARow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.gating()
	f.speca.Print(t, gatetest.Fail(gateFail, "FAIL x"))
	it, rec := f.working(t, true)
	reason := "gate failed: " + gateFail

	f.step(t, it.Number)

	if got := f.check(t, rec, "nightshift-gate"); got.Status != "failed" || got.Version != 2 || got.Summary != gateFail+"\nall_tests exited 1\nFAIL x" {
		t.Errorf("the hub holds the check %+v, want nightshift-gate failed on version 2 with the failed command and its tail", got)
	}
	waiting := f.waiting(t, it.Number)
	if len(waiting) != 1 || waiting[0].Source != "gate" || waiting[0].Text != gateFail || waiting[0].Output != "FAIL x" || waiting[0].Binding {
		t.Fatalf("the findings waiting are %+v, want one of the gate with the summary's first line and the tail", waiting)
	}
	failures, opened := f.sessions.recorded()
	if want := []failure{{item: it.Number, step: "implement", reasons: []string{reason}}}; !reflect.DeepEqual(failures, want) || len(opened) != 0 {
		t.Errorf("the scheduler was given the failures %+v and the decisions %+v, want %+v and none", failures, opened, want)
	}
	if state := f.get(t, it.Number).State; state != item.StateImplementing {
		t.Errorf("the item is %s after a failed gate, want implementing", state)
	}
	asked := f.sessions.asked()
	if len(asked) != 1 || !strings.Contains(asked[0].Prompt, "--rework") || !strings.Contains(asked[0].Inputs["findings"], waiting[0].ID) {
		t.Fatalf("the sessions asked for after a failed gate are %+v, want one rework with the gate's finding", asked)
	}

	// A daemon that stopped before it noted the report as followed follows
	// it again: the failure of version 2 is counted and recorded once.
	report := impl.Report{Change: rec.Change, Version: 2, Name: "nightshift-gate", Status: "failed", Summary: gateFail + "\nall_tests exited 1\nFAIL x"}
	if err := impl.Follow(context.Background(), f.svc, it.Number, report); err != nil {
		t.Fatalf("following the report of version 2 again: %v", err)
	}
	if failures, opened := f.sessions.recorded(); len(failures) != 1 || len(opened) != 0 {
		t.Fatalf("after the report of one failed gate was followed twice the scheduler has the failures %+v and the decisions %+v, want one failure and no decision",
			failures, opened)
	}
	if got := ids(f.waiting(t, it.Number)); len(got) != 1 {
		t.Errorf("the findings waiting after the report was followed twice are %q, want the gate's one", got)
	}

	// The rework pushes version 3, whose gate fails too: two in a row.
	f.thenPushing(t, rec)
	f.step(t, it.Number)

	if got := f.check(t, rec, "nightshift-gate"); got.Status != "failed" || got.Version != 3 {
		t.Errorf("the hub holds the check %+v, want nightshift-gate failed on version 3", got)
	}
	failures, opened = f.sessions.recorded()
	if want := []failure{{item: it.Number, step: "implement", reasons: []string{reason, reason}}}; len(failures) != 1 || !reflect.DeepEqual(opened, want) {
		t.Fatalf("after a second failed gate the scheduler was given the failures %+v and the decisions %+v, want one failure and %+v", failures, opened, want)
	}
	open := f.decisions(t, it.Number)
	if len(open) != 1 || open[0].Kind != sched.KindSessionFailed {
		t.Fatalf("the open decisions are %+v, want the one of two failures in a row", open)
	}
	f.step(t, it.Number)
	if got := f.reworks(); got != 2 {
		t.Errorf("%d reworks were asked for while the decision is open, want the 2 before it", got)
	}

	// The person has it tried again, and version 4 passes.
	f.answer(t, open[0], "retry", "")
	f.speca.Print(t, gatetest.Pass(gatePass))
	f.thenPushing(t, rec)
	f.step(t, it.Number)

	if state := f.get(t, it.Number).State; state != item.StateReviewing {
		t.Fatalf("the item is %s after version 4 passed its gate, want reviewing", state)
	}

	// A gate that fails after one that passed is the first in a row again.
	f.move(t, it.Number, item.StateImplementing)
	f.add(t, rec, greeting)
	f.speca.Print(t, gatetest.Fail(gateFail, "FAIL y"))
	f.step(t, it.Number)

	failures, opened = f.sessions.recorded()
	if len(failures) != 2 || len(opened) != 1 {
		t.Errorf("after a passed gate and a failed one the scheduler has %d failures and %d decisions, want 2 and 1", len(failures), len(opened))
	}
	if got := len(f.speca.Runs(t)); got != 4 {
		t.Errorf("speca ran %d times for 4 versions, want once for each", got)
	}
}

func TestReport_IsSentAgainUntilTheHubTakesIt(t *testing.T) {
	t.Parallel()
	unavailable := &hubtest.ErrorAnswer{Status: http.StatusServiceUnavailable, Name: "unavailable", Message: "try again"}
	t.Run("the gate", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			output  string
			status  string
			summary string
			// state is where the item is once the hub took the report, and
			// findings how many wait then.
			state    string
			findings int
		}{
			{name: "passed", output: gatetest.Pass(gatePass), status: "passed", summary: gatePass, state: item.StateReviewing},
			{name: "failed", output: gatetest.Fail(gateFail, "FAIL x"), status: "failed", summary: gateFail + "\nall_tests exited 1\nFAIL x",
				state: item.StateImplementing, findings: 1},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				f.gating()
				f.speca.Print(t, tc.output)
				it, rec := f.working(t, true)
				f.hub.SetError(hubtest.RouteReportCheck, unavailable)

				for range 2 {
					if err := f.svc.Step(context.Background(), f.get(t, it.Number)); err == nil {
						t.Fatal("Step = nil while the hub takes no check report, want the hub's error")
					}
				}

				if checks := f.hub.Checks(rec.Workspace, rec.Change); len(checks) != 0 {
					t.Errorf("the hub holds the checks %+v, want none while it answers 503", checks)
				}
				failures, _ := f.sessions.recorded()
				if state, waiting := f.get(t, it.Number).State, f.waiting(t, it.Number); state != item.StateImplementing || len(waiting) != 0 || len(failures) != 0 {
					t.Errorf("before the hub took the report the item is %s with the findings %+v and the failures %+v, want it implementing with neither",
						state, waiting, failures)
				}

				f.hub.SetError(hubtest.RouteReportCheck, nil)
				f.step(t, it.Number)

				if got, want := f.check(t, rec, "nightshift-gate"), (hubtest.Check{Name: "nightshift-gate", Status: tc.status, Version: 2, Summary: tc.summary}); got != want {
					t.Errorf("the hub holds the check %+v, want the stored verdict %+v", got, want)
				}
				if checks := f.hub.Checks(rec.Workspace, rec.Change); len(checks) != 1 {
					t.Errorf("the hub holds the checks %+v, want one result", checks)
				}
				if got := len(f.speca.Runs(t)); got != 1 {
					t.Errorf("speca ran %d times, want once: a report that was not taken runs no gate again", got)
				}
				failures, _ = f.sessions.recorded()
				if state, waiting := f.get(t, it.Number).State, f.waiting(t, it.Number); state != tc.state || len(waiting) != tc.findings || len(failures) != tc.findings {
					t.Errorf("once the hub took the report the item is %s with %d findings and %d failures, want %s with %d of each",
						state, len(waiting), len(failures), tc.state, tc.findings)
				}
				if got := len(texts(f.entries(t, it.Number, "check"))); got != 1 {
					t.Errorf("the thread has %d check entries, want one", got)
				}
			})
		}
	})
	t.Run("a check another step reports", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		f := newFixture(t)
		it, rec := f.working(t, true)
		ch := f.current(t, rec)
		if err := impl.MarkEvaluated(ctx, f.svc, it.Number, ch); err != nil {
			t.Fatal(err)
		}
		if err := impl.StoreGate(ctx, f.svc, it.Number, ch, true); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var followed []impl.Report
		f.svc.OnReported("nightshift-review", func(_ context.Context, n int64, r impl.Report) error {
			mu.Lock()
			defer mu.Unlock()
			followed = append(followed, r)
			return nil
		})
		seen := func() []impl.Report {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(followed)
		}
		f.hub.SetError(hubtest.RouteReportCheck, unavailable)

		if err := f.svc.ReportCheck(ctx, it.Number, "nightshift-review", "passed", "reviewer agrees"); err == nil {
			t.Fatal("ReportCheck = nil while the hub takes no check report, want the hub's error")
		}
		if err := f.svc.Step(ctx, f.get(t, it.Number)); err == nil {
			t.Fatal("Step = nil while the hub takes no check report, want the hub's error")
		}
		if checks, state := f.hub.Checks(rec.Workspace, rec.Change), f.get(t, it.Number).State; len(checks) != 0 || state != item.StateImplementing || len(seen()) != 0 {
			t.Errorf("before the hub took the report it holds %+v, the item is %s and %d reports were followed, want none, implementing and none",
				checks, state, len(seen()))
		}

		f.hub.SetError(hubtest.RouteReportCheck, nil)
		f.step(t, it.Number)
		// Nothing is left to send: a further step sends nothing.
		f.move(t, it.Number, item.StateImplementing)
		f.step(t, it.Number)

		if got, want := f.check(t, rec, "nightshift-review"), (hubtest.Check{Name: "nightshift-review", Status: "passed", Version: 2, Summary: "reviewer agrees"}); got != want {
			t.Errorf("the hub holds the check %+v, want %+v", got, want)
		}
		want := []impl.Report{{Change: rec.Change, Version: 2, Name: "nightshift-review", Status: "passed", Summary: "reviewer agrees"}}
		if got := seen(); !reflect.DeepEqual(got, want) {
			t.Errorf("what follows the report was done for %+v, want once for %+v", got, want)
		}
		if got := texts(f.entries(t, it.Number, "check")); !slices.Equal(got, []string{"nightshift-review passed on version 2: reviewer agrees"}) {
			t.Errorf("the thread's check entries are %q, want the one of the report the hub took", got)
		}
		if taken := len(f.hub.Sent(http.MethodPut, "/checks/nightshift-review")); taken != 3 {
			t.Errorf("the hub saw %d reports of nightshift-review, want 3: two it refused and the one it took", taken)
		}
		if state := f.get(t, it.Number).State; state != item.StateReviewing {
			t.Errorf("the item is %s once the hub took the report, want it moved on to reviewing", state)
		}
	})
}

func TestReportCheckOn_RefusesAVersionThatIsNotTheCurrentOneAnyMore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	it, rec := f.working(t, true)
	// A person pushes version 3 after the verdict on version 2 was reached.
	if v := f.version(t, rec); v != 2 {
		t.Fatalf("the change is at version %d, want 2", v)
	}
	f.push(t, rec, "good day")
	var followed atomic.Int64
	f.svc.OnReported("nightshift-review", func(context.Context, int64, impl.Report) error {
		followed.Add(1)
		return nil
	})

	err := f.svc.ReportCheckOn(ctx, it.Number, rec.Change, 2, "nightshift-review", "passed", "reviewer agrees")

	if !errors.Is(err, impl.ErrStale) {
		t.Errorf("ReportCheckOn for version 2 of a change at version 3 = %v, want ErrStale", err)
	}
	f.recorded(t)
	f.step(t, it.Number)
	if sent, checks := f.hub.Sent(http.MethodPut, "/checks/nightshift-review"), f.hub.Checks(rec.Workspace, rec.Change); len(sent) != 0 || len(checks) != 0 {
		t.Errorf("the hub was sent %d reports and holds the checks %+v after the refused report and a step, want none", len(sent), checks)
	}
	if entries := texts(f.entries(t, it.Number, "check")); len(entries) != 0 || followed.Load() != 0 {
		t.Errorf("the thread has the check entries %q and %d reports were followed, want none", entries, followed.Load())
	}

	if err := f.svc.ReportCheckOn(ctx, it.Number, rec.Change, 3, "nightshift-review", "passed", "reviewer agrees"); err != nil {
		t.Fatalf("ReportCheckOn for the current version: %v", err)
	}
	if got, want := f.check(t, rec, "nightshift-review"), (hubtest.Check{Name: "nightshift-review", Status: "passed", Version: 3, Summary: "reviewer agrees"}); got != want || followed.Load() != 1 {
		t.Errorf("the hub holds the check %+v and %d reports were followed, want %+v and one", got, followed.Load(), want)
	}
}

func TestGate_NotesEachOverlappingChangeOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.gating()
	f.speca.Print(t, gatetest.Pass(gatePass))
	// Two other changes of the workspace, and the item's own.
	var others []change.Record
	for range 2 {
		other := f.planned(t)
		others = append(others, f.drafted(t, other.Number, greeting.files(t)))
	}
	it, rec := f.working(t, true)
	overlap := func(rec change.Record) hubtest.Overlap {
		return hubtest.Overlap{Change: rec.Change, Paths: []string{"greet.go"}}
	}
	note := func(rec change.Record) string { return fmt.Sprintf("overlaps change demo#%d", rec.Change) }
	f.hub.SetOverlaps(rec.Workspace, rec.Change, overlap(others[0]))

	f.step(t, it.Number)

	noted := f.entries(t, it.Number, "overlap")
	if got, want := texts(noted), []string{note(others[0])}; !slices.Equal(got, want) {
		t.Fatalf("the thread's overlap entries are %q, want %q", got, want)
	}
	if thread, err := f.inbox.Thread(ctx, it.Thread); err != nil || thread.Unread || noted[0].Unread {
		t.Errorf("the thread is unread (%v, entry %v, %v) after an overlap was noted, want it not to be", thread.Unread, noted[0].Unread, err)
	}
	if state := f.get(t, it.Number).State; state != item.StateReviewing {
		t.Errorf("the item is %s after its gate passed, want reviewing: no overlap holds it", state)
	}

	// A rework pushes version 3, which overlaps a second change too.
	f.rework(t, it.Number, impl.Finding{Source: "review", Text: "say more"})
	f.hub.SetOverlaps(rec.Workspace, rec.Change, overlap(others[0]), overlap(others[1]))
	f.thenPushing(t, rec)
	f.step(t, it.Number)

	if got, want := texts(f.entries(t, it.Number, "overlap")), []string{note(others[0]), note(others[1])}; !slices.Equal(got, want) {
		t.Errorf("the thread's overlap entries after version 3 are %q, want %q", got, want)
	}

	// A version that overlaps a change noted before writes no entry.
	f.rework(t, it.Number, impl.Finding{Source: "review", Text: "say less"})
	f.hub.SetOverlaps(rec.Workspace, rec.Change, overlap(others[1]))
	f.thenPushing(t, rec)
	f.step(t, it.Number)

	if got := texts(f.entries(t, it.Number, "overlap")); len(got) != 2 {
		t.Errorf("the thread's overlap entries after a further version are %q, want the two as before", got)
	}
	if got, state := len(f.speca.Runs(t)), f.get(t, it.Number).State; got != 3 || state != item.StateReviewing {
		t.Errorf("speca ran %d times and the item is %s, want 3 gates and the item reviewing", got, state)
	}
}

func TestGate_ReadsTheOverlapsOfAVersionAtALaterStepWhenTheHubFailedAfterItsGate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.gating()
	f.speca.Print(t, gatetest.Pass(gatePass))
	other := f.drafted(t, f.planned(t).Number, greeting.files(t))
	it, rec := f.working(t, true)
	f.hub.SetOverlaps(rec.Workspace, rec.Change, hubtest.Overlap{Change: other.Change, Paths: []string{"greet.go"}})
	// The hub fails the first read of the change after the gate ran, which
	// is the one for the overlaps.
	var failed atomic.Bool
	f.hub.OnChangeGet("demo", func() {
		if len(f.speca.Runs(t)) == 1 && failed.CompareAndSwap(false, true) {
			f.hub.SetError(hubtest.RouteChange, &hubtest.ErrorAnswer{Status: http.StatusServiceUnavailable, Name: "unavailable", Message: "try again"})
		}
	})

	if err := f.svc.Step(ctx, f.get(t, it.Number)); err == nil {
		t.Fatal("Step = nil while the hub does not answer for the change after the gate, want the hub's error")
	}
	if noted := texts(f.entries(t, it.Number, "overlap")); !failed.Load() || len(noted) != 0 {
		t.Fatalf("the hub failed a read: %v, and the thread has the overlap entries %q; want a failed read and no entry yet", failed.Load(), noted)
	}

	f.hub.OnChangeGet("demo", nil)
	f.hub.SetError(hubtest.RouteChange, nil)
	f.step(t, it.Number)

	if got, want := texts(f.entries(t, it.Number, "overlap")), []string{fmt.Sprintf("overlaps change demo#%d", other.Change)}; !slices.Equal(got, want) {
		t.Errorf("the thread's overlap entries after a later step are %q, want %q", got, want)
	}
	if runs, state := len(f.speca.Runs(t)), f.get(t, it.Number).State; runs != 1 || state != item.StateReviewing {
		t.Errorf("speca ran %d times and the item is %s, want one gate and the item reviewing", runs, state)
	}
	// Once read, the overlaps of the version are not read again.
	reads := len(f.hub.Sent(http.MethodGet, fmt.Sprintf("/changes/%d", rec.Change)))
	f.move(t, it.Number, item.StateImplementing)
	f.hub.SetOverlaps(rec.Workspace, rec.Change)
	f.step(t, it.Number)
	if again := len(f.hub.Sent(http.MethodGet, fmt.Sprintf("/changes/%d", rec.Change))) - reads; again != 1 {
		t.Errorf("a further step of the gated version read the change %d times, want once: its overlaps were read", again)
	}
}

// resolved is path with every link in it followed.
func resolved(t *testing.T, path string) string {
	t.Helper()
	out, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("resolving %s: %v", path, err)
	}
	return out
}

func TestReport_TheHubRefusesIsTakenToThePersonOnce(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		answer *hubtest.ErrorAnswer
		reason string
	}{
		{name: "a summary the hub does not take", reason: "400 validation_error",
			answer: &hubtest.ErrorAnswer{Status: http.StatusBadRequest, Name: "validation_error", Message: "summary is not valid"}},
		{name: "a change that was closed", reason: "404 not_found",
			answer: &hubtest.ErrorAnswer{Status: http.StatusNotFound, Name: "not_found", Message: "no such change"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.gating()
			f.speca.Print(t, gatetest.Pass(gatePass))
			it, rec := f.working(t, true)
			f.hub.SetError(hubtest.RouteReportCheck, tc.answer)

			// The scheduler calls no step of an item with an open decision;
			// a step called all the same sends nothing.
			for range 3 {
				f.step(t, it.Number)
			}

			if sent := f.hub.Sent(http.MethodPut, "/checks/nightshift-gate"); len(sent) != 1 {
				t.Errorf("the report was sent %d times, want once: the hub's answer will not change", len(sent))
			}
			failures, opened := f.sessions.recorded()
			if len(failures) != 0 || len(opened) != 1 || len(opened[0].reasons) != 1 || !strings.Contains(opened[0].reasons[0], tc.reason) ||
				!strings.Contains(opened[0].reasons[0], "nightshift-gate") {
				t.Fatalf("the scheduler was given the failures %+v and the decisions %+v, want one decision whose reason names nightshift-gate and %s",
					failures, opened, tc.reason)
			}
			open := f.decisions(t, it.Number)
			if len(open) != 1 || open[0].Kind != sched.KindSessionFailed {
				t.Fatalf("the item's open decisions are %+v, want one session_failed", open)
			}
			if state := f.get(t, it.Number).State; state != item.StateImplementing {
				t.Errorf("the item is %s while the hub holds no verdict, want implementing", state)
			}

			// The person had the hub's refusal seen to and asks for the step
			// again: the stored verdict is sent, and no gate runs for it.
			f.hub.SetError(hubtest.RouteReportCheck, nil)
			if _, err := f.inbox.Answer(context.Background(), open[0].ID, inbox.Answer{Option: "retry"}); err != nil {
				t.Fatalf("answering the decision: %v", err)
			}
			f.step(t, it.Number)

			if got, want := f.check(t, rec, "nightshift-gate"), (hubtest.Check{Name: "nightshift-gate", Status: "passed", Version: 2, Summary: gatePass}); got != want {
				t.Errorf("the hub holds the check %+v, want the stored verdict %+v", got, want)
			}
			if got := len(f.speca.Runs(t)); got != 1 {
				t.Errorf("speca ran %d times, want once", got)
			}
			if state := f.get(t, it.Number).State; state != item.StateReviewing {
				t.Errorf("the item is %s once the hub took the report, want reviewing", state)
			}
		})
	}
}

func TestReportCheck_IsNotDelayedByAReportOfAnotherItemTheHubDoesNotAnswer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	slow, _ := f.working(t, true)
	it, rec := f.working(t, true)
	f.holding(t, hubtest.RouteReportCheck, http.MethodPut, "/checks/nightshift-review", func(ctx context.Context) {
		f.svc.ReportCheck(ctx, slow.Number, "nightshift-review", "passed", "reviewer agrees")
	})

	answers(t, "ReportCheck", func() {
		if err := f.svc.ReportCheck(context.Background(), it.Number, "nightshift-review", "failed", "reviewer disagrees"); err != nil {
			t.Errorf("ReportCheck: %v", err)
		}
	})

	if got, want := f.check(t, rec, "nightshift-review"), (hubtest.Check{Name: "nightshift-review", Status: "failed", Version: 2, Summary: "reviewer disagrees"}); got != want {
		t.Errorf("the hub holds the check %+v, want %+v", got, want)
	}
}
