package takeover_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/review"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
	"github.com/agent-fox-dev/nightshift/internal/takeover"
)

// takeOverDoes is what the option take_over says it does.
const takeOverDoes = "hands the item's branch to you; nothing runs for it until you resume it"

// recorder is the fixture's inbox, which keeps the handlers registered
// through it, so that a test calls one again as the inbox may.
type recorder struct {
	*inbox.Inbox
	mu       sync.Mutex
	handlers map[string]inbox.Handler
}

func (r *recorder) OnAnswer(kind, option string, fn inbox.Handler) {
	r.mu.Lock()
	if r.handlers == nil {
		r.handlers = map[string]inbox.Handler{}
	}
	r.handlers[kind+"/"+option] = fn
	r.mu.Unlock()
	r.Inbox.OnAnswer(kind, option, fn)
}

// handler is the handler registered for option in a decision of kind.
func (r *recorder) handler(t *testing.T, kind, option string) inbox.Handler {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	fn := r.handlers[kind+"/"+option]
	if fn == nil {
		t.Fatalf("no handler of %s in a decision of the kind %s is registered", option, kind)
	}
	return fn
}

// offer adds the option take_over to the fixture's kinds and returns the
// recorder of its handlers.
func (f *fixture) offer(t *testing.T) *recorder {
	t.Helper()
	r := &recorder{Inbox: f.inbox}
	if err := f.svc.RegisterOption(r); err != nil {
		t.Fatalf("RegisterOption: %v", err)
	}
	return r
}

// answerTakeOver answers the decision id take_over and carries the
// answers out.
func (f *fixture) answerTakeOver(t *testing.T, id int64) {
	t.Helper()
	if _, err := f.inbox.Answer(context.Background(), id, inbox.Answer{Option: "take_over"}); err != nil {
		t.Fatalf("Answer(%d): %v", id, err)
	}
	f.dispatch(t)
}

// dispatch runs one dispatch pass of the inbox.
func (f *fixture) dispatch(t *testing.T) {
	t.Helper()
	if err := f.inbox.Dispatch(context.Background()); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
}

// pending is the number of answers not carried out yet.
func (f *fixture) pending(t *testing.T) int {
	t.Helper()
	n, err := f.inbox.Pending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// entriesOf is the entries of the thread th of the kind kind.
func (f *fixture) entriesOf(t *testing.T, th int64, kind string) []inbox.Entry {
	t.Helper()
	var out []inbox.Entry
	for _, e := range f.entries(t, th) {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// declared is the kind name as the fixture declares it.
func declared(t *testing.T, name string) inbox.Kind {
	t.Helper()
	n := slices.IndexFunc(kinds, func(k inbox.Kind) bool { return k.Name == name })
	if n < 0 {
		t.Fatalf("the fixture declares no kind %s", name)
	}
	return kinds[n]
}

func TestRegisterOption_AddsTheTakeOverAfterTheOptionsOfEachKind(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	f.offer(t)
	for _, kind := range []string{sched.KindSessionFailed, sched.KindSessionLimit, review.KindDisagreement, impl.KindBlocked,
		land.KindConflict} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			it := f.in(t, item.StateImplementing)
			d := f.openKind(t, it.Thread, kind)

			r := f.send(t, "GET", fmt.Sprintf("/api/v1/decisions/%d", d.ID))
			if r.status != 200 {
				t.Fatalf("GET answered %d %s", r.status, r.raw)
			}
			options, _ := r.body["options"].([]any)
			var keys []string
			for _, o := range options {
				m, _ := o.(map[string]any)
				keys = append(keys, fmt.Sprint(m["key"]))
			}
			var want []string
			for _, o := range declared(t, kind).Options {
				want = append(want, o.Key)
			}
			want = append(want, "take_over")
			if !slices.Equal(keys, want) {
				t.Fatalf("the decision's options are %v, want %v", keys, want)
			}
			last, _ := options[len(options)-1].(map[string]any)
			if last["does"] != takeOverDoes || last["comment_required"] != false || last["recommended"] != false {
				t.Errorf("the option take_over is %v, want does %q, no comment required and not recommended", last, takeOverDoes)
			}

			a := f.send(t, "POST", fmt.Sprintf("/api/v1/decisions/%d/answer", d.ID), map[string]any{"option": "take_over"})
			if a.status != 200 {
				t.Errorf("the answer take_over without a comment answered %d %s, want 200", a.status, a.raw)
			}
		})
	}
}

