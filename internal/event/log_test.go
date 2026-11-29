package event_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

var day0 = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

// clock is a time the test moves by hand.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock(t time.Time) *clock { return &clock{now: t} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func openLog(t *testing.T, st *store.Store, c *clock) *event.Log {
	t.Helper()
	l, err := event.Open(st, c.Now)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return l
}

func appendEvent(t *testing.T, l *event.Log, typ string) event.Event {
	t.Helper()
	ev, err := l.Append(context.Background(), typ, map[string]string{"type": typ})
	if err != nil {
		t.Fatalf("Append(%q): %v", typ, err)
	}
	return ev
}

func seqs(events []event.Event) []int64 {
	out := make([]int64, len(events))
	for i, ev := range events {
		out[i] = ev.Seq
	}
	return out
}

func TestAppend_GivesGaplessSeqsToConcurrentCallers(t *testing.T) {
	t.Parallel()
	l := openLog(t, storetest.Open(t), newClock(day0))
	const callers, each = 8, 50

	type appended struct {
		seq  int64
		typ  string
		data string
	}
	results := make(chan appended, callers*each)
	var wg sync.WaitGroup
	for g := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				typ := fmt.Sprintf("test.%d", g)
				data := map[string]int{"caller": g, "i": i}
				ev, err := l.Append(context.Background(), typ, data)
				if err != nil {
					t.Errorf("Append: %v", err)
					return
				}
				want, _ := json.Marshal(data)
				results <- appended{seq: ev.Seq, typ: typ, data: string(want)}
			}
		}()
	}
	wg.Wait()
	close(results)

	bySeq := map[int64]appended{}
	for r := range results {
		if _, dup := bySeq[r.seq]; dup {
			t.Errorf("seq %d given twice", r.seq)
		}
		bySeq[r.seq] = r
	}
	got := make([]int64, 0, len(bySeq))
	for seq := range bySeq {
		got = append(got, seq)
	}
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	for i, seq := range got {
		if seq != int64(i+1) {
			t.Fatalf("seqs given = %v, want 1..%d", got, callers*each)
		}
	}
	if len(got) != callers*each {
		t.Fatalf("%d seqs given, want %d", len(got), callers*each)
	}

	kept, err := l.After(context.Background(), 0)
	if err != nil {
		t.Fatalf("After(0): %v", err)
	}
	if len(kept) != callers*each {
		t.Fatalf("After(0) returned %d events, want %d", len(kept), callers*each)
	}
	for i, ev := range kept {
		want := bySeq[int64(i+1)]
		if ev.Seq != int64(i+1) || ev.Type != want.typ || string(ev.Data) != want.data {
			t.Errorf("event %d = {%d %q %s}, want {%d %q %s}", i, ev.Seq, ev.Type, ev.Data, i+1, want.typ, want.data)
		}
		if !ev.Time.Equal(day0) {
			t.Errorf("event %d time = %v, want %v", ev.Seq, ev.Time, day0)
		}
	}
}

func TestPrune_RemovesEventsOlderThanSevenDays(t *testing.T) {
	t.Parallel()
	c := newClock(day0)
	l := openLog(t, storetest.Open(t), c)
	old := appendEvent(t, l, "test.day0")
	c.Set(day0.AddDate(0, 0, 3))
	young := appendEvent(t, l, "test.day3")
	c.Set(day0.AddDate(0, 0, 8))
	newest := appendEvent(t, l, "test.day8")

	c.Set(day0.AddDate(0, 0, 8).Add(time.Minute))
	if err := l.Prune(context.Background()); err != nil {
		t.Fatalf("Prune: %v", err)
	}

	_, err := l.After(context.Background(), 0)
	var expired *event.CursorExpiredError
	if !errors.As(err, &expired) || expired.OldestSeq != young.Seq {
		t.Errorf("After(0) error = %v, want cursor expired with oldest seq %d", err, young.Seq)
	}
	kept, err := l.After(context.Background(), old.Seq)
	if err != nil {
		t.Fatalf("After(%d): %v", old.Seq, err)
	}
	if got, want := fmt.Sprint(seqs(kept)), fmt.Sprint([]int64{young.Seq, newest.Seq}); got != want {
		t.Errorf("After(%d) seqs = %s, want %s", old.Seq, got, want)
	}
	if next := appendEvent(t, l, "test.next"); next.Seq != newest.Seq+1 {
		t.Errorf("the next Append got seq %d, want %d", next.Seq, newest.Seq+1)
	}
}

