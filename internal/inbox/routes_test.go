package inbox_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

// threadPath is the path of the thread id.
func threadPath(id int64) string { return "/api/v1/threads/" + strconv.FormatInt(id, 10) }

// listAll follows next_cursor from path until it is null and returns the
// ids of every page's threads and the size of each page.
func (f *fixture) listAll(t *testing.T, path string) (ids []int64, pages []int) {
	t.Helper()
	cursor := ""
	for range 10 {
		u, err := url.Parse(path)
		if err != nil {
			t.Fatal(err)
		}
		if cursor != "" {
			q := u.Query()
			q.Set("cursor", cursor)
			u.RawQuery = q.Encode()
		}
		r := f.do(http.MethodGet, u.String())
		if r.status != http.StatusOK {
			t.Fatalf("GET %s answered %d %s", u, r.status, r.raw)
		}
		items, ok := r.body["items"].([]any)
		if !ok {
			t.Fatalf("GET %s answered %s, want a list of items", u, r.raw)
		}
		for _, item := range items {
			ids = append(ids, int64(item.(map[string]any)["id"].(float64)))
		}
		pages = append(pages, len(items))
		next, ok := r.body["next_cursor"]
		if !ok {
			t.Fatalf("GET %s answered %s without next_cursor", u, r.raw)
		}
		if next == nil {
			return ids, pages
		}
		cursor = next.(string)
	}
	t.Fatalf("GET %s gave a next_cursor for more than 10 pages", path)
	return nil, nil
}

func TestListThreads_PagesTheViewNewestFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	items := make([]int64, 120)
	for i := range items {
		items[i] = int64(i + 1)
	}
	slug := func(n int64) string {
		if n%3 == 0 {
			return "other"
		}
		return "demo"
	}
	// Two items share each time, so that the id orders the threads of one
	// time.
	threads := f.itemThreads(t, items, slug, func(n int64) time.Time { return at(int(n+1) / 2) })
	five, seven, nine := threads[4], threads[6], threads[8]
	// The decisions are opened at their threads' creation times, so that
	// the order of the threads stays; seven's is answered and read.
	f.declareTest(t)
	f.clock.Set(at(4))
	f.answer(t, f.open(t, seven.ID, "Seven?").ID, inbox.Answer{Option: "yes"})
	if _, err := f.inbox.MarkRead(ctx, seven.ID); err != nil {
		t.Fatal(err)
	}
	f.clock.Set(at(5))
	ninth := f.open(t, nine.ID, "Nine?")
	f.appendAt(t, five.ID, at(61), inbox.Entry{Kind: "done", Text: "item 5 done", Unread: true})
	f.appendAt(t, nine.ID, at(62), inbox.Entry{Kind: "done", Text: "item 9 done", Unread: true})
	f.clock.Set(at(63))
	demo, err := f.inbox.WorkspaceThread(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Set(at(64))
	brief, err := f.inbox.BriefThread(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Newest first: the brief, demo's thread, the two unread items, then the
	// items in the reverse of the order they were created.
	newest := []inbox.Thread{brief, demo, nine, five}
	for _, th := range slices.Backward(threads) {
		if th.ID != five.ID && th.ID != nine.ID {
			newest = append(newest, th)
		}
	}
	having := func(keep func(inbox.Thread) bool) []int64 {
		var ids []int64
		for _, th := range newest {
			if keep(th) {
				ids = append(ids, th.ID)
			}
		}
		return ids
	}
	every := func(inbox.Thread) bool { return true }
	of := func(ws string) func(inbox.Thread) bool {
		return func(th inbox.Thread) bool { return th.Workspace == ws }
	}

	tests := []struct {
		query     string
		want      []int64
		wantPages []int
	}{
		{query: "", want: having(every), wantPages: []int{50, 50, 22}},
		{query: "?view=all", want: having(every), wantPages: []int{50, 50, 22}},
		{query: "?view=unread", want: []int64{nine.ID, five.ID}, wantPages: []int{2}},
		{query: "?view=action", want: []int64{nine.ID}, wantPages: []int{1}},
		{query: "?workspace=demo", want: having(of("demo")), wantPages: []int{50, 31}},
		{query: "?workspace=other", want: having(of("other")), wantPages: []int{40}},
		{query: "?view=unread&workspace=other", want: []int64{nine.ID}, wantPages: []int{1}},
		{query: "?view=unread&workspace=demo", want: []int64{five.ID}, wantPages: []int{1}},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			t.Parallel()
			ids, pages := f.listAll(t, "/api/v1/threads"+tt.query)
			if !slices.Equal(ids, tt.want) {
				t.Errorf("the threads are %v, want %v", ids, tt.want)
			}
			if !slices.Equal(pages, tt.wantPages) {
				t.Errorf("the pages hold %v threads, want %v", pages, tt.wantPages)
			}
		})
	}

	t.Run("thread objects", func(t *testing.T) {
		t.Parallel()
		r := f.do(http.MethodGet, "/api/v1/threads?view=unread&workspace=other")
		want := map[string]any{
			"id": float64(nine.ID), "path": threadPath(nine.ID), "kind": "item", "workspace": "other",
			"item": float64(9), "title": "item 9", "unread": true,
			"last_activity":  at(62).Format(time.RFC3339),
			"open_decisions": []any{map[string]any{"id": float64(ninth.ID), "kind": "test", "question": "Nine?"}},
		}
		if items, _ := r.body["items"].([]any); len(items) != 1 || !reflect.DeepEqual(items[0], want) {
			t.Errorf("the unread thread of other is %s, want %v", r.raw, want)
		}
		r = f.do(http.MethodGet, "/api/v1/threads")
		want = map[string]any{
			"id": float64(brief.ID), "path": threadPath(brief.ID), "kind": "brief", "workspace": nil,
			"item": nil, "title": "daily brief", "unread": false,
			"last_activity": at(64).Format(time.RFC3339), "open_decisions": []any{},
		}
		if items, _ := r.body["items"].([]any); len(items) == 0 || !reflect.DeepEqual(items[0], want) {
			t.Errorf("the newest thread is %v, want %v", r.body["items"], want)
		}
	})
}