func TestRegisterOption_RefusesTheFirstKindNotDeclared(t *testing.T) {
	t.Parallel()
	tests := []struct {
		declared []string
		want     string
	}{
		{nil, sched.KindSessionFailed},
		{[]string{sched.KindSessionFailed, sched.KindSessionLimit}, review.KindDisagreement},
		{[]string{sched.KindSessionFailed, sched.KindSessionLimit, review.KindDisagreement, land.KindConflict}, impl.KindBlocked},
		{[]string{sched.KindSessionFailed, sched.KindSessionLimit, review.KindDisagreement, impl.KindBlocked}, land.KindConflict},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, false)
			st := storetest.Open(t)
			log, err := event.Open(st, f.clock.time)
			if err != nil {
				t.Fatal(err)
			}
			in := inbox.New(st, log, f.clock.time, impltest.Registered{"demo"})
			for _, name := range tt.declared {
				if err := in.RegisterKind(declared(t, name)); err != nil {
					t.Fatal(err)
				}
			}

			err = f.svc.RegisterOption(in)

			want := fmt.Sprintf("take_over: decision kind %q is not declared", tt.want)
			if err == nil || err.Error() != want {
				t.Fatalf("RegisterOption = %v, want %q", err, want)
			}
			for _, name := range tt.declared {
				k, _ := in.Kind(name)
				if slices.ContainsFunc(k.Options, func(o inbox.Option) bool { return o.Key == "take_over" }) {
					t.Errorf("the kind %s was given the option take_over", name)
				}
			}
		})
	}
}

func TestTakeOverOption_TakesTheItemOverAndLeavesItsOtherDecisionsOpen(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		kind   string
		paused bool
	}{
		{name: sched.KindSessionFailed, kind: sched.KindSessionFailed},
		{name: sched.KindSessionLimit, kind: sched.KindSessionLimit},
		{name: review.KindDisagreement, kind: review.KindDisagreement},
		{name: impl.KindBlocked, kind: impl.KindBlocked},
		{name: land.KindConflict, kind: land.KindConflict},
		{name: "an item paused before", kind: sched.KindSessionFailed, paused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t, tt.paused)
			handlers := f.offer(t)
			it := f.in(t, item.StateReviewing)
			n := it.Number
			if tt.paused {
				if _, err := f.sched.PauseItem(ctx, n); err != nil {
					t.Fatalf("PauseItem: %v", err)
				}
			}
			d := f.openKind(t, it.Thread, tt.kind)
			other := f.openKind(t, it.Thread, "test")

			f.answerTakeOver(t, d.ID)

			if p := f.pending(t); p != 0 {
				t.Fatalf("%d answers are not carried out, want none; the thread holds %v", p, f.entries(t, it.Thread))
			}
			if got := f.holder.calls(); !slices.Equal(got, []int64{n}) {
				t.Errorf("HoldItem was called for %v, want [%d] once", got, n)
			}
			rec, lasting, err := f.svc.Lasting(ctx, n)
			if err != nil || !lasting || rec.Version != 3 || rec.Via != fmt.Sprintf("decision %d", d.ID) {
				t.Fatalf("Lasting = %+v, %v, %v, want version 3 via decision %d", rec, lasting, err, d.ID)
			}
			if got := f.get(t, n).Markers; !slices.Contains(got, takeover.Marker) {
				t.Errorf("the item's markers are %v, want taken over among them", got)
			}
			entries := f.entries(t, it.Thread)
			last := entries[len(entries)-1]
			if last.Kind != "taken_over" || !strings.Contains(last.Text, fmt.Sprintf("branch item-%d of https://hub.example/git/acme/demo--i%d.git", n, n)) {
				t.Errorf("the thread's last entry is %s %q, want taken_over naming the branch and the git URL", last.Kind, last.Text)
			}
			if got := f.decision(t, other.ID); got.State != inbox.StateOpen {
				t.Errorf("the decision of the kind test is %s, want it still open", got.State)
			}

			// The inbox may call the handler twice for one answer, and an
			// answer may come for an item taken over already.
			if err := handlers.handler(t, tt.kind, "take_over")(ctx, f.decision(t, d.ID)); err != nil {
				t.Errorf("the handler called again = %v, want nil", err)
			}
			again := f.openKind(t, it.Thread, tt.kind)
			f.answerTakeOver(t, again.ID)
			if p := f.pending(t); p != 0 {
				t.Errorf("%d answers are not carried out after an answer for an item taken over, want none", p)
			}
			if got := f.takeOvers(t); got != 1 {
				t.Errorf("the store holds %d take-overs, want 1", got)
			}
			if got := f.holder.calls(); len(got) != 1 {
				t.Errorf("HoldItem was called for %v, want once", got)
			}
			if got := f.entriesOf(t, it.Thread, "taken_over"); len(got) != 1 {
				t.Errorf("the thread holds %d taken_over entries, want 1", len(got))
			}
		})
	}
}

