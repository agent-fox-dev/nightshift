package impl_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// path is the states an item goes through to landing, in order.
var path = []string{item.StateNew, item.StatePlanning, item.StateAwaitingApproval, item.StateReady, item.StateImplementing,
	item.StateReviewing, item.StateLanding, item.StateVerifying, item.StatePublishing, item.StateDone}

// in creates a change request with the greeting package kept for it and
// moves it to the state state.
func (f *fixture) in(t *testing.T, state string) item.Item {
	t.Helper()
	ctx := context.Background()
	it, err := f.items.Create(ctx, item.NewItem{Workspace: "demo", Text: "Greet the person"})
	if err != nil {
		t.Fatalf("creating an item: %v", err)
	}
	f.plans.keep(it.Number, greetingDir)
	if state == item.StateAbandoned {
		if it, err = f.items.Abandon(ctx, it.Number, "not wanted"); err != nil {
			t.Fatalf("abandoning item %d: %v", it.Number, err)
		}
		return it
	}
	for _, next := range path[1:] {
		if it.State == state {
			break
		}
		it = f.move(t, it.Number, next)
	}
	return it
}

// all is every entry of item n's thread, in order.
func (f *fixture) all(t *testing.T, n int64) []inbox.Entry {
	t.Helper()
	all, err := f.inbox.Entries(context.Background(), f.get(t, n).Thread)
	if err != nil {
		t.Fatalf("Entries of item %d: %v", n, err)
	}
	return all
}

// texts is the texts of entries, in order.
func texts(entries []inbox.Entry) []string {
	out := []string{}
	for _, e := range entries {
		out = append(out, e.Text)
	}
	return out
}

// rework stores findings for the item n.
func (f *fixture) rework(t *testing.T, n int64, findings ...impl.Finding) {
	t.Helper()
	if err := f.svc.Rework(context.Background(), n, findings); err != nil {
		t.Fatalf("Rework(%d): %v", n, err)
	}
}

// history is the findings of the item n an accepted rework was given.
func (f *fixture) history(t *testing.T, n int64) []impl.Answered {
	t.Helper()
	h, err := f.svc.History(context.Background(), n)
	if err != nil {
		t.Fatalf("History(%d): %v", n, err)
	}
	return h
}

// findingsOf is the findings file of the request req, as the JSON it is.
func findingsOf(t *testing.T, req sched.Request) []map[string]any {
	t.Helper()
	return inputOf(t, req, "findings")
}

// inputOf is the input name of the request req, a JSON array, as the JSON
// it is.
func inputOf(t *testing.T, req sched.Request, name string) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := json.Unmarshal([]byte(req.Inputs[name]), &out); err != nil {
		t.Fatalf("the input %s of the request is %q, want a JSON array: %v", name, req.Inputs[name], err)
	}
	return out
}

// answering scripts a session that completes with the result file result
// and pushes nothing.
func answering(result string) func(sched.Request) (session.RunResult, error) {
	return func(sched.Request) (session.RunResult, error) {
		return session.RunResult{ID: "s-2", Outcome: session.Completed, ResultFile: []byte(result)}, nil
	}
}

