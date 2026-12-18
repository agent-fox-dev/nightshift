package inbox_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/stats/statstest"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

// threadIDs is the ids of a page of threads.
func threadIDs(page inbox.Page) []int64 {
	ids := []int64{}
	for _, th := range page.Threads {
		ids = append(ids, th.ID)
	}
	return ids
}

func TestOpen_StoresTheDecisionWithTheKindsOptionsOfThatMoment(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	th := f.itemThread(t, 12)
	f.declareTest(t)
	if err := f.inbox.AddOption("test", inbox.Option{Key: "take_over", Does: "hands it to you"}); err != nil {
		t.Fatalf("AddOption: %v", err)
	}
	f.clock.Set(at(5))

	d, err := f.inbox.Open(ctx, inbox.OpenRequest{
		Kind: "test", Thread: th.ID, Question: "Go on?",
		Evidence:    []inbox.Evidence{{Label: "diff", URL: "https://x"}, {Label: "verdict", Text: "agree"}},
		Recommended: "yes", Blocks: "item 12",
	})

	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	want := inbox.Decision{
		ID: 1, Kind: "test", State: inbox.StateOpen, Thread: th.ID, Workspace: "demo", Item: 12,
		Question: "Go on?",
		Evidence: []inbox.Evidence{{Label: "diff", URL: "https://x"}, {Label: "verdict", Text: "agree"}},
		Options: []inbox.Option{
			{Key: "yes", Does: "goes on"},
			{Key: "no", Does: "sends it back", CommentRequired: true},
			{Key: "take_over", Does: "hands it to you"},
		},
		Recommended: "yes", Blocks: "item 12", OpenedAt: at(5),
	}
	if !reflect.DeepEqual(d, want) {
		t.Errorf("Open = %+v, want %+v", d, want)
	}
	if e := f.lastEntry(t, th.ID); e.Kind != "decision_opened" || e.Text != "test: Go on?" || !e.Unread {
		t.Errorf("the thread's last entry is %+v, want an unread decision_opened 'test: Go on?'", e)
	}
	wantData := fmt.Sprintf(`{"decision":1,"kind":"test","thread":"/api/v1/threads/%d","workspace":"demo","item":12}`, th.ID)
	if ev := f.lastEvent(t); ev.Type != "decision.opened" || string(ev.Data) != wantData {
		t.Errorf("the last event is %s %s, want decision.opened %s", ev.Type, ev.Data, wantData)
	}
	for _, view := range []string{inbox.ViewUnread, inbox.ViewAction} {
		page, err := f.inbox.Threads(ctx, inbox.Query{View: view})
		if err != nil || !slices.Equal(threadIDs(page), []int64{th.ID}) {
			t.Errorf("the view %s holds %v (%v), want the thread %d", view, threadIDs(page), err, th.ID)
		}
	}

	// A decision keeps the options it was opened with.
	if err := f.inbox.AddOption("test", inbox.Option{Key: "later", Does: "asks again tomorrow"}); err != nil {
		t.Fatalf("AddOption(later): %v", err)
	}
	if got := f.decision(t, 1); !reflect.DeepEqual(got, want) {
		t.Errorf("Decision(1) after a later option = %+v, want %+v", got, want)
	}
	if k, _ := f.inbox.Kind("test"); len(k.Options) != 4 {
		t.Errorf("the kind test has %d options, want 4", len(k.Options))
	}
}

