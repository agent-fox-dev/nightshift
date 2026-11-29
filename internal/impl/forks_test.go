package impl_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// disagreement is a kind of decision another package declares, which the
// items of these tests wait on.
const disagreement = "review_disagreement"

// forked creates an item in the state state with a fork and a change of
// versions versions: the greeting package as its plan left it, then the
// finished package, then a greeting of its own for each further version.
func (f *fixture) forked(t *testing.T, state string, versions int) (item.Item, change.Record) {
	t.Helper()
	it := f.in(t, state)
	rec := f.drafted(t, it.Number, greeting.Files(t))
	for v := 2; v <= versions; v++ {
		f.push(t, rec, fmt.Sprintf("hello %d", v))
		if got := f.version(t, rec); got != v {
			t.Fatalf("the change is at version %d after a push, want %d", got, v)
		}
	}
	return f.get(t, it.Number), rec
}

// waits opens a decision of the kind disagreement on the thread of the
// item n, which the item waits on from then.
func (f *fixture) waits(t *testing.T, n int64) inbox.Decision {
	t.Helper()
	// A kind that is declared already is the one of an earlier call.
	_ = f.inbox.RegisterKind(inbox.Kind{Name: disagreement, Options: []inbox.Option{
		{Key: "side_with_reviewer", Does: "gives the implementer one more session"}, {Key: "abandon", Does: "ends the item"}}})
	d, err := f.inbox.Open(context.Background(), inbox.OpenRequest{Kind: disagreement, Thread: f.get(t, n).Thread,
		Question: "Whose side do you take?", Recommended: "side_with_reviewer", Blocks: fmt.Sprintf("item %d", n)})
	if err != nil {
		t.Fatalf("opening a decision of item %d: %v", n, err)
	}
	return d
}

// lifetimes is the lifetime of each request that set one, by the
// workspace it was sent for, in the order the hub saw them.
func (f *fixture) lifetimes(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, req := range f.hub.Requests() {
		slug, ok := strings.CutPrefix(req.Path, "/api/v1/workspaces/")
		if req.Method != http.MethodPatch || !ok || strings.Contains(slug, "/") {
			continue
		}
		ttl, _ := req.JSON(t)["ttl"].(string)
		out[slug] = append(out[slug], ttl)
	}
	return out
}

// follow runs the service's reader of the event log until the test ends.
func (f *fixture) follow(t *testing.T) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.svc.Follow(ctx)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
}

// answered appends the event of an answer option to a decision of the
// item n, as the inbox does.
func (f *fixture) answered(t *testing.T, n int64, option string) {
	t.Helper()
	data := map[string]any{"decision": 1, "kind": disagreement, "option": option, "thread": f.get(t, n).Thread,
		"workspace": "demo", "item": n}
	if _, err := f.log.Append(context.Background(), "decision.answered", data); err != nil {
		t.Fatalf("appending decision.answered: %v", err)
	}
}

// record is the fork and change stored for the item n.
func (f *fixture) record(t *testing.T, n int64) change.Record {
	t.Helper()
	rec, err := f.changes.Get(context.Background(), n)
	if err != nil {
		t.Fatalf("the fork of item %d: %v", n, err)
	}
	return rec
}

// held is the change number of demo as the hub holds it.
func (f *fixture) held(t *testing.T, number int64) hubtest.Change {
	t.Helper()
	c, ok := f.hub.Change("demo", number)
	if !ok {
		t.Fatalf("the hub has no change %d of demo", number)
	}
	return c
}

// created is how many forks the hub created.
func (f *fixture) created() int {
	count := 0
	for _, req := range f.hub.Sent(http.MethodPost, "/forks") {
		if req.Status == http.StatusCreated {
			count++
		}
	}
	return count
}