func TestRework_StoresFindingsAndSendsTheItemBack(t *testing.T) {
	t.Parallel()
	cases := []struct {
		// state is the state the item is in, and want the one it is in
		// after the call.
		state, want string
	}{
		{state: item.StateReady, want: item.StateReady},
		{state: item.StateImplementing, want: item.StateImplementing},
		{state: item.StateReviewing, want: item.StateImplementing},
		{state: item.StateLanding, want: item.StateImplementing},
	}
	for _, tc := range cases {
		t.Run(tc.state, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			it := f.in(t, tc.state)
			moves := len(f.entries(t, it.Number, "state"))

			err := f.svc.Rework(ctx, it.Number, []impl.Finding{
				{Source: "review", Text: "a", File: "x.go", Line: 3},
				{Source: "person", Text: "b"},
			})

			if err != nil {
				t.Fatalf("Rework: %v", err)
			}
			want := []impl.Finding{
				{ID: "f1", Source: "review", Text: "a", File: "x.go", Line: 3},
				{ID: "f2", Source: "person", Text: "b", Binding: true},
			}
			if got := f.waiting(t, it.Number); !reflect.DeepEqual(got, want) {
				t.Fatalf("the findings waiting are\n%+v, want\n%+v", got, want)
			}
			if state := f.get(t, it.Number).State; state != tc.want {
				t.Errorf("the item is %s, want %s", state, tc.want)
			}
			entries := f.entries(t, it.Number, "state")
			if tc.want == tc.state {
				if len(entries) != moves {
					t.Errorf("the thread has %d state entries, want the %d it had", len(entries), moves)
				}
			} else if text := tc.state + " -> implementing: rework: 2 findings (review, person)"; len(entries) != moves+1 ||
				entries[len(entries)-1].Text != text {
				t.Errorf("the thread's state entries are %q, want one more: %q", texts(entries), text)
			}
			if n := f.sessions.Woken(); n != 1 {
				t.Errorf("the scheduler was woken %d times, want once", n)
			}

			// A caller that is called twice may call twice with its own id.
			for round := 1; round <= 2; round++ {
				f.rework(t, it.Number, impl.Finding{ID: "blocked-5", Source: "person", Text: "c"})
			}
			want = append(want, impl.Finding{ID: "blocked-5", Source: "person", Text: "c", Binding: true})
			if got := f.waiting(t, it.Number); !reflect.DeepEqual(got, want) {
				t.Fatalf("the findings waiting after one id was given twice are\n%+v, want\n%+v", got, want)
			}
			f.restart(t)
			if got := f.waiting(t, it.Number); !reflect.DeepEqual(got, want) {
				t.Errorf("the findings waiting after a restart are\n%+v, want\n%+v", got, want)
			}
			// The ids go on from the newest, whatever id a caller gave.
			f.rework(t, it.Number, impl.Finding{Source: "gate", Text: "d"})
			if got := ids(f.waiting(t, it.Number)); !reflect.DeepEqual(got, []string{"f1", "f2", "blocked-5", "f3"}) {
				t.Errorf("the ids after a further finding are %q, want f1, f2, blocked-5, f3", got)
			}
		})
	}
}

func TestRework_CalledAgainMovesTheItemOnlyWhileAFindingOfTheCallWaits(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// settled has an accepted rework take the finding before the call is
		// repeated.
		settled bool
		// want is the state of the item after the repeated call, and woken
		// whether the call wakes the scheduler.
		want  string
		woken bool
	}{
		{name: "the finding still waits", want: item.StateImplementing, woken: true},
		{name: "an accepted rework was given the finding", settled: true, want: item.StateReviewing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			it, rec := f.working(t, true)
			finding := impl.Finding{ID: "gate-1-2", Source: "gate", Text: "tests fail"}
			f.rework(t, it.Number, finding)
			if tc.settled {
				f.thenPushing(t, rec)
				f.step(t, it.Number)
				if waiting := f.waiting(t, it.Number); len(waiting) != 0 {
					t.Fatalf("the findings %+v wait after the accepted rework, want none", waiting)
				}
			}
			// The item went on, or the move of an earlier call failed.
			f.move(t, it.Number, item.StateReviewing)
			moves, woken := len(f.entries(t, it.Number, "state")), f.sessions.Woken()

			if err := f.svc.Rework(ctx, it.Number, []impl.Finding{finding}); err != nil {
				t.Fatalf("Rework called again: %v", err)
			}

			if state := f.get(t, it.Number).State; state != tc.want {
				t.Errorf("the item is %s after the repeated call, want %s", state, tc.want)
			}
			entries := texts(f.entries(t, it.Number, "state"))
			if tc.want == item.StateReviewing && len(entries) != moves {
				t.Errorf("the repeated call wrote the state entry %q, want none", entries[len(entries)-1])
			}
			if tc.want == item.StateImplementing && (len(entries) != moves+1 || entries[len(entries)-1] != "reviewing -> implementing: rework: 1 findings (gate)") {
				t.Errorf("the thread's state entries after the repeated call are %q, want one more for the rework", entries)
			}
			if got := f.sessions.Woken() - woken; (got == 1) != tc.woken || got > 1 {
				t.Errorf("the repeated call woke the scheduler %d times, want it woken: %v", got, tc.woken)
			}
			if stored := len(f.waiting(t, it.Number)) + len(f.history(t, it.Number)); stored != 1 {
				t.Errorf("the item has %d findings after the repeated call, want the one", stored)
			}
		})
	}
}