func TestDecisionCalls_RefuseAndChangeNothing(t *testing.T) {
	t.Parallel()
	open := func(kind string, thread int64, question, recommended string) func(*fixture, int64) error {
		return func(f *fixture, th int64) error {
			if thread != 0 {
				th = thread
			}
			_, err := f.inbox.Open(context.Background(), inbox.OpenRequest{Kind: kind, Thread: th, Question: question, Recommended: recommended})
			return err
		}
	}
	register := func(k inbox.Kind) func(*fixture, int64) error {
		return func(f *fixture, _ int64) error { return f.inbox.RegisterKind(k) }
	}
	add := func(kind string, o inbox.Option) func(*fixture, int64) error {
		return func(f *fixture, _ int64) error { return f.inbox.AddOption(kind, o) }
	}
	a := inbox.Option{Key: "a", Does: "does a"}
	tests := []struct {
		name string
		call func(f *fixture, th int64) error
		want error
		// names is what the error's message names.
		names []string
	}{
		{"Open of a kind not declared", open("nope", 0, "Go on?", "yes"), inbox.ErrInvalid, []string{"nope"}},
		{"Open on a thread that does not exist", open("test", 999, "Go on?", "yes"), inbox.ErrNotFound, []string{"999"}},
		{"Open with an empty question", open("test", 0, "", "yes"), inbox.ErrInvalid, []string{"test", "question"}},
		{"Open recommending no option of the kind", open("test", 0, "Go on?", "maybe"), inbox.ErrInvalid, []string{"test", "maybe"}},
		{"RegisterKind of a declared kind", register(inbox.Kind{Name: "test", Options: []inbox.Option{a}}), inbox.ErrInvalid, []string{"test", "declared"}},
		{"RegisterKind without a name", register(inbox.Kind{Options: []inbox.Option{a}}), inbox.ErrInvalid, []string{"name"}},
		{"RegisterKind without an option", register(inbox.Kind{Name: "other"}), inbox.ErrInvalid, []string{"other", "option"}},
		{"RegisterKind with one key twice", register(inbox.Kind{Name: "other", Options: []inbox.Option{a, a}}), inbox.ErrInvalid, []string{"other", "a"}},
		{"AddOption to a kind not declared", add("nope", a), inbox.ErrInvalid, []string{"nope"}},
		{"AddOption of a key the kind has", add("test", inbox.Option{Key: "yes", Does: "again"}), inbox.ErrInvalid, []string{"test", "yes"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			th := f.itemThread(t, 12)
			f.declareTest(t)
			before := f.log.Newest()

			err := tt.call(f, th.ID)

			if !errors.Is(err, tt.want) {
				t.Fatalf("the call returned %v, want %v", err, tt.want)
			}
			for _, name := range tt.names {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("the error %q does not name %q", err, name)
				}
			}
			page, err := f.inbox.Decisions(context.Background(), inbox.DecisionQuery{All: true})
			if err != nil || len(page.Decisions) != 0 {
				t.Errorf("the inbox holds the decisions %+v (%v), want none", page.Decisions, err)
			}
			if n := len(f.entries(t, th.ID)); n != 0 {
				t.Errorf("the thread has %d entries, want none", n)
			}
			if n := f.log.Newest(); n != before {
				t.Errorf("the log's newest seq is %d, want %d", n, before)
			}
			wantKind := inbox.Kind{Name: "test", Options: []inbox.Option{
				{Key: "yes", Does: "goes on"},
				{Key: "no", Does: "sends it back", CommentRequired: true},
			}}
			if k, ok := f.inbox.Kind("test"); !ok || !reflect.DeepEqual(k, wantKind) {
				t.Errorf("Kind(test) = %+v, %v; want %+v", k, ok, wantKind)
			}
			if k, ok := f.inbox.Kind("other"); ok {
				t.Errorf("Kind(other) = %+v, want no such kind", k)
			}
		})
	}
}

