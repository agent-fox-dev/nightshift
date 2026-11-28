package plan_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

func TestStepPlanning_AsksForThePlannerOfTheItemsPackage(t *testing.T) {
	t.Parallel()
	const prompt = "/af-spec {input:text} --unattended --number 05 --no-activate --result {result}"
	tests := []struct {
		name string
		// make creates the item in new.
		make func(t *testing.T, f *fixture) item.Item
		// wantPrompt and wantText are the session's prompt and its input
		// text.
		wantPrompt, wantText string
	}{
		{
			name: "a change request",
			make: func(t *testing.T, f *fixture) item.Item {
				it, err := f.items.Create(context.Background(), item.NewItem{Workspace: "demo", Text: "Add a greeting endpoint"})
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				return it
			},
			wantPrompt: prompt, wantText: "Add a greeting endpoint",
		},
		{
			name:       "a defect",
			make:       func(t *testing.T, f *fixture) item.Item { return f.text(t, "demo", item.KindDefect) },
			wantPrompt: prompt + " --defect", wantText: "Sort the list",
		},
		{
			name: "an item imported from an issue with two comments",
			make: func(t *testing.T, f *fixture) item.Item {
				f.hub.AddIssue("demo", hubtest.Issue{Number: 3, Title: "T", Body: "B",
					Comments: []hubtest.Comment{{Author: "ann", Body: "c1"}, {Author: "bob", Body: "c2"}}})
				it, err := f.items.ImportIssue(context.Background(), item.IssueImport{Workspace: "demo", Issue: 3})
				if err != nil {
					t.Fatalf("ImportIssue: %v", err)
				}
				return it
			},
			wantPrompt: prompt, wantText: "# T\n\nB\n\n## Comment by ann\n\nc1\n\n## Comment by bob\n\nc2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.setSpecs(t, "01_a", "02_b", "03_c", "04_d")
			it := tt.make(t, f)
			f.walk(t, it.Number, item.StatePlanning)
			// The session stops before it wrote anything, so that the step
			// returns after asking.
			f.sessions.thenResult(session.RunResult{Outcome: session.Interrupted})

			if err := f.step(t, it.Number); err != nil {
				t.Fatalf("StepPlanning = %v, want nil", err)
			}

			asked := f.sessions.asked()
			if len(asked) != 1 {
				t.Fatalf("the step asked for %d sessions, want one", len(asked))
			}
			spec := asked[0].Spec
			want := session.Spec{Item: it.Number, Role: session.RolePlanner, Step: "plan", Fork: forkOf(it.Number),
				Branch: fmt.Sprintf("item-%d", it.Number), Prompt: tt.wantPrompt, Inputs: map[string]string{"text": tt.wantText}}
			if spec.Accept == nil {
				t.Error("the session has no acceptance function, want the planner's")
			}
			spec.Accept = nil
			if !reflect.DeepEqual(spec, want) {
				t.Errorf("the session asked for is\n%+v, want\n%+v", spec, want)
			}
			if asked[0].Class != sched.ClassItem {
				t.Errorf("the request's class is %v, want none", asked[0].Class)
			}
			if _, ok := f.hub.Fork(forkOf(it.Number)); !ok {
				t.Errorf("the hub holds no fork %s, want the item's", forkOf(it.Number))
			}
			if p := f.stored(t, it.Number); p.Number != "05" {
				t.Errorf("the item's package number is %q, want 05", p.Number)
			}
		})
	}
}

func TestStepPlanning_LeavesThePlanAsItWasWhenTheSessionDidNotComplete(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// session is the planner session the scheduler answers with; it
		// may end the step's context.
		session func(stop context.CancelFunc) (session.RunResult, error)
		// wantErr is what the step returns, nil for none.
		wantErr error
	}{
		{
			name: "the session failed",
			session: func(context.CancelFunc) (session.RunResult, error) {
				return session.RunResult{ID: "s-1", Outcome: session.Failed, Reason: "boom"}, nil
			},
		},
		{
			name: "the session was interrupted",
			session: func(context.CancelFunc) (session.RunResult, error) {
				return session.RunResult{ID: "s-1", Outcome: session.Interrupted}, nil
			},
		},
		{
			name: "the session was not started",
			session: func(context.CancelFunc) (session.RunResult, error) {
				return session.RunResult{}, fmt.Errorf("item at its limit: %w", sched.ErrNotStarted)
			},
		},
		{
			name: "the context was cancelled",
			session: func(stop context.CancelFunc) (session.RunResult, error) {
				stop()
				return session.RunResult{}, context.Canceled
			},
			wantErr: context.Canceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			it := f.planned(t, item.KindChangeRequest)
			f.number(t, it.Number)
			before := f.stored(t, it.Number)

			var asked []sched.Request
			for range 2 {
				ctx, stop := context.WithCancel(context.Background())
				f.sessions.then(func(sched.Request) (session.RunResult, error) { return tt.session(stop) })
				err := f.svc.StepPlanning(ctx, f.get(t, it.Number))
				stop()
				if !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil) {
					t.Fatalf("StepPlanning = %v, want %v", err, tt.wantErr)
				}
				if got := f.stored(t, it.Number); !reflect.DeepEqual(got, before) {
					t.Errorf("the plan after the step is\n%+v, want it as it was:\n%+v", got, before)
				}
				asked = f.sessions.asked()
			}

			if len(asked) != 2 {
				t.Fatalf("two steps asked for %d sessions, want one each", len(asked))
			}
			if asked[0].Role != session.RolePlanner || asked[1].Prompt != asked[0].Prompt || !maps.Equal(asked[1].Inputs, asked[0].Inputs) {
				t.Errorf("the second step asked for\n%+v, want the planner session of the first again:\n%+v", asked[1].Spec, asked[0].Spec)
			}
			if texts := f.entries(t, it.Number, "plan_written"); len(texts) != 0 {
				t.Errorf("the thread holds the entries %q, want none for a session that did not complete", texts)
			}
			if changes := f.hub.Changes("demo"); len(changes) != 0 {
				t.Errorf("the hub holds the changes %+v, want none", changes)
			}
			if _, err := f.svc.Kept(context.Background(), it.Number); !errors.Is(err, plan.ErrNotFound) {
				t.Errorf("Kept = %v, want plan.ErrNotFound", err)
			}
		})
	}
}
