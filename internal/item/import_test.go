package item_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/hubtest"
)

func TestImportIssue_StoresTheIssueAsAnItem(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name           string
		labels         []string
		comments       int
		noPlanApproval bool
		kind           string
		// held is how many comments the item holds, pages how many comment
		// pages were asked after the issue's own.
		held, pages int
		truncated   bool
	}{
		{name: "the label bug", labels: []string{"bug"}, kind: "defect"},
		{name: "the label af:defect", labels: []string{"af:defect"}, kind: "defect"},
		{name: "a label in another case", labels: []string{"Bug", "ui"}, kind: "defect"},
		{name: "another label", labels: []string{"ui"}, kind: "change_request"},
		{name: "no label", kind: "change_request"},
		{name: "comments over three pages", comments: 250, kind: "change_request", held: 250, pages: 2},
		{name: "more comments than are read", comments: 1100, kind: "change_request", held: 1000, pages: 9, truncated: true},
		{name: "no plan approval", noPlanApproval: true, kind: "change_request"},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			hf := newHubFixture(t)
			var made []hubtest.Comment
			comments := []any{}
			for n := range r.comments {
				c := hubtest.Comment{Body: fmt.Sprintf("comment %d", n+1), Author: fmt.Sprintf("user%d", n%3),
					CreatedAt: t0.Add(time.Duration(n) * time.Minute).Format(time.RFC3339)}
				made = append(made, c)
				if n < r.held {
					comments = append(comments, map[string]any{"author": c.Author, "body": c.Body, "created_at": c.CreatedAt})
				}
			}
			hf.hub.AddIssue("demo", hubtest.Issue{Number: 7, Title: "Greeting fails", Body: "It says nothing.", Labels: r.labels,
				Comments: made})
			req := map[string]any{"workspace": "demo", "issue": 7}
			if r.noPlanApproval {
				req["no_plan_approval"] = true
			}

			a := hf.importing(req)

			if a.status != http.StatusCreated {
				t.Fatalf("POST /api/v1/items/import answered %d %s, want 201", a.status, a.raw)
			}
			got := decodeItem(t, []byte(a.raw))
			labels := []any{}
			for _, l := range r.labels {
				labels = append(labels, l)
			}
			want := itemObject{Number: 1, Workspace: "demo", Kind: r.kind, Title: "Greeting fails", State: "new", StateSince: t0,
				CreatedAt: t0, PlanApproval: !r.noPlanApproval, Children: []int64{}, Thread: got.Thread, Markers: []string{},
				Source: map[string]any{"type": "issue", "issue": 7.0, "url": "https://forge.example/acme/demo/issues/7",
					"title": "Greeting fails", "body": "It says nothing.", "labels": labels, "comments": comments,
					"comments_truncated": r.truncated}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("POST /api/v1/items/import answered\n%+v\nwant\n%+v", got, want)
			}
			shown := hf.do(http.MethodGet, itemPath(1))
			if s := decodeItem(t, []byte(shown.raw)); !reflect.DeepEqual(s.Source, want.Source) {
				t.Errorf("GET %s answered the source %v, want %v", itemPath(1), s.Source, want.Source)
			}
			listed := map[string]any{"type": "issue", "issue": 7.0, "url": "https://forge.example/acme/demo/issues/7"}
			if s := hf.listedSource(t, 1); !reflect.DeepEqual(s, listed) {
				t.Errorf("GET /api/v1/items lists the source %v, want %v", s, listed)
			}
			if entries := hf.entries(t, threadID(t, got.Thread)); len(entries) != 1 || entries[0].Kind != "created" {
				t.Errorf("the item's thread holds %+v, want one entry created", entries)
			}
			if ev := hf.lastEvent(t); ev.Type != "item.created" {
				t.Errorf("the last event is %s, want item.created", ev.Type)
			}
			if created, _ := hf.hooks(); created != 1 {
				t.Errorf("the creation hook was called %d times, want 1", created)
			}
			pages := 0
			for _, req := range hf.hub.Requests() {
				if req.Bearer != hf.worker {
					t.Errorf("the hub saw %s %s bearing %q, not the worker token", req.Method, req.Path, req.Bearer)
				}
				if strings.HasSuffix(req.Path, "/comments") {
					pages++
				}
			}
			if pages != r.pages {
				t.Errorf("the hub was asked for %d pages of comments, want %d", pages, r.pages)
			}
		})
	}
}