func TestTakeOverOption_OpensTheDecisionAgainForAnItemWithNoChange(t *testing.T) {
	t.Parallel()
	noFork := func(c *changes, n int64) { c.fail(n, fmt.Errorf("item %d: %w", n, change.ErrNotFound)) }
	tests := []struct {
		name string
		set  func(c *changes, n int64)
		// openBefore opens a decision of the answered one's kind before it,
		// which is asked still: none is opened again, and a second call
		// tells the thread once more.
		openBefore bool
	}{
		{name: "no fork", set: noFork},
		{name: "no change open", set: func(c *changes, n int64) { c.noChange(n) }},
		{name: "a decision of the kind open already", set: noFork, openBefore: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t, false)
			handlers := f.offer(t)
			it := f.in(t, item.StateImplementing)
			n := it.Number
			tt.set(f.changes, n)
			evidence := []inbox.Evidence{{Label: "stream", Text: "/x"}}
			blocks := fmt.Sprintf("item %d", n)
			var before inbox.Decision
			if tt.openBefore {
				var err error
				if before, err = f.inbox.Open(ctx, inbox.OpenRequest{Kind: sched.KindSessionFailed, Thread: it.Thread,
					Question: "the session failed again", Recommended: "retry"}); err != nil {
					t.Fatal(err)
				}
			}
			d, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: sched.KindSessionFailed, Thread: it.Thread, Question: "the session failed twice",
				Evidence: evidence, Recommended: "retry", Blocks: blocks})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: "take_over"}); err != nil {
				t.Fatal(err)
			}
			f.read(t, it.Thread)

			f.dispatch(t)

			if p := f.pending(t); p != 0 {
				t.Fatalf("%d answers are not carried out, want none; the thread holds %v", p, f.entries(t, it.Thread))
			}
			if got := f.holder.calls(); len(got) != 0 {
				t.Errorf("HoldItem was called for %v, want no call", got)
			}
			if got := f.takeOvers(t); got != 0 {
				t.Errorf("the store holds %d take-overs, want none", got)
			}
			want := fmt.Sprintf("take-over refused: item %d has no change yet", n)
			refused := f.entriesOf(t, it.Thread, "take_over_refused")
			if len(refused) != 1 || refused[0].Text != want || !refused[0].Unread {
				t.Errorf("the take_over_refused entries are %+v, want one unread %q", refused, want)
			}
			if !f.unread(t, it.Thread) {
				t.Error("the thread is not marked unread")
			}
			open, err := f.inbox.OpenDecisions(ctx, n)
			if err != nil {
				t.Fatal(err)
			}
			if len(open) != 1 {
				t.Fatalf("the item has %d open decisions, want 1", len(open))
			}
			got := open[0]
			if tt.openBefore {
				if got.ID != before.ID {
					t.Errorf("the open decision is %+v, want the one open before, %d, and none opened again", got, before.ID)
				}
			} else if got.ID == d.ID || got.Kind != sched.KindSessionFailed || got.Question != d.Question || !slices.Equal(got.Evidence, evidence) ||
				got.Blocks != blocks || got.Recommended != "retry" {
				t.Errorf("the open decision is %+v, want a new session_failed decision with the question, evidence, blocks and recommendation of %+v", got, d)
			}
			if !slices.ContainsFunc(got.Options, func(o inbox.Option) bool { return o.Key == "take_over" }) {
				t.Errorf("the decision opened again offers %v, want take_over among them", got.Options)
			}
			if w := f.get(t, n).WaitingOn; w == nil || w.ID != got.ID {
				t.Errorf("the item waits on %+v, want the decision %d", w, got.ID)
			}

			if err := handlers.handler(t, sched.KindSessionFailed, "take_over")(ctx, f.decision(t, d.ID)); err != nil {
				t.Errorf("the handler called again = %v, want nil", err)
			}
			if open, _ := f.inbox.OpenDecisions(ctx, n); len(open) != 1 {
				t.Errorf("the item has %d open decisions after the second call, want 1", len(open))
			}
			want2 := 1
			if tt.openBefore {
				want2 = 2
			}
			if got := f.entriesOf(t, it.Thread, "take_over_refused"); len(got) != want2 {
				t.Errorf("the thread holds %d take_over_refused entries after the second call, want %d", len(got), want2)
			}
		})
	}
}

