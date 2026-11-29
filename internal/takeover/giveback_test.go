package takeover_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/takeover"
)

// takenOver is an item in state, taken over by the command at the
// version the fixture's stub answers then, with an open approval
// decision first where decided says so, and its thread marked read.
func (f *fixture) takenOver(t *testing.T, state string, decided bool) (item.Item, inbox.Decision) {
	t.Helper()
	it := f.in(t, state)
	var d inbox.Decision
	if decided {
		d = f.openKind(t, it.Thread, land.KindApproval)
	}
	if _, err := f.svc.TakeOver(context.Background(), it.Number, takeover.ViaCommand); err != nil {
		t.Fatalf("TakeOver(%d): %v", it.Number, err)
	}
	f.read(t, it.Thread)
	return it, d
}

// resume resumes the item n through the scheduler's route and returns
// its answer.
func (f *fixture) resume(t *testing.T, n int64) answer {
	t.Helper()
	return f.send(t, "POST", fmt.Sprintf("/api/v1/items/%d/resume", n))
}

// ended is the end of the item n's only take-over: its time and its
// version, each invalid where the store holds none.
func (f *fixture) ended(t *testing.T, n int64) (at, version sql.NullInt64) {
	t.Helper()
	if err := f.store.DB().QueryRow(`SELECT ended, end_version FROM takeovers WHERE item = ?`, n).Scan(&at, &version); err != nil {
		t.Fatalf("reading the take-over of item %d: %v", n, err)
	}
	return at, version
}

// updates is the number of item.updated events of the item n after the
// event seq.
func (f *fixture) updates(t *testing.T, n int64, seq int64) int {
	t.Helper()
	count := 0
	for _, ev := range f.events(t) {
		if ev.Seq <= seq || ev.Type != "item.updated" {
			continue
		}
		var data struct{ Item int64 }
		if err := json.Unmarshal(ev.Data, &data); err == nil && data.Item == n {
			count++
		}
	}
	return count
}

// newest is the seq of the newest event of the log.
func (f *fixture) newest(t *testing.T) int64 {
	t.Helper()
	evs := f.events(t)
	if len(evs) == 0 {
		return 0
	}
	return evs[len(evs)-1].Seq
}

// givenBack checks what the resume r of the item it left: a 200 with the
// item and no marker, the last entry of its thread a given_back one with
// text that does not mark the thread unread, and the take-over ended at
// the clock's time with version, where it is not 0, else with none.
func (f *fixture) givenBack(t *testing.T, it item.Item, r answer, text string, version int) {
	t.Helper()
	if r.status != 200 {
		t.Fatalf("the resume answered %d %s, want 200", r.status, r.raw)
	}
	if got := markers(r.body); r.body["number"] != float64(it.Number) || len(got) != 0 {
		t.Errorf("the resume answered %s, want the item with no marker", r.raw)
	}
	entries := f.entries(t, it.Thread)
	if last := entries[len(entries)-1]; last.Kind != takeover.EntryGivenBack || last.Text != text {
		t.Errorf("the thread's last entry is %s %q, want %s %q", last.Kind, last.Text, takeover.EntryGivenBack, text)
	}
	if f.unread(t, it.Thread) {
		t.Error("the give back marked the thread unread")
	}
	got := f.send(t, "GET", fmt.Sprintf("/api/v1/items/%d", it.Number))
	if m := markers(got.body); len(m) != 0 {
		t.Errorf("the item's markers are %v after the resume, want none", m)
	}
	at, v := f.ended(t, it.Number)
	if !at.Valid || at.Int64 != f.clock.time().UnixNano() {
		t.Errorf("the take-over ended at %v, want the clock's %v", at, f.clock.time())
	}
	switch {
	case version == 0 && v.Valid:
		t.Errorf("the take-over ended with the version %d, want none", v.Int64)
	case version != 0 && (!v.Valid || v.Int64 != int64(version)):
		t.Errorf("the take-over ended with the version %v, want %d", v, version)
	}
}

func TestGiveBack_ClosesTheDecisionsOfAnItemWithANewerVersionForItsStep(t *testing.T) {
	t.Parallel()
	for _, state := range []string{item.StateImplementing, item.StateReviewing, item.StateLanding} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, true)
			it, d := f.takenOver(t, state, true)
			f.versions.set(5, nil)
			f.clock.advance(time.Minute)
			steps, mark := f.steps.get(it.Number), f.newest(t)

			r := f.resume(t, it.Number)

			f.givenBack(t, it, r, "given back with version 5 (taken over at version 3); it is gated and reviewed", 5)
			if got := f.decision(t, d.ID); got.State != inbox.StateClosed || got.ClosedReason != "superseded by version 5" {
				t.Errorf("the approval decision is %s closed as %q, want closed as superseded by version 5", got.State, got.ClosedReason)
			}
			if got := f.send(t, "GET", fmt.Sprintf("/api/v1/items/%d", it.Number)); got.body["waiting_on"] != nil {
				t.Errorf("the item waits on %v after the resume, want nothing", got.body["waiting_on"])
			}
			// The scheduler's resume appends one item.updated, the give
			// back another.
			if got := f.updates(t, it.Number, mark); got < 2 {
				t.Errorf("the resume appended %d item.updated events of the item, want the give back's beside the resume's", got)
			}
			waitFor(t, "the step of "+state+" is called", func() bool { return f.steps.get(it.Number) > steps })
		})
	}
}