// entryMarks is the unread member of every entry of a thread's answer.
func entryMarks(r answer) []bool {
	marks := []bool{}
	entries, _ := r.body["entries"].([]any)
	for _, e := range entries {
		marks = append(marks, e.(map[string]any)["unread"] == true)
	}
	return marks
}

func TestGetThread_AnswersItAsItWasThenMarksItRead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	th := f.itemThread(t, 1)
	f.appendAt(t, th.ID, at(1), inbox.Entry{Kind: "created", Text: "item 1 created: item 1"})
	f.appendAt(t, th.ID, at(2), inbox.Entry{Kind: "state", Text: "new -> ready"})
	f.appendAt(t, th.ID, at(3), inbox.Entry{Kind: "done", Text: "landed", Unread: true})
	f.appendAt(t, th.ID, at(4), inbox.Entry{Kind: "state", Text: "ready -> done"})
	before := f.log.Newest()

	r1 := f.do(http.MethodGet, threadPath(th.ID))

	if r1.status != http.StatusOK || r1.body["unread"] != true || r1.body["path"] != threadPath(th.ID) || r1.body["title"] != "item 1" {
		t.Fatalf("the first GET answered %d %s, want 200 with the thread unread", r1.status, r1.raw)
	}
	if got := entryMarks(r1); !slices.Equal(got, []bool{false, false, true, true}) {
		t.Errorf("the first GET marks the entries unread %v, want [false false true true]", got)
	}
	wantEntry := map[string]any{"seq": float64(3), "time": at(3).Format(time.RFC3339), "kind": "done", "text": "landed", "unread": true}
	if entries, _ := r1.body["entries"].([]any); len(entries) != 4 || !reflect.DeepEqual(entries[2], wantEntry) {
		t.Errorf("the entries are %v, want the third %v", r1.body["entries"], wantEntry)
	}
	if decisions, ok := r1.body["decisions"].([]any); !ok || len(decisions) != 0 {
		t.Errorf("the decisions are %v, want an empty list", r1.body["decisions"])
	}
	events := f.eventsAfter(t, before)
	if want := fmt.Sprintf(`{"thread":%d,"unread":false}`, th.ID); len(events) != 1 || events[0].Type != "thread.updated" || string(events[0].Data) != want {
		t.Errorf("the first GET appended %v, want one thread.updated %s", events, want)
	}

	r2 := f.do(http.MethodGet, threadPath(th.ID))

	if r2.status != http.StatusOK || r2.body["unread"] != false {
		t.Errorf("the second GET answered %d %s, want 200 with the thread read", r2.status, r2.raw)
	}
	if got := entryMarks(r2); !slices.Equal(got, []bool{false, false, false, false}) {
		t.Errorf("the second GET marks the entries unread %v, want none", got)
	}
	if n := len(f.eventsAfter(t, before)); n != 1 {
		t.Errorf("after the second GET the log holds %d events after the first, want 1", n)
	}
	if ids, _ := f.listAll(t, "/api/v1/threads?view=unread"); len(ids) != 0 {
		t.Errorf("view=unread lists %v, want no thread", ids)
	}
}

