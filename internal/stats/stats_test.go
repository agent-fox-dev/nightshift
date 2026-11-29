package stats_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/stats"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

func TestCompute_CountsTheOutcomeNumbersOfAWorkspaceOverTheDaysAsked(t *testing.T) {
	t.Parallel()
	f := seeded(t)
	for _, tc := range []struct {
		name string
		slug string
		days int
		want stats.Outcomes
	}{
		{name: "thirty days: A and B done, B reworked, reverted and taken over", slug: "demo", days: 30, want: stats.Outcomes{
			Workspace: "demo", Done: 2, Abandoned: 1, FirstPass: intOf(50), SessionsPerItem: numberOf(4),
			Reverted: 1, TakenOver: 1, DecisionsPerDoneItem: numberOf(1.5), DecisionWaitSeconds: numberOf(7200),
			// The median of A's 4 hours and B's 24: their mean.
			CreationToDoneSeconds: numberOf(50400), TokensPerDoneItem: numberOf(1175),
		}},
		{name: "one day: A alone, its decision answered before the day", slug: "demo", days: 1, want: stats.Outcomes{
			Workspace: "demo", Done: 1, Abandoned: 0, FirstPass: intOf(100), SessionsPerItem: numberOf(3),
			DecisionsPerDoneItem: numberOf(1), CreationToDoneSeconds: numberOf(14400), TokensPerDoneItem: numberOf(1300),
		}},
		{name: "a year: D done too, the first pass rounded to the nearest", slug: "demo", days: 365, want: stats.Outcomes{
			Workspace: "demo", Done: 3, Abandoned: 1, FirstPass: intOf(67), SessionsPerItem: numberOf(3),
			Reverted: 1, TakenOver: 1, DecisionsPerDoneItem: numberOf(1), DecisionWaitSeconds: numberOf(7200),
			CreationToDoneSeconds: numberOf(14400), TokensPerDoneItem: numberOf(1300),
		}},
		{name: "a workspace with no item: the counts 0 and the rest null", slug: "empty", days: 30, want: stats.Outcomes{
			Workspace: "empty",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := f.stats.Compute(context.Background(), tc.slug, tc.days)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Compute(%s, %d) =\n%s\nwant\n%s", tc.slug, tc.days, show(got), show(tc.want))
			}
		})
	}
}

func TestCompute_RefusesAWorkspaceThatIsNotRegistered(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if _, err := f.stats.Compute(context.Background(), "nope", 30); !errors.Is(err, workspace.ErrNotFound) {
		t.Errorf("Compute(nope) = %v, want an error wrapping workspace.ErrNotFound", err)
	}
}