func TestImportIssue_RefusesAndStoresNothing(t *testing.T) {
	t.Parallel()
	issue := hubtest.Issue{Number: 7, Title: "Greeting fails", Body: "It says nothing."}
	importedBefore := func(t *testing.T, hf *hubFixture) {
		hf.hub.AddIssue("demo", issue)
		if a := hf.importing(map[string]any{"workspace": "demo", "issue": 7}); a.status != http.StatusCreated {
			t.Fatalf("the first import answered %d %s", a.status, a.raw)
		}
	}
	for _, r := range []struct {
		name  string
		setup func(t *testing.T, hf *hubFixture)
		req   map[string]any
		// raw, when not empty, is the body in place of req.
		raw            string
		status         int
		errorType, msg string
		asksTheHub     bool
	}{
		{name: "an issue imported before", setup: importedBefore, req: map[string]any{"workspace": "demo", "issue": 7},
			status: 409, errorType: "conflict", msg: "issue #7 is already item 1"},
		{name: "an issue imported before and abandoned", setup: func(t *testing.T, hf *hubFixture) {
			importedBefore(t, hf)
			if _, err := hf.items.Abandon(context.Background(), 1, ""); err != nil {
				t.Fatal(err)
			}
		}, req: map[string]any{"workspace": "demo", "issue": 7}, status: 409, errorType: "conflict", msg: "issue #7 is already item 1"},
		{name: "a hub marked unreachable", setup: func(t *testing.T, hf *hubFixture) { hf.unreachable(t) },
			req: map[string]any{"workspace": "demo", "issue": 7}, status: 503, errorType: "hub_unavailable"},
		{name: "a hub that gives no answer", setup: func(t *testing.T, hf *hubFixture) { hf.hub.Stop() },
			req: map[string]any{"workspace": "demo", "issue": 7}, status: 503, errorType: "hub_unavailable", asksTheHub: true},
		{name: "a refused worker token", setup: func(t *testing.T, hf *hubFixture) { hf.hub.AddIssue("demo", issue); hf.hub.Revoke(hf.worker) },
			req: map[string]any{"workspace": "demo", "issue": 7}, status: 503, errorType: "hub_unavailable", asksTheHub: true},
		{name: "an issue the forge does not have", req: map[string]any{"workspace": "demo", "issue": 7},
			status: 502, errorType: "hub_error", msg: "forge_not_found: the forge answered 404: 404 Not Found", asksTheHub: true},
		{name: "a page of comments that fails", setup: func(t *testing.T, hf *hubFixture) {
			hf.hub.AddIssue("demo", hubtest.Issue{Number: 7, Title: "Greeting fails", CommentCount: 250,
				PageError: map[int]*hubtest.ErrorAnswer{2: {Status: 502, Name: "forge_unreachable", Message: "the forge cannot be reached"}}})
		}, req: map[string]any{"workspace": "demo", "issue": 7},
			status: 502, errorType: "hub_error", msg: "forge_unreachable: the forge cannot be reached", asksTheHub: true},
		{name: "comments that cannot be read", setup: func(t *testing.T, hf *hubFixture) {
			hf.hub.AddIssue("demo", hubtest.Issue{Number: 7, Title: "Greeting fails",
				CommentsError: &hubtest.ErrorAnswer{Status: 504, Name: "forge_timeout", Message: "the forge took too long"}})
		}, req: map[string]any{"workspace": "demo", "issue": 7},
			status: 502, errorType: "hub_error", msg: "forge_timeout: the forge took too long", asksTheHub: true},
		{name: "a pull request", setup: func(t *testing.T, hf *hubFixture) {
			hf.hub.AddIssue("demo", hubtest.Issue{Number: 7, Title: "Add a greeting", IsPR: true})
		}, req: map[string]any{"workspace": "demo", "issue": 7},
			status: 409, errorType: "conflict", msg: "#7 is a pull request", asksTheHub: true},
		{name: "issue 0", req: map[string]any{"workspace": "demo", "issue": 0}, status: 400, errorType: "invalid_request"},
		{name: "an issue that is a string", req: map[string]any{"workspace": "demo", "issue": "x"}, status: 400, errorType: "invalid_request"},
		{name: "an issue that is a fraction", req: map[string]any{"workspace": "demo", "issue": 7.5}, status: 400, errorType: "invalid_request"},
		{name: "both an issue and a package", req: map[string]any{"workspace": "demo", "issue": 7, "spec": "04"},
			status: 400, errorType: "invalid_request"},
		{name: "neither an issue nor a package", req: map[string]any{"workspace": "demo"}, status: 400, errorType: "invalid_request"},
		{name: "no workspace", req: map[string]any{"issue": 7}, status: 400, errorType: "invalid_request"},
		{name: "a member it does not have", req: map[string]any{"workspace": "demo", "issue": 7, "kind": "defect"},
			status: 400, errorType: "invalid_request"},
		{name: "a body that is not JSON", raw: "not json", status: 400, errorType: "invalid_request"},
		{name: "a workspace that is not registered", req: map[string]any{"workspace": "nope", "issue": 7},
			status: 404, errorType: "not_found", msg: "workspace nope is not registered"},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			hf := newHubFixture(t)
			if r.setup != nil {
				r.setup(t, hf)
			}
			items, threads, events := hf.stored(t)
			asked := hf.hub.APIRequests()

			var a answer
			if r.raw != "" {
				a = hf.send(http.MethodPost, "/api/v1/items/import", r.raw)
			} else {
				a = hf.importing(r.req)
			}

			if a.status != r.status || a.body["error_type"] != r.errorType {
				t.Fatalf("POST /api/v1/items/import answered %d %s, want %d %s", a.status, a.raw, r.status, r.errorType)
			}
			if msg, _ := a.body["message"].(string); r.msg != "" && msg != r.msg {
				t.Errorf("the message is %q, want %q", msg, r.msg)
			}
			if i, th, ev := hf.stored(t); i != items || th != threads || ev != events {
				t.Errorf("the store holds %d items, %d threads, %d events, want %d, %d, %d", i, th, ev, items, threads, events)
			}
			if n := hf.hub.APIRequests(); !r.asksTheHub && n != asked {
				t.Errorf("the hub saw %d requests, want none", n-asked)
			}
		})
	}
}

