package land_test

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/land"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// lander is a land service over the hub client and a fake hub that holds
// the workspace demo.
type lander struct {
	hub    *hubtest.Hub
	client *hub.Client
	worker string
	svc    *land.Service
}

// newLander builds the service from cfg, with a poll interval of a
// millisecond unless cfg sets one.
func newLander(t *testing.T, cfg land.Config) *lander {
	t.Helper()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	c := hub.New(h.URL(), worker, approver)
	cfg.Hub = c
	if cfg.PollInterval == 0 {
		cfg.PollInterval = time.Millisecond
	}
	return &lander{hub: h, client: c, worker: worker, svc: land.New(cfg)}
}

// openChange opens a change of demo from a branch of a task fork and
// returns its number.
func (l *lander) openChange(t *testing.T) int64 {
	t.Helper()
	ctx := t.Context()
	if _, err := l.client.CreateFork(ctx, "demo", "i7", ""); err != nil {
		t.Fatalf("CreateFork: %v", err)
	}
	l.hub.Repository("acme", "demo--i7").AddCommitTo(t, "item-7", map[string]string{"greet.go": "package main // hello\n"}, "Greet")
	ch, err := l.client.OpenChange(ctx, "demo", hub.NewChange{
		Source: hub.ChangeSource{WorkspaceSlug: "demo--i7", Branch: "item-7"}, Title: "Greet", Intent: "Because",
	})
	if err != nil {
		t.Fatalf("OpenChange: %v", err)
	}
	return ch.Number
}

// requirements names each requirement with its approvals and whether it
// blocks.
func requirements(reqs []hub.Requirement) []string {
	var out []string
	for _, r := range reqs {
		out = append(out, fmt.Sprintf("%s %d/%d block=%t", r.Rule, r.Approvals.Counted, r.Approvals.Required, r.Block))
	}
	return out
}

func conflictFiles(report *hub.ConflictReport) []string {
	if report == nil {
		return nil
	}
	var out []string
	for _, f := range report.Files {
		out = append(out, f.Path)
	}
	return out
}