func TestMarkThreadRead_MarksItReadOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	th := f.itemThread(t, 1)
	f.appendAt(t, th.ID, at(1), inbox.Entry{Kind: "done", Text: "landed", Unread: true})
	entries, err := f.inbox.Entries(context.Background(), th.ID)
	if err != nil {
		t.Fatal(err)
	}
	before := f.log.Newest()
	want := map[string]any{
		"id": float64(th.ID), "path": threadPath(th.ID), "kind": "item", "workspace": "demo",
		"item": float64(1), "title": "item 1", "unread": false,
		"last_activity": at(1).Format(time.RFC3339), "open_decisions": []any{},
	}

	// The second read finds the thread read and appends nothing more.
	for i := range 2 {
		r := f.do(http.MethodPost, threadPath(th.ID)+"/read")

		if r.status != http.StatusOK || !reflect.DeepEqual(r.body, want) {
			t.Errorf("read %d answered %d %s, want 200 %v", i+1, r.status, r.raw, want)
		}
		events := f.eventsAfter(t, before)
		if len(events) != 1 || events[0].Type != "thread.updated" || string(events[0].Data) != fmt.Sprintf(`{"thread":%d,"unread":false}`, th.ID) {
			t.Errorf("after read %d the log holds %v after the start, want one thread.updated with unread false", i+1, events)
		}
	}
	after, err := f.inbox.Entries(context.Background(), th.ID)
	if err != nil || len(after) != 1 || after[0].Seq != entries[0].Seq || after[0].Text != entries[0].Text {
		t.Errorf("the entries are %v (%v), want %v unchanged", after, err, entries)
	}
}

