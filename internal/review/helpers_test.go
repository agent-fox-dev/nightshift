package review_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/gate/gatetest"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/hubtest"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
	"github.com/agent-fox-dev/nightshift/internal/review"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

// packageDir is the directory of the package the fixtures' items
// implement, and gateSummary what the fake speca says of its gate.
const (
	packageDir  = ".specs/12_greeting"
	gateSummary = "speca: 12_greeting full gate pass"
)

// greeting is the greeting package with every task done, whose task
// touches api.
var greeting = impltest.Package{ID: "12", Name: "greeting"}.Touching("api").Finished()

// keptPlans stands in for the plan service: every item's kept package is
// the greeting package.
type keptPlans struct{}

func (keptPlans) Kept(context.Context, int64) (plan.Package, error) {
	return plan.Package{Number: "12", Dir: packageDir}, nil
}

// RegisterPrepare takes the function a plan's answer is prepared with,
// which no test of the review calls.
func (keptPlans) RegisterPrepare(string, func(context.Context, int64) error) {}

// TakeRestored is what a restore of an awaiting item's fork tells the
// plan, which no test of the review reaches.
func (keptPlans) TakeRestored(context.Context, int64) error { return nil }

// fixture is a review service over the real impl service, item service,
// inbox, event log, change service and a copy of the store template,
// against a fake hub that holds the workspace demo, with a stub scheduler
// whose sessions a test scripts. The gate of the impl service runs a fake
// speca that passes.
type fixture struct {
	hub      *hubtest.Hub
	client   *hub.Client
	inbox    *inbox.Inbox
	items    *item.Service
	changes  *change.Service
	sessions *impltest.Scheduler
	impl     *impl.Service
	svc      *review.Service
	approver string
	// borne is how many requests bore the approver token when the
	// fixture was made: the reads of the token itself.
	borne int
	// pushes counts the versions the fixture pushed, so that each differs.
	pushes int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	h := hubtest.New(t)
	worker, approver := h.GoodTokens()
	f := &fixture{hub: h, client: hub.New(h.URL(), worker, approver), sessions: &impltest.Scheduler{}, approver: approver}
	h.AddWorkspace(t, hubtest.Workspace{Slug: "demo"})
	st := storetest.Open(t)
	log, err := event.Open(st, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	ws := impltest.Registered{"demo"}
	f.inbox = inbox.New(st, log, time.Now, ws)
	f.items = item.New(st, f.inbox, log, ws, time.Now, os.Stderr, item.WithHub(f.client))
	f.changes = change.New(st, log, f.client, f.items, f.inbox)
	f.changes.RegisterWith(f.items)
	speca := gatetest.WriteSpeca(t, t.TempDir())
	speca.Print(t, gatetest.Pass(gateSummary))
	f.impl = impl.New(impl.Config{
		Store: st, Log: log, Hub: f.client, Items: f.items, Inbox: f.inbox, Changes: f.changes,
		Plans: keptPlans{}, Sessions: f.sessions, Runner: speca.Runner(t), SessionsDir: t.TempDir(),
		GateTimeout: 30 * time.Minute,
	})
	if err := f.impl.RegisterDecisions(); err != nil {
		t.Fatalf("the implementation's RegisterDecisions: %v", err)
	}
	f.svc = review.New(review.Config{Hub: f.client, Items: f.items, Inbox: f.inbox, Changes: f.changes, Impl: f.impl, Sessions: f.sessions})
	if err := f.svc.RegisterDecisions(); err != nil {
		t.Fatalf("RegisterDecisions: %v", err)
	}
	f.borne = len(h.Bearing(approver))
	return f
}

// get is the item n as it is stored now.
func (f *fixture) get(t *testing.T, n int64) item.Item {
	t.Helper()
	it, err := f.items.Get(context.Background(), n)
	if err != nil {
		t.Fatalf("Get(%d): %v", n, err)
	}
	return it
}

// move moves the item n to the state to.
func (f *fixture) move(t *testing.T, n int64, to string) {
	t.Helper()
	if _, err := f.items.Transition(context.Background(), n, to, ""); err != nil {
		t.Fatalf("moving item %d to %s: %v", n, to, err)
	}
}

// push commits the finished package and a handler of its own to the
// branch of the change rec names, which is a new version of it, and
// returns its head.
func (f *fixture) push(t *testing.T, rec change.Record) string {
	t.Helper()
	files := greeting.Files(t)
	f.pushes++
	tree := map[string]string{"api/greet.go": fmt.Sprintf("package api\n\n// Greeting is what a person is greeted with.\nconst Greeting = \"hello %d\"\n", f.pushes)}
	for name, content := range files {
		tree[name] = content
	}
	return f.hub.Repository("acme", rec.Fork).AddCommitTo(t, rec.Branch, tree, fmt.Sprintf("Say hello %d", f.pushes))
}

// reviewing gives an item its fork and its change, whose version 2 holds
// the finished package and a handler, and steps it as an implementing
// item until that version passed its gate: the item is reviewing.
func (f *fixture) reviewing(t *testing.T) (item.Item, change.Record) {
	t.Helper()
	ctx := context.Background()
	it, err := f.items.Create(ctx, item.NewItem{Workspace: "demo", Text: "Greet the person"})
	if err != nil {
		t.Fatalf("creating an item: %v", err)
	}
	n := it.Number
	rec, err := f.changes.EnsureFork(ctx, n)
	if err != nil {
		t.Fatalf("EnsureFork(%d): %v", n, err)
	}
	files := greeting.Files(t)
	f.hub.Repository("acme", rec.Fork).AddCommitTo(t, rec.Branch, files, "Plan the item")
	if rec, err = f.changes.OpenDraft(ctx, n, "Greet the person", "Greet the person.", ""); err != nil {
		t.Fatalf("OpenDraft(%d): %v", n, err)
	}
	f.push(t, rec)
	f.move(t, n, item.StateReady)
	f.move(t, n, item.StateImplementing)
	f.step(t, n)
	if it = f.get(t, n); it.State != item.StateReviewing {
		t.Fatalf("the item is %s after the gate of version 2, want it reviewing", it.State)
	}
	return it, rec
}

// step calls the step of the item n as it is now: the review's for an
// item that is reviewing, the implementation's otherwise.
func (f *fixture) step(t *testing.T, n int64) {
	t.Helper()
	it := f.get(t, n)
	step := f.impl.Step
	if it.State == item.StateReviewing {
		step = f.svc.Step
	}
	if err := step(context.Background(), it); err != nil {
		t.Fatalf("the step of item %d, which is %s: %v", n, it.State, err)
	}
}

// verdict scripts the next session as a reviewer's that completes with
// the verdict v and its findings.
func (f *fixture) verdict(v string, findings ...session.Finding) {
	f.sessions.Then(func(sched.Request) (session.RunResult, error) {
		return session.RunResult{ID: "s-review", Outcome: session.Completed, Verdict: &session.Verdict{Verdict: v, Findings: findings}}, nil
	})
}

// objected has the reviewer object to the current version of the
// reviewing item n with findings, and its implementer rework them: the
// rework pushes a version, answers every finding it was given with action
// and text, and the version passes its gate, so that the item is
// reviewing again.
func (f *fixture) objected(t *testing.T, n int64, rec change.Record, action, text string, findings ...session.Finding) {
	t.Helper()
	f.verdict(session.VerdictObject, findings...)
	f.step(t, n)
	f.reworked(t, n, rec, action, text)
}

// reworked steps the implementing item n through a rework that pushes a
// version and answers every finding it was given with action and text,
// and through the gate of that version: the item is reviewing again.
func (f *fixture) reworked(t *testing.T, n int64, rec change.Record, action, text string) {
	t.Helper()
	f.sessions.Then(func(req sched.Request) (session.RunResult, error) {
		var given []impl.Finding
		if err := json.Unmarshal([]byte(req.Inputs["findings"]), &given); err != nil {
			return session.RunResult{}, fmt.Errorf("the findings file of the rework: %w", err)
		}
		replies := []map[string]string{}
		for _, g := range given {
			replies = append(replies, map[string]string{"id": g.ID, "action": action, "text": text})
		}
		result, err := json.Marshal(map[string]any{"replies": replies})
		f.push(t, rec)
		return session.RunResult{ID: "s-rework", Outcome: session.Completed, ResultFile: result}, err
	})
	if state := f.get(t, n).State; state != item.StateImplementing {
		t.Fatalf("the item is %s after the objection, want it implementing", state)
	}
	f.step(t, n)
	if state := f.get(t, n).State; state != item.StateReviewing {
		t.Fatalf("the item is %s after its rework and the gate, want it reviewing", state)
	}
}

// disagreed takes a reviewing item through two objections, each reworked,
// and a third to version 4, and returns it with its change and the
// decision the third opened.
func (f *fixture) disagreed(t *testing.T) (item.Item, change.Record, inbox.Decision) {
	t.Helper()
	it, rec := f.reviewing(t)
	n := it.Number
	f.objected(t, n, rec, "declined", "it is named", session.Finding{Text: "name the handler", File: "api/greet.go", Line: 3})
	f.objected(t, n, rec, "fixed", "renamed", session.Finding{Text: "the criterion is not met", Criterion: "REQ-1.1"})
	f.verdict(session.VerdictObject, session.Finding{Text: "still wrong", File: "a.go", Line: 1})
	f.step(t, n)
	open := f.decisions(t, n)
	if len(open) != 1 || open[0].Kind != review.KindDisagreement {
		t.Fatalf("the open decisions after the third objection are %+v, want one of the kind %s", open, review.KindDisagreement)
	}
	return f.get(t, n), rec, open[0]
}

// decisions is the open decisions of the item n.
func (f *fixture) decisions(t *testing.T, n int64) []inbox.Decision {
	t.Helper()
	open, err := f.inbox.OpenDecisions(context.Background(), n)
	if err != nil {
		t.Fatalf("OpenDecisions(%d): %v", n, err)
	}
	return open
}

// answer answers the decision d with option, has the inbox carry the
// answer out, and returns the decision with its answer.
func (f *fixture) answer(t *testing.T, d inbox.Decision, option string) inbox.Decision {
	t.Helper()
	ctx := context.Background()
	if _, err := f.inbox.Answer(ctx, d.ID, inbox.Answer{Option: option}); err != nil {
		t.Fatalf("answering the decision %d with %s: %v", d.ID, option, err)
	}
	if err := f.inbox.Dispatch(ctx); err != nil {
		t.Fatalf("carrying out the answer %s of the decision %d: %v", option, d.ID, err)
	}
	answered, err := f.inbox.Decision(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	return answered
}

// waiting is the findings that wait for the item n.
func (f *fixture) waiting(t *testing.T, n int64) []impl.Finding {
	t.Helper()
	w, err := f.impl.Waiting(context.Background(), n)
	if err != nil {
		t.Fatalf("Waiting(%d): %v", n, err)
	}
	return w
}

// entries is the texts of the entries of the kind kind of item n's
// thread, in order.
func (f *fixture) entries(t *testing.T, n int64, kind string) []string {
	t.Helper()
	all, err := f.inbox.Entries(context.Background(), f.get(t, n).Thread)
	if err != nil {
		t.Fatalf("Entries of item %d: %v", n, err)
	}
	var out []string
	for _, e := range all {
		if e.Kind == kind {
			out = append(out, e.Text)
		}
	}
	return out
}

// last is the last of texts, empty for none.
func last(texts []string) string {
	if len(texts) == 0 {
		return ""
	}
	return texts[len(texts)-1]
}

// reviews is the results the hub holds of the review's check for the
// change rec names, by version.
func (f *fixture) reviews(rec change.Record) map[int]hubtest.Check {
	out := map[int]hubtest.Check{}
	for _, c := range f.hub.Checks(rec.Workspace, rec.Change) {
		if c.Name == review.CheckName {
			out[c.Version] = c
		}
	}
	return out
}

// approvedNothing fails the test when the hub was sent an approval, or a
// request with the approver token since the fixture was made.
func (f *fixture) approvedNothing(t *testing.T) {
	t.Helper()
	if sent := f.hub.Sent(http.MethodPost, "/approvals"); len(sent) != 0 {
		t.Errorf("the hub was sent %d approvals, want none: a reviewer's verdict is a check", len(sent))
	}
	if borne := len(f.hub.Bearing(f.approver)); borne != f.borne {
		t.Errorf("%d requests bore the approver token after the review, want the %d of before it", borne, f.borne)
	}
}