func TestTakeOverOption_TriesAgainWhileTheVersionCannotBeRead(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		fail func(f *fixture)
		want string
	}{
		{"hub unavailable", func(f *fixture) { f.hub.down.Store(true) }, "hub unavailable"},
		{"version error", func(f *fixture) { f.versions.set(0, errors.New("the hub answered 500\n{\"error\": \"internal\"}")) },
			"the hub answered 500"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t, false)
			f.offer(t)
			it := f.in(t, item.StateLanding)
			n := it.Number
			tt.fail(f)
			d := f.openKind(t, it.Thread, land.KindConflict)

			f.answerTakeOver(t, d.ID)

			failed := f.entriesOf(t, it.Thread, "decision_effect_failed")
			if len(failed) != 1 || !strings.HasSuffix(failed[0].Text, ": "+tt.want) {
				t.Fatalf("the decision_effect_failed entries are %+v, want one ending %q", failed, tt.want)
			}
			for range 2 {
				f.clock.advance(inbox.DefaultRetryInterval)
				f.dispatch(t)
			}
			if got := f.entriesOf(t, it.Thread, "decision_effect_failed"); len(got) != 1 {
				t.Errorf("the thread holds %d decision_effect_failed entries, want 1", len(got))
			}
			if p := f.pending(t); p != 1 {
				t.Errorf("%d answers are not carried out, want the take_over", p)
			}
			if got := f.takeOvers(t); got != 0 {
				t.Errorf("the store holds %d take-overs, want none", got)
			}
			if got := f.holder.calls(); len(got) != 0 {
				t.Errorf("HoldItem was called for %v, want no call", got)
			}
			for _, kind := range []string{"taken_over", "take_over_refused"} {
				if got := f.entriesOf(t, it.Thread, kind); len(got) != 0 {
					t.Errorf("the thread holds the entries %+v, want none of the kind %s", got, kind)
				}
			}

			f.hub.down.Store(false)
			f.versions.set(3, nil)
			f.clock.advance(inbox.DefaultRetryInterval - time.Nanosecond)
			f.dispatch(t)
			if got := f.takeOvers(t); got != 0 {
				t.Fatalf("the store holds %d take-overs before the retry interval passed, want none", got)
			}
			f.clock.advance(time.Nanosecond)
			f.dispatch(t)

			if p := f.pending(t); p != 0 {
				t.Errorf("%d answers are not carried out, want none", p)
			}
			if rec, lasting, err := f.svc.Lasting(ctx, n); err != nil || !lasting || rec.Via != fmt.Sprintf("decision %d", d.ID) {
				t.Errorf("Lasting = %+v, %v, %v, want a take-over via decision %d", rec, lasting, err, d.ID)
			}
		})
	}
}

func TestTakeOverOption_TellsTheThreadOfAnItemThatEndedAndAsksNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, false)
	f.offer(t)
	it := f.in(t, item.StateVerifying)
	n := it.Number
	d := f.openKind(t, it.Thread, land.KindConflict)

	f.answerTakeOver(t, d.ID)

	if p := f.pending(t); p != 0 {
		t.Fatalf("%d answers are not carried out, want none; the thread holds %v", p, f.entries(t, it.Thread))
	}
	want := fmt.Sprintf("take-over refused: item %d is verifying", n)
	if got := f.entriesOf(t, it.Thread, "take_over_refused"); len(got) != 1 || got[0].Text != want || !got[0].Unread {
		t.Errorf("the take_over_refused entries are %+v, want one unread %q", got, want)
	}
	if open, err := f.inbox.OpenDecisions(ctx, n); err != nil || len(open) != 0 {
		t.Errorf("OpenDecisions = %+v, %v, want none open", open, err)
	}
	if got := f.takeOvers(t); got != 0 || len(f.holder.calls()) != 0 {
		t.Errorf("the store holds %d take-overs and HoldItem was called for %v, want neither", got, f.holder.calls())
	}
}
