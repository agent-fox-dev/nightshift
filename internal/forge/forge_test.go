package forge_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/forge"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

const (
	reverted  = "nightshift: the change was reverted after a failed health command."
	abandoned = "nightshift: the item was abandoned."
)

func approved(f *fixture, change string) string {
	return "nightshift: the plan is approved. The work is change " + change + " of demo on " + f.hub.URL() + "."
}

func TestPass_CommentsOnTheIssueOfAnItemWhenItsPlanIsApprovedRevertedOrAbandoned(t *testing.T) {
	t.Parallel()
	toLanding := []string{"ready", "implementing", "reviewing", "landing"}
	for _, tt := range []struct {
		name string
		// before are the moves made before the one the row is about.
		before []string
		move   string
		want   func(f *fixture) []string
	}{
		{"planning to ready", []string{"planning"}, "ready", func(f *fixture) []string { return []string{approved(f, "41")} }},
		{"awaiting_approval to ready", []string{"planning", "awaiting_approval"}, "ready",
			func(f *fixture) []string { return []string{approved(f, "41")} }},
		{"verifying to awaiting_approval", append(slices.Clone(toLanding), "verifying"), "awaiting_approval",
			func(*fixture) []string { return []string{reverted} }},
		{"landing to abandoned", toLanding, "abandoned", func(*fixture) []string { return []string{abandoned} }},
		{"new to planning", nil, "planning", func(*fixture) []string { return nil }},
		{"implementing to reviewing", []string{"ready", "implementing"}, "reviewing", func(*fixture) []string { return nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, true)
			others := []item.Item{f.textItem(t), f.specItem(t)}
			it := f.issueItem(t, 7)
			for _, n := range append([]int64{it.Number}, others[0].Number, others[1].Number) {
				f.setChange(n, 41)
				f.setLanded(n, "c0ffee")
				f.move(t, n, tt.before...)
			}
			f.pass(t, f.w)
			mark := len(f.issueRequests())

			for _, n := range []int64{it.Number, others[0].Number, others[1].Number} {
				f.move(t, n, tt.move)
			}
			if sent := f.issueRequests()[mark:]; len(sent) != 0 {
				t.Fatalf("the hub saw %+v before the writer's pass, want nothing sent by the move", sent)
			}
			f.pass(t, f.w)

			if got, want := f.hub.PostedComments("demo", 7), tt.want(f); !slices.Equal(got, want) {
				t.Errorf("issue 7 holds the comments %q, want %q", got, want)
			}
			if got := f.state(t, 7); got != "open" {
				t.Errorf("issue 7 is %s, want open", got)
			}
			for _, r := range f.issueRequests()[mark:] {
				if r.Method != http.MethodPost || r.Path != "/api/v1/workspaces/demo/issues/7/comments" {
					t.Errorf("the hub saw %s %s, want only comments on issue 7", r.Method, r.Path)
				}
				if r.IdempotencyKey == "" || r.Bearer != f.worker {
					t.Errorf("a comment was sent with the Idempotency-Key %q and the bearer %q, want a key and the worker token", r.IdempotencyKey, r.Bearer)
				}
			}
			for _, r := range f.hub.Requests() {
				if strings.Contains(r.Path, "/labels") {
					t.Errorf("the hub saw %s %s, want no label route asked", r.Method, r.Path)
				}
			}
		})
	}
}

func TestPass_CommentsAgainOnASecondApprovalNamingTheChangeTheItemHasThen(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	it := f.issueItem(t, 7)
	f.setChange(it.Number, 41)
	f.move(t, it.Number, "planning", "ready")
	f.pass(t, f.w)
	f.move(t, it.Number, "implementing", "reviewing", "landing", "verifying", "awaiting_approval")
	f.pass(t, f.w)
	f.setChange(it.Number, 44)
	f.move(t, it.Number, "ready")
	f.pass(t, f.w)

	if got, want := f.hub.PostedComments("demo", 7), []string{approved(f, "41"), reverted, approved(f, "44")}; !slices.Equal(got, want) {
		t.Errorf("issue 7 holds the comments %q, want %q", got, want)
	}
	var keys []string
	for _, r := range f.commentsSent(7) {
		keys = append(keys, r.IdempotencyKey)
	}
	if slices.Sort(keys); len(slices.Compact(slices.Clone(keys))) != 3 {
		t.Errorf("the comments were sent with the Idempotency-Keys %q, want three different ones", keys)
	}
}

