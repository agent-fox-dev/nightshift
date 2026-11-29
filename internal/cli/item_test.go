package cli_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestWorkspaceList_PrintsTheOpenItemsOfEachWorkspace(t *testing.T) {
	t.Parallel()
	const workspace = `"state":"green","health_command":"true","health_timeout":"30m0s","daily_tokens":100,` +
		`"tokens_used_today":0,"created_at":"2026-11-28T12:00:00Z"`
	served := `{"workspaces":[` +
		`{"slug":"demo",` + workspace + `,"items":{"landing":1,"ready":2}},` +
		`{"slug":"other",` + workspace + `,"items":{}},` +
		`{"slug":"plain",` + workspace + `}]}`
	d := newFakeDaemon(t, http.StatusOK, served)

	code, stdout, stderr := newClient(t).run("workspace", "list", "--addr", d.addr())

	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	want := []string{
		"demo  green  0/100 tokens  health: true (30m0s)  3 open (2 ready, 1 landing)",
		"other  green  0/100 tokens  health: true (30m0s)  0 open",
		"plain  green  0/100 tokens  health: true (30m0s)",
	}
	if len(lines) != len(want) {
		t.Fatalf("stdout = %q, want the lines %q", stdout, want)
	}
	for n := range want {
		if lines[n] != want[n] {
			t.Errorf("line %d = %q, want %q", n+1, lines[n], want[n])
		}
	}
}

// itemJSON is an item as the daemon answers it, with the members given in
// place of the defaults.
func itemJSON(members string) string {
	obj := map[string]any{
		"number": 1, "workspace": "demo", "kind": "change_request", "title": "Add x", "state": "new",
		"state_since": "2026-11-28T09:00:00Z", "created_at": "2026-11-28T09:00:00Z", "plan_approval": true,
		"source": map[string]any{"type": "text"}, "parent": nil, "children": []any{},
		"thread": "/api/v1/threads/30", "waiting_on": nil, "waits_for": nil, "markers": []any{},
	}
	var over map[string]any
	if err := json.Unmarshal([]byte("{"+members+"}"), &over); err != nil {
		panic(err)
	}
	for k, v := range over {
		obj[k] = v
	}
	out, _ := json.Marshal(obj)
	return string(out)
}

func TestItemNewAndImport_SendTheItemAndPrintItsNumberAndThread(t *testing.T) {
	t.Parallel()
	served := itemJSON(`"number": 12, "thread": "/api/v1/threads/31"`)
	tests := []struct {
		name     string
		args     []string
		wantPath string
		wantBody map[string]any
	}{
		{
			name:     "text",
			args:     []string{"item", "new", "demo", "--text", "Add x"},
			wantPath: "/api/v1/items",
			wantBody: map[string]any{"workspace": "demo", "text": "Add x"},
		},
		{
			name:     "text with its kind and no plan approval, the flags before the slug",
			args:     []string{"item", "new", "--kind", "defect", "--no-plan-approval", "--text", "t", "demo"},
			wantPath: "/api/v1/items",
			wantBody: map[string]any{"workspace": "demo", "text": "t", "kind": "defect", "no_plan_approval": true},
		},
		{
			name:     "issue",
			args:     []string{"item", "import", "demo", "--issue", "7"},
			wantPath: "/api/v1/items/import",
			wantBody: map[string]any{"workspace": "demo", "issue": 7.0},
		},
		{
			name:     "issue with no plan approval",
			args:     []string{"item", "import", "--no-plan-approval", "demo", "--issue", "7"},
			wantPath: "/api/v1/items/import",
			wantBody: map[string]any{"workspace": "demo", "issue": 7.0, "no_plan_approval": true},
		},
		{
			name:     "spec package",
			args:     []string{"item", "import", "demo", "--spec", "04"},
			wantPath: "/api/v1/items/import",
			wantBody: map[string]any{"workspace": "demo", "spec": "04"},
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
				d := newFakeDaemon(t, http.StatusCreated, served)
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
				} else if want := "item 12\nthread /api/v1/threads/31\n"; stdout != want {
					t.Errorf("stdout = %q, want %q", stdout, want)
				}
				got := d.seen()
				if len(got) != 1 || got[0].method != http.MethodPost || got[0].path != tt.wantPath {
					t.Fatalf("the daemon saw %+v, want one POST %s", got, tt.wantPath)
				}
				var body map[string]any
				if err := json.Unmarshal([]byte(got[0].body), &body); err != nil {
					t.Fatalf("the request's body %q is not JSON: %v", got[0].body, err)
				}
				if !reflect.DeepEqual(body, tt.wantBody) {
					t.Errorf("the request's body = %v, want %v", body, tt.wantBody)
				}
			})
		}
	}

	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		d := newFakeDaemon(t, http.StatusConflict, `{"error_type":"conflict","message":"issue #7 is already item 3"}`)

		code, stdout, stderr := newClient(t).run("item", "import", "demo", "--issue", "7", "--addr", d.addr())

		if code != 1 || stdout != "" || stderr != "issue #7 is already item 3\n" {
			t.Errorf("a refused import = %d, stdout %q, stderr %q; want 1, nothing, the message", code, stdout, stderr)
		}
	})
}