func TestThreadRoutes_RefuseWhatTheyCannotServe(t *testing.T) {
	t.Parallel()
	foreign := base64.RawURLEncoding.EncodeToString([]byte("not a cursor"))
	tests := []struct {
		method, path string
		status       int
		errorType    string
	}{
		{http.MethodGet, "/api/v1/threads/999", http.StatusNotFound, "not_found"},
		{http.MethodPost, "/api/v1/threads/999/read", http.StatusNotFound, "not_found"},
		{http.MethodGet, "/api/v1/threads/abc", http.StatusBadRequest, "invalid_request"},
		{http.MethodGet, "/api/v1/threads/0", http.StatusBadRequest, "invalid_request"},
		{http.MethodGet, "/api/v1/threads/-1", http.StatusBadRequest, "invalid_request"},
		{http.MethodGet, "/api/v1/threads/+1", http.StatusBadRequest, "invalid_request"},
		{http.MethodPost, "/api/v1/threads/abc/read", http.StatusBadRequest, "invalid_request"},
		{http.MethodGet, "/api/v1/threads?view=bogus", http.StatusBadRequest, "invalid_request"},
		{http.MethodGet, "/api/v1/threads?cursor=%%%", http.StatusBadRequest, "invalid_request"},
		{http.MethodGet, "/api/v1/threads?cursor=%25%25%25", http.StatusBadRequest, "invalid_request"},
		{http.MethodGet, "/api/v1/threads?cursor=" + foreign, http.StatusBadRequest, "invalid_request"},
		{http.MethodGet, "/api/v1/threads?workspace=nope", http.StatusNotFound, "not_found"},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			th := f.itemThread(t, 1)
			f.appendAt(t, th.ID, at(1), inbox.Entry{Kind: "done", Text: "landed", Unread: true})
			before := f.log.Newest()

			r := f.do(tt.method, tt.path)

			if r.status != tt.status || r.body["error_type"] != tt.errorType || r.body["message"] == "" {
				t.Errorf("answered %d %s, want %d %s with a message", r.status, r.raw, tt.status, tt.errorType)
			}
			if n := f.log.Newest(); n != before {
				t.Errorf("the log's newest seq is %d, want %d", n, before)
			}
			if got, err := f.inbox.Thread(context.Background(), th.ID); err != nil || !got.Unread {
				t.Errorf("the fixture's thread is %+v (%v), want it still unread", got, err)
			}
		})
	}
}

// decisionPath is the path of the decision id.
func decisionPath(id int64) string { return "/api/v1/decisions/" + strconv.FormatInt(id, 10) }

// answerObject is an answer as the API answers it.
func answerObject(a inbox.Answer) map[string]any {
	return map[string]any{"option": a.Option, "comment": a.Comment, "record": a.Record, "time": a.Time.Format(time.RFC3339)}
}