func TestAnswer_HasTheHandlerCarryItOut(t *testing.T) {
	t.Parallel()

	t.Run("at once, without the answer waiting for it", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		th := f.itemThread(t, 12)
		f.declareTest(t)
		called, release := make(chan inbox.Decision, 10), make(chan struct{})
		f.inbox.OnAnswer("test", "yes", func(ctx context.Context, d inbox.Decision) error {
			called <- d
			select {
			case <-release:
			case <-time.After(10 * time.Second):
			}
			_, err := f.inbox.Append(ctx, d.Thread, inbox.Entry{Kind: "test_effect", Text: "went on"})
			return err
		})
		stop := f.run(t)
		d := f.open(t, th.ID, "Go on?")

		start := time.Now()
		f.answer(t, d.ID, inbox.Answer{Option: "yes", Record: true})
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("Answer took %v, waiting for the handler", took)
		}
		var got inbox.Decision
		select {
		case got = <-called:
		case <-time.After(5 * time.Second):
			t.Fatal("the handler was not called within 5 seconds of the answer")
		}
		close(release)

		if got.ID != d.ID || got.Thread != th.ID || got.Item != 12 || got.Answer == nil ||
			got.Answer.Option != "yes" || got.Answer.Comment != "" || !got.Answer.Record {
			t.Errorf("the handler was called with %+v (answer %+v), want decision %d of thread %d, item 12, answered yes with record", got, got.Answer, d.ID, th.ID)
		}
		eventually(t, "the answer is carried out", func() bool { return f.pending(t) == 0 })
		if e := f.lastEntry(t, th.ID); e.Kind != "test_effect" {
			t.Errorf("the thread's last entry is %+v, want the handler's test_effect", e)
		}
		if err := f.inbox.Dispatch(context.Background()); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		stop()
		if n := len(called); n != 0 {
			t.Errorf("the handler was called %d more times after it returned nil", n)
		}
	})

	t.Run("at the next start", func(t *testing.T) {
		t.Parallel()
		path, c := storetest.Path(t), statstest.NewClock(t0)
		first := openFixture(t, path, c)
		th := first.itemThread(t, 12)
		first.declareTest(t)
		d := first.open(t, th.ID, "Go on?")
		first.answer(t, d.ID, inbox.Answer{Option: "no", Comment: "too wide"})
		if err := first.store.Close(); err != nil {
			t.Fatal(err)
		}

		next := openFixture(t, path, c)
		next.declareTest(t)
		rec := newRecorder(0)
		next.inbox.OnAnswer("test", "no", rec.handle)
		stop := next.run(t)

		got := rec.wait(t)
		eventually(t, "the answer is carried out", func() bool { return next.pending(t) == 0 })
		stop()
		if got.ID != d.ID || got.Answer == nil || got.Answer.Option != "no" || got.Answer.Comment != "too wide" {
			t.Errorf("the handler was called with %+v (answer %+v), want decision %d answered no: too wide", got, got.Answer, d.ID)
		}
		if n := rec.calls(); n != 1 {
			t.Errorf("the handler was called %d times, want once", n)
		}
	})

	t.Run("with no handler for the option", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		th := f.itemThread(t, 12)
		f.declareTest(t)
		d := f.open(t, th.ID, "Go on?")
		f.answer(t, d.ID, inbox.Answer{Option: "yes"})
		if n := f.pending(t); n != 1 {
			t.Errorf("before the pass %d answers are pending, want 1", n)
		}

		if err := f.inbox.Dispatch(context.Background()); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}

		if n := f.pending(t); n != 0 {
			t.Errorf("after the pass %d answers are pending, want none", n)
		}
	})
}

func TestDispatch_CallsAFailingHandlerAgainAtTheRetryInterval(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	threads := f.itemThreads(t, []int64{12, 13}, func(int64) string { return "demo" }, func(int64) time.Time { return t0 })
	f.declareTest(t)
	failing, working := newRecorder(2), newRecorder(0)
	f.inbox.OnAnswer("test", "yes", failing.handle)
	f.inbox.OnAnswer("test", "no", working.handle)
	d := f.open(t, threads[0].ID, "Go on?")
	other := f.open(t, threads[1].ID, "Go on too?")
	f.answer(t, d.ID, inbox.Answer{Option: "yes"})
	f.answer(t, other.ID, inbox.Answer{Option: "no", Comment: "too wide"})
	failed := inbox.Entry{Kind: "decision_effect_failed", Text: "test: yes could not be carried out: hub unavailable"}

	// The interval is the default, 30 seconds.
	steps := []struct {
		after     time.Duration
		wantCalls int
		wantOpen  int
	}{
		{0, 1, 1},
		{29 * time.Second, 1, 1},
		{30 * time.Second, 2, 1},
		{60 * time.Second, 3, 0},
		{90 * time.Second, 3, 0},
	}
	for _, step := range steps {
		f.clock.Set(t0.Add(step.after))
		if err := f.inbox.Dispatch(ctx); err != nil {
			t.Fatalf("Dispatch at +%v: %v", step.after, err)
		}
		if n := failing.calls(); n != step.wantCalls {
			t.Errorf("at +%v the failing handler was called %d times, want %d", step.after, n, step.wantCalls)
		}
		if n := f.pending(t); n != step.wantOpen {
			t.Errorf("at +%v %d answers are pending, want %d", step.after, n, step.wantOpen)
		}
		if n := f.entriesOf(t, threads[0].ID, failed.Kind); n != 1 {
			t.Errorf("at +%v the thread has %d %s entries, want 1", step.after, n, failed.Kind)
		}
		if n := working.calls(); n != 1 {
			t.Errorf("at +%v the working handler was called %d times, want once", step.after, n)
		}
		if got := f.decision(t, d.ID); got.State != inbox.StateAnswered || got.Answer == nil || got.Answer.Option != "yes" {
			t.Errorf("at +%v the decision is %+v, want it answered yes", step.after, got)
		}
	}
	var noted []inbox.Entry
	for _, e := range f.entries(t, threads[0].ID) {
		if e.Kind == failed.Kind {
			noted = append(noted, e)
		}
	}
	if len(noted) != 1 || noted[0].Text != failed.Text || !noted[0].Unread {
		t.Errorf("the failure entries are %+v, want one unread %q", noted, failed.Text)
	}
}