func TestExtendForks_SetsTheLifetimeOfTheForkOfEveryRunningItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	running, runningRec := f.forked(t, item.StateImplementing, 1)
	waiting, _ := f.forked(t, item.StateReviewing, 1)
	f.waits(t, waiting.Number)
	f.forked(t, item.StateDone, 1)
	abandoned, _ := f.forked(t, item.StateReady, 1)
	if _, err := f.items.Abandon(ctx, abandoned.Number, "not wanted"); err != nil {
		t.Fatalf("abandoning item %d: %v", abandoned.Number, err)
	}
	f.in(t, item.StateNew)
	paused, pausedRec := f.forked(t, item.StateReady, 1)
	f.sessions.Pause(paused.Number)
	gone, goneRec := f.forked(t, item.StateLanding, 1)
	f.hub.ExpireFork(t, goneRec.Fork)

	if err := f.svc.ExtendForks(ctx); err != nil {
		t.Fatalf("ExtendForks: %v", err)
	}
	week := []string{"7d"}
	want := map[string][]string{runningRec.Fork: week, pausedRec.Fork: week, goneRec.Fork: week}
	if got := f.lifetimes(t); !reflect.DeepEqual(got, want) {
		t.Fatalf("the hub was sent the lifetimes %v, want %v: one of 7d for the fork of the implementing item %d, "+
			"of the paused item %d and of the item %d whose fork is gone", got, want, running.Number, paused.Number, gone.Number)
	}
	logged := false
	for line := range strings.Lines(f.logs.String()) {
		logged = logged || strings.Contains(line, fmt.Sprintf("item %d:", gone.Number)) && strings.Contains(line, "no such workspace")
	}
	if !logged {
		t.Errorf("the log is %q, want a line naming item %d with the hub's message %q", f.logs.String(), gone.Number, "no such workspace")
	}

	// The pass runs at the start of the loop and again at every tick.
	ticks := make(chan time.Time)
	loop, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.svc.KeepForks(loop, ticks)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
	passes := func(n int) func() bool {
		return func() bool {
			got := f.lifetimes(t)
			return len(got[runningRec.Fork]) == n && len(got[pausedRec.Fork]) == n && len(got[goneRec.Fork]) == n
		}
	}
	eventually(t, "the pass at the loop's start", passes(2))
	select {
	case ticks <- time.Time{}:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not take a tick within 5s")
	}
	eventually(t, "the pass of the tick", passes(3))
	if got := f.lifetimes(t); len(got) != 3 {
		t.Errorf("the hub was sent the lifetimes %v, want none but those of the three forks", got)
	}
}

