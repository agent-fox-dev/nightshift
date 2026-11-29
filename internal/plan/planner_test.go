package plan_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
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
	phases := []struct {
		// phase is the phase of the plan the step is called in, and role
		// the role of the session that phase asks for.
		phase, role string
		// reach brings the plan of a new item to the phase.
		reach func(t *testing.T, f *fixture) item.Item
	}{
		{phase: plan.PhaseDraft, role: session.RolePlanner, reach: func(t *testing.T, f *fixture) item.Item {
			it := f.planned(t, item.KindChangeRequest)
			f.number(t, it.Number)
			return it
		}},
		{phase: plan.PhaseReview, role: session.RoleReviewer, reach: func(t *testing.T, f *fixture) item.Item {
			it, _ := f.reviewing(t, item.KindChangeRequest)
			return it
		}},
		{phase: plan.PhaseRevise, role: session.RolePlanner, reach: func(t *testing.T, f *fixture) item.Item {
			it, _ := f.reviewing(t, item.KindChangeRequest)
			f.thenReview(session.VerdictObject, session.Finding{Text: "the path has one step"})
			f.steps(t, it.Number, 1)
			return it
		}},
	}
	sessions := []struct {
		name string
		// session is the session the scheduler answers with; it may end
		// the step's context.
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
	for _, ph := range phases {
		for _, tt := range sessions {
			t.Run(ph.phase+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				it := ph.reach(t, f)
				before := f.stored(t, it.Number)
				if before.Phase != ph.phase {
					t.Fatalf("the plan is %+v, want it in %s", before, ph.phase)
				}
				earlier := len(f.sessions.asked())
				written, reviews := f.entries(t, it.Number, "plan_written"), f.entries(t, it.Number, "plan_review")
				kept, changes := f.keptCommits(t, it.Number), len(f.hub.Changes("demo"))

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
				}

				asked := f.sessions.asked()[earlier:]
				if len(asked) != 2 {
					t.Fatalf("two steps asked for %d sessions, want one each", len(asked))
				}
				one, two := asked[0].Spec, asked[1].Spec
				if one.Role != ph.role {
					t.Errorf("the step asked for the session of a %s, want a %s's", one.Role, ph.role)
				}
				// Functions do not compare; that both have one, or neither, does.
				if (one.Accept == nil) != (two.Accept == nil) {
					t.Errorf("the acceptance functions of the two sessions are %v and %v, want both or neither", one.Accept != nil, two.Accept != nil)
				}
				one.Accept, two.Accept = nil, nil
				if !reflect.DeepEqual(two, one) {
					t.Errorf("the second step asked for\n%+v, want the session of the first again:\n%+v", two, one)
				}
				if got := f.entries(t, it.Number, "plan_written"); !slices.Equal(got, written) {
					t.Errorf("the thread's plan_written entries are %q, want them as they were: %q", got, written)
				}
				if got := f.entries(t, it.Number, "plan_review"); !slices.Equal(got, reviews) {
					t.Errorf("the thread's plan_review entries are %q, want them as they were: %q", got, reviews)
				}
				if got := len(f.hub.Changes("demo")); got != changes {
					t.Errorf("the hub holds %d changes, want the %d it held", got, changes)
				}
				if got := f.keptCommits(t, it.Number); got != kept {
					t.Errorf("the store keeps the package at %d commits, want the %d it kept", got, kept)
				}
				if ph.phase != plan.PhaseDraft {
					return
				}
				if len(written) != 0 || changes != 0 {
					t.Errorf("a plan in draft has the plan_written entries %q and %d changes, want none", written, changes)
				}
				if _, err := f.svc.Kept(context.Background(), it.Number); !errors.Is(err, plan.ErrNotFound) {
					t.Errorf("Kept = %v, want plan.ErrNotFound", err)
				}
			})
		}
	}
}
