package inbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

func TestCreateItemThread_GivesAnItemOneThread(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	create := func(item int64, title string) (inbox.Thread, error) {
		var th inbox.Thread
		err := f.log.Tx(ctx, func(tx *event.Tx) error {
			var err error
			th, err = f.inbox.CreateItemThread(tx, "demo", item, title)
			return err
		})
		return th, err
	}

	th, err := create(12, "Greeting")

	if err != nil {
		t.Fatalf("CreateItemThread: %v", err)
	}
	want := inbox.Thread{ID: th.ID, Kind: inbox.KindItem, Workspace: "demo", Item: 12, Title: "Greeting", LastActivity: t0}
	if th.ID < 1 || th != want {
		t.Errorf("CreateItemThread = %+v, want %+v with a positive id", th, want)
	}
	if got, err := f.inbox.Thread(ctx, th.ID); err != nil || got != want {
		t.Errorf("Thread(%d) = %+v, %v; want %+v", th.ID, got, err, want)
	}
	if _, err := create(12, "Again"); err == nil {
		t.Error("a second CreateItemThread for item 12 succeeded")
	}
	other, err := create(13, "Other")
	if err != nil || other.ID == th.ID {
		t.Errorf("the thread of item 13 = %+v, %v; want a thread of its own", other, err)
	}
}

func TestWorkspaceThread_GivesConcurrentFirstCallsOneThread(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()

	ids := make(chan int64, 8)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			th, err := f.inbox.WorkspaceThread(ctx, "demo")
			if err != nil {
				t.Errorf("WorkspaceThread(demo): %v", err)
				return
			}
			ids <- th.ID
		})
	}
	wg.Wait()
	close(ids)

	distinct := map[int64]bool{}
	for id := range ids {
		distinct[id] = true
	}
	if len(distinct) != 1 {
		t.Fatalf("concurrent first calls returned the ids %v, want one", distinct)
	}
	demo, err := f.inbox.WorkspaceThread(ctx, "demo")
	if want := (inbox.Thread{ID: demo.ID, Kind: inbox.KindWorkspace, Workspace: "demo", Title: "workspace demo", LastActivity: t0}); err != nil || !distinct[demo.ID] || demo != want {
		t.Errorf("a later WorkspaceThread(demo) = %+v, %v; want %+v with the id the first calls returned", demo, err, want)
	}
	page, err := f.inbox.Threads(ctx, inbox.Query{Workspace: "demo"})
	if err != nil || len(page.Threads) != 1 {
		t.Errorf("the threads of demo are %+v (%v), want its one workspace thread", page.Threads, err)
	}
	other, err := f.inbox.WorkspaceThread(ctx, "other")
	if err != nil || other.ID == demo.ID || other.Title != "workspace other" {
		t.Errorf("WorkspaceThread(other) = %+v, %v; want a thread of its own titled \"workspace other\"", other, err)
	}
	if _, err := f.inbox.WorkspaceThread(ctx, "nope"); !errors.Is(err, inbox.ErrNotFound) {
		t.Errorf("WorkspaceThread of an unregistered workspace returned %v, want ErrNotFound", err)
	}
}

func TestBriefThread_IsTheSameThreadAtEveryCall(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()

	first, err := f.inbox.BriefThread(ctx)
	if err != nil {
		t.Fatalf("BriefThread: %v", err)
	}
	f.clock.Set(at(5))
	second, err := f.inbox.BriefThread(ctx)

	want := inbox.Thread{ID: first.ID, Kind: inbox.KindBrief, Title: "daily brief", LastActivity: t0}
	if first.ID < 1 || first != want {
		t.Errorf("the first BriefThread = %+v, want %+v with a positive id", first, want)
	}
	if err != nil || second != want {
		t.Errorf("the second BriefThread = %+v, %v; want %+v", second, err, want)
	}
}