func TestLog_KeepsEventsAndSeqAcrossReopen(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// use appends to the log before the store is closed, moving c.
		use       func(t *testing.T, l *event.Log, c *clock)
		after     int64
		wantAfter []int64
		wantNext  int64
	}{
		{
			name: "kept events",
			use: func(t *testing.T, l *event.Log, c *clock) {
				for range 5 {
					appendEvent(t, l, "test.kept")
				}
			},
			after:     2,
			wantAfter: []int64{3, 4, 5},
			wantNext:  6,
		},
		{
			name: "every event pruned",
			use: func(t *testing.T, l *event.Log, c *clock) {
				for range 3 {
					appendEvent(t, l, "test.pruned")
				}
				c.Set(day0.AddDate(0, 0, 8))
				if err := l.Prune(context.Background()); err != nil {
					t.Fatalf("Prune: %v", err)
				}
			},
			after:     3,
			wantAfter: []int64{},
			wantNext:  4,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := storetest.Path(t)
			c := newClock(day0)
			st, err := store.Open(path)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			tt.use(t, openLog(t, st, c), c)
			if err := st.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			st, err = store.Open(path)
			if err != nil {
				t.Fatalf("store.Open again: %v", err)
			}
			defer st.Close()
			l := openLog(t, st, c)
			kept, err := l.After(context.Background(), tt.after)
			if err != nil {
				t.Fatalf("After(%d): %v", tt.after, err)
			}
			if got, want := fmt.Sprint(seqs(kept)), fmt.Sprint(tt.wantAfter); got != want {
				t.Errorf("After(%d) seqs = %s, want %s", tt.after, got, want)
			}
			if next := appendEvent(t, l, "test.next"); next.Seq != tt.wantNext {
				t.Errorf("Append after the reopen got seq %d, want %d", next.Seq, tt.wantNext)
			}
		})
	}
}