func TestGiveBack_LetsTheItemGoOnWithTheStepOfItsState(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		state   string
		decided bool
		version int
		text    string
	}{
		{item.StateImplementing, false, 3, "given back; continuing with implementing"},
		{item.StateLanding, false, 3, "given back; continuing with landing"},
		{item.StateAwaitingApproval, true, 5, "given back with version 5; continuing with awaiting_approval"},
		{item.StateReady, false, 5, "given back with version 5; continuing with ready"},
		{item.StatePlanning, false, 3, "given back; continuing with planning"},
	} {
		t.Run(fmt.Sprintf("%s at version %d", c.state, c.version), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, true)
			it, d := f.takenOver(t, c.state, c.decided)
			f.versions.set(c.version, nil)
			f.clock.advance(time.Minute)
			steps := f.steps.get(it.Number)

			r := f.resume(t, it.Number)

			f.givenBack(t, it, r, c.text, c.version)
			if c.decided {
				if got := f.decision(t, d.ID); got.State != inbox.StateOpen {
					t.Errorf("the open decision is %s after the resume, want it open", got.State)
				}
				return
			}
			waitFor(t, "the step of "+c.state+" is called", func() bool { return f.steps.get(it.Number) > steps })
		})
	}
}

func TestGiveBack_EndsTheTakeOverAllTheSameWhenTheVersionCannotBeRead(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		state string
		down  bool
	}{
		{item.StateReviewing, false},
		{item.StateLanding, true},
		{item.StateAwaitingApproval, false},
	} {
		t.Run(c.state, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, true)
			it, d := f.takenOver(t, c.state, true)
			if c.down {
				f.hub.down.Store(true)
			} else {
				f.versions.set(5, errors.New("hub answered 500\nmore"))
			}
			f.clock.advance(time.Minute)

			r := f.resume(t, it.Number)

			f.givenBack(t, it, r, "given back; the hub could not be asked for the version; continuing with "+c.state, 0)
			if got := f.decision(t, d.ID); got.State != inbox.StateOpen {
				t.Errorf("the open decision is %s after the resume, want it open", got.State)
			}
		})
	}
}

func TestGiveBack_StopsWaitingForAHubThatDoesNotAnswerAndHoldsUpNoPause(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	it, d := f.takenOver(t, item.StateReviewing, true)
	other := f.in(t, item.StateImplementing)
	entered := f.versions.hangs(t)
	f.clock.advance(time.Minute)

	resumed := make(chan answer, 1)
	go func() { resumed <- f.resume(t, it.Number) }()
	select {
	case <-entered:
	case <-time.After(waitTimeout):
		t.Fatal("the give back did not read the version")
	}
	// The pause of another item waits for the give back's lock.
	paused := make(chan answer, 1)
	go func() { paused <- f.send(t, "POST", fmt.Sprintf("/api/v1/items/%d/pause", other.Number)) }()

	var r answer
	select {
	case r = <-resumed:
	case <-time.After(waitTimeout):
		t.Fatalf("the resume did not answer within %v while the hub did not answer", waitTimeout)
	}
	select {
	case p := <-paused:
		if p.status != 200 {
			t.Errorf("the pause of item %d answered %d %s, want 200", other.Number, p.status, p.raw)
		}
	case <-time.After(waitTimeout):
		t.Fatalf("the pause of item %d did not answer within %v while the hub did not answer", other.Number, waitTimeout)
	}
	f.givenBack(t, it, r, "given back; the hub could not be asked for the version; continuing with reviewing", 0)
	if got := f.decision(t, d.ID); got.State != inbox.StateOpen {
		t.Errorf("the open decision is %s after the resume, want it open", got.State)
	}
}

func TestGiveBack_ChangesNothingAtTheResumeOfAnItemNotTakenOver(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	it := f.in(t, item.StateImplementing)
	pause := fmt.Sprintf("/api/v1/items/%d/pause", it.Number)
	if r := f.send(t, "POST", pause); r.status != 200 {
		t.Fatalf("the pause answered %d %s", r.status, r.raw)
	}

	if r := f.resume(t, it.Number); r.status != 200 {
		t.Fatalf("the resume answered %d %s, want 200", r.status, r.raw)
	}
	if got := f.versions.count(); got != 0 {
		t.Errorf("the resume read the version %d times, want never", got)
	}
	if got := f.entriesOf(t, it.Thread, takeover.EntryGivenBack); len(got) != 0 {
		t.Errorf("the thread holds the given_back entries %+v, want none", got)
	}
	want := fmt.Sprintf("item %d is not paused", it.Number)
	if r := f.resume(t, it.Number); r.status != 409 || r.body["message"] != want {
		t.Errorf("a second resume answered %d %s, want 409 %q", r.status, r.raw, want)
	}

	// Given back once, the item is paused and resumed again.
	if _, err := f.svc.TakeOver(context.Background(), it.Number, takeover.ViaCommand); err != nil {
		t.Fatalf("TakeOver(%d): %v", it.Number, err)
	}
	if r := f.resume(t, it.Number); r.status != 200 {
		t.Fatalf("the give back answered %d %s, want 200", r.status, r.raw)
	}
	reads := f.versions.count()
	if r := f.send(t, "POST", pause); r.status != 200 {
		t.Fatalf("the second pause answered %d %s", r.status, r.raw)
	}
	if r := f.resume(t, it.Number); r.status != 200 {
		t.Fatalf("the last resume answered %d %s, want 200", r.status, r.raw)
	}
	if got := f.entriesOf(t, it.Thread, takeover.EntryGivenBack); len(got) != 1 {
		t.Errorf("the thread holds %d given_back entries, want the one of the give back", len(got))
	}
	if got := f.versions.count(); got != reads {
		t.Errorf("the last resume read the version %d times, want never", got-reads)
	}
}
