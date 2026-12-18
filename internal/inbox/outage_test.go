package inbox_test

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/notify"
)

// hubState is a hub monitor whose state the test sets.
type hubState struct {
	mu     sync.Mutex
	since  time.Time
	errors []string
}

func (h *hubState) Since() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.since
}

func (h *hubState) CredentialErrors() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.errors...)
}

func (h *hubState) set(since time.Time, errors ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.since, h.errors = since, errors
}

// check runs one check of w at the time when.
func (f *fixture) check(t *testing.T, w *inbox.HubWatch, when time.Time) {
	t.Helper()
	f.clock.Set(when)
	if err := w.Check(context.Background()); err != nil {
		t.Fatalf("Check at %v: %v", when, err)
	}
}

// workspaceEntries is the entries of kind in the thread of each of the
// workspaces demo and other, and whether each thread is unread.
func (f *fixture) workspaceEntries(t *testing.T, kind string) (texts [][]string, unread []bool) {
	t.Helper()
	for _, slug := range []string{"demo", "other"} {
		th, err := f.inbox.WorkspaceThread(context.Background(), slug)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range f.entries(t, th.ID) {
			if e.Kind == kind {
				got = append(got, e.Text)
			}
		}
		texts = append(texts, got)
		th, err = f.inbox.Thread(context.Background(), th.ID)
		if err != nil {
			t.Fatal(err)
		}
		unread = append(unread, th.Unread)
	}
	return texts, unread
}

func TestHubWatch_NotesAnOutageOnceItHasLastedTheThreshold(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	hub := &hubState{}
	rec := &notified{}
	w := inbox.NewHubWatch(hub, impltest.Registered{"demo", "other"}, f.inbox, rec, f.clock.Now)
	since := func(at time.Time) string { return "hub unreachable since " + at.Format(time.RFC3339) }
	t1 := t0.Add(time.Hour)

	// The threshold is the default, 15 minutes.
	steps := []struct {
		name   string
		hub    time.Time
		at     time.Time
		want   []string
		events []notify.Event
	}{
		{"before 15 minutes", t0, t0.Add(15*time.Minute - time.Second), nil, nil},
		{"at 15 minutes", t0, t0.Add(15 * time.Minute), []string{since(t0)},
			[]notify.Event{{Event: "hub_unreachable", Time: t0.Add(15 * time.Minute)}}},
		{"later in the same outage", t0, t0.Add(40 * time.Minute), []string{since(t0)},
			[]notify.Event{{Event: "hub_unreachable", Time: t0.Add(15 * time.Minute)}}},
		{"reachable again", time.Time{}, t0.Add(50 * time.Minute), []string{since(t0)},
			[]notify.Event{{Event: "hub_unreachable", Time: t0.Add(15 * time.Minute)}}},
		{"a second outage of 15 minutes", t1, t1.Add(15 * time.Minute), []string{since(t0), since(t1)},
			[]notify.Event{{Event: "hub_unreachable", Time: t0.Add(15 * time.Minute)}, {Event: "hub_unreachable", Time: t1.Add(15 * time.Minute)}}},
	}
	for _, step := range steps {
		hub.set(step.hub)
		f.check(t, w, step.at)
		texts, unread := f.workspaceEntries(t, "hub_outage")
		for n, slug := range []string{"demo", "other"} {
			if !reflect.DeepEqual(texts[n], step.want) {
				t.Errorf("%s: the thread of %s holds the outage entries %q, want %q", step.name, slug, texts[n], step.want)
			}
			if step.want != nil && !unread[n] {
				t.Errorf("%s: the thread of %s is read, want it unread", step.name, slug)
			}
		}
		if got := rec.all(); !reflect.DeepEqual(got, step.events) {
			t.Errorf("%s: the person was told %+v, want %+v", step.name, got, step.events)
		}
	}

	// With no workspace registered nothing is written, and the person is
	// still told.
	g := newFixture(t)
	alone := &notified{}
	none := inbox.NewHubWatch(&hubState{since: t0}, impltest.Registered{}, g.inbox, alone, g.clock.Now)
	g.check(t, none, t0.Add(15*time.Minute))
	if page, err := g.inbox.Threads(context.Background(), inbox.Query{}); err != nil || len(page.Threads) != 0 {
		t.Errorf("without a workspace the inbox holds %+v (%v), want no thread", page.Threads, err)
	}
	if got := alone.all(); len(got) != 1 || got[0].Event != "hub_unreachable" {
		t.Errorf("without a workspace the person was told %+v, want one hub_unreachable", got)
	}
}

func TestHubWatch_WritesEachNewCredentialErrorToEveryWorkspace(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	hub := &hubState{}
	rec := &notified{}
	w := inbox.NewHubWatch(hub, impltest.Registered{"demo", "other"}, f.inbox, rec, f.clock.Now)
	const worker, approver = "worker token: 401 unauthenticated", "approver token: 401 unauthenticated"

	steps := []struct {
		name   string
		errors []string
		want   []string
	}{
		{"the worker token refused", []string{worker}, []string{worker}},
		{"the same error at the next check", []string{worker}, []string{worker}},
		{"the approver token refused as well", []string{worker, approver}, []string{worker, approver}},
		{"the worker token's error cleared", []string{approver}, []string{worker, approver}},
		{"the worker token refused again", []string{worker, approver}, []string{worker, approver, worker}},
	}
	for n, step := range steps {
		hub.set(time.Time{}, step.errors...)
		f.check(t, w, at(n))
		texts, unread := f.workspaceEntries(t, "credential")
		for i, slug := range []string{"demo", "other"} {
			if !reflect.DeepEqual(texts[i], step.want) {
				t.Errorf("%s: the thread of %s holds the credential entries %q, want %q", step.name, slug, texts[i], step.want)
			}
			if !unread[i] {
				t.Errorf("%s: the thread of %s is read, want it unread", step.name, slug)
			}
		}
	}
	if got := rec.all(); len(got) != 0 {
		t.Errorf("the person was told %+v, want nothing", got)
	}
}

func TestHubWatch_RunChecksAtEveryIntervalUntilStopped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	hub := &hubState{}
	rec := &notified{}
	w := inbox.NewHubWatch(hub, impltest.Registered{"demo", "other"}, f.inbox, rec, f.clock.Now,
		inbox.WithOutageThreshold(time.Minute), inbox.WithWatchInterval(10*time.Millisecond))
	f.clock.Set(t0.Add(time.Minute))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	t.Cleanup(cancel)
	told := func() int { return len(rec.all()) }

	hub.set(t0)
	eventually(t, "a check notes the outage of the threshold", func() bool { return told() == 1 })
	hub.set(time.Time{})
	time.Sleep(30 * time.Millisecond)
	hub.set(t0.Add(time.Second))
	f.clock.Set(t0.Add(2 * time.Minute))
	eventually(t, "a later check notes the next outage", func() bool { return told() == 2 })
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return within a second of its context's end")
	}
	hub.set(t0.Add(time.Minute))
	f.clock.Set(t0.Add(time.Hour))
	time.Sleep(50 * time.Millisecond)
	if n := told(); n != 2 {
		t.Errorf("after Run returned the person was told %d times, want 2", n)
	}
	if inbox.DefaultOutageThreshold != 15*time.Minute || inbox.DefaultWatchInterval != 30*time.Second {
		t.Errorf("the defaults are a threshold of %v and an interval of %v, want 15m0s and 30s",
			inbox.DefaultOutageThreshold, inbox.DefaultWatchInterval)
	}
}