func TestLandChange_MapsEveryAnswerOfTheHubToAnOutcome(t *testing.T) {
	t.Parallel()
	const landed = "1111111111111111111111111111111111111111"
	report := &hubtest.ConflictReport{
		TargetSHA: "aaaa", HeadSHA: "bbbb", BaseSHA: "cccc", CommitSHA: "dddd",
		Files:         []hubtest.ConflictFile{{Path: "greet.go", Kind: "content", LandedBy: []int64{5}}},
		LandedChanges: []hubtest.LandedChange{{Number: 5, Title: "Greet louder", LandedSHA: "eeee"}},
	}
	for _, r := range []struct {
		name   string
		answer hubtest.LandAnswer
		// change opens a change on the hub to land, for an answer the
		// service reads the change after.
		change       bool
		kind         string
		landedSHA    string
		reason       string
		reasonPrefix string
		requirements []string
		files        []string
	}{
		{
			name:   "landed",
			answer: hubtest.LandAnswer{Status: http.StatusOK, Attempt: &hubtest.Attempt{Status: "landed", LandedSHA: landed}},
			kind:   land.KindLanded, landedSHA: landed,
		},
		{
			name: "pending on an approval",
			answer: hubtest.LandAnswer{Status: http.StatusConflict, Name: "policy_blocked", Attempt: &hubtest.Attempt{Status: "blocked",
				Blocked: &hubtest.Blocked{Status: "pending", Requirements: []hubtest.Required{
					{Rule: "deploy", Paths: []string{"deploy/config.yaml"}, Approvals: 1},
				}}}},
			kind: land.KindPendingApproval, reason: "policy_blocked: 0 of 1 approvals count under rule deploy",
			requirements: []string{"deploy 0/1 block=false"},
		},
		{
			name: "pending on a check alone",
			answer: hubtest.LandAnswer{Status: http.StatusConflict, Name: "policy_blocked", Attempt: &hubtest.Attempt{Status: "blocked",
				Blocked: &hubtest.Blocked{Status: "pending", Requirements: []hubtest.Required{
					{Rule: "default", Checks: []hubtest.RequiredCheck{{Name: "nightshift-gate", Status: "passed"}}, Satisfied: true},
					{Rule: "docs", Checks: []hubtest.RequiredCheck{{Name: "spell", Status: "pending"}}},
				}}}},
			kind: land.KindPending, reason: "policy_blocked: check spell is pending under rule docs",
			requirements: []string{"default 0/0 block=false", "docs 0/0 block=false"},
		},
		{
			name: "blocked by a rule",
			answer: hubtest.LandAnswer{Status: http.StatusConflict, Name: "policy_blocked", Attempt: &hubtest.Attempt{Status: "blocked",
				Blocked: &hubtest.Blocked{Status: "blocked", Requirements: []hubtest.Required{{Rule: "secrets", Block: true}}}}},
			kind: land.KindBlocked, reasonPrefix: "policy_blocked: ", requirements: []string{"secrets 0/0 block=true"},
		},
		{
			name: "blocked by no rule, for the landing's reason",
			answer: hubtest.LandAnswer{Status: http.StatusConflict, Name: "policy_blocked", Message: "the change cannot land",
				LandingReason: "merge_commits",
				Attempt:       &hubtest.Attempt{Status: "blocked", Blocked: &hubtest.Blocked{Status: "blocked"}}},
			change: true,
			kind:   land.KindBlocked, reason: "policy_blocked: blocked: merge_commits",
		},
		{
			name: "a conflict",
			answer: hubtest.LandAnswer{Status: http.StatusConflict, Name: "land_conflict",
				Attempt: &hubtest.Attempt{Status: "conflict", Conflict: report}},
			kind: land.KindConflict, files: []string{"greet.go"},
		},
		{
			name:   "another version is current",
			answer: hubtest.LandAnswer{Status: http.StatusConflict, Name: "version_mismatch", Message: "the change is at version 3"},
			kind:   land.KindVersionMismatch,
		},
		{
			name: "the land failed",
			answer: hubtest.LandAnswer{Status: http.StatusServiceUnavailable, Name: "land_failed", Message: "could not land",
				Attempt: &hubtest.Attempt{Status: "failed", Error: "contention"}},
			kind: land.KindFailed, reason: "land_failed: contention",
		},
		{
			name:   "the workspace is busy",
			answer: hubtest.LandAnswer{Status: http.StatusConflict, Name: "workspace_busy", Message: "another land is running"},
			kind:   land.KindFailed, reasonPrefix: "workspace_busy: ",
		},
		{
			name:   "no such change",
			answer: hubtest.LandAnswer{Status: http.StatusNotFound, Name: "change_not_found", Message: "no such change"},
			kind:   land.KindFailed, reason: "change_not_found: no such change",
		},
	} {
		t.Run(r.name, func(t *testing.T) {
			t.Parallel()
			l := newLander(t, land.Config{})
			number := int64(7)
			if r.change {
				number = l.openChange(t)
			}
			l.hub.ScriptLand("demo", number, r.answer)

			out, err := l.svc.LandChange(t.Context(), land.Request{Workspace: "demo", Change: number, Version: 2, SessionID: "s1"})
			if err != nil {
				t.Fatalf("LandChange: %v", err)
			}
			if out.Kind != r.kind || out.LandedSHA != r.landedSHA {
				t.Errorf("LandChange = %+v, want the kind %s with the landed commit %q", out, r.kind, r.landedSHA)
			}
			if (r.reason != "" || r.reasonPrefix == "") && out.Reason != r.reason {
				t.Errorf("the reason is %q, want %q", out.Reason, r.reason)
			}
			if r.reasonPrefix != "" && !strings.HasPrefix(out.Reason, r.reasonPrefix) {
				t.Errorf("the reason is %q, want it to start with %q", out.Reason, r.reasonPrefix)
			}
			if got := requirements(out.Requirements); !reflect.DeepEqual(got, r.requirements) {
				t.Errorf("the requirements are %q, want %q", got, r.requirements)
			}
			if got := conflictFiles(out.Conflict); !reflect.DeepEqual(got, r.files) {
				t.Errorf("the conflict's files are %q, want %q", got, r.files)
			}
			if r.kind == land.KindConflict && (out.Conflict.CommitSHA != "dddd" || len(out.Conflict.LandedChanges) != 1 ||
				out.Conflict.LandedChanges[0].Title != "Greet louder") {
				t.Errorf("the conflict report is %+v, want the hub's", out.Conflict)
			}

			sent := l.hub.LandRequests("demo", number)
			if len(sent) != 1 {
				t.Fatalf("the hub saw %d land requests, want 1", len(sent))
			}
			if sent[0].Bearer != l.worker {
				t.Errorf("the land was sent with %q, want the worker token", sent[0].Bearer)
			}
			if sent[0].Query != "wait=30" {
				t.Errorf("the land's query is %q, want wait=30", sent[0].Query)
			}
			body := sent[0].JSON(t)
			want := map[string]any{"expected_version": float64(2), "session_id": "s1"}
			if !reflect.DeepEqual(body, want) {
				t.Errorf("the land's body is %v, want exactly %v: never override, never stack", body, want)
			}
		})
	}
	t.Run("a red workspace and a paused item", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		n := f.landingItem(t, "demo").Number
		f.setState(t, "demo", workspace.Red)
		f.sessions.Pause(n)
		before := f.get(t, n)
		entries, err := f.inbox.Entries(t.Context(), before.Thread)
		if err != nil {
			t.Fatal(err)
		}
		mark := len(f.hub.Requests())
		if _, err := f.svc.LandChange(t.Context(), land.Request{Workspace: "demo", Change: f.change(t, n), Version: 2}); err != nil {
			t.Fatalf("LandChange: %v", err)
		}
		if got := f.lands(t, n); got != 1 {
			t.Errorf("the hub saw %d land requests, want 1 whatever the landing conditions say", got)
		}
		for _, r := range f.requestsSince(mark) {
			if r.Method == http.MethodPut && strings.Contains(r.Path, "/checks/") {
				t.Errorf("LandChange reported a check: %s %s", r.Method, r.Path)
			}
		}
		if got := f.impl.called(); len(got) != 0 {
			t.Errorf("LandChange called the implementation: %+v", got)
		}
		if after := f.get(t, n); after.State != before.State {
			t.Errorf("the item is %s after LandChange, want %s", after.State, before.State)
		}
		if open, err := f.inbox.OpenDecisions(t.Context(), n); err != nil || len(open) != 0 {
			t.Errorf("OpenDecisions = %+v, %v; want none", open, err)
		}
		if got, err := f.inbox.Entries(t.Context(), before.Thread); err != nil || len(got) != len(entries) {
			t.Errorf("the thread holds %d entries after LandChange (%v), want %d", len(got), err, len(entries))
		}
	})
	t.Run("no answer, from a stopped hub", func(t *testing.T) {
		t.Parallel()
		l := newLander(t, land.Config{})
		l.hub.Stop()
		if out, err := l.svc.LandChange(t.Context(), land.Request{Workspace: "demo", Change: 7, Version: 2}); err == nil {
			t.Errorf("LandChange against a stopped hub = %+v, nil; want an error", out)
		}
	})
}