func TestImportSpec_StoresThePackageAsAnItem(t *testing.T) {
	t.Parallel()
	want := func(got itemObject) itemObject {
		return itemObject{Number: 1, Workspace: "demo", Kind: "spec", Title: "Greeting", State: "new", StateSince: t0, CreatedAt: t0,
			PlanApproval: true, Children: []int64{}, Thread: got.Thread, Markers: []string{},
			Source: map[string]any{"type": "spec", "spec_id": "04", "spec_name": "greeting", "dir": ".specs/04_greeting"}}
	}

	t.Run("a checkout given to the service", func(t *testing.T) {
		t.Parallel()
		hf := newHubFixture(t)

		a := hf.importing(map[string]any{"workspace": "demo", "spec": "04"})

		if a.status != http.StatusCreated {
			t.Fatalf("POST /api/v1/items/import answered %d %s, want 201", a.status, a.raw)
		}
		got := decodeItem(t, []byte(a.raw))
		if !reflect.DeepEqual(got, want(got)) {
			t.Errorf("POST /api/v1/items/import answered\n%+v\nwant\n%+v", got, want(got))
		}
		if entries := hf.entries(t, threadID(t, got.Thread)); len(entries) != 1 || entries[0].Kind != "created" {
			t.Errorf("the item's thread holds %+v, want one entry created", entries)
		}
		if ev := hf.lastEvent(t); ev.Type != "item.created" {
			t.Errorf("the last event is %s, want item.created", ev.Type)
		}
		if created, _ := hf.hooks(); created != 1 {
			t.Errorf("the creation hook was called %d times, want 1", created)
		}
		listed := map[string]any{"type": "spec", "spec_id": "04", "spec_name": "greeting"}
		if s := hf.listedSource(t, 1); !reflect.DeepEqual(s, listed) {
			t.Errorf("GET /api/v1/items lists the source %v, want %v", s, listed)
		}
	})

	t.Run("the checkout of the default branch's tip", func(t *testing.T) {
		t.Parallel()
		wf := newWorkspaceFixture(t)
		files, err := specFiles()
		if err != nil {
			t.Fatal(err)
		}
		head := wf.repos["demo"].AddCommit(t, files, "Add the packages")

		a := wf.importing(map[string]any{"workspace": "demo", "spec": "04"})

		if a.status != http.StatusCreated {
			t.Fatalf("POST /api/v1/items/import answered %d %s, want 201", a.status, a.raw)
		}
		if got := decodeItem(t, []byte(a.raw)); !reflect.DeepEqual(got, want(got)) {
			t.Errorf("POST /api/v1/items/import answered\n%+v\nwant\n%+v", got, want(got))
		}
		clone := filepath.Join(wf.clones, "demo.import")
		out, err := exec.Command("git", "-C", clone, "rev-parse", "HEAD").Output()
		if err != nil || strings.TrimSpace(string(out)) != head {
			t.Errorf("the clone %s is at %q (%v), want the head %s", clone, out, err, head)
		}
	})
}