func TestClose_ClosesAnOpenDecisionWithoutCallingItsHandler(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	th := f.itemThread(t, 12)
	f.declareTest(t)
	rec := newRecorder(0)
	f.inbox.OnAnswer("test", "yes", rec.handle)
	f.inbox.OnAnswer("test", "no", rec.handle)
	d := f.open(t, th.ID, "Go on?")
	f.clock.Set(at(1))
	later := f.open(t, th.ID, "Go on later?")
	f.clock.Set(at(2))

	got, err := f.inbox.Close(ctx, d.ID, "superseded by a note")

	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got.State != inbox.StateClosed || got.ClosedReason != "superseded by a note" || got.Answer != nil {
		t.Errorf("Close = %+v, want it closed, superseded by a note", got)
	}
	if e := f.lastEntry(t, th.ID); e.Kind != "decision_closed" || e.Text != "test: closed: superseded by a note" {
		t.Errorf("the thread's last entry is %+v, want decision_closed 'test: closed: superseded by a note'", e)
	}
	wantData := fmt.Sprintf(`{"decision":%d,"kind":"test","thread":"/api/v1/threads/%d","workspace":"demo","item":12,"reason":"superseded by a note"}`, d.ID, th.ID)
	if ev := f.lastEvent(t); ev.Type != "decision.closed" || string(ev.Data) != wantData {
		t.Errorf("the last event is %s %s, want decision.closed %s", ev.Type, ev.Data, wantData)
	}
	open, err := f.inbox.OpenDecisions(ctx, 12)
	if err != nil || len(open) != 1 || open[0].ID != later.ID {
		t.Errorf("OpenDecisions(12) = %+v, %v; want only decision %d", open, err, later.ID)
	}
	page, _ := f.inbox.Threads(ctx, inbox.Query{View: inbox.ViewAction})
	if !slices.Equal(threadIDs(page), []int64{th.ID}) {
		t.Errorf("the action view holds %v while the later decision is open, want [%d]", threadIDs(page), th.ID)
	}
	if _, err := f.inbox.Close(ctx, later.ID, "superseded by a note"); err != nil {
		t.Fatalf("Close(later): %v", err)
	}
	if page, _ := f.inbox.Threads(ctx, inbox.Query{View: inbox.ViewAction}); len(page.Threads) != 0 {
		t.Errorf("the action view holds %v with no open decision, want none", threadIDs(page))
	}
	if err := f.inbox.Dispatch(ctx); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if n := rec.calls(); n != 0 {
		t.Errorf("a handler was called %d times for closed decisions", n)
	}

	answered := f.open(t, th.ID, "Answered?")
	f.answer(t, answered.ID, inbox.Answer{Option: "yes"})
	tests := []struct {
		name   string
		id     int64
		reason string
		want   error
	}{
		{"a closed decision", d.ID, "again", inbox.ErrNotOpen},
		{"an answered decision", answered.ID, "too late", inbox.ErrNotOpen},
		{"an id no decision has", 999, "superseded by a note", inbox.ErrNotFound},
		{"an empty reason", answered.ID + 1, "", inbox.ErrInvalid},
	}
	open1 := f.open(t, th.ID, "Still open?")
	if open1.ID != answered.ID+1 {
		t.Fatalf("the open decision is %d, want %d", open1.ID, answered.ID+1)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			before, entries := f.log.Newest(), len(f.entries(t, th.ID))
			var was inbox.Decision
			if tt.id != 999 {
				was = f.decision(t, tt.id)
			}

			_, err := f.inbox.Close(ctx, tt.id, tt.reason)

			if !errors.Is(err, tt.want) {
				t.Errorf("Close(%d, %q) returned %v, want %v", tt.id, tt.reason, err, tt.want)
			}
			if n := f.log.Newest(); n != before {
				t.Errorf("the log's newest seq is %d, want %d", n, before)
			}
			if n := len(f.entries(t, th.ID)); n != entries {
				t.Errorf("the thread has %d entries, want %d", n, entries)
			}
			if tt.id != 999 {
				if now := f.decision(t, tt.id); !reflect.DeepEqual(now, was) {
					t.Errorf("the decision is %+v, want %+v unchanged", now, was)
				}
			}
		})
	}
}