func TestListDecisions_AnswersThemOldestFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	threads := f.itemThreads(t, []int64{1, 2, 3, 4}, func(int64) string { return "demo" }, func(int64) time.Time { return t0 })
	f.declareTest(t)
	f.clock.Set(at(1))
	first, err := f.inbox.Open(ctx, inbox.OpenRequest{
		Kind: "test", Thread: threads[0].ID, Question: "One?",
		Evidence:    []inbox.Evidence{{Label: "diff", URL: "https://x"}, {Label: "verdict", Text: "agree"}},
		Recommended: "yes", Blocks: "item 1",
	})
	if err != nil {
		t.Fatal(err)
	}
	for n := 2; n <= 4; n++ {
		f.clock.Set(at(n))
		f.open(t, threads[n-1].ID, fmt.Sprintf("Q%d?", n))
	}
	f.clock.Set(at(5))
	f.answer(t, first.ID, inbox.Answer{Option: "yes"})
	if _, err := f.inbox.Close(ctx, 3, "superseded by a note"); err != nil {
		t.Fatal(err)
	}

	lists := []struct {
		query string
		want  []int64
	}{
		{"", []int64{2, 4}},
		{"?state=all", []int64{1, 2, 3, 4}},
	}
	for _, tt := range lists {
		t.Run("GET /api/v1/decisions"+tt.query, func(t *testing.T) {
			t.Parallel()
			if ids, _ := f.listAll(t, "/api/v1/decisions"+tt.query); !slices.Equal(ids, tt.want) {
				t.Errorf("the decisions are %v, want %v", ids, tt.want)
			}
		})
	}

	t.Run("one decision", func(t *testing.T) {
		t.Parallel()
		r := f.do(http.MethodGet, decisionPath(1))
		want := map[string]any{
			"id": float64(1), "kind": "test", "state": "answered", "thread": threadPath(threads[0].ID),
			"workspace": "demo", "item": float64(1), "question": "One?",
			"evidence": []any{
				map[string]any{"label": "diff", "url": "https://x"},
				map[string]any{"label": "verdict", "text": "agree"},
			},
			"options": []any{
				map[string]any{"key": "yes", "does": "goes on", "comment_required": false, "recommended": true},
				map[string]any{"key": "no", "does": "sends it back", "comment_required": true, "recommended": false},
			},
			"blocks": "item 1", "opened_at": at(1).Format(time.RFC3339),
			"answer":        answerObject(inbox.Answer{Option: "yes", Time: at(5)}),
			"closed_reason": nil, "urgent": false,
		}
		if r.status != http.StatusOK || !reflect.DeepEqual(r.body, want) {
			t.Errorf("GET %s answered %d %s, want 200 %v", decisionPath(1), r.status, r.raw, want)
		}
		r = f.do(http.MethodGet, decisionPath(3))
		if r.status != http.StatusOK || r.body["state"] != "closed" || r.body["closed_reason"] != "superseded by a note" || r.body["answer"] != nil {
			t.Errorf("GET %s answered %d %s, want 200 with the closed decision", decisionPath(3), r.status, r.raw)
		}
	})

	t.Run("the threads name their decisions", func(t *testing.T) {
		t.Parallel()
		r := f.do(http.MethodGet, "/api/v1/threads?view=action")
		items, _ := r.body["items"].([]any)
		var open []any
		for _, item := range items {
			open = append(open, item.(map[string]any)["open_decisions"])
		}
		wantOpen := []any{
			[]any{map[string]any{"id": float64(4), "kind": "test", "question": "Q4?"}},
			[]any{map[string]any{"id": float64(2), "kind": "test", "question": "Q2?"}},
		}
		if !reflect.DeepEqual(open, wantOpen) {
			t.Errorf("the action view's open decisions are %v, want %v", open, wantOpen)
		}
		r = f.do(http.MethodGet, threadPath(threads[0].ID))
		if decisions, _ := r.body["decisions"].([]any); len(decisions) != 1 || decisions[0].(map[string]any)["id"] != float64(1) || decisions[0].(map[string]any)["state"] != "answered" {
			t.Errorf("the thread of decision 1 answered the decisions %v, want decision 1", r.body["decisions"])
		}
	})

	refusals := []struct {
		path      string
		status    int
		errorType string
	}{
		{"/api/v1/decisions?state=open", http.StatusBadRequest, "invalid_request"},
		{"/api/v1/decisions?cursor=bogus", http.StatusBadRequest, "invalid_request"},
		{"/api/v1/decisions/999", http.StatusNotFound, "not_found"},
		{"/api/v1/decisions/abc", http.StatusBadRequest, "invalid_request"},
	}
	for _, tt := range refusals {
		t.Run("GET "+tt.path, func(t *testing.T) {
			t.Parallel()
			if r := f.do(http.MethodGet, tt.path); r.status != tt.status || r.body["error_type"] != tt.errorType {
				t.Errorf("answered %d %s, want %d %s", r.status, r.raw, tt.status, tt.errorType)
			}
		})
	}

	t.Run("pages of 50", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		items := make([]int64, 60)
		for i := range items {
			items[i] = int64(i + 1)
		}
		threads := f.itemThreads(t, items, func(int64) string { return "demo" }, func(int64) time.Time { return t0 })
		f.declareTest(t)
		var want []int64
		for _, th := range threads {
			want = append(want, f.open(t, th.ID, "Go on?").ID)
		}
		ids, pages := f.listAll(t, "/api/v1/decisions")
		if !slices.Equal(ids, want) || !slices.Equal(pages, []int{50, 10}) {
			t.Errorf("the pages hold %v decisions %v, want [50 10] of %v", pages, ids, want)
		}
	})
}

