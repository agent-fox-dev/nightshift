package health_test

import (
	"context"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

func TestRecover_FinishesTheIncidentOfATipAStopLeftBeforeItsDecision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	// What a stop right after the store of a tip's failure leaves: the
	// incident, with the workspace green, nobody told and nothing asked.
	if _, err := f.store.DB().Exec(`INSERT INTO health_incidents (workspace, item, commit_sha, phase, reason, runs, opened_at)
		VALUES ('demo', 0, 'tip', ?, 'health command exited 1 on tip',
		'[{"commit":"tip","result":"exited 1","output":["broken"]}]', '2026-11-29T09:00:00Z')`, health.PhaseMainRed); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := f.svc.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}
	}

	if got := f.ws.state("demo"); got != workspace.Red {
		t.Errorf("demo is %s, want %s", got, workspace.Red)
	}
	th, err := f.inbox.WorkspaceThread(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if told := f.notifier.told(); len(told) != 1 || told[0].Event != health.EventWorkspaceRed || told[0].Item != 0 {
		t.Errorf("the notifier was told %+v, want one workspace_red without an item", told)
	}
	page, err := f.inbox.Decisions(ctx, inbox.DecisionQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var open []inbox.Decision
	for _, d := range page.Decisions {
		if d.Thread == th.ID && d.Kind == health.KindMainRed {
			open = append(open, d)
		}
	}
	if len(open) != 1 {
		t.Errorf("the workspace's thread holds the main_red decisions %+v, want one", open)
	}
	if inc, ok := f.incident(t); !ok || inc.Decision == 0 {
		t.Errorf("the incident is %+v, %v; want it open with its decision", inc, ok)
	}
}