func TestRework_RefusesWhatItCannotStore(t *testing.T) {
	t.Parallel()
	good := impl.Finding{Source: "review", Text: "x"}
	cases := []struct {
		name string
		// state is the state of the item; unknown asks for an item that
		// does not exist.
		state    string
		unknown  bool
		findings []impl.Finding
		want     error
	}{
		{name: "no finding", state: item.StateImplementing, want: impl.ErrInvalid},
		{name: "a finding without a text", state: item.StateImplementing,
			findings: []impl.Finding{{Source: "review", Text: ""}}, want: impl.ErrInvalid},
		{name: "a finding of an unknown source", state: item.StateImplementing,
			findings: []impl.Finding{{Source: "robot", Text: "x"}}, want: impl.ErrInvalid},
		{name: "a good finding and a bad one", state: item.StateImplementing,
			findings: []impl.Finding{good, {Source: "robot", Text: "x"}}, want: impl.ErrInvalid},
		{name: "an item that does not exist", unknown: true, findings: []impl.Finding{good}, want: item.ErrNotFound},
		{name: "an item that is new", state: item.StateNew, findings: []impl.Finding{good}, want: impl.ErrState},
		{name: "an item that is planning", state: item.StatePlanning, findings: []impl.Finding{good}, want: impl.ErrState},
		{name: "an item that awaits approval", state: item.StateAwaitingApproval, findings: []impl.Finding{good}, want: impl.ErrState},
		{name: "an item that is verifying", state: item.StateVerifying, findings: []impl.Finding{good}, want: impl.ErrState},
		{name: "an item that is publishing", state: item.StatePublishing, findings: []impl.Finding{good}, want: impl.ErrState},
		{name: "an item that is done", state: item.StateDone, findings: []impl.Finding{good}, want: impl.ErrState},
		{name: "an item that is abandoned", state: item.StateAbandoned, findings: []impl.Finding{good}, want: impl.ErrState},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			n := int64(999)
			var entries []inbox.Entry
			if !tc.unknown {
				n = f.in(t, tc.state).Number
				entries = f.all(t, n)
			}

			err := f.svc.Rework(ctx, n, tc.findings)

			if !errors.Is(err, tc.want) {
				t.Errorf("Rework = %v, want an error that is %v", err, tc.want)
			}
			if got := f.waiting(t, n); len(got) != 0 {
				t.Errorf("%d findings wait after the refused call, want none: %+v", len(got), got)
			}
			if woken := f.sessions.Woken(); woken != 0 {
				t.Errorf("the scheduler was woken %d times, want not at all", woken)
			}
			if tc.unknown {
				return
			}
			if after := f.all(t, n); len(after) != len(entries) {
				t.Errorf("the thread has %d entries after the refused call, want the %d it had", len(after), len(entries))
			}
			if state := f.get(t, n).State; state != tc.state {
				t.Errorf("the item is %s after the refused call, want it left %s", state, tc.state)
			}
		})
	}
}