func TestListDecisions_AnswersTheUrgentOnesFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t, inbox.WithPageSize(2))
	ctx := context.Background()
	threads := f.itemThreads(t, []int64{1, 2, 3, 4}, func(int64) string { return "demo" }, func(int64) time.Time { return t0 })
	f.declareTest(t)
	var ids []int64
	for n, th := range threads {
		f.clock.Set(at(n + 1))
		d, err := f.inbox.Open(ctx, inbox.OpenRequest{Kind: "test", Thread: th.ID, Question: fmt.Sprintf("Q%d?", n+1), Recommended: "yes",
			Urgent: n == 2})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ID)
	}
	if err := f.inbox.SetUrgent(ctx, ids[3], true); err != nil {
		t.Fatalf("SetUrgent: %v", err)
	}
	a, b, c, d := ids[0], ids[1], ids[2], ids[3]

	if got, _ := f.listAll(t, "/api/v1/decisions"); !slices.Equal(got, []int64{c, d, a, b}) {
		t.Errorf("GET /api/v1/decisions lists %v, want %v", got, []int64{c, d, a, b})
	}
	r := f.do(http.MethodGet, "/api/v1/decisions")
	items, _ := r.body["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["urgent"] != true {
		t.Errorf("the first page answers %s, want the urgent decision %d first with urgent true", r.raw, c)
	}
	if r := f.do(http.MethodGet, decisionPath(a)); r.body["urgent"] != false {
		t.Errorf("GET %s answers %s, want urgent false", decisionPath(a), r.raw)
	}
	f.answer(t, c, inbox.Answer{Option: "yes"})
	if got, _ := f.listAll(t, "/api/v1/decisions"); !slices.Equal(got, []int64{d, a, b}) {
		t.Errorf("after the answer GET /api/v1/decisions lists %v, want %v", got, []int64{d, a, b})
	}
}

func TestAnswerDecision_StoresTheAnswerWithItsEntryAndEvent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		body      string
		want      inbox.Answer
		wantEntry string
	}{
		{`{"option":"yes"}`, inbox.Answer{Option: "yes"}, "test: yes"},
		{`{"option":"no","comment":"too wide"}`, inbox.Answer{Option: "no", Comment: "too wide"}, "test: no: too wide"},
		{`{"option":"yes","record":true}`, inbox.Answer{Option: "yes", Record: true}, "test: yes"},
	}
	for _, tt := range tests {
		t.Run(tt.body, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			th := f.itemThread(t, 12)
			f.declareTest(t)
			d := f.open(t, th.ID, "Go on?")
			f.clock.Set(at(7))

			r := f.send(http.MethodPost, decisionPath(d.ID)+"/answer", tt.body)

			want := tt.want
			want.Time = at(7)
			if r.status != http.StatusOK || r.body["state"] != "answered" || !reflect.DeepEqual(r.body["answer"], answerObject(want)) {
				t.Errorf("answered %d %s, want 200 answered with %v", r.status, r.raw, answerObject(want))
			}
			if e := f.lastEntry(t, th.ID); e.Kind != "decision_answered" || e.Text != tt.wantEntry {
				t.Errorf("the thread's last entry is %+v, want decision_answered %q", e, tt.wantEntry)
			}
			wantData := fmt.Sprintf(`{"decision":%d,"kind":"test","option":%q,"thread":"/api/v1/threads/%d","workspace":"demo","item":12}`, d.ID, tt.want.Option, th.ID)
			if ev := f.lastEvent(t); ev.Type != "decision.answered" || string(ev.Data) != wantData {
				t.Errorf("the last event is %s %s, want decision.answered %s", ev.Type, ev.Data, wantData)
			}
			if ids, _ := f.listAll(t, "/api/v1/threads?view=action"); len(ids) != 0 {
				t.Errorf("view=action lists %v, want no thread", ids)
			}
		})
	}

	t.Run("concurrent answers", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		th := f.itemThread(t, 12)
		f.declareTest(t)
		d := f.open(t, th.ID, "Go on?")
		answers := make(chan answer, 8)
		var wg sync.WaitGroup
		for n := range 8 {
			body := `{"option":"yes"}`
			if n%2 == 1 {
				body = fmt.Sprintf(`{"option":"no","comment":"answer %d"}`, n)
			}
			wg.Go(func() { answers <- f.send(http.MethodPost, decisionPath(d.ID)+"/answer", body) })
		}
		wg.Wait()
		close(answers)

		stored := f.decision(t, d.ID)
		if stored.Answer == nil {
			t.Fatalf("the decision is %+v, want it answered", stored)
		}
		var ok, refused int
		for r := range answers {
			switch {
			case r.status == http.StatusOK:
				ok++
			case r.status == http.StatusConflict && r.body["error_type"] == "already_answered" && reflect.DeepEqual(r.body["answer"], answerObject(*stored.Answer)):
				refused++
			default:
				t.Errorf("an answer was answered %d %s", r.status, r.raw)
			}
		}
		if ok != 1 || refused != 7 {
			t.Errorf("%d answers were stored and %d refused as already answered, want 1 and 7", ok, refused)
		}
		if n := f.entriesOf(t, th.ID, "decision_answered"); n != 1 {
			t.Errorf("the thread has %d decision_answered entries, want 1", n)
		}
	})
}