func TestDecisions_ListsTheUrgentOpenDecisionsFirst(t *testing.T) {
	t.Parallel()
	// A page of one, so that every next page starts from a cursor.
	f := newFixture(t, inbox.WithPageSize(1))
	ctx := context.Background()
	th := f.itemThread(t, 12)
	f.declareTest(t)
	open := func(n int, question string, urgent bool) inbox.Decision {
		t.Helper()
		f.clock.Set(at(n))
		d, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: "test", Thread: th.ID, Question: question, Recommended: "yes", Urgent: urgent})
		if err != nil {
			t.Fatalf("Open(%q): %v", question, err)
		}
		return d
	}
	listed := func() []int64 {
		t.Helper()
		var ids []int64
		cursor := ""
		for range 10 {
			page, err := f.inbox.Decisions(ctx, inbox.DecisionQuery{Cursor: cursor})
			if err != nil {
				t.Fatalf("Decisions: %v", err)
			}
			for _, d := range page.Decisions {
				ids = append(ids, d.ID)
			}
			if cursor = page.Next; cursor == "" {
				return ids
			}
		}
		t.Fatal("Decisions gave a next page more than 10 times")
		return nil
	}
	a, b := open(1, "A?", false), open(2, "B?", false)
	c, d := open(3, "C?", true), open(4, "D?", false)

	if err := f.inbox.SetUrgent(ctx, d.ID, true); err != nil {
		t.Fatalf("SetUrgent: %v", err)
	}

	if got, want := listed(), []int64{c.ID, d.ID, a.ID, b.ID}; !slices.Equal(got, want) {
		t.Errorf("the open decisions are listed %v, want the urgent ones first, each group oldest first: %v", got, want)
	}
	for _, tt := range []struct {
		d      inbox.Decision
		urgent bool
	}{{a, false}, {b, false}, {c, true}, {d, true}} {
		if got := f.decision(t, tt.d.ID); got.Urgent != tt.urgent {
			t.Errorf("decision %s is urgent %v, want %v", tt.d.Question, got.Urgent, tt.urgent)
		}
	}
	f.answer(t, c.ID, inbox.Answer{Option: "yes"})
	if got, want := listed(), []int64{d.ID, a.ID, b.ID}; !slices.Equal(got, want) {
		t.Errorf("after the answer to C the open decisions are listed %v, want %v", got, want)
	}
	if err := f.inbox.SetUrgent(ctx, 999, true); !errors.Is(err, inbox.ErrNotFound) {
		t.Errorf("SetUrgent of an id no decision has = %v, want ErrNotFound", err)
	}
}

