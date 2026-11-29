package cli_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The open decisions and the unread threads the fake daemon answers for
// the inbox: the decisions over two pages, the threads on one.
const (
	decisionPlan   = `{"id": 5, "kind": "plan", "state": "open", "thread": "/api/v1/threads/31", "workspace": "demo", "item": 12, "question": "Approve the plan?"}`
	decisionOrigin = `{"id": 9, "kind": "origin", "state": "open", "thread": "/api/v1/threads/50", "workspace": "demo", "item": null, "question": "Push again?"}`
	decisionRevert = `{"id": 14, "kind": "approval", "state": "open", "thread": "/api/v1/threads/31", "workspace": "demo", "item": 12, "question": "Approve version 1 of change demo#10?", "urgent": true}`
	threadItem     = `{"id": 31, "path": "/api/v1/threads/31", "kind": "item", "workspace": "demo", "item": 12, "title": "Greeting", "unread": true, "last_activity": "2026-11-28T10:05:00Z", "open_decisions": []}`
	threadBrief    = `{"id": 40, "path": "/api/v1/threads/40", "kind": "brief", "workspace": null, "item": null, "title": "daily brief", "unread": true, "last_activity": "2026-11-28T08:00:00Z", "open_decisions": []}`
)

func TestInbox_PrintsTheActionAndUnreadSections(t *testing.T) {
	t.Parallel()
	const (
		decisions     = "GET /api/v1/decisions"
		decisionsPage = "GET /api/v1/decisions?cursor=c2"
		unread        = "GET /api/v1/threads?view=unread"
	)
	full := func(d *fakeDaemon) {
		d.route(http.MethodGet, "/api/v1/decisions", http.StatusOK, `{"items": [`+decisionPlan+`], "next_cursor": "c2"}`)
		d.route(http.MethodGet, "/api/v1/decisions?cursor=c2", http.StatusOK, `{"items": [`+decisionOrigin+`], "next_cursor": null}`)
		d.route(http.MethodGet, "/api/v1/threads?view=unread", http.StatusOK, `{"items": [`+threadItem+`, `+threadBrief+`], "next_cursor": null}`)
	}
	// The daemon lists an urgent decision before an older one that is not.
	urgentFirst := func(d *fakeDaemon) {
		d.route(http.MethodGet, "/api/v1/decisions", http.StatusOK, `{"items": [`+decisionRevert+`, `+decisionPlan+`], "next_cursor": null}`)
	}
	empty := func(d *fakeDaemon) {
		d.route(http.MethodGet, "/api/v1/decisions", http.StatusOK, `{"items": [], "next_cursor": null}`)
		d.route(http.MethodGet, "/api/v1/threads?view=unread", http.StatusOK, `{"items": [], "next_cursor": null}`)
	}
	const (
		action        = "Action\n5 plan demo item 12 Approve the plan?\n9 origin demo Push again?\n"
		unreadSection = "Unread\n31 demo item 12 Greeting 2026-11-28T10:05:00Z\n40 brief daily brief 2026-11-28T08:00:00Z\n"
	)
	tests := []struct {
		name         string
		args         []string
		serve        func(*fakeDaemon)
		wantRequests []string
		want         string
		// wantJSON is the object --json prints, when the case runs with it.
		wantJSON string
	}{
		{
			name:         "both sections",
			args:         []string{"inbox"},
			serve:        full,
			wantRequests: []string{decisions, decisionsPage, unread},
			want:         action + unreadSection,
		},
		{
			name:         "action only",
			args:         []string{"inbox", "--action"},
			serve:        full,
			wantRequests: []string{decisions, decisionsPage},
			want:         action,
		},
		{
			name:         "unread only",
			args:         []string{"inbox", "--unread"},
			serve:        full,
			wantRequests: []string{unread},
			want:         unreadSection,
		},
		{
			name:         "urgent decisions in the order served",
			args:         []string{"inbox", "--action"},
			serve:        urgentFirst,
			wantRequests: []string{decisions},
			want:         "Action\n14 approval demo item 12 Approve version 1 of change demo#10?\n5 plan demo item 12 Approve the plan?\n",
		},
		{
			name:         "nothing in either",
			args:         []string{"inbox"},
			serve:        empty,
			wantRequests: []string{decisions, unread},
			want:         "Action: nothing waits for you\nUnread: nothing new\n",
		},
		{
			name:         "both as JSON",
			args:         []string{"inbox", "--json"},
			serve:        full,
			wantRequests: []string{decisions, decisionsPage, unread},
			wantJSON:     `{"action": [` + decisionPlan + `, ` + decisionOrigin + `], "unread": [` + threadItem + `, ` + threadBrief + `]}`,
		},
		{
			name:         "action as JSON",
			args:         []string{"inbox", "--action", "--json"},
			serve:        full,
			wantRequests: []string{decisions, decisionsPage},
			wantJSON:     `{"action": [` + decisionPlan + `, ` + decisionOrigin + `]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, http.StatusNotFound, `{"error_type":"not_found","message":"no route"}`)
			tt.serve(d)

			code, stdout, stderr := newClient(t).run(append(slices.Clone(tt.args), "--addr", d.addr())...)

			if code != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
			}
			if tt.wantJSON != "" {
				assertSameJSON(t, stdout, tt.wantJSON)
			} else if stdout != tt.want {
				t.Errorf("stdout = %q, want %q", stdout, tt.want)
			}
			var got []string
			for _, r := range d.seen() {
				uri := r.method + " " + r.path
				if r.query != "" {
					uri += "?" + r.query
				}
				got = append(got, uri)
			}
			if !slices.Equal(got, tt.wantRequests) {
				t.Errorf("the daemon saw %q, want %q", got, tt.wantRequests)
			}
		})
	}
}

func TestThreadShow_PrintsTheEntriesAndTheOpenDecisions(t *testing.T) {
	t.Parallel()
	const served = `{"id": 31, "path": "/api/v1/threads/31", "kind": "item", "workspace": "demo", "item": 12, "title": "Greeting",
		"unread": true, "last_activity": "2026-11-28T10:03:00Z",
		"open_decisions": [{"id": 5, "kind": "plan", "question": "Approve?"}],
		"entries": [
			{"seq": 1, "time": "2026-11-28T10:01:00Z", "kind": "created", "text": "item 12 created", "unread": false},
			{"seq": 2, "time": "2026-11-28T10:02:00Z", "kind": "state", "text": "new -> planning", "unread": false},
			{"seq": 3, "time": "2026-11-28T10:03:00Z", "kind": "decision_opened", "text": "plan: Approve?", "unread": true}],
		"decisions": [
			{"id": 3, "kind": "origin", "state": "answered", "question": "Push?"},
			{"id": 5, "kind": "plan", "state": "open", "question": "Approve?"}]}`

	for _, asJSON := range []bool{false, true} {
		name := "text"
		if asJSON {
			name = "json"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, http.StatusOK, served)
			args := []string{"thread", "show", "31", "--addr", d.addr()}
			if asJSON {
				args = append(args, "--json")
			}

			code, stdout, stderr := newClient(t).run(args...)

			if code != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
			}
			if asJSON {
				assertSameJSON(t, stdout, served)
			} else if want := "thread 31: Greeting\n" +
				"  2026-11-28T10:01:00Z created item 12 created\n" +
				"  2026-11-28T10:02:00Z state new -> planning\n" +
				"* 2026-11-28T10:03:00Z decision_opened plan: Approve?\n" +
				"decision 5 (plan) waits: nightshift decision show 5\n"; stdout != want {
				t.Errorf("stdout = %q, want %q", stdout, want)
			}
			if got := d.seen(); len(got) != 1 || got[0].method != http.MethodGet || got[0].path != "/api/v1/threads/31" {
				t.Errorf("the daemon saw %+v, want one GET /api/v1/threads/31", got)
			}
		})
	}

	t.Run("unknown", func(t *testing.T) {
		t.Parallel()
		d := newFakeDaemon(t, http.StatusNotFound, `{"error_type":"not_found","message":"thread 99 not found"}`)

		code, stdout, stderr := newClient(t).run("thread", "show", "99", "--addr", d.addr())

		if code != 1 || stdout != "" || stderr != "thread 99 not found\n" {
			t.Errorf("thread show of an unknown thread = %d, stdout %q, stderr %q; want 1, nothing, the message", code, stdout, stderr)
		}
	})
}

func TestDecisionShow_PrintsTheDecisionWithItsOptionsAndAnswer(t *testing.T) {
	t.Parallel()
	decision := func(members string) string {
		return `{"id": 5, "kind": "plan", "thread": "/api/v1/threads/31", "workspace": "demo", "item": 12,
			"question": "Approve the plan?",
			"evidence": [{"label": "draft change", "url": "https://x"}, {"label": "verdict", "text": "agree"}],
			"options": [
				{"key": "approve", "does": "activates the package", "comment_required": false, "recommended": true},
				{"key": "revise", "does": "plans once more", "comment_required": true, "recommended": false}],
			"blocks": "item 12", "opened_at": "2026-11-28T10:00:00Z", ` + members + `}`
	}
	const head = "Approve the plan?\n" +
		"thread: /api/v1/threads/31 item 12\n" +
		"blocks: item 12\n" +
		"evidence: draft change: https://x\n" +
		"evidence: verdict: agree\n" +
		"option approve: activates the package (recommended)\n" +
		"option revise: plans once more (comment required)\n"
	tests := []struct {
		name   string
		served string
		want   string
	}{
		{
			name:   "open",
			served: decision(`"state": "open", "answer": null, "closed_reason": null`),
			want:   "decision 5 (plan) open\n" + head,
		},
		{
			name: "answered with a comment, recorded",
			served: decision(`"state": "answered", "closed_reason": null,
				"answer": {"option": "revise", "comment": "too wide", "record": true, "time": "2026-11-28T11:00:00Z"}`),
			want: "decision 5 (plan) answered\n" + head + "answered 2026-11-28T11:00:00Z: revise: too wide (recorded)\n",
		},
		{
			name: "answered without a comment",
			served: decision(`"state": "answered", "closed_reason": null,
				"answer": {"option": "approve", "comment": "", "record": false, "time": "2026-11-28T11:00:00Z"}`),
			want: "decision 5 (plan) answered\n" + head + "answered 2026-11-28T11:00:00Z: approve\n",
		},
		{
			name:   "closed",
			served: decision(`"state": "closed", "answer": null, "closed_reason": "superseded by a note"`),
			want:   "decision 5 (plan) closed\n" + head + "closed: superseded by a note\n",
		},
		{
			name: "blocking nothing",
			served: strings.Replace(decision(`"state": "open", "answer": null, "closed_reason": null`),
				`"blocks": "item 12"`, `"blocks": ""`, 1),
			want: "decision 5 (plan) open\n" + strings.Replace(head, "blocks: item 12\n", "blocks: \n", 1),
		},
	}
	for _, tt := range tests {
		for _, asJSON := range []bool{false, true} {
			name := tt.name
			if asJSON {
				name += " as JSON"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				d := newFakeDaemon(t, http.StatusOK, tt.served)
				args := []string{"decision", "show", "5", "--addr", d.addr()}
				if asJSON {
					args = append(args, "--json")
				}

				code, stdout, stderr := newClient(t).run(args...)

				if code != 0 {
					t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
				}
				if asJSON {
					assertSameJSON(t, stdout, tt.served)
				} else if stdout != tt.want {
					t.Errorf("stdout = %q, want %q", stdout, tt.want)
				}
				if got := d.seen(); len(got) != 1 || got[0].method != http.MethodGet || got[0].path != "/api/v1/decisions/5" {
					t.Errorf("the daemon saw %+v, want one GET /api/v1/decisions/5", got)
				}
			})
		}
	}

	t.Run("unknown", func(t *testing.T) {
		t.Parallel()
		d := newFakeDaemon(t, http.StatusNotFound, `{"error_type":"not_found","message":"decision 6 not found"}`)

		code, stdout, stderr := newClient(t).run("decision", "show", "6", "--addr", d.addr())

		if code != 1 || stdout != "" || stderr != "decision 6 not found\n" {
			t.Errorf("decision show of an unknown decision = %d, stdout %q, stderr %q; want 1, nothing, the message", code, stdout, stderr)
		}
	})
}

func TestDecide_SendsTheAnswerAndPrintsIt(t *testing.T) {
	t.Parallel()
	const served = `{"id": 5, "kind": "plan", "state": "answered", "answer": {"option": "approve", "comment": "", "record": false, "time": "2026-11-28T11:00:00Z"}}`
	tests := []struct {
		name     string
		args     []string
		wantBody map[string]any
		want     string
	}{
		{
			name:     "an option",
			args:     []string{"decide", "5", "--option", "approve"},
			wantBody: map[string]any{"option": "approve"},
			want:     "decision 5 answered: approve\n",
		},
		{
			name:     "an option with a comment, recorded, the flags before the id",
			args:     []string{"decide", "--option", "revise", "--comment", "too wide", "--record", "5"},
			wantBody: map[string]any{"option": "revise", "comment": "too wide", "record": true},
			want:     "decision 5 answered: revise\n",
		},
	}
	for _, tt := range tests {
		for _, asJSON := range []bool{false, true} {
			name := tt.name
			if asJSON {
				name += " as JSON"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				d := newFakeDaemon(t, http.StatusOK, served)
				args := append(slices.Clone(tt.args), "--addr", d.addr())
				if asJSON {
					args = append(args, "--json")
				}

				code, stdout, stderr := newClient(t).run(args...)

				if code != 0 {
					t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
				}
				if asJSON {
					assertSameJSON(t, stdout, served)
				} else if stdout != tt.want {
					t.Errorf("stdout = %q, want %q", stdout, tt.want)
				}
				got := d.seen()
				if len(got) != 1 || got[0].method != http.MethodPost || got[0].path != "/api/v1/decisions/5/answer" {
					t.Fatalf("the daemon saw %+v, want one POST /api/v1/decisions/5/answer", got)
				}
				var body map[string]any
				if err := json.Unmarshal([]byte(got[0].body), &body); err != nil || !reflect.DeepEqual(body, tt.wantBody) {
					t.Errorf("the request's body = %q, want %v", got[0].body, tt.wantBody)
				}
			})
		}
	}
}

func TestDecide_ReportsTheDaemonsRefusal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"unknown option", http.StatusBadRequest, `{"error_type":"unknown_option","message":"decision 5 has no option bogus; it has approve, revise"}`},
		{"comment required", http.StatusBadRequest, `{"error_type":"comment_required","message":"option revise of decision 5 needs a comment"}`},
		{"already answered", http.StatusConflict, `{"error_type":"already_answered","message":"decision 5 was answered: approve",` +
			`"answer":{"option":"approve","comment":"","record":false,"time":"2026-11-28T11:00:00Z"}}`},
	}
	for _, tt := range tests {
		for _, asJSON := range []bool{false, true} {
			name := tt.name
			if asJSON {
				name += " as JSON"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				d := newFakeDaemon(t, tt.status, tt.body)
				args := []string{"decide", "5", "--option", "bogus", "--addr", d.addr()}
				if asJSON {
					args = append(args, "--json")
				}

				code, stdout, stderr := newClient(t).run(args...)

				var e struct {
					Message string         `json:"message"`
					Answer  map[string]any `json:"answer"`
				}
				json.Unmarshal([]byte(tt.body), &e)
				if code != 1 || stderr != e.Message+"\n" {
					t.Errorf("a refused decide = %d, stderr %q; want 1, %q", code, stderr, e.Message+"\n")
				}
				switch {
				case asJSON:
					assertSameJSON(t, stdout, tt.body)
					if strings.Contains(tt.body, "already_answered") && !strings.Contains(stdout, `"answer"`) {
						t.Errorf("stdout = %q, want the first answer in it", stdout)
					}
				case stdout != "":
					t.Errorf("stdout = %q, want nothing", stdout)
				}
			})
		}
	}
}