func TestAnswerDecision_RefusesAndChangesNothing(t *testing.T) {
	t.Parallel()
	const open, answered, closed = 1, 2, 3
	tests := []struct {
		name      string
		id        int64
		body      string
		status    int
		errorType string
		// message, when set, is the error's message; firstAnswer, that the
		// body carries the first answer.
		message     string
		firstAnswer bool
	}{
		{"an option the decision does not have", open, `{"option":"maybe"}`, http.StatusBadRequest, "unknown_option", "", false},
		{"no option", open, `{}`, http.StatusBadRequest, "unknown_option", "", false},
		{"no comment where one is required", open, `{"option":"no"}`, http.StatusBadRequest, "comment_required", "", false},
		{"a blank comment where one is required", open, `{"option":"no","comment":"   "}`, http.StatusBadRequest, "comment_required", "", false},
		{"an answered decision", answered, `{"option":"no","comment":"x"}`, http.StatusConflict, "already_answered", "", true},
		{"an answered decision and an unknown option", answered, `{"option":"maybe"}`, http.StatusConflict, "already_answered", "", true},
		{"a closed decision", closed, `{"option":"yes"}`, http.StatusConflict, "conflict", "decision 3 was closed: superseded by a note", false},
		{"an id no decision has", 999, `{"option":"yes"}`, http.StatusNotFound, "not_found", "", false},
		{"a body that is not a JSON object", open, `x`, http.StatusBadRequest, "invalid_request", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			th := f.itemThread(t, 12)
			f.declareTest(t)
			for _, q := range []string{"Open?", "Answered?", "Closed?"} {
				f.open(t, th.ID, q)
			}
			first := f.answer(t, answered, inbox.Answer{Option: "yes"})
			if _, err := f.inbox.Close(ctx, closed, "superseded by a note"); err != nil {
				t.Fatal(err)
			}
			// The stored answer is carried out before the handlers come, so
			// that a later call could only be the refused answer's.
			if err := f.inbox.Dispatch(ctx); err != nil {
				t.Fatal(err)
			}
			rec := newRecorder(0)
			f.inbox.OnAnswer("test", "yes", rec.handle)
			f.inbox.OnAnswer("test", "no", rec.handle)
			before, entries := f.log.Newest(), len(f.entries(t, th.ID))
			var was inbox.Decision
			if tt.id != 999 {
				was = f.decision(t, tt.id)
			}

			r := f.send(http.MethodPost, decisionPath(tt.id)+"/answer", tt.body)

			if r.status != tt.status || r.body["error_type"] != tt.errorType || r.body["message"] == "" {
				t.Errorf("answered %d %s, want %d %s with a message", r.status, r.raw, tt.status, tt.errorType)
			}
			if tt.message != "" && r.body["message"] != tt.message {
				t.Errorf("the message is %q, want %q", r.body["message"], tt.message)
			}
			if tt.firstAnswer && !reflect.DeepEqual(r.body["answer"], answerObject(*first.Answer)) {
				t.Errorf("the body's answer is %v, want the first %v", r.body["answer"], answerObject(*first.Answer))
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
			if err := f.inbox.Dispatch(ctx); err != nil {
				t.Fatal(err)
			}
			if n := rec.calls(); n != 0 {
				t.Errorf("a handler was called %d times", n)
			}
		})
	}
}