func TestReworkUnlessLanding_RefusesAnItemThatIsLandingAndStoresNothing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, state string
		// lands moves the item from reviewing to landing once the
		// findings are stored and before the item is moved.
		lands bool
		want  error
		// after is the state of the item after the call, and waits whether
		// the finding waits.
		after string
		waits bool
	}{
		{name: "an item that is reviewing", state: item.StateReviewing, after: item.StateImplementing, waits: true},
		{name: "an item read as landing", state: item.StateLanding, want: impl.ErrLanding, after: item.StateLanding},
		{name: "an item that lands while the findings are stored", state: item.StateReviewing, lands: true,
			want: impl.ErrLanding, after: item.StateLanding},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			it := f.in(t, tc.state)
			if tc.lands {
				impl.OnStored(f.svc, func(n int64) { f.move(t, n, item.StateLanding) })
			}

			err := f.svc.ReworkUnlessLanding(ctx, it.Number, []impl.Finding{{ID: "note-1", Source: "person", Text: "b"}})

			if !errors.Is(err, tc.want) {
				t.Fatalf("ReworkUnlessLanding = %v, want %v", err, tc.want)
			}
			if state := f.get(t, it.Number).State; state != tc.after {
				t.Errorf("the item is %s, want %s", state, tc.after)
			}
			if got := f.waiting(t, it.Number); (len(got) == 1) != tc.waits || len(got) > 1 {
				t.Errorf("the findings waiting are %+v, want the note's only if the item was reworked", got)
			}
		})
	}
}

func TestStep_StartsAReworkWithTheFindingsWaiting(t *testing.T) {
	t.Parallel()
	gateFinding := impl.Finding{Source: "gate", Text: "tests fail", Output: "FAIL x"}
	personFinding := impl.Finding{Source: "person", Text: "keep the log line"}
	reviewFinding := impl.Finding{Source: "review", Text: "no test", File: "greet.go", Line: 4, Criterion: "REQ-1.1"}
	cases := []struct {
		name string
		// finished is whether the package at the change's head has every
		// task done.
		finished bool
		// waiting is the findings stored before the step.
		waiting []impl.Finding
		prompt  string
		// input names the one input the session is given, empty for none,
		// and findings is what it holds.
		input    string
		findings []map[string]any
	}{
		{name: "a package with every task done", finished: true, waiting: []impl.Finding{gateFinding, personFinding, reviewFinding},
			prompt: "/af-impl .specs/12_greeting --unattended --rework {input:findings} --result {result}", input: "findings",
			findings: []map[string]any{
				{"id": "f1", "source": "gate", "text": "tests fail", "output": "FAIL x"},
				{"id": "f2", "source": "person", "text": "keep the log line", "binding": true},
				{"id": "f3", "source": "review", "text": "no test", "file": "greet.go", "line": float64(4), "criterion": "REQ-1.1"},
			}},
		{name: "a package with a task to do", waiting: []impl.Finding{gateFinding, reviewFinding},
			prompt: "/af-impl .specs/12_greeting --unattended --no-merge --result {result}"},
		{name: "a package with a task to do and a finding of the person", waiting: []impl.Finding{gateFinding, personFinding, reviewFinding},
			prompt: "/af-impl .specs/12_greeting --unattended --no-merge --result {result}\n" +
				"Findings of the person, each of which must be followed: {input:notes}", input: "notes",
			findings: []map[string]any{{"id": "f2", "source": "person", "text": "keep the log line", "binding": true}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, rec := f.working(t, tc.finished)
			f.rework(t, it.Number, tc.waiting...)
			before := ids(f.waiting(t, it.Number))

			f.step(t, it.Number)

			asked := f.sessions.Asked()
			if len(asked) != 1 {
				t.Fatalf("the step asked for %d sessions, want 1: %+v", len(asked), asked)
			}
			req := asked[0]
			if req.Accept == nil {
				t.Error("the request has no accept function")
			}
			if req.Item != it.Number || req.Role != session.RoleImplementer || req.Step != "implement" ||
				req.Fork != rec.Fork || req.Branch != rec.Branch || req.Prompt != tc.prompt {
				t.Errorf("the step asked for %+v, want an implementer session of the step implement on %s at %s with the prompt %q",
					req.Spec, rec.Fork, rec.Branch, tc.prompt)
			}
			if tc.input == "" {
				if len(req.Inputs) != 0 {
					t.Errorf("the request has the inputs %v, want none", req.Inputs)
				}
			} else if got := inputOf(t, req, tc.input); len(req.Inputs) != 1 || !reflect.DeepEqual(got, tc.findings) {
				t.Errorf("the request's inputs are %v, want the input %s alone with\n%v", req.Inputs, tc.input, tc.findings)
			}
			if got := ids(f.waiting(t, it.Number)); !reflect.DeepEqual(got, before) {
				t.Errorf("the findings waiting after a session that did not complete are %q, want %q", got, before)
			}
		})
	}
}