func TestPass_CommentsTheLandedCommitOfADoneItemAndThenClosesTheIssue(t *testing.T) {
	t.Parallel()
	done := []string{"ready", "implementing", "reviewing", "landing", "verifying", "publishing", "done"}
	const sha = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b"
	want := []string{"nightshift: done. Commit " + sha + " is on origin."}

	t.Run("in one pass", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, true)
		it := f.issueItem(t, 7)
		f.setLanded(it.Number, sha)
		f.move(t, it.Number, done...)
		f.pass(t, f.w)

		if got := f.hub.PostedComments("demo", 7); !slices.Equal(got, want) {
			t.Errorf("issue 7 holds the comments %q, want %q", got, want)
		}
		if got := f.state(t, 7); got != "closed" {
			t.Errorf("issue 7 is %s, want closed", got)
		}
		var order []string
		for _, r := range f.issueRequests() {
			if r.Method != http.MethodPost {
				continue
			}
			order = append(order, strings.TrimPrefix(r.Path, "/api/v1/workspaces/demo/issues/7/"))
			if strings.HasSuffix(r.Path, "/close") && r.Body != "" {
				t.Errorf("the close was sent with the body %q, want none", r.Body)
			}
			if strings.HasSuffix(r.Path, "/comments") && r.Status != http.StatusCreated {
				t.Errorf("the comment was answered %d, want 201", r.Status)
			}
		}
		if !slices.Equal(order, []string{"comments", "close"}) {
			t.Errorf("the hub saw the writes %v, want the comment, then the close", order)
		}
	})

	t.Run("with the close tried again", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, true)
		it := f.issueItem(t, 7)
		f.setLanded(it.Number, sha)
		f.move(t, it.Number, done...)
		f.hub.FailNext(hubtest.RouteIssueClose, hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "forge_error", Message: "the forge failed"})
		f.pass(t, f.w)
		if got := f.state(t, 7); got != "open" {
			t.Fatalf("issue 7 is %s after the failed close, want open", got)
		}
		f.clock.Add(10 * time.Minute)
		f.pass(t, f.w)

		if got := f.hub.PostedComments("demo", 7); !slices.Equal(got, want) {
			t.Errorf("issue 7 holds the comments %q, want %q", got, want)
		}
		if n := len(f.commentsSent(7)); n != 1 {
			t.Errorf("the hub saw %d comment requests, want 1", n)
		}
		if got := f.state(t, 7); got != "closed" {
			t.Errorf("issue 7 is %s after the close was tried again, want closed", got)
		}
	})
}

func TestPass_TriesAFailedWriteAgainTenMinutesLaterAndLeavesTheItemAlone(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		// fail makes the comment fail; lift lets it through again.
		fail, lift func(t *testing.T, f *fixture)
	}{
		{"a forge that does not answer", sticky(http.StatusBadGateway, "forge_unreachable"), clear},
		{"a rate limit", sticky(http.StatusTooManyRequests, "forge_rate_limited"), clear},
		{"a hub that is stopped", func(_ *testing.T, f *fixture) { f.hub.Stop() }, func(t *testing.T, f *fixture) {
			f.hub.Start(t)
			f.client.Monitor().Probe(context.Background())
		}},
		{"a hub that is not available", func(t *testing.T, f *fixture) { f.hub.Lose(t, f.client.Ready) }, func(_ *testing.T, f *fixture) {
			f.client.Monitor().Probe(context.Background())
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, true)
			it := f.issueItem(t, 7)
			f.setChange(it.Number, 41)
			f.move(t, it.Number, "planning")
			tt.fail(t, f)
			f.move(t, it.Number, "ready")
			f.pass(t, f.w)

			if got, err := f.items.Get(context.Background(), it.Number); err != nil || got.State != item.StateReady {
				t.Errorf("the item is %q (%v) after the failed write, want ready", got.State, err)
			}
			if got := f.hub.PostedComments("demo", 7); len(got) != 0 {
				t.Errorf("issue 7 holds %q after the failed write, want nothing", got)
			}
			tried := len(f.commentsSent(7))
			f.clock.Add(9 * time.Minute)
			f.pass(t, f.w)
			if n := len(f.commentsSent(7)); n != tried {
				t.Errorf("the hub saw %d comment requests 9 minutes after the failed try, want still %d", n, tried)
			}
			f.clock.Add(time.Minute)
			tt.lift(t, f)
			f.pass(t, f.w)
			if got, want := f.hub.PostedComments("demo", 7), []string{approved(f, "41")}; !slices.Equal(got, want) {
				t.Errorf("issue 7 holds %q 10 minutes after the failed try, want %q", got, want)
			}
		})
	}
}