func TestRestoreFork_ReplacesAnExpiredForkAndContinuesItsChange(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// state is the item's state, and versions how many its change has;
		// imported is a ready item of an imported package with a fork and
		// no change; kept leaves the fork on the hub, and unreadable leaves
		// it there and takes the worker's level on its parent away, so that
		// the hub answers 404 for a fork it still has.
		state      string
		versions   int
		imported   bool
		kept       bool
		unreadable bool
		// by is what starts the restore: the event of an answer with this
		// option, "call" for RestoreFork and "step" for the item's step.
		by string

		// refused is the status of the hub's error the restore returns, 0
		// for none.
		refused int

		// restored is whether the item gets a new fork; state is the state
		// of the new change, empty for none, and want the item's state
		// after it, with moved the entry of the move there.
		restored bool
		change   string
		want     string
		moved    string
	}{
		{name: "a reviewing item, by the answer to a decision of it", state: item.StateReviewing, versions: 3, by: "side_with_reviewer",
			restored: true, change: "open", want: item.StateImplementing, moved: "reviewing -> implementing: fork restored"},
		{name: "a landing item, by a call", state: item.StateLanding, versions: 3, by: "call",
			restored: true, change: "open", want: item.StateImplementing, moved: "landing -> implementing: fork restored"},
		{name: "an implementing item, by its step", state: item.StateImplementing, versions: 3, by: "step",
			restored: true, change: "open", want: item.StateImplementing},
		{name: "a planning item keeps a draft", state: item.StatePlanning, versions: 1, by: "call",
			restored: true, change: "draft", want: item.StatePlanning},
		{name: "a ready item with a fork and no change", imported: true, by: "call", restored: true, want: item.StateReady},
		{name: "an answer that abandons the item", state: item.StateReviewing, versions: 2, by: "abandon", want: item.StateReviewing},
		{name: "a fork the hub still has", state: item.StateReviewing, versions: 2, kept: true, by: "call", want: item.StateReviewing},
		{name: "a fork the worker may no longer read", state: item.StateReviewing, versions: 2, unreadable: true, by: "call",
			refused: http.StatusNotFound, want: item.StateReviewing},
		{name: "a fork without a change the worker may no longer read", imported: true, unreadable: true, by: "call",
			refused: http.StatusNotFound, want: item.StateReady},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			f.follow(t)
			var it item.Item
			var rec change.Record
			var old hubtest.Change
			if tc.imported {
				it = f.imported(t)
				var err error
				if rec, err = f.changes.EnsureFork(ctx, it.Number); err != nil {
					t.Fatalf("EnsureFork: %v", err)
				}
			} else {
				it, rec = f.forked(t, tc.state, tc.versions)
				old = f.held(t, rec.Change)
			}
			n := it.Number
			switch {
			case tc.unreadable:
				f.hub.UpdateWorkspace("demo", func(w *hubtest.Workspace) { w.Owner = "u_someone_else" })
			case !tc.kept:
				f.hub.ExpireFork(t, rec.Fork)
			}
			entries, requests := len(f.all(t, n)), len(f.hub.Requests())

			switch tc.by {
			case "call":
				err := f.svc.RestoreFork(ctx, n)
				var he *hub.Error
				switch {
				case tc.refused == 0 && err != nil:
					t.Fatalf("RestoreFork: %v", err)
				case tc.refused != 0 && (!errors.As(err, &he) || he.Status != tc.refused):
					t.Fatalf("RestoreFork returned %v, want the hub's %d", err, tc.refused)
				}
			case "step":
				f.step(t, n)
			default:
				f.answered(t, n, tc.by)
				// The reader takes the events in order: once the item of a
				// later one has moved, it is done with this one.
				marker := f.planned(t)
				data := map[string]any{"session": "s-1", "item": marker.Number, "workspace": "demo", "role": "implementer", "model": "m", "step": "implement"}
				if _, err := f.log.Append(ctx, "session.started", data); err != nil {
					t.Fatalf("appending session.started: %v", err)
				}
				eventually(t, "the item of a later event to move", func() bool {
					return f.get(t, marker.Number).State == item.StateImplementing
				})
			}

			if got := f.get(t, n).State; got != tc.want {
				t.Errorf("the item is %s, want %s", got, tc.want)
			}
			restores := f.entries(t, n, "fork_restored")
			now := f.record(t, n)
			if !tc.restored {
				if now != rec || f.created() != 1 || len(restores) != 0 || len(f.all(t, n)) != entries {
					t.Errorf("the item has the fork and change %+v, the hub created %d forks and the thread got %v; want %+v, 1 and nothing",
						now, f.created(), texts(f.all(t, n)[entries:]), rec)
				}
				if tc.kept {
					sent := f.hub.Requests()[requests:]
					if len(sent) != 1 || sent[0].Method != http.MethodGet || sent[0].Path != "/api/v1/workspaces/"+rec.Fork {
						t.Errorf("the hub saw %+v, want the one read of the fork %s", sent, rec.Fork)
					}
				}
				return
			}

			fork := fmt.Sprintf("demo--i%d-2", n)
			if _, ok := f.hub.Fork(fork); !ok || now.Fork != fork || f.created() != 2 {
				t.Fatalf("the item's fork is %q and the hub created %d forks, want the second fork %s", now.Fork, f.created(), fork)
			}
			if tc.change == "" {
				if now.Change != 0 || len(f.hub.Changes("demo")) != 0 || len(restores) != 0 {
					t.Errorf("the item has the change %d, the hub %d changes and the thread %v; want a fork alone",
						now.Change, len(f.hub.Changes("demo")), texts(restores))
				}
				return
			}
			if got := f.hub.Ref(fork, now.Branch); got != old.HeadSHA || now.Branch != rec.Branch {
				t.Errorf("the branch %s of %s is at %q, want %s at the head %s of the earlier change's last version", now.Branch, fork, got, rec.Branch, old.HeadSHA)
			}
			if got := f.held(t, rec.Change); got.State != "abandoned" || got.Version != tc.versions {
				t.Errorf("the earlier change is %s at version %d, want abandoned at version %d", got.State, got.Version, tc.versions)
			}
			if now.Change == rec.Change || now.Change == 0 {
				t.Fatalf("the item's change is %d, want a new one, not %d", now.Change, rec.Change)
			}
			created := f.held(t, now.Change)
			if created.State != tc.change || created.Title != old.Title || created.Intent != old.Intent ||
				created.Version != 1 || created.HeadSHA != old.HeadSHA || created.Source.WorkspaceSlug != fork {
				t.Errorf("the new change is %+v, want it %s with the title %q and the intent %q, from %s, at version 1 with the head %s",
					created, tc.change, old.Title, old.Intent, fork, old.HeadSHA)
			}
			text := fmt.Sprintf("fork expired: change demo#%d continues as demo#%d", rec.Change, now.Change)
			if len(restores) != 1 || restores[0].Text != text || restores[0].Unread {
				t.Errorf("the thread's fork_restored entries are %+v, want one that is not unread: %q", restores, text)
			}
			if tc.moved != "" {
				moves := f.entries(t, n, "state")
				if last := moves[len(moves)-1].Text; last != tc.moved {
					t.Errorf("the item's last move is %q, want %q", last, tc.moved)
				}
			}
			// The new version has no verdict, so that gate and review run
			// again on it.
			gate, err := f.svc.GateOf(ctx, n, now.Change, 1)
			if err != nil || gate.Ran {
				t.Errorf("the gate of version 1 of the new change is %+v, %v; want none", gate, err)
			}
			reviews, err := f.svc.Reviews(ctx, n)
			if err != nil {
				t.Fatalf("Reviews: %v", err)
			}
			for _, r := range reviews {
				if r.Change == now.Change {
					t.Errorf("the new change has the review %+v, want none", r)
				}
			}
		})
	}
}