func TestDecisions_TellThePersonWhenOpenedAndReminded(t *testing.T) {
	t.Parallel()
	rec := &notified{}
	f := newFixture(t, inbox.WithNotifier(rec))
	ctx := context.Background()
	// The person is told once what they are told of is stored for every
	// reader.
	rec.during = func(ev notify.Event) {
		d, err := f.inbox.Decision(ctx, ev.Decision.ID)
		if err != nil {
			t.Errorf("when %s was told, the decision could not be read: %v", ev.Event, err)
			return
		}
		if e := f.lastEntry(t, d.Thread); e.Kind != ev.Event {
			t.Errorf("when %s was told, the thread's last entry was %+v", ev.Event, e)
		}
	}
	th := f.itemThread(t, 12)
	ws, err := f.inbox.WorkspaceThread(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	f.declareTest(t)
	f.clock.Set(at(5))
	d := f.open(t, th.ID, "Go on?")
	f.clock.Set(at(6))
	w := f.open(t, ws.ID, "Hold it?")
	if _, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: "undeclared", Thread: th.ID, Question: "?"}); err == nil {
		t.Fatal("Open of an undeclared kind succeeded")
	}
	f.clock.Set(at(5).Add(24 * time.Hour))
	for range 2 {
		if err := f.inbox.RemindDue(ctx); err != nil {
			t.Fatalf("RemindDue: %v", err)
		}
	}

	ref := func(d inbox.Decision) *notify.DecisionRef {
		return &notify.DecisionRef{ID: d.ID, Kind: "test", Question: d.Question, Options: []string{"yes", "no"}}
	}
	path := func(id int64) string { return fmt.Sprintf("/api/v1/threads/%d", id) }
	want := []notify.Event{
		{Event: "decision_opened", Time: at(5), Workspace: "demo", Item: 12, Thread: path(th.ID), Decision: ref(d)},
		{Event: "decision_opened", Time: at(6), Workspace: "demo", Thread: path(ws.ID), Decision: ref(w)},
		{Event: "decision_reminder", Time: at(5).Add(24 * time.Hour), Workspace: "demo", Item: 12, Thread: path(th.ID), Decision: ref(d)},
	}
	if got := rec.all(); !reflect.DeepEqual(got, want) {
		t.Errorf("the person was told\n%+v\nwant\n%+v", got, want)
	}
}

func TestOpen_GoesOnWhenTheNotifyCommandFails(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	n := notify.New("echo refused >&2; exit 3", &log)
	t.Cleanup(n.Stop)
	f := newFixture(t, inbox.WithNotifier(n))
	th := f.itemThread(t, 12)
	f.declareTest(t)

	d, err := f.inbox.Open(context.Background(), inbox.OpenRequest{Kind: "test", Thread: th.ID, Question: "Go on?", Recommended: "yes"})

	if err != nil || d.ID == 0 || d.State != inbox.StateOpen {
		t.Fatalf("Open = %+v, %v; want the open decision", d, err)
	}
	if e := f.lastEntry(t, th.ID); e.Kind != "decision_opened" {
		t.Errorf("the thread's last entry is %+v, want decision_opened", e)
	}
	n.Wait()
	if got, want := log.String(), "notify: decision_opened: exit 3: refused\n"; got != want {
		t.Errorf("the log holds %q, want %q", got, want)
	}
}

func TestOpenDecisions_LeavesOutTheDecisionsOfADetachedKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.declareTest(t)
	if err := f.inbox.RegisterKind(inbox.Kind{Name: "aside", Detached: true, Options: []inbox.Option{{Key: "ok", Does: "takes it"}}}); err != nil {
		t.Fatal(err)
	}
	th := f.itemThread(t, 7)
	held := f.open(t, th.ID, "Go on?")
	aside, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: "aside", Thread: th.ID, Question: "Keep this?", Recommended: "ok"})
	if err != nil {
		t.Fatal(err)
	}

	open, err := f.inbox.OpenDecisions(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].ID != held.ID {
		t.Errorf("OpenDecisions(7) = %+v, want only decision %d of the kind that holds the item", open, held.ID)
	}
	if k, ok := f.inbox.Kind("aside"); !ok || !k.Detached {
		t.Errorf("Kind(aside) = %+v, %v; want it declared detached", k, ok)
	}
	// The detached decision is still the person's to answer.
	page, err := f.inbox.Decisions(ctx, inbox.DecisionQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var listed []int64
	for _, d := range page.Decisions {
		listed = append(listed, d.ID)
	}
	if !slices.Equal(listed, []int64{held.ID, aside.ID}) {
		t.Errorf("Decisions = %v, want both open decisions %v", listed, []int64{held.ID, aside.ID})
	}
	if d := f.decision(t, aside.ID); d.State != inbox.StateOpen || d.Kind != "aside" {
		t.Errorf("Decision(%d) = %+v, want the open decision", aside.ID, d)
	}
}