func TestStep_TakesThePersonsFindingsGivenWithTheFirstImplementationOutOfTheWaitingOnes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	it, rec := f.working(t, false)
	f.rework(t, it.Number, impl.Finding{Source: "gate", Text: "tests fail"}, impl.Finding{Source: "person", Text: "keep the log line"})
	f.sessions.Then(func(sched.Request) (session.RunResult, error) {
		f.push(t, rec, "hello")
		// A finding stored while the session runs was not given to it.
		if err := f.svc.Rework(ctx, it.Number, []impl.Finding{{Source: "person", Text: "greet by name"}}); err != nil {
			return session.RunResult{}, err
		}
		return session.RunResult{ID: "s-1", Outcome: session.Completed, ResultFile: []byte(`{"outcome": "complete"}`)}, nil
	})

	f.step(t, it.Number)

	if answers := f.sessions.Accepted(); len(answers) != 1 || answers[0] != nil {
		t.Fatalf("the accept function answered %v, want nil once", answers)
	}
	wantHistory := []impl.Answered{{Finding: impl.Finding{ID: "f2", Source: "person", Text: "keep the log line", Binding: true},
		Reply: impl.Reply{Text: "given with the first implementation"}}}
	if got := f.history(t, it.Number); !reflect.DeepEqual(got, wantHistory) {
		t.Errorf("the history is %+v, want %+v", got, wantHistory)
	}
	// The findings of another source and the one stored meanwhile start
	// the rework that follows.
	if got := ids(f.waiting(t, it.Number)); !reflect.DeepEqual(got, []string{"f1", "f3"}) {
		t.Errorf("the findings waiting are %q, want f1 and f3", got)
	}
	asked := f.sessions.Asked()
	if len(asked) != 2 {
		t.Fatalf("%d sessions were asked for, want the first implementation and a rework", len(asked))
	}
	var given []any
	for _, f := range findingsOf(t, asked[1]) {
		given = append(given, f["id"])
	}
	if !reflect.DeepEqual(given, []any{"f1", "f3"}) {
		t.Errorf("the rework was given the findings %q, want f1 and f3", given)
	}
}