// logLine is the package text kept for the items that await an approval:
// three files that are no package afspec wrote, one of them not text.
var logLine = map[string][]byte{
	"prd.md":            []byte("# Log line\n\n## Intent\n\nLog one line.\n"),
	"requirements.json": []byte("{\"requirements\": [\"café\"]}"),
	"tasks.json":        {'{', '}', '\n', 0x00, 0xff, 0xfe},
}

// logLineDir is the directory of the package logLine.
const logLineDir = ".specs/13_log_line"

// awaiting creates an item that awaits the approval of its plan, with the
// kept package logLine, a fork whose branch holds it and a draft change.
func (f *fixture) awaiting(t *testing.T) (item.Item, change.Record) {
	t.Helper()
	it := f.in(t, item.StateAwaitingApproval)
	f.plans.keepFiles(it.Number, logLineDir, logLine)
	files := map[string]string{}
	for name, content := range logLine {
		files[logLineDir+"/"+name] = string(content)
	}
	return it, f.drafted(t, it.Number, files)
}

func TestRestoreFork_CommitsTheKeptPlanOfAnItemThatAwaitsItsApproval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// prepared is the function the service registered with the plan
	// service to prepare a plan's answer.
	prepared := func(t *testing.T, f *fixture) func(context.Context, int64) error {
		t.Helper()
		fn := f.plans.prepare(impl.PrepareName)
		if fn == nil {
			t.Fatalf("the service registered no function %q with the plan service", impl.PrepareName)
		}
		return fn
	}

	t.Run("an expired fork", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		it, rec := f.awaiting(t)
		n := it.Number
		old := f.held(t, rec.Change)
		f.hub.ExpireFork(t, rec.Fork)

		if err := prepared(t, f)(ctx, n); err != nil {
			t.Fatalf("the prepare function: %v", err)
		}
		now := f.record(t, n)
		fork := fmt.Sprintf("demo--i%d-2", n)
		if _, ok := f.hub.Fork(fork); !ok || now.Fork != fork {
			t.Fatalf("the item's fork is %q, want the second fork %s on the hub", now.Fork, fork)
		}
		listed, err := f.client.Tree(ctx, fork, now.Branch, logLineDir)
		if err != nil {
			t.Fatalf("listing %s on %s of %s: %v", logLineDir, now.Branch, fork, err)
		}
		got := map[string][]byte{}
		for _, e := range listed {
			if got[e.Name], err = f.client.File(ctx, fork, now.Branch, e.Path); err != nil {
				t.Fatalf("reading %s: %v", e.Path, err)
			}
		}
		if !reflect.DeepEqual(got, logLine) {
			t.Errorf("%s on %s of %s holds %q, want the kept files %q", logLineDir, now.Branch, fork, got, logLine)
		}
		sent := f.hub.Sent(http.MethodPost, "/scm/commits")
		if len(sent) != 1 {
			t.Fatalf("the hub saw %d commits, want 1", len(sent))
		}
		body := sent[0].JSON(t)
		message := fmt.Sprintf("plan for item %d", n)
		if body["message"] != message || body["base_ref"] != "main" || body["branch"] != now.Branch || len(body["operations"].([]any)) != len(logLine) {
			t.Errorf("the commit was sent as %v, want the message %q, the base main, the branch %s and %d operations", body, message, now.Branch, len(logLine))
		}
		created := f.held(t, now.Change)
		if now.Change == rec.Change || created.State != "draft" || created.Title != old.Title || created.Intent != old.Intent {
			t.Errorf("the item's change is %+v, want a new draft with the title %q and the intent %q", created, old.Title, old.Intent)
		}
		if state := f.get(t, n).State; state != item.StateAwaitingApproval {
			t.Errorf("the item is %s, want awaiting_approval", state)
		}
		if taken := f.plans.restored(n); taken != 1 {
			t.Errorf("the plan was told %d times to take the head of the restored branch, want once", taken)
		}
		text := fmt.Sprintf("fork expired: change demo#%d continues as demo#%d", rec.Change, now.Change)
		if restores := f.entries(t, n, "fork_restored"); len(restores) != 1 || restores[0].Text != text {
			t.Errorf("the thread's fork_restored entries are %+v, want one: %q", restores, text)
		}
	})

	t.Run("a fork the hub still has", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		it, rec := f.awaiting(t)
		entries, requests := len(f.all(t, it.Number)), len(f.hub.Requests())
		if err := prepared(t, f)(ctx, it.Number); err != nil {
			t.Fatalf("the prepare function: %v", err)
		}
		sent := f.hub.Requests()[requests:]
		if len(sent) != 1 || sent[0].Method != http.MethodGet || sent[0].Path != "/api/v1/workspaces/"+rec.Fork {
			t.Errorf("the hub saw %+v, want the one read of the fork %s", sent, rec.Fork)
		}
		if taken := f.plans.restored(it.Number); taken != 0 {
			t.Errorf("the plan was told %d times to take the head of a restored branch, want never", taken)
		}
		if now := f.record(t, it.Number); now != rec || len(f.all(t, it.Number)) != entries {
			t.Errorf("the item has the fork and change %+v and its thread %d entries, want %+v and %d", now, len(f.all(t, it.Number)), rec, entries)
		}
	})

	t.Run("a hub that refuses the new fork", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		it, rec := f.awaiting(t)
		f.hub.ExpireFork(t, rec.Fork)
		f.hub.SetError(hubtest.RouteCreateFork, &hubtest.ErrorAnswer{Status: http.StatusServiceUnavailable, Name: "unavailable", Message: "try again"})
		err := prepared(t, f)(ctx, it.Number)
		var he *hub.Error
		if !errors.As(err, &he) || he.Status != http.StatusServiceUnavailable {
			t.Fatalf("the prepare function returned %v, want the hub's 503", err)
		}
		if state := f.get(t, it.Number).State; state != item.StateAwaitingApproval || len(f.entries(t, it.Number, "fork_restored")) != 0 {
			t.Errorf("the item is %s with %d fork_restored entries, want awaiting_approval and none", state, len(f.entries(t, it.Number, "fork_restored")))
		}
	})
}