func TestAppend_StoresEntriesInSeqOrderAndMarksTheThreadUnread(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	th := f.itemThread(t, 1)
	before := f.log.Newest()

	appended := []inbox.Entry{
		f.appendAt(t, th.ID, at(1), inbox.Entry{Kind: "state", Text: "a"}),
		f.appendAt(t, th.ID, at(2), inbox.Entry{Kind: "check", Text: "b"}),
	}
	read, err := f.inbox.Thread(ctx, th.ID)
	if err != nil || read.Unread || !read.LastActivity.Equal(at(2)) {
		t.Errorf("after two entries that do not mark it, the thread is %+v (%v), want it read with last_activity %v", read, err, at(2))
	}
	appended = append(appended,
		f.appendAt(t, th.ID, at(3), inbox.Entry{Kind: "decision_opened", Text: "c", Unread: true}),
		f.appendAt(t, th.ID, at(4), inbox.Entry{Kind: "x", Text: "d", Unread: true}))

	want := []inbox.Entry{
		{Seq: 1, Time: at(1), Kind: "state", Text: "a"},
		{Seq: 2, Time: at(2), Kind: "check", Text: "b"},
		{Seq: 3, Time: at(3), Kind: "decision_opened", Text: "c", Unread: true},
		{Seq: 4, Time: at(4), Kind: "x", Text: "d", Unread: true},
	}
	if got := fmt.Sprint(appended); got != fmt.Sprint(want) {
		t.Errorf("Append returned %s, want %s", got, fmt.Sprint(want))
	}
	entries, err := f.inbox.Entries(ctx, th.ID)
	if got := fmt.Sprint(entries); err != nil || got != fmt.Sprint(want) {
		t.Errorf("Entries = %s (%v), want %s", got, err, fmt.Sprint(want))
	}
	unread, err := f.inbox.Thread(ctx, th.ID)
	if err != nil || !unread.Unread || !unread.LastActivity.Equal(at(4)) {
		t.Errorf("after the entries that mark it, the thread is %+v (%v), want it unread with last_activity %v", unread, err, at(4))
	}
	var marks []bool
	for _, ev := range f.eventsAfter(t, before) {
		var data struct {
			Thread int64 `json:"thread"`
			Unread bool  `json:"unread"`
		}
		if err := json.Unmarshal(ev.Data, &data); ev.Type != "thread.updated" || err != nil || data.Thread != th.ID {
			t.Errorf("event %s %s, want thread.updated of thread %d", ev.Type, ev.Data, th.ID)
		}
		marks = append(marks, data.Unread)
	}
	if got, want := fmt.Sprint(marks), "[false false true true]"; got != want {
		t.Errorf("the thread.updated events carry unread %s, want %s", got, want)
	}
}

func TestAppend_RefusesAndWritesNothing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		thread int64 // 0 is the fixture's thread
		entry  inbox.Entry
		want   error
	}{
		{name: "unknown thread", thread: 999, entry: inbox.Entry{Kind: "state", Text: "a"}, want: inbox.ErrNotFound},
		{name: "kind with a space", entry: inbox.Entry{Kind: "Bad Kind", Text: "a"}, want: inbox.ErrInvalid},
		{name: "kind starting with a digit", entry: inbox.Entry{Kind: "1st", Text: "a"}, want: inbox.ErrInvalid},
		{name: "empty kind", entry: inbox.Entry{Text: "a"}, want: inbox.ErrInvalid},
		{name: "empty text", entry: inbox.Entry{Kind: "state", Unread: true}, want: inbox.ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			th := f.itemThread(t, 1)
			f.appendAt(t, th.ID, at(1), inbox.Entry{Kind: "state", Text: "first"})
			before := f.log.Newest()
			id := tt.thread
			if id == 0 {
				id = th.ID
			}

			f.clock.Set(at(2))
			_, err := f.inbox.Append(ctx, id, tt.entry)

			if !errors.Is(err, tt.want) {
				t.Errorf("Append returned %v, want %v", err, tt.want)
			}
			if entries, err := f.inbox.Entries(ctx, th.ID); err != nil || len(entries) != 1 {
				t.Errorf("the thread holds %d entries (%v), want 1", len(entries), err)
			}
			if got, err := f.inbox.Thread(ctx, th.ID); err != nil || got.Unread || !got.LastActivity.Equal(at(1)) {
				t.Errorf("the thread is %+v (%v), want it read with last_activity %v", got, err, at(1))
			}
			if n := f.log.Newest(); n != before {
				t.Errorf("the log's newest seq is %d, want %d", n, before)
			}
		})
	}
}