func TestWorkspaceDecisions_ListsEveryDecisionOfTheWorkspacesThreadsOldestFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.declareTest(t)
	threads := f.itemThreads(t, []int64{7, 8}, func(n int64) string {
		if n == 8 {
			return "other"
		}
		return "demo"
	}, func(int64) time.Time { return t0 })
	own, err := f.inbox.WorkspaceThread(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Set(at(1))
	answered := f.open(t, threads[0].ID, "Go on with 7?")
	f.clock.Set(at(2))
	f.open(t, threads[1].ID, "Go on with 8?")
	f.clock.Set(at(3))
	onWorkspace := f.open(t, own.ID, "Go on with demo?")
	f.clock.Set(at(4))
	closed := f.open(t, threads[0].ID, "And then?")
	f.clock.Set(at(5))
	f.answer(t, answered.ID, inbox.Answer{Option: "yes"})
	if _, err := f.inbox.Close(ctx, closed.ID, "superseded"); err != nil {
		t.Fatal(err)
	}

	got, err := f.inbox.WorkspaceDecisions(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	var ids, states []string
	for _, d := range got {
		ids = append(ids, fmt.Sprint(d.ID))
		states = append(states, d.State)
	}
	wantIDs := []string{fmt.Sprint(answered.ID), fmt.Sprint(onWorkspace.ID), fmt.Sprint(closed.ID)}
	if !slices.Equal(ids, wantIDs) || !slices.Equal(states, []string{inbox.StateAnswered, inbox.StateOpen, inbox.StateClosed}) {
		t.Errorf("WorkspaceDecisions(demo) = %v in the states %v, want %v answered, open and closed", ids, states, wantIDs)
	}
	if len(got) > 0 && (got[0].Answer == nil || !got[0].Answer.Time.Equal(at(5)) || !got[0].OpenedAt.Equal(at(1))) {
		t.Errorf("the answered decision = %+v, want it opened at %v and answered at %v", got[0], at(1), at(5))
	}
	if none, err := f.inbox.WorkspaceDecisions(ctx, "quiet"); err != nil || len(none) != 0 {
		t.Errorf("WorkspaceDecisions(quiet) = %v, %v; want none", none, err)
	}
}

func TestNotCarriedOut_LeavesOutTheAnswersOfADetachedKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.declareTest(t)
	if err := f.inbox.RegisterKind(inbox.Kind{Name: "aside", Detached: true, Options: []inbox.Option{{Key: "ok", Does: "takes it"}}}); err != nil {
		t.Fatal(err)
	}
	th := f.itemThread(t, 7)
	held := f.open(t, th.ID, "Go on?")
	aside, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: "aside", Thread: th.ID, Question: "Keep this?", Recommended: "ok"})
	if err != nil {
		t.Fatal(err)
	}
	f.answer(t, aside.ID, inbox.Answer{Option: "ok"})
	f.answer(t, held.ID, inbox.Answer{Option: "yes"})

	for _, n := range []int64{7, 0} {
		got, err := f.inbox.NotCarriedOut(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].ID != held.ID {
			t.Errorf("NotCarriedOut(%d) = %+v, want only decision %d of the kind that holds the item", n, got, held.ID)
		}
	}
	if n := f.pending(t); n != 2 {
		t.Errorf("Pending = %d, want both answers still to carry out", n)
	}
}