func TestRework_WritesTheRepliesOfASessionItRefuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	it, rec := f.working(t, true)
	f.rework(t, it.Number, impl.Finding{Source: "review", Text: "no test"}, impl.Finding{Source: "gate", Text: "tests fail"})
	long := strings.Repeat("é", 3000)
	f.sessions.Then(answering(`{"outcome": "nothing_changed", "replies": [
		{"id": "f1", "action": "declined", "text": "the test already covers it"},
		{"id": "f2", "action": "not_reproduced", "text": "passes"},
		{"id": "zz", "action": "fixed", "text": "x"},
		{"id": "f2", "action": "failed", "text": "` + long + `"}]}`))

	f.step(t, it.Number)

	want := []string{"f1 declined: the test already covers it", "f2 not_reproduced: passes", "zz fixed: x",
		"f2 failed: " + strings.Repeat("é", 2000-len("f2 failed: "))}
	if got := texts(f.entries(t, it.Number, "reply")); !reflect.DeepEqual(got, want) {
		t.Errorf("the thread's reply entries are %s, want %s", brief(got), brief(want))
	}
	th, err := f.inbox.Thread(ctx, f.get(t, it.Number).Thread)
	if err != nil || th.Unread {
		t.Errorf("the thread is unread: %v, %v; want it left read", th.Unread, err)
	}
	if answers := f.sessions.Accepted(); len(answers) != 1 || answers[0] == nil {
		t.Fatalf("the accept function answered %v, want one error", answers)
	}
	if got := f.history(t, it.Number); len(got) != 0 {
		t.Errorf("the history after a refused session is %+v, want none", got)
	}

	// The replies are kept with their findings: a later session that is
	// accepted and answers f1 only leaves f2 with the reply it had.
	f.sessions.Then(func(sched.Request) (session.RunResult, error) {
		f.push(t, rec, "good day")
		return session.RunResult{ID: "s-3", Outcome: session.Completed,
			ResultFile: []byte(`{"outcome": "reworked", "replies": [{"id": "f1", "action": "fixed", "text": "added"}]}`)}, nil
	})
	f.step(t, it.Number)
	wantHistory := []impl.Answered{
		{Finding: impl.Finding{ID: "f1", Source: "review", Text: "no test"}, Reply: impl.Reply{Action: "fixed", Text: "added"}},
		{Finding: impl.Finding{ID: "f2", Source: "gate", Text: "tests fail"}, Reply: impl.Reply{Action: "failed", Text: long}},
	}
	if got := f.history(t, it.Number); !reflect.DeepEqual(got, wantHistory) {
		t.Errorf("the history after the accepted session is\n%.300v, want\n%.300v", got, wantHistory)
	}
}

func TestRework_AcceptsASessionThatPushedAVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	it, rec := f.working(t, true)
	f.rework(t, it.Number, impl.Finding{Source: "review", Text: "no test"})
	seen := f.evaluations()
	f.sessions.Then(func(sched.Request) (session.RunResult, error) {
		f.push(t, rec, "good day")
		// A finding stored while the session runs was not given to it.
		if err := f.svc.Rework(ctx, it.Number, []impl.Finding{{Source: "person", Text: "greet by name"}}); err != nil {
			return session.RunResult{}, err
		}
		return session.RunResult{ID: "s-2", Outcome: session.Completed, ResultFile: []byte(`{"outcome": "reworked",
			"replies": [{"id": "f1", "action": "fixed", "text": "done", "commit": "abc"}],
			"open_items": [{"title": "Follow-up"}]}`)}, nil
	})

	f.step(t, it.Number)

	if answers := f.sessions.Accepted(); len(answers) != 1 || answers[0] != nil {
		t.Fatalf("the accept function answered %v, want nil once", answers)
	}
	if got := ids(f.waiting(t, it.Number)); !reflect.DeepEqual(got, []string{"f2"}) {
		t.Errorf("the findings waiting are %q, want f2 alone", got)
	}
	wantHistory := []impl.Answered{
		{Finding: impl.Finding{ID: "f1", Source: "review", Text: "no test"}, Reply: impl.Reply{Action: "fixed", Text: "done"}},
	}
	if got := f.history(t, it.Number); !reflect.DeepEqual(got, wantHistory) {
		t.Errorf("the history is %+v, want %+v", got, wantHistory)
	}
	if kids := f.children(t, it.Number); len(kids) != 1 || kids[0].Title != "Follow-up" || kids[0].Kind != item.KindDefect {
		t.Errorf("the linked items are %+v, want one defect titled Follow-up", kids)
	}
	if got, want := seen(), []evaluated{{item: it.Number, change: rec.Change, version: 3}}; !reflect.DeepEqual(got, want) {
		t.Errorf("the evaluation was asked for %+v, want %+v", got, want)
	}
	if gate, err := f.svc.GateOf(ctx, it.Number, rec.Change, 3); err != nil || gate.Ran {
		t.Errorf("GateOf the new version = %+v, %v; want no verdict of the gate for it", gate, err)
	}
	if state := f.get(t, it.Number).State; state != item.StateImplementing {
		t.Errorf("the item is %s, want implementing", state)
	}

	// The finding that waited through the session starts the next rework,
	// once the version the session pushed is evaluated.
	asked := f.sessions.Asked()
	if len(asked) != 2 {
		t.Fatalf("%d sessions were asked for, want 2", len(asked))
	}
	want := []map[string]any{{"id": "f2", "source": "person", "text": "greet by name", "binding": true}}
	if got := findingsOf(t, asked[1]); !reflect.DeepEqual(got, want) {
		t.Errorf("the next rework's findings are %v, want %v", got, want)
	}
}