func sticky(status int, name string) func(*testing.T, *fixture) {
	return func(_ *testing.T, f *fixture) {
		f.hub.SetError(hubtest.RouteIssueComment, &hubtest.ErrorAnswer{Status: status, Name: name, Message: "the forge refused"})
	}
}

func clear(_ *testing.T, f *fixture) { f.hub.SetError(hubtest.RouteIssueComment, nil) }

func TestPass_SendsTheWritesOfAnItemInOrderAndThoseOfOtherItemsMeanwhile(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	first, other := f.issueItem(t, 7), f.issueItem(t, 8)
	const sha = "c0ffee"
	f.setChange(first.Number, 41)
	f.setChange(other.Number, 42)
	f.setLanded(first.Number, sha)
	f.move(t, first.Number, "planning")
	f.move(t, other.Number, "planning")
	f.hub.FailNext(hubtest.RouteIssueComment, hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "forge_unreachable", Message: "no answer"})
	f.move(t, first.Number, "ready")
	f.pass(t, f.w)

	f.move(t, first.Number, "implementing", "reviewing", "landing", "verifying", "publishing", "done")
	f.move(t, other.Number, "ready")
	f.pass(t, f.w)
	if got, want := f.hub.PostedComments("demo", 8), []string{"nightshift: the plan is approved. The work is change 42 of demo on " + f.hub.URL() + "."}; !slices.Equal(got, want) {
		t.Errorf("issue 8 holds %q, want %q", got, want)
	}
	if got := f.hub.PostedComments("demo", 7); len(got) != 0 {
		t.Errorf("issue 7 holds %q while its approval waits for its next try, want nothing", got)
	}

	f.clock.Add(10 * time.Minute)
	f.pass(t, f.w)
	if got, want := f.hub.PostedComments("demo", 7), []string{approved(f, "41"), "nightshift: done. Commit " + sha + " is on origin."}; !slices.Equal(got, want) {
		t.Errorf("issue 7 holds %q, want %q", got, want)
	}
}

func TestPass_TriesAWriteNotTakenAgainAfterARestart(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	it := f.issueItem(t, 7)
	f.setChange(it.Number, 41)
	f.move(t, it.Number, "planning")
	f.hub.FailNext(hubtest.RouteIssueComment, hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "forge_unreachable", Message: "no answer"})
	f.move(t, it.Number, "ready")
	f.pass(t, f.w)

	again := f.newWriter()
	f.clock.Add(10 * time.Minute)
	f.pass(t, again)
	if got, want := f.hub.PostedComments("demo", 7), []string{approved(f, "41")}; !slices.Equal(got, want) {
		t.Errorf("issue 7 holds %q after the restart, want %q", got, want)
	}
}

func TestPass_GivesUpAWriteThatStillFailsADayAfterItsFirstTry(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	it := f.issueItem(t, 7)
	f.setChange(it.Number, 41)
	f.setLanded(it.Number, "c0ffee")
	f.move(t, it.Number, "planning")
	f.hub.SetError(hubtest.RouteIssueComment, &hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "forge_forbidden", Message: "the forge refused the token"})
	f.move(t, it.Number, "ready")
	f.pass(t, f.w)
	for range 143 {
		f.clock.Add(10 * time.Minute)
		f.pass(t, f.w)
	}
	if n := len(f.commentsSent(7)); n != 144 {
		t.Fatalf("the hub saw %d comment requests up to 23 hours 50 minutes after the first try, want 144", n)
	}
	if _, entries := f.thread(t, it); len(entriesOf(entries, forge.EntryForgeFailed)) != 0 {
		t.Fatalf("the thread holds a forge_failed entry before the day passed: %+v", entries)
	}
	if _, err := f.inbox.MarkRead(context.Background(), it.Thread); err != nil {
		t.Fatal(err)
	}

	f.clock.Add(10 * time.Minute)
	f.pass(t, f.w)
	if n := len(f.commentsSent(7)); n != 145 {
		t.Errorf("the hub saw %d comment requests a day after the first try, want 145", n)
	}
	th, entries := f.thread(t, it)
	if last := entries[len(entries)-1]; last.Kind != forge.EntryForgeFailed || last.Text != "could not write to issue #7: forge_forbidden: the forge refused the token" {
		t.Errorf("the thread's last entry is %+v, want forge_failed with the last error", last)
	}
	if th.Unread {
		t.Errorf("the thread is unread after the write was given up, want it left read")
	}

	f.clock.Add(time.Hour)
	f.pass(t, f.w)
	if n := len(f.commentsSent(7)); n != 145 {
		t.Errorf("the hub saw %d comment requests after the write was given up, want still 145", n)
	}
	if _, entries := f.thread(t, it); len(entriesOf(entries, forge.EntryForgeFailed)) != 1 {
		t.Errorf("the thread holds %d forge_failed entries, want 1", len(entriesOf(entries, forge.EntryForgeFailed)))
	}
	f.hub.SetError(hubtest.RouteIssueComment, nil)
	f.move(t, it.Number, "implementing", "reviewing", "landing", "verifying", "publishing", "done")
	f.pass(t, f.w)
	if got, want := f.hub.PostedComments("demo", 7), []string{"nightshift: done. Commit c0ffee is on origin."}; !slices.Equal(got, want) {
		t.Errorf("issue 7 holds %q, want the done comment", got)
	}
}