func TestItemListShowAndAbandon_PrintWhatTheDaemonAnswered(t *testing.T) {
	t.Parallel()
	waiting := `"number": 2, "kind": "defect", "title": "Fix y", "state": "ready", "state_since": "2026-11-28T10:00:00Z",
		"markers": ["paused"], "waiting_on": {"id": 5, "kind": "plan", "question": "Approve?"}, "thread": "/api/v1/threads/31"`
	list := `{"items": [` + itemJSON("") + `, ` + itemJSON(waiting+`, "source": {"type": "issue", "issue": 7, "url": "https://forge.example/o/demo/issues/7"}`) + `]}`
	tests := []struct {
		name   string
		args   []string
		served string
		// wantMethod, wantPath and wantQuery are the request the command
		// sends.
		wantMethod, wantPath string
		wantQuery            url.Values
		want                 string
	}{
		{
			name:       "list",
			args:       []string{"item", "list"},
			served:     list,
			wantMethod: http.MethodGet, wantPath: "/api/v1/items", wantQuery: url.Values{},
			want: "#1 demo new Add x\n#2 demo ready [paused] waiting on plan decision 5 Fix y\n",
		},
		{
			name:       "list of a workspace in a state",
			args:       []string{"item", "list", "demo", "--state", "ready"},
			served:     `{"items": []}`,
			wantMethod: http.MethodGet, wantPath: "/api/v1/items",
			wantQuery: url.Values{"workspace": {"demo"}, "state": {"ready"}},
			want:      "",
		},
		{
			name: "show an item that waits",
			args: []string{"item", "show", "2"},
			served: itemJSON(waiting + `, "parent": 1, "children": [3, 4],
				"source": {"type": "issue", "issue": 7, "url": "https://forge.example/o/demo/issues/7", "title": "Fix y", "body": "", "labels": [], "comments": [], "comments_truncated": false}`),
			wantMethod: http.MethodGet, wantPath: "/api/v1/items/2", wantQuery: url.Values{},
			want: "item 2 (defect) Fix y\n" +
				"workspace: demo\n" +
				"state: ready since 2026-11-28T10:00:00Z [paused]\n" +
				"waiting on: plan decision 5: Approve?\n" +
				"source: issue #7 https://forge.example/o/demo/issues/7\n" +
				"parent: item 1\n" +
				"children: item 3, item 4\n" +
				"thread: /api/v1/threads/31\n",
		},
		{
			name:       "show an item that waits for nothing",
			args:       []string{"item", "show", "1"},
			served:     itemJSON(`"source": {"type": "text", "text": "Add x"}`),
			wantMethod: http.MethodGet, wantPath: "/api/v1/items/1", wantQuery: url.Values{},
			want: "item 1 (change_request) Add x\n" +
				"workspace: demo\n" +
				"state: new since 2026-11-28T09:00:00Z\n" +
				"waiting on: nothing\n" +
				"source: text\n" +
				"thread: /api/v1/threads/30\n",
		},
		{
			name: "show an item whose next session is held back",
			args: []string{"item", "show", "5"},
			served: itemJSON(`"number": 5, "kind": "spec", "title": "Greeting", "state": "ready", "thread": "/api/v1/threads/50",
				"waits_for": "package 03 on main", "source": {"type": "spec", "spec_id": "12", "spec_name": "greeting", "dir": ".specs/12_greeting"}`),
			wantMethod: http.MethodGet, wantPath: "/api/v1/items/5", wantQuery: url.Values{},
			want: "item 5 (spec) Greeting\n" +
				"workspace: demo\n" +
				"state: ready since 2026-11-28T09:00:00Z\n" +
				"waiting on: nothing\n" +
				"waits for: package 03 on main\n" +
				"source: package 12_greeting\n" +
				"thread: /api/v1/threads/50\n",
		},
		{
			name: "show an imported package",
			args: []string{"item", "show", "4"},
			served: itemJSON(`"number": 4, "kind": "spec", "title": "Greeting", "thread": "/api/v1/threads/40",
				"source": {"type": "spec", "spec_id": "04", "spec_name": "greeting", "dir": ".specs/04_greeting"}`),
			wantMethod: http.MethodGet, wantPath: "/api/v1/items/4", wantQuery: url.Values{},
			want: "item 4 (spec) Greeting\n" +
				"workspace: demo\n" +
				"state: new since 2026-11-28T09:00:00Z\n" +
				"waiting on: nothing\n" +
				"source: package 04_greeting\n" +
				"thread: /api/v1/threads/40\n",
		},
		{
			name: "show a linked item",
			args: []string{"item", "show", "3"},
			served: itemJSON(`"number": 3, "kind": "defect", "title": "Part", "parent": 2, "thread": "/api/v1/threads/33",
				"source": {"type": "item", "item": 2, "text": "Part"}`),
			wantMethod: http.MethodGet, wantPath: "/api/v1/items/3", wantQuery: url.Values{},
			want: "item 3 (defect) Part\n" +
				"workspace: demo\n" +
				"state: new since 2026-11-28T09:00:00Z\n" +
				"waiting on: nothing\n" +
				"source: item 2\n" +
				"parent: item 2\n" +
				"thread: /api/v1/threads/33\n",
		},
		{
			name:       "abandon",
			args:       []string{"item", "abandon", "2"},
			served:     itemJSON(`"number": 2, "state": "abandoned"`),
			wantMethod: http.MethodPost, wantPath: "/api/v1/items/2/abandon", wantQuery: url.Values{},
			want: "item 2 abandoned\n",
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
				args := append(slices.Clone(tt.args), "--addr", d.addr())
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
				got := d.seen()
				if len(got) != 1 || got[0].method != tt.wantMethod || got[0].path != tt.wantPath {
					t.Fatalf("the daemon saw %+v, want one %s %s", got, tt.wantMethod, tt.wantPath)
				}
				if query, err := url.ParseQuery(got[0].query); err != nil || !reflect.DeepEqual(query, tt.wantQuery) {
					t.Errorf("the request's query = %q, want %v", got[0].query, tt.wantQuery)
				}
			})
		}
	}

	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		d := newFakeDaemon(t, http.StatusConflict, `{"error_type":"conflict","message":"item 2 is done and cannot be abandoned"}`)

		code, stdout, stderr := newClient(t).run("item", "abandon", "2", "--addr", d.addr())

		if code != 1 || stdout != "" || stderr != "item 2 is done and cannot be abandoned\n" {
			t.Errorf("a refused abandon = %d, stdout %q, stderr %q; want 1, nothing, the message", code, stdout, stderr)
		}
	})
}