func TestImportSpec_KeepsTheWorkerTokenFromTheCommandsItRuns(t *testing.T) {
	t.Parallel()
	wf := newWorkspaceFixture(t)
	files, err := specFiles()
	if err != nil {
		t.Fatal(err)
	}
	wf.repos["demo"].AddCommit(t, files, "Add the packages")
	before := len(wf.hub.MintedTokens())
	var mu sync.Mutex
	var seen []string
	wf.runner.SetIdentity(func(cmd *exec.Cmd) (func(), error) {
		mu.Lock()
		seen = append(seen, cmd.Env...)
		mu.Unlock()
		cmd.Env = append(os.Environ(), cmd.Env...)
		return nil, nil
	})

	a := wf.importing(map[string]any{"workspace": "demo", "spec": "04"})

	if a.status != http.StatusCreated {
		t.Fatalf("POST /api/v1/items/import answered %d %s, want 201", a.status, a.raw)
	}
	mu.Lock()
	defer mu.Unlock()
	basic := base64.StdEncoding.EncodeToString([]byte("x:" + wf.worker))
	for _, kv := range seen {
		if strings.Contains(kv, wf.worker) || strings.Contains(kv, basic) {
			t.Errorf("a command was given the worker token in %s", strings.SplitN(kv, "=", 2)[0])
		}
	}
	minted := wf.hub.MintedTokens()[before:]
	if len(minted) != 1 {
		t.Fatalf("the import minted %d tokens, want 1", len(minted))
	}
	if tok := minted[0]; tok.Workspace != "demo" || !slices.Equal(tok.Permissions, []string{"git:read"}) || !tok.Revoked {
		t.Errorf("the fetch's token = %+v, want one bound to demo, holding git:read alone, revoked after the fetch", tok)
	}
}