func TestStart_RecordsTheWriteOfAnItemDoneOrAbandonedWithoutOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t, false)
	done, gone := f.issueItem(t, 7), f.issueItem(t, 9)
	f.setLanded(done.Number, "c0ffee")
	f.move(t, done.Number, "ready", "implementing", "reviewing", "landing", "verifying", "publishing", "done")
	f.move(t, gone.Number, "abandoned")

	for range 2 {
		w := f.newWriter()
		if err := w.Start(ctx); err != nil {
			t.Fatalf("Start: %v", err)
		}
		f.pass(t, w)
	}

	if got, want := f.hub.PostedComments("demo", 7), []string{"nightshift: done. Commit c0ffee is on origin."}; !slices.Equal(got, want) {
		t.Errorf("issue 7 holds %q, want %q", got, want)
	}
	if got := f.state(t, 7); got != "closed" {
		t.Errorf("issue 7 is %s, want closed", got)
	}
	if got, want := f.hub.PostedComments("demo", 9), []string{abandoned}; !slices.Equal(got, want) {
		t.Errorf("issue 9 holds %q, want %q", got, want)
	}
	var writes int
	for _, r := range f.issueRequests() {
		if r.Method == http.MethodPost {
			writes++
		}
	}
	if writes != 3 {
		t.Errorf("the hub saw %d writes over two starts, want 3: the two comments and the close", writes)
	}
}

func TestRemoveWorkspace_DropsTheWritesOfItsItems(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	it := f.issueItem(t, 7)
	f.setChange(it.Number, 41)
	f.move(t, it.Number, "planning")
	f.hub.FailNext(hubtest.RouteIssueComment, hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "forge_unreachable", Message: "no answer"})
	f.move(t, it.Number, "ready")
	f.pass(t, f.w)

	f.w.RemoveWorkspace(context.Background(), "demo")
	f.clock.Add(10 * time.Minute)
	f.pass(t, f.w)
	if n := len(f.commentsSent(7)); n != 1 {
		t.Errorf("the hub saw %d comment requests after the workspace was removed, want only the failed one", n)
	}
}

func TestPass_NamesTheChangeApprovedInAnApprovalHeldBehindAnEarlierWrite(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	it := f.issueItem(t, 7)
	f.setChange(it.Number, 41)
	f.move(t, it.Number, "planning", "ready")
	f.pass(t, f.w)
	f.hub.FailNext(hubtest.RouteIssueComment, hubtest.ErrorAnswer{Status: http.StatusBadGateway, Name: "forge_unreachable", Message: "no answer"})
	f.move(t, it.Number, "implementing", "reviewing", "landing", "verifying", "awaiting_approval")
	f.pass(t, f.w)
	// Approved with change 44 while the revert's comment waits for its
	// next try; the item has another change by the time the approval's
	// first try comes.
	f.setChange(it.Number, 44)
	f.move(t, it.Number, "ready")
	f.pass(t, f.w)
	f.setChange(it.Number, 45)
	f.clock.Add(10 * time.Minute)
	f.pass(t, f.w)

	if got, want := f.hub.PostedComments("demo", 7), []string{approved(f, "41"), reverted, approved(f, "44")}; !slices.Equal(got, want) {
		t.Errorf("issue 7 holds the comments %q, want %q", got, want)
	}
}
