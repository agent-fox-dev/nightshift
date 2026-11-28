package inbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

func TestRemindDue_RemindsOfAnOpenDecisionOncePerPeriod(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	threads := f.itemThreads(t, []int64{1, 2, 3}, func(int64) string { return "demo" }, func(int64) time.Time { return t0 })
	f.declareTest(t)
	open := f.open(t, threads[0].ID, "Go on?")
	answered := f.open(t, threads[1].ID, "Answered?")
	closed := f.open(t, threads[2].ID, "Closed?")
	f.answer(t, answered.ID, inbox.Answer{Option: "yes"})
	if _, err := f.inbox.Close(ctx, closed.ID, "superseded by a note"); err != nil {
		t.Fatal(err)
	}
	for _, th := range threads {
		if _, err := f.inbox.MarkRead(ctx, th.ID); err != nil {
			t.Fatal(err)
		}
	}
	const reminder = "decision_reminder"

	// The period is the default, 24 hours, counted from the later of the
	// opening and the last reminder.
	day := 24 * time.Hour
	steps := []struct {
		at   time.Time
		want int
	}{
		{t0.Add(day - time.Minute), 0},
		{t0.Add(day), 1},
		{t0.Add(day), 1},
		{t0.Add(2 * day), 2},
		{t0.Add(9 * day), 3},
		{t0.Add(10*day - time.Hour), 3},
		{t0.Add(10 * day), 4},
	}
	for _, step := range steps {
		f.clock.Set(step.at)
		if err := f.inbox.RemindDue(ctx); err != nil {
			t.Fatalf("RemindDue at %v: %v", step.at, err)
		}
		if n := f.entriesOf(t, threads[0].ID, reminder); n != step.want {
			t.Errorf("at +%v the open decision has %d reminders, want %d", step.at.Sub(t0), n, step.want)
		}
		for _, th := range threads[1:] {
			if n := f.entriesOf(t, th.ID, reminder); n != 0 {
				t.Errorf("at +%v the decision of thread %d, not open, has %d reminders", step.at.Sub(t0), th.ID, n)
			}
		}
	}
	want := "test: open since " + t0.Format(time.RFC3339) + ": Go on?"
	if e := f.lastEntry(t, threads[0].ID); e.Kind != reminder || e.Text != want {
		t.Errorf("the last entry is %+v, want %s %q", e, reminder, want)
	}
	if th, err := f.inbox.Thread(ctx, threads[0].ID); err != nil || !th.Unread {
		t.Errorf("the open decision's thread is %+v (%v), want it unread", th, err)
	}
	if got := f.decision(t, open.ID); got.State != inbox.StateOpen || got.Answer != nil {
		t.Errorf("the reminded decision is %+v, want it open without an answer", got)
	}
}

func TestRun_RemindsAtEveryPassUntilStopped(t *testing.T) {
	t.Parallel()
	f := newFixture(t, inbox.WithReminderInterval(10*time.Millisecond))
	th := f.itemThread(t, 1)
	f.declareTest(t)
	f.open(t, th.ID, "Go on?")
	f.clock.Set(t0.Add(24 * time.Hour))
	reminders := func() int { return f.entriesOf(t, th.ID, "decision_reminder") }

	stop := f.run(t)

	eventually(t, "the start pass writes the reminder due", func() bool { return reminders() == 1 })
	f.clock.Set(t0.Add(48 * time.Hour))
	eventually(t, "a later pass writes the next reminder", func() bool { return reminders() == 2 })
	stop()
	f.clock.Set(t0.Add(72 * time.Hour))
	time.Sleep(50 * time.Millisecond)
	if n := reminders(); n != 2 {
		t.Errorf("after Run returned the thread has %d reminders, want 2", n)
	}
	if inbox.DefaultReminderInterval != time.Minute {
		t.Errorf("the default pass interval is %v, want a minute", inbox.DefaultReminderInterval)
	}
}
