package brief_test

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/brief"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/notify"
)

// periodOf is how the first line of a brief names the period from since
// to until.
func periodOf(since, until time.Time) string {
	return "brief " + since.UTC().Format(time.RFC3339) + " to " + until.UTC().Format(time.RFC3339) + "\n"
}

// check runs one check of the fixture's runner at the local time at.
func (f *fixture) check(t *testing.T, at time.Time) {
	t.Helper()
	f.Clock.Set(at)
	if err := f.brief.Check(context.Background()); err != nil {
		t.Fatalf("Check at %v: %v", at, err)
	}
}

// briefs is the entries of kind brief of the brief thread.
func (f *fixture) briefs(t *testing.T) []inbox.Entry {
	t.Helper()
	_, entries := f.briefThread(t)
	var out []inbox.Entry
	for _, e := range entries {
		if e.Kind == "brief" {
			out = append(out, e)
		}
	}
	return out
}

func TestCheck_WritesOneBriefADayAtItsTimeWhenSomethingHappened(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.Create(t, "Add a greeting", local(27, 12, 0))

	f.check(t, local(28, 7, 59))
	if got := f.briefs(t); len(got) != 0 {
		t.Fatalf("before 08:00 the brief thread holds %v, want no brief", got)
	}

	f.check(t, local(28, 8, 0))
	th, _ := f.briefThread(t)
	got := f.briefs(t)
	first := local(28, 8, 0)
	if len(got) != 1 || !strings.HasPrefix(got[0].Text, periodOf(first.Add(-24*time.Hour), first)) || !th.Unread {
		t.Fatalf("at 08:00 the brief thread holds %+v (unread %v), want one brief of the 24 hours before, unread", got, th.Unread)
	}
	want := []notify.Event{{Event: "brief", Time: got[0].Time, Thread: "/api/v1/threads/" + strconv.FormatInt(th.ID, 10)}}
	if told := f.notifier.told(); !reflect.DeepEqual(told, want) {
		t.Errorf("the notifier was told %+v, want %+v", told, want)
	}
	firstTime := got[0].Time

	// One a day.
	f.check(t, local(28, 9, 0))
	if got := f.briefs(t); len(got) != 1 || len(f.notifier.told()) != 1 {
		t.Errorf("a second check that day left %d briefs and %d notifications, want 1 and 1", len(got), len(f.notifier.told()))
	}

	// The next day nothing changed and no decision is open: no brief, the
	// thread's mark as it was, and none later that day either.
	if _, err := f.Inbox.MarkRead(ctx, th.ID); err != nil {
		t.Fatal(err)
	}
	f.check(t, local(29, 8, 0))
	f.Create(t, "Add a farewell", local(29, 9, 0))
	f.check(t, local(29, 10, 0))
	th, _ = f.briefThread(t)
	if got := f.briefs(t); len(got) != 1 || th.Unread || len(f.notifier.told()) != 1 {
		t.Errorf("on a day with nothing to say the thread holds %d briefs (unread %v) and %d notifications, want 1, read and 1",
			len(got), th.Unread, len(f.notifier.told()))
	}

	// The day after, the period starts at the last brief written.
	f.check(t, local(30, 8, 0))
	got = f.briefs(t)
	if len(got) != 2 || !strings.HasPrefix(got[1].Text, periodOf(firstTime, local(30, 8, 0))) {
		t.Errorf("the third day the thread holds %+v, want a second brief from the first one's time", got)
	}

	// A decision that is open is reason enough.
	own, err := f.Inbox.WorkspaceThread(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	f.Open(t, "test", own.ID, "Go on?", local(30, 12, 0))
	f.check(t, local(31, 8, 0))
	if got := f.briefs(t); len(got) != 3 || len(f.notifier.told()) != 3 {
		t.Errorf("with a decision open the thread holds %d briefs and %d notifications, want 3 and 3", len(got), len(f.notifier.told()))
	}
}

func TestCheck_MakesTheBriefOfTodayOnlyOnceAcrossARestart(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// before is what happened before the runner is created at 11:00
		// on the 30th.
		before func(t *testing.T, f *fixture)
		// want is the number of briefs written once it checked twice.
		want int
	}{
		{"no brief made that day", func(*testing.T, *fixture) {}, 1},
		{"the day's brief made already", func(t *testing.T, f *fixture) { f.check(t, local(30, 8, 0)) }, 1},
		{"the last brief three days back", func(t *testing.T, f *fixture) {
			f.check(t, local(27, 8, 0))
			f.Create(t, "Add a farewell", local(28, 12, 0))
		}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.Create(t, "Add a greeting", local(26, 12, 0))
			f.Create(t, "Add a greeting again", local(29, 12, 0))
			tt.before(t, f)

			f.brief = f.newBrief(f.Items)
			f.check(t, local(30, 11, 0))
			f.check(t, local(30, 12, 0))

			if got := f.briefs(t); len(got) != tt.want || len(f.notifier.told()) != tt.want {
				t.Errorf("the thread holds %d briefs and %d notifications, want %d and %d", len(got), len(f.notifier.told()), tt.want, tt.want)
			}
		})
	}
}

// listing is the items of the brief, which run fn, once, before their
// first List after it is set.
type listing struct {
	brief.Items
	mu sync.Mutex
	fn func()
}

func (l *listing) List(ctx context.Context, filter item.Filter) ([]item.Item, error) {
	l.mu.Lock()
	fn := l.fn
	l.fn = nil
	l.mu.Unlock()
	if fn != nil {
		fn()
	}
	return l.Items.List(ctx, filter)
}

func TestCheck_StartsTheNextPeriodWhereTheLastBriefEnded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	items := &listing{Items: f.Items}
	f.brief = f.newBrief(items)
	f.Create(t, "Add a greeting", local(27, 12, 0))
	late := f.Create(t, "Add a farewell", local(27, 13, 0))
	// The farewell is abandoned while the first brief is being made, after
	// the end of its period.
	items.fn = func() { f.Move(t, late.Number, "abandoned", "", local(28, 8, 1)) }

	f.check(t, local(28, 8, 0))
	f.check(t, local(29, 8, 0))

	got := f.briefs(t)
	if len(got) != 2 {
		t.Fatalf("the brief thread holds %+v, want two briefs, the second for the farewell's abandon", got)
	}
	if !got[0].Time.Equal(local(28, 8, 0)) || !strings.HasPrefix(got[1].Text, periodOf(local(28, 8, 0), local(29, 8, 0))) {
		t.Errorf("the briefs = %+v, want the first at the end of its period and the second from there", got)
	}
	if !strings.Contains(got[1].Text, "abandoned:\n    #"+strconv.FormatInt(late.Number, 10)+" Add a farewell") {
		t.Errorf("the second brief = %q, want the farewell abandoned in it", got[1].Text)
	}
}