func TestRework_TakesRepliesThatAreNoListAsNone(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		result string
		// want is the reply entries of the thread.
		want []string
	}{
		{name: "a text", result: `{"outcome": "reworked", "replies": "f1 is fixed"}`, want: []string{}},
		{name: "an object", result: `{"outcome": "reworked", "replies": {"f1": "fixed"}}`, want: []string{}},
		{name: "a list with an entry that is no object", result: `{"replies": ["fixed", {"id": "f1", "action": "fixed", "text": "done"}]}`,
			want: []string{"f1 fixed: done"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, rec := f.working(t, true)
			f.rework(t, it.Number, impl.Finding{Source: "review", Text: "no test"})
			f.sessions.Then(func(sched.Request) (session.RunResult, error) {
				f.push(t, rec, "good day")
				return session.RunResult{ID: "s-2", Outcome: session.Completed, ResultFile: []byte(tc.result)}, nil
			})

			f.step(t, it.Number)

			if answers := f.sessions.Accepted(); len(answers) != 1 || answers[0] != nil {
				t.Fatalf("the accept function answered %v, want nil once: the session pushed a version", answers)
			}
			if got := texts(f.entries(t, it.Number, "reply")); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("the thread's reply entries are %q, want %q", got, tc.want)
			}
			if got, waiting := ids(findingsIn(f.history(t, it.Number))), f.waiting(t, it.Number); !reflect.DeepEqual(got, []string{"f1"}) || len(waiting) != 0 {
				t.Errorf("the history holds %q and %+v wait, want f1 in the history and none waiting", got, waiting)
			}
		})
	}
}

// findingsIn is the findings of answered, in order.
func findingsIn(answered []impl.Answered) []impl.Finding {
	out := []impl.Finding{}
	for _, a := range answered {
		out = append(out, a.Finding)
	}
	return out
}

func TestRework_RefusesASessionWithoutANewVersion(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"nothing_changed", "rework_failed", "push_failed", "reworked"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it, _ := f.working(t, true)
			f.rework(t, it.Number, impl.Finding{Source: "gate", Text: "tests fail"})
			seen := f.evaluations()
			f.sessions.Then(answering(`{"outcome": "` + outcome + `", "open_items": [{"title": "Follow-up"}]}`))

			f.step(t, it.Number)

			answers := f.sessions.Accepted()
			if len(answers) != 1 || answers[0] == nil || answers[0].Error() != "no new version" {
				t.Fatalf("the accept function answered %v, want the error %q once", answers, "no new version")
			}
			if got := ids(f.waiting(t, it.Number)); !reflect.DeepEqual(got, []string{"f1"}) {
				t.Errorf("the findings waiting are %q, want f1 still", got)
			}
			if state := f.get(t, it.Number).State; state != item.StateImplementing {
				t.Errorf("the item is %s, want it left implementing", state)
			}
			if kids := f.children(t, it.Number); len(kids) != 0 {
				t.Errorf("the refused session made %d linked items, want none", len(kids))
			}
			if got := seen(); len(got) != 0 {
				t.Errorf("the evaluation was asked for %+v, want nothing evaluated", got)
			}

			f.step(t, it.Number)
			asked := f.sessions.Asked()
			if len(asked) != 2 {
				t.Fatalf("%d sessions were asked for, want 2", len(asked))
			}
			if got := findingsOf(t, asked[1]); len(got) != 1 || got[0]["id"] != "f1" {
				t.Errorf("the next rework's findings are %v, want f1 again", got)
			}
		})
	}
}