func TestItemPlan_AsksForTheItemsPlan(t *testing.T) {
	t.Parallel()
	served := itemJSON(`"number": 12, "kind": "defect", "source": {"type": "item", "item": 3, "text": "Part"}`)
	tests := []struct {
		name     string
		args     []string
		wantBody map[string]any
	}{
		{"the number alone", []string{"item", "plan", "12"}, map[string]any{}},
		{"without plan approval, before the number", []string{"item", "plan", "--no-plan-approval", "12"}, map[string]any{"no_plan_approval": true}},
		{"without plan approval, after the number", []string{"item", "plan", "12", "--no-plan-approval"}, map[string]any{"no_plan_approval": true}},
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
				} else if want := "planning item 12\n"; stdout != want {
					t.Errorf("stdout = %q, want %q", stdout, want)
				}
				got := d.seen()
				if len(got) != 1 || got[0].method != http.MethodPost || got[0].path != "/api/v1/items/12/plan" {
					t.Fatalf("the daemon saw %+v, want one POST /api/v1/items/12/plan", got)
				}
				var body map[string]any
				if err := json.Unmarshal([]byte(got[0].body), &body); err != nil {
					t.Fatalf("the request's body %q is not JSON: %v", got[0].body, err)
				}
				if !reflect.DeepEqual(body, tt.wantBody) {
					t.Errorf("the request's body = %v, want %v", body, tt.wantBody)
				}
			})
		}
	}

	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		d := newFakeDaemon(t, http.StatusConflict, `{"error_type":"conflict","message":"item 12 is ready, not new"}`)

		code, stdout, stderr := newClient(t).run("item", "plan", "12", "--addr", d.addr())

		if code != 1 || stdout != "" || stderr != "item 12 is ready, not new\n" {
			t.Errorf("a refused plan = %d, stdout %q, stderr %q; want 1, nothing, the message", code, stdout, stderr)
		}
	})

	for _, tt := range []struct {
		name string
		args []string
	}{
		{"without a number", []string{"item", "plan"}},
		{"of x", []string{"item", "plan", "x"}},
		{"of 0", []string{"item", "plan", "0"}},
		{"of two numbers", []string{"item", "plan", "12", "13"}},
		{"with the option alone", []string{"item", "plan", "--no-plan-approval"}},
	} {
		t.Run("a wrong command line "+tt.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDaemon(t, http.StatusOK, served)

			code, stdout, stderr := newClient(t).run(append(slices.Clone(tt.args), "--addr", d.addr())...)

			if code != 2 || stdout != "" || !strings.Contains(stderr, "usage: nightshift item plan <N> [--no-plan-approval]") {
				t.Errorf("exit code = %d, stdout %q, stderr %q; want 2, nothing, the command's usage", code, stdout, stderr)
			}
			if got := d.seen(); len(got) != 0 {
				t.Errorf("the daemon saw %+v, want no request", got)
			}
		})
	}
}
