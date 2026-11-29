package brief_test

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/brief"
)

func TestBriefRoute_AnswersTheBriefSinceTheLastOneAndStoresNothing(t *testing.T) {
	t.Parallel()
	f := seeded(t)
	ctx := context.Background()
	th, entries := f.briefThread(t)

	status, body := f.get(t, "/api/v1/brief")

	var got brief.Brief
	if status != 200 || json.Unmarshal(body, &got) != nil {
		t.Fatalf("GET /api/v1/brief = %d %s, want 200 and a brief", status, body)
	}
	want, err := f.brief.Build(ctx, since, until)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != want.Text || got.Text != seededText || !got.Since.Equal(since) || !got.Until.Equal(until) {
		t.Errorf("GET /api/v1/brief answered\n%s\nfrom %v to %v, want the brief of the 24 hours before\n%s", got.Text, got.Since, got.Until, want.Text)
	}
	if len(got.Workspaces) != 2 {
		t.Fatalf("GET /api/v1/brief answered %d workspaces, want demo and quiet", len(got.Workspaces))
	}
	demo := got.Workspaces[0]
	wantDone := []brief.Done{
		{Item: 1, Title: "Add a greeting endpoint", Published: "change 41 is on origin as 7c1e9a2; 54200 tokens spent",
			OutsidePlan: []string{"docs/api.md", "internal/api/server.go"}},
		{Item: 10, Title: "Say hello in French", OutsidePlan: []string{}},
	}
	if !reflect.DeepEqual(demo.Done, wantDone) || demo.Tokens.Total != 54200 || demo.Tokens.DailyLimit != 50000000 ||
		demo.Outcomes.Workspace != "demo" || demo.Outcomes.Done != 3 {
		t.Errorf("the block of demo is %+v, want the done items %+v, 54200 tokens of 50000000 and the numbers of demo", demo, wantDone)
	}
	wantWaiting := []brief.Waiting{{4, "awaiting_approval", "decision 1 (plan)"}, {5, "ready", "the daily limit"},
		{6, "implementing", "paused"}, {9, "implementing", "taken over"}}
	if !reflect.DeepEqual(demo.Waiting, wantWaiting) || len(demo.Decisions) != 2 || demo.Decisions[0].AgeSeconds != 27*3600 ||
		!reflect.DeepEqual(demo.Reverted, []brief.Listed{{2, "Cache the greeting"}}) || !reflect.DeepEqual(demo.Abandoned, []brief.Listed{{3, "Rename the endpoint"}}) {
		t.Errorf("the block of demo is %+v, want its reverted, abandoned, two decisions and waiting %+v", demo, wantWaiting)
	}

	after, afterEntries := f.briefThread(t)
	if len(afterEntries) != len(entries) || after.Unread != th.Unread || len(f.notifier.told()) != 0 {
		t.Errorf("after the request the brief thread holds %d entries (unread %v) and %d were told, want it as before and nobody told",
			len(afterEntries), after.Unread, len(f.notifier.told()))
	}
	// The daily brief of today is still to be made.
	f.check(t, until)
	if got := f.briefs(t); len(got) != 1 {
		t.Errorf("the daily check after the request wrote %d briefs, want 1", len(got))
	}

	// Later, the period starts at that brief.
	later := until.Add(2 * time.Hour)
	f.clock.Set(later)
	status, body = f.get(t, "/api/v1/brief")
	if err := json.Unmarshal(body, &got); status != 200 || err != nil || !got.Since.Equal(until) || !got.Until.Equal(later) {
		t.Errorf("GET /api/v1/brief after the daily one = %d %s, want the brief from %v to %v", status, body, until, later)
	}
}

func TestBriefRoute_AnswersTheBlocksOfTheWorkspacesWhenNothingHappened(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.clock.Set(local(28, 9, 0))

	status, body := f.get(t, "/api/v1/brief")

	var got brief.Brief
	if status != 200 || json.Unmarshal(body, &got) != nil || len(got.Workspaces) != 2 || got.Workspaces[0].Workspace != "demo" ||
		got.Workspaces[1].Workspace != "quiet" || got.Workspaces[0].Done == nil || got.Workspaces[0].Waiting == nil {
		t.Errorf("GET /api/v1/brief with nothing to say = %d %s, want 200 with the blocks of demo and quiet and their empty lists", status, body)
	}
}