func TestAppend_DropsASubscriberThatStopsReading(t *testing.T) {
	t.Parallel()
	l := openLog(t, storetest.Open(t), newClock(day0))
	reading, err := l.Subscribe(context.Background(), 0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer reading.Close()
	stalled, err := l.Subscribe(context.Background(), 0)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer stalled.Close()
	const total = event.Buffer + 44

	// The stalled subscriber reads nothing until every append has returned,
	// so an append that waited for it would never return. The reading
	// subscriber takes each event before the next append, so it never falls
	// behind, however slow the machine.
	for i := range total {
		want := appendEvent(t, l, "test.flood").Seq
		ev, ok := <-reading.C
		if !ok {
			t.Fatalf("the reading subscriber was dropped at event %d", i+1)
		}
		if ev.Seq != want {
			t.Fatalf("the reading subscriber received seq %d, want %d", ev.Seq, want)
		}
		select {
		case <-stalled.Done():
			if i+1 <= event.Buffer {
				t.Fatalf("the stalled subscriber was dropped at event %d, want at %d", i+1, event.Buffer+1)
			}
		default:
			if i+1 > event.Buffer {
				t.Fatalf("the stalled subscriber is still open after event %d, want dropped at %d", i+1, event.Buffer+1)
			}
		}
	}

	waiting := 0
	for range stalled.C {
		waiting++
	}
	if waiting != event.Buffer {
		t.Errorf("the stalled subscriber held %d events before it was closed, want %d", waiting, event.Buffer)
	}
	if n := l.Subscribers(); n != 1 {
		t.Errorf("Subscribers() = %d, want 1", n)
	}
}

func TestTx_WritesTheChangeAndItsEventsTogetherOrNeither(t *testing.T) {
	t.Parallel()
	refused := errors.New("refused")
	tests := []struct {
		name string
		fail error
		// wantSeqs are the events kept and delivered after the transaction.
		wantSeqs  []int64
		wantTable bool
	}{
		{name: "committed", wantSeqs: []int64{1, 2}, wantTable: true},
		{name: "rolled back", fail: refused, wantSeqs: []int64{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			l := openLog(t, st, newClock(day0))
			sub := l.SubscribeNow()
			defer sub.Close()

			err := l.Tx(context.Background(), func(tx *event.Tx) error {
				if _, err := tx.ExecContext(tx.Context(), `CREATE TABLE probe (v TEXT)`); err != nil {
					return err
				}
				for _, typ := range []string{"test.first", "test.second"} {
					if err := tx.Append(typ, map[string]string{"type": typ}); err != nil {
						return err
					}
				}
				select {
				case ev := <-sub.C:
					t.Errorf("event %d was delivered before the transaction ended", ev.Seq)
				default:
				}
				return tt.fail
			})

			if !errors.Is(err, tt.fail) {
				t.Fatalf("Tx returned %v, want %v", err, tt.fail)
			}
			var tables int
			if err := st.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'probe'`).Scan(&tables); err != nil {
				t.Fatal(err)
			}
			if got := tables == 1; got != tt.wantTable {
				t.Errorf("the transaction's change is kept: %v, want %v", got, tt.wantTable)
			}
			kept, err := l.After(context.Background(), 0)
			if err != nil {
				t.Fatalf("After(0): %v", err)
			}
			if got, want := fmt.Sprint(seqs(kept)), fmt.Sprint(tt.wantSeqs); got != want {
				t.Errorf("kept seqs = %s, want %s", got, want)
			}
			var delivered []int64
			for range tt.wantSeqs {
				select {
				case ev := <-sub.C:
					delivered = append(delivered, ev.Seq)
				case <-time.After(time.Second):
				}
			}
			select {
			case ev := <-sub.C:
				delivered = append(delivered, ev.Seq)
			default:
			}
			if got, want := fmt.Sprint(delivered), fmt.Sprint(tt.wantSeqs); got != want {
				t.Errorf("delivered seqs = %v, want %s", delivered, want)
			}
			if next := appendEvent(t, l, "test.next"); next.Seq != int64(len(tt.wantSeqs))+1 {
				t.Errorf("the next Append got seq %d, want %d", next.Seq, len(tt.wantSeqs)+1)
			}
		})
	}
}

// A writer of the store that does not go through the log, such as the
// workspace service, may commit while a transaction of the log has read
// and not yet written; the transaction still commits, and the other
// writer waits for it rather than fail it.
func TestTx_CommitsBesideAWriterOutsideTheLog(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t)
	l := openLog(t, st, newClock(day0))
	if _, err := st.DB().Exec(`CREATE TABLE elsewhere (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	other := make(chan error, 1)

	err := l.Tx(context.Background(), func(tx *event.Tx) error {
		var n int
		if err := tx.QueryRowContext(tx.Context(), `SELECT count(*) FROM events`).Scan(&n); err != nil {
			return err
		}
		go func() {
			_, err := st.DB().Exec(`INSERT INTO elsewhere (n) VALUES (1)`)
			other <- err
		}()
		select {
		case err := <-other:
			other <- err
		case <-time.After(300 * time.Millisecond):
		}
		return tx.Append("test.written", map[string]int{"read": n})
	})

	if err != nil {
		t.Errorf("Tx beside a writer outside the log = %v, want nil", err)
	}
	if err := <-other; err != nil {
		t.Errorf("the writer outside the log failed: %v", err)
	}
}