func TestLandChange_SendsNoSessionWhenTheRequestNamesNone(t *testing.T) {
	t.Parallel()
	l := newLander(t, land.Config{})
	l.hub.ScriptLand("demo", 7, hubtest.LandAnswer{Status: http.StatusOK, Attempt: &hubtest.Attempt{Status: "landed", LandedSHA: "abc"}})

	if _, err := l.svc.LandChange(t.Context(), land.Request{Workspace: "demo", Change: 7, Version: 2}); err != nil {
		t.Fatalf("LandChange: %v", err)
	}
	sent := l.hub.LandRequests("demo", 7)
	if len(sent) != 1 {
		t.Fatalf("the hub saw %d land requests, want 1", len(sent))
	}
	if body := sent[0].JSON(t); !reflect.DeepEqual(body, map[string]any{"expected_version": float64(2)}) {
		t.Errorf("the land's body is %v, want exactly the expected version", body)
	}
}

func TestLandChange_SendsTheLandAgainWithoutASessionTheHubDoesNotKnow(t *testing.T) {
	t.Parallel()
	l := newLander(t, land.Config{})
	l.hub.ScriptLand("demo", 7,
		hubtest.LandAnswer{Status: http.StatusBadRequest, Name: "unknown_session", Message: "no such session"},
		hubtest.LandAnswer{Status: http.StatusOK, Attempt: &hubtest.Attempt{Status: "landed", LandedSHA: "abc"}},
	)

	out, err := l.svc.LandChange(t.Context(), land.Request{Workspace: "demo", Change: 7, Version: 2, SessionID: "gone"})
	if err != nil || out.Kind != land.KindLanded || out.LandedSHA != "abc" {
		t.Errorf("LandChange = %+v, %v; want the change landed as abc", out, err)
	}
	sent := l.hub.LandRequests("demo", 7)
	if len(sent) != 2 {
		t.Fatalf("the hub saw %d land requests, want 2", len(sent))
	}
	if body := sent[0].JSON(t); body["session_id"] != "gone" {
		t.Errorf("the first land's body is %v, want the session gone", body)
	}
	if body := sent[1].JSON(t); !reflect.DeepEqual(body, map[string]any{"expected_version": float64(2)}) {
		t.Errorf("the second land's body is %v, want the expected version alone", body)
	}
}