func TestImportSpec_RefusesAndStoresNothing(t *testing.T) {
	t.Parallel()
	for _, r := range []struct {
		name             string
		setup            func(t *testing.T, hf *hubFixture)
		req              map[string]any
		status           int
		errorType, msg   string
		messageIsAPrefix bool
		checksOut        bool
	}{
		{name: "a number no package has", req: map[string]any{"workspace": "demo", "spec": "09"}, checksOut: true,
			status: 404, errorType: "not_found", msg: "package 09 not found on the default branch"},
		{name: "a package that does not load", req: map[string]any{"workspace": "demo", "spec": "05"}, checksOut: true,
			status: 409, errorType: "conflict", msg: "package 05 does not load: ", messageIsAPrefix: true},
		{name: "a package with a validation error", req: map[string]any{"workspace": "demo", "spec": "06"}, checksOut: true,
			status: 409, errorType: "conflict", msg: "package 06 does not load: C4: ", messageIsAPrefix: true},
		{name: "a draft package", req: map[string]any{"workspace": "demo", "spec": "07"}, checksOut: true,
			status: 409, errorType: "conflict", msg: "package 07 is draft, not active"},
		{name: "a package with every task done", req: map[string]any{"workspace": "demo", "spec": "08"}, checksOut: true,
			status: 409, errorType: "conflict", msg: "package 08 has no open task"},
		{name: "a package imported before", setup: func(t *testing.T, hf *hubFixture) {
			if a := hf.importing(map[string]any{"workspace": "demo", "spec": "04"}); a.status != http.StatusCreated {
				t.Fatalf("the first import answered %d %s", a.status, a.raw)
			}
		}, req: map[string]any{"workspace": "demo", "spec": "04"}, status: 409, errorType: "conflict", msg: "package 04 is already item 1"},
		{name: "a checkout that fails", setup: func(t *testing.T, hf *hubFixture) {
			hf.failCheckout(errors.New("cannot fetch the default branch of demo: the remote hung up"))
		}, req: map[string]any{"workspace": "demo", "spec": "04"}, checksOut: true,
			status: 502, errorType: "hub_error", msg: "cannot fetch the default branch of demo: the remote hung up"},
		{name: "a hub marked unreachable", setup: func(t *testing.T, hf *hubFixture) { hf.unreachable(t) },
			req: map[string]any{"workspace": "demo", "spec": "04"}, status: 503, errorType: "hub_unavailable"},
		{name: "a number of one digit", req: map[string]any{"workspace": "demo", "spec": "4"}, status: 400, errorType: "invalid_request"},
		{name: "a number that is not a string", req: map[string]any{"workspace": "demo", "spec": 4}, status: 400, errorType: "invalid_request"},
		{name: "a package without plan approval", req: map[string]any{"workspace": "demo", "spec": "04", "no_plan_approval": true},
			status: 400, errorType: "invalid_request"},
		{name: "a workspace that is not registered", req: map[string]any{"workspace": "nope", "spec": "04"},
			status: 404, errorType: "not_found", msg: "workspace nope is not registered"},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			hf := newHubFixture(t)
			if r.setup != nil {
				r.setup(t, hf)
			}
			items, threads, events := hf.stored(t)
			checkouts := hf.checkoutCalls()

			a := hf.importing(r.req)

			if a.status != r.status || a.body["error_type"] != r.errorType {
				t.Fatalf("POST /api/v1/items/import answered %d %s, want %d %s", a.status, a.raw, r.status, r.errorType)
			}
			msg, _ := a.body["message"].(string)
			if r.messageIsAPrefix && !strings.HasPrefix(msg, r.msg) || !r.messageIsAPrefix && r.msg != "" && msg != r.msg {
				t.Errorf("the message is %q, want %q", msg, r.msg)
			}
			if i, th, ev := hf.stored(t); i != items || th != threads || ev != events {
				t.Errorf("the store holds %d items, %d threads, %d events, want %d, %d, %d", i, th, ev, items, threads, events)
			}
			if n := hf.checkoutCalls() - checkouts; r.checksOut != (n == 1) || n > 1 {
				t.Errorf("the service asked for %d checkouts, want %d", n, map[bool]int{true: 1}[r.checksOut])
			}
		})
	}
}
