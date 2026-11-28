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
	five, nine := threads[4], threads[8]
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
		// No decision is opened in this inbox, so no thread waits on one.
		{query: "?view=action", want: nil, wantPages: []int{0}},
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
			"last_activity": at(62).Format(time.RFC3339), "open_decisions": []any{},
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