func TestLandChange_FollowsARunningAttemptToItsEnd(t *testing.T) {
	t.Parallel()
	running := hubtest.Attempt{ID: "A", Status: "running"}
	finals := []struct {
		name      string
		final     hubtest.Attempt
		kind      string
		landedSHA string
		reason    string
		files     []string
	}{
		{name: "landed", final: hubtest.Attempt{Status: "landed", LandedSHA: "abc"}, kind: land.KindLanded, landedSHA: "abc"},
		{name: "a conflict", final: hubtest.Attempt{Status: "conflict", Conflict: &hubtest.ConflictReport{
			Files: []hubtest.ConflictFile{{Path: "greet.go", Kind: "content"}},
		}}, kind: land.KindConflict, files: []string{"greet.go"}},
		{name: "failed", final: hubtest.Attempt{Status: "failed", Error: "timeout"}, kind: land.KindFailed, reason: "land_failed: timeout"},
	}
	firsts := []struct {
		name   string
		answer hubtest.LandAnswer
	}{
		{name: "running", answer: hubtest.LandAnswer{Status: http.StatusAccepted}},
		{name: "in progress", answer: hubtest.LandAnswer{Status: http.StatusConflict, Name: "land_in_progress", Message: "a land is running"}},
	}
	for _, first := range firsts {
		for _, final := range finals {
			t.Run(first.name+" then "+final.name, func(t *testing.T) {
				t.Parallel()
				l := newLander(t, land.Config{})
				answer := first.answer
				answer.Attempt = &running
				answer.Then = []hubtest.Attempt{running, running, final.final}
				l.hub.ScriptLand("demo", 7, answer)

				out, err := l.svc.LandChange(t.Context(), land.Request{Workspace: "demo", Change: 7, Version: 2})
				if err != nil {
					t.Fatalf("LandChange: %v", err)
				}
				if out.Kind != final.kind || out.LandedSHA != final.landedSHA || out.Reason != final.reason {
					t.Errorf("LandChange = %+v, want the kind %s, the landed commit %q and the reason %q",
						out, final.kind, final.landedSHA, final.reason)
				}
				if got := conflictFiles(out.Conflict); !reflect.DeepEqual(got, final.files) {
					t.Errorf("the conflict's files are %q, want %q", got, final.files)
				}
				if out.Attempt.ID != "A" {
					t.Errorf("the outcome's attempt is %+v, want A", out.Attempt)
				}
				if n := len(l.hub.LandRequests("demo", 7)); n != 1 {
					t.Errorf("the hub saw %d land requests, want 1", n)
				}
				if n := len(l.hub.Sent(http.MethodGet, "/lands/A")); n != 3 {
					t.Errorf("the hub saw %d reads of the attempt, want 3", n)
				}
			})
		}
	}
	for _, first := range firsts {
		t.Run(first.name+" for longer than the limit", func(t *testing.T) {
			t.Parallel()
			// The limit counts from before the land request, which a busy test
			// process may take some milliseconds to answer.
			l := newLander(t, land.Config{PollLimit: 250 * time.Millisecond})
			answer := first.answer
			answer.Attempt = &running
			answer.Then = []hubtest.Attempt{running}
			l.hub.ScriptLand("demo", 7, answer)

			out, err := l.svc.LandChange(t.Context(), land.Request{Workspace: "demo", Change: 7, Version: 2})
			if err != nil || out.Kind != land.KindFailed || out.Reason != "land attempt A is still running" {
				t.Errorf("LandChange = %+v, %v; want failed: land attempt A is still running", out, err)
			}
			if n := len(l.hub.LandRequests("demo", 7)); n != 1 {
				t.Errorf("the hub saw %d land requests, want 1", n)
			}
			if !slices.ContainsFunc(l.hub.Requests(), func(r hubtest.Request) bool { return strings.HasSuffix(r.Path, "/lands/A") }) {
				t.Error("the attempt was never read")
			}
		})
	}
}