func TestRestoreFork_GoesOnWhereARestoreTheHubRefusedStopped(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// route is the call the hub refuses once; taken has the hub make
		// the call though its answer did not arrive, as for a daemon that
		// stopped before it recorded the call.
		route string
		taken bool
		// state is the item's state; step starts the restore with the
		// item's step, not with RestoreFork.
		state string
		step  bool
	}{
		{name: "the read of the earlier change", route: hubtest.RouteChange, state: item.StateReviewing},
		{name: "the fork's creation", route: hubtest.RouteCreateFork, state: item.StateReviewing},
		{name: "the branch's creation", route: hubtest.RouteCreateRef, state: item.StateReviewing},
		{name: "the change's opening", route: hubtest.RouteOpenChange, state: item.StateReviewing},
		{name: "the change's setting open", route: hubtest.RouteSetChange, state: item.StateReviewing},
		{name: "the fork's creation, in the step", route: hubtest.RouteCreateFork, state: item.StateImplementing, step: true},
		{name: "the plan's commit", route: hubtest.RouteCommit, state: item.StateAwaitingApproval},
		{name: "the plan's commit, made though its answer did not arrive", route: hubtest.RouteCommit, taken: true, state: item.StateAwaitingApproval},
		{name: "the opening of a plan's change", route: hubtest.RouteOpenChange, state: item.StateAwaitingApproval},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			var it item.Item
			var rec change.Record
			if tc.state == item.StateAwaitingApproval {
				it, rec = f.awaiting(t)
			} else {
				it, rec = f.forked(t, tc.state, 2)
			}
			n := it.Number
			f.hub.ExpireFork(t, rec.Fork)
			restore := func() error {
				if tc.step {
					return f.svc.Step(ctx, f.get(t, n))
				}
				return f.svc.RestoreFork(ctx, n)
			}

			f.hub.SetError(tc.route, &hubtest.ErrorAnswer{Status: http.StatusServiceUnavailable, Name: "unavailable", Message: "try again"})
			err := restore()
			var he *hub.Error
			if !errors.As(err, &he) || he.Status != http.StatusServiceUnavailable {
				t.Fatalf("the restore the hub refused returned %v, want the hub's 503", err)
			}
			if state := f.get(t, n).State; state != tc.state || len(f.entries(t, n, "fork_restored")) != 0 {
				t.Fatalf("after the refused restore the item is %s with %d fork_restored entries, want %s and none",
					state, len(f.entries(t, n, "fork_restored")), tc.state)
			}
			f.hub.SetError(tc.route, nil)
			if tc.taken {
				lost := f.record(t, n)
				files := map[string][]byte{}
				for name, content := range logLine {
					files[logLineDir+"/"+name] = content
				}
				if err := f.client.Commit(ctx, lost.Fork, lost.Branch, "main", fmt.Sprintf("plan for item %d", n), files); err != nil {
					t.Fatalf("committing the plan as the call whose answer was lost: %v", err)
				}
			}
			if err := restore(); err != nil {
				t.Fatalf("the restore after the hub answered again: %v", err)
			}
			// A further call finds the fork there.
			if err := f.svc.RestoreFork(ctx, n); err != nil {
				t.Fatalf("RestoreFork after the restore: %v", err)
			}

			now := f.record(t, n)
			fork := fmt.Sprintf("demo--i%d-2", n)
			if _, third := f.hub.Fork(fork[:len(fork)-1] + "3"); now.Fork != fork || f.created() != 2 || third {
				t.Errorf("the item's fork is %q and the hub created %d forks, want %s and one fork beside the first", now.Fork, f.created(), fork)
			}
			changes := f.hub.Changes("demo")
			if len(changes) != 2 || now.Change != changes[1].Number || changes[1].Version != 1 {
				t.Errorf("the hub holds the changes %+v and the item has %d, want the earlier one and one new one at version 1", changes, now.Change)
			}
			if restores := f.entries(t, n, "fork_restored"); len(restores) != 1 {
				t.Errorf("the thread's fork_restored entries are %v, want one", texts(restores))
			}
			accepted := func(suffix string) int {
				return len(slices.DeleteFunc(f.hub.Sent(http.MethodPost, suffix), func(r hubtest.Request) bool { return r.Status != http.StatusCreated }))
			}
			if tc.state == item.StateAwaitingApproval {
				if got := accepted("/scm/commits"); got != 1 {
					t.Errorf("the hub took %d commits of the plan, want 1", got)
				}
			} else if got := accepted("/scm/refs"); got != 1 {
				t.Errorf("the hub created %d branches, want 1", got)
			}
		})
	}
}
