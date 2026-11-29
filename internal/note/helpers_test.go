package note_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/impl/impltest"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/note"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

const clientToken = "client-token"

// t0 is the time of the fixture's clock.
var t0 = time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)

// greeting is the package a spec item is imported from.
var greeting = impltest.Package{ID: "12", Name: "greeting"}

// clock is a time the test moves by hand.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// added is a call of AddFinding.
type added struct {
	n    int64
	text string
}

// revision is a call of ReviseWith.
type revision struct {
	n               int64
	comment, reason string
}

// planner records what the service asks of the planning, and answers
// AddFinding and ReviseWith with refuse and PendingFindings with pending.
type planner struct {
	mu      sync.Mutex
	added   []added
	revised []revision
	refuse  error
	pending int
}

func (p *planner) AddFinding(_ context.Context, n int64, text string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.added = append(p.added, added{n, text})
	return p.refuse
}

func (p *planner) PendingFindings(context.Context, int64) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pending, nil
}

func (p *planner) ReviseWith(_ context.Context, n int64, comment, reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.revised = append(p.revised, revision{n, comment, reason})
	return p.refuse
}

func (p *planner) setPending(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending = n
}

func (p *planner) calls() ([]added, []revision) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.added), slices.Clone(p.revised)
}

// trace is the calls of the implementer and the lander in their order,
// each with the number of notes stored when it was made.
type trace struct {
	mu     sync.Mutex
	lines  []string
	stored func() int
}

func (tr *trace) add(format string, args ...any) {
	line := fmt.Sprintf(format, args...) + fmt.Sprintf(" with %d stored", tr.stored())
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.lines = append(tr.lines, line)
}

func (tr *trace) calls() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return slices.Clone(tr.lines)
}

// rework is a call of Rework.
type rework struct {
	n        int64
	findings []impl.Finding
}

// implementer records the reworks the service asks for, by either
// method, answers them with refuse, and answers History with history. A
// ReworkUnlessLanding answers what lands answers, when it is set, which
// stands for an item that left its state meanwhile.
type implementer struct {
	mu      sync.Mutex
	reworks []rework
	refuse  error
	lands   func(n int64) error
	history map[int64][]string
	trace   *trace
}

func (m *implementer) Rework(_ context.Context, n int64, findings []impl.Finding) error {
	return m.record("Rework", n, findings, nil)
}

func (m *implementer) ReworkUnlessLanding(_ context.Context, n int64, findings []impl.Finding) error {
	m.mu.Lock()
	lands := m.lands
	m.mu.Unlock()
	return m.record("ReworkUnlessLanding", n, findings, lands)
}

// record traces and records the call method, and answers it.
func (m *implementer) record(method string, n int64, findings []impl.Finding, lands func(int64) error) error {
	var given []string
	for _, f := range findings {
		given = append(given, fmt.Sprintf("%s %s %q", f.ID, f.Source, f.Text))
	}
	m.trace.add("%s(%d, [%s])", method, n, strings.Join(given, ", "))
	if lands != nil {
		if err := lands(n); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reworks = append(m.reworks, rework{n, slices.Clone(findings)})
	return m.refuse
}

// setRefuse makes the reworks answer err.
func (m *implementer) setRefuse(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refuse = err
}

// setLands makes ReworkUnlessLanding answer what fn answers.
func (m *implementer) setLands(fn func(n int64) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lands = fn
}

func (m *implementer) History(_ context.Context, n int64) ([]impl.Answered, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []impl.Answered
	for _, id := range m.history[n] {
		out = append(out, impl.Answered{Finding: impl.Finding{ID: id, Source: impl.SourcePerson, Text: "t"}})
	}
	return out, nil
}

// given makes History of the item n answer the findings ids.
func (m *implementer) given(n int64, ids ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.history == nil {
		m.history = map[int64][]string{}
	}
	m.history[n] = ids
}

func (m *implementer) calls() []rework {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.reworks)
}

// lander counts the landings the service withdraws, and answers each
// with refuse.
type lander struct {
	withdrawn atomic.Int32
	refuse    error
	trace     *trace
}

func (l *lander) Withdraw(_ context.Context, n int64, summary string) error {
	l.withdrawn.Add(1)
	l.trace.add("Withdraw(%d, %q)", n, summary)
	return l.refuse
}

// hubState is a hub the test makes unavailable.
type hubState struct{ down atomic.Bool }

func (h *hubState) Available(hub.Credential) bool { return !h.down.Load() }

// fixture is a note service over a copy of the store template, with a
// real item service and inbox over the workspace demo, an injected clock
// and recording stubs of the planner, the implementer and the lander,
// mounted on an API server.
type fixture struct {
	clock       *clock
	path        string
	store       *store.Store
	log         *event.Log
	inbox       *inbox.Inbox
	items       *item.Service
	svc         *note.Service
	srv         *api.Server
	planner     *planner
	implementer *implementer
	lander      *lander
	hub         *hubState
	trace       *trace
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	tr := &trace{}
	f := &fixture{clock: &clock{now: t0}, path: storetest.Path(t), planner: &planner{}, implementer: &implementer{trace: tr},
		lander: &lander{trace: tr}, hub: &hubState{}, trace: tr}
	tr.stored = func() int {
		var n int
		if err := f.store.DB().QueryRow(`SELECT count(*) FROM notes`).Scan(&n); err != nil {
			t.Errorf("counting the notes: %v", err)
		}
		return n
	}
	f.open(t)
	return f
}

// open opens the fixture's store file and builds the services over it,
// as a start of the daemon does.
func (f *fixture) open(t *testing.T) {
	t.Helper()
	st, err := store.Open(f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log, err := event.Open(st, f.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	ws := impltest.Registered{"demo"}
	f.store, f.log = st, log
	f.inbox = inbox.New(st, log, f.clock.Now, ws)
	// A spec item is imported from a tree of the test's own; the hub
	// client is asked nothing.
	f.items = item.New(st, f.inbox, log, ws, f.clock.Now, io.Discard, item.WithHub(hub.New("http://127.0.0.1:1", "w", "a")),
		item.WithCheckout(func(context.Context, string) (string, error) {
			root := t.TempDir()
			for name, content := range greeting.Files(t) {
				path := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					return "", err
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					return "", err
				}
			}
			return root, nil
		}))
	// The kind test stands for any kind, plan and approval for the kinds
	// of the planning and the landing.
	for _, kind := range []string{"test", "plan", "approval"} {
		if err := f.inbox.RegisterKind(inbox.Kind{Name: kind, Options: []inbox.Option{{Key: "yes", Does: "goes on"}}}); err != nil {
			t.Fatal(err)
		}
	}
	f.svc = note.New(note.Config{
		Store: st, Log: log, Items: f.items, Inbox: f.inbox, Hub: f.hub,
		Planner: f.planner, Implementer: f.implementer, Lander: f.lander, Clock: f.clock.Now, Logger: io.Discard,
	})
	f.srv = api.New(clientToken, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	f.svc.Mount(f.srv)
}

// walks are the allowed moves that take a new item to each state.
var walks = map[string][]string{
	item.StateNew:              nil,
	item.StatePlanning:         {item.StatePlanning},
	item.StateAwaitingApproval: {item.StatePlanning, item.StateAwaitingApproval},
	item.StateReady:            {item.StateReady},
	item.StateImplementing:     {item.StateReady, item.StateImplementing},
	item.StateReviewing:        {item.StateReady, item.StateImplementing, item.StateReviewing},
	item.StateLanding:          {item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding},
	item.StateVerifying: {item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding,
		item.StateVerifying},
	item.StatePublishing: {item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding,
		item.StateVerifying, item.StatePublishing},
	item.StateDone: {item.StateReady, item.StateImplementing, item.StateReviewing, item.StateLanding,
		item.StateVerifying, item.StatePublishing, item.StateDone},
	item.StateAbandoned: {item.StateAbandoned},
}

// in creates a text item in the workspace demo and walks it to state.
func (f *fixture) in(t *testing.T, state string) item.Item {
	t.Helper()
	ctx := context.Background()
	it, err := f.items.Create(ctx, item.NewItem{Workspace: "demo", Text: "an item in " + state})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	steps, ok := walks[state]
	if !ok {
		t.Fatalf("no walk to the state %q", state)
	}
	for _, to := range steps {
		if it, err = f.items.Transition(ctx, it.Number, to, ""); err != nil {
			t.Fatalf("walking item %d to %s: Transition(%s): %v", it.Number, state, to, err)
		}
	}
	return it
}

// spec imports the item of kind spec from the package greeting; it is new.
func (f *fixture) spec(t *testing.T) item.Item {
	t.Helper()
	it, err := f.items.ImportSpec(context.Background(), "demo", greeting.ID)
	if err != nil {
		t.Fatalf("ImportSpec: %v", err)
	}
	return it
}

// add adds the note text to the item n.
func (f *fixture) add(t *testing.T, n int64, text string) note.Note {
	t.Helper()
	nt, err := f.svc.Add(context.Background(), n, text)
	if err != nil {
		t.Fatalf("Add(%d, %q): %v", n, text, err)
	}
	return nt
}

// pending is the texts of the pending notes of the item n.
func (f *fixture) pending(t *testing.T, n int64) []string {
	t.Helper()
	notes, err := f.svc.Pending(context.Background(), n)
	if err != nil {
		t.Fatalf("Pending(%d): %v", n, err)
	}
	texts := []string{}
	for _, nt := range notes {
		texts = append(texts, nt.Text)
	}
	return texts
}

// notes is every note of the item n.
func (f *fixture) notes(t *testing.T, n int64) []note.Note {
	t.Helper()
	notes, err := f.svc.Notes(context.Background(), n)
	if err != nil {
		t.Fatalf("Notes(%d): %v", n, err)
	}
	return notes
}

// openDecision opens a decision of the kind test on the thread th.
func (f *fixture) openDecision(t *testing.T, th int64) inbox.Decision {
	t.Helper()
	return f.openKind(t, th, "test")
}

// openKind opens a decision of the kind kind on the thread th.
func (f *fixture) openKind(t *testing.T, th int64, kind string) inbox.Decision {
	t.Helper()
	d, err := f.inbox.Open(context.Background(), inbox.OpenRequest{Kind: kind, Thread: th, Question: "go on?", Recommended: "yes"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return d
}

// entries is the entries of the thread th.
func (f *fixture) entries(t *testing.T, th int64) []inbox.Entry {
	t.Helper()
	entries, err := f.inbox.Entries(context.Background(), th)
	if err != nil {
		t.Fatalf("Entries(%d): %v", th, err)
	}
	return entries
}

// lastEntry is the newest entry of the thread th as "<kind> <text>".
func (f *fixture) lastEntry(t *testing.T, th int64) string {
	t.Helper()
	entries := f.entries(t, th)
	if len(entries) == 0 {
		t.Fatalf("thread %d has no entry", th)
	}
	e := entries[len(entries)-1]
	return e.Kind + " " + e.Text
}

// read marks the thread th read.
func (f *fixture) read(t *testing.T, th int64) {
	t.Helper()
	if _, err := f.inbox.MarkRead(context.Background(), th); err != nil {
		t.Fatalf("MarkRead(%d): %v", th, err)
	}
}

// unread is whether the thread th is marked unread.
func (f *fixture) unread(t *testing.T, th int64) bool {
	t.Helper()
	thread, err := f.inbox.Thread(context.Background(), th)
	if err != nil {
		t.Fatalf("Thread(%d): %v", th, err)
	}
	return thread.Unread
}

// ended is the event session.ended of the session id of the item n.
func ended(t *testing.T, id string, n int64, role, outcome string) event.Event {
	t.Helper()
	data, err := json.Marshal(map[string]any{"session": id, "item": n, "workspace": "demo", "role": role, "model": "m",
		"step": "s", "outcome": outcome, "reason": "", "tokens": 10})
	if err != nil {
		t.Fatal(err)
	}
	return event.Event{Seq: 1, Time: t0, Type: "session.ended", Data: data}
}

// updated is the event item.updated of the item it.
func updated(t *testing.T, it item.Item) event.Event {
	t.Helper()
	data, err := json.Marshal(map[string]any{"item": it.Number, "workspace": it.Workspace, "state": it.State})
	if err != nil {
		t.Fatal(err)
	}
	return event.Event{Seq: 1, Time: t0, Type: "item.updated", Data: data}
}

// answer is the API's answer: its status and its JSON body.
type answer struct {
	status int
	body   map[string]any
	raw    string
}

// post sends body to the path as an authenticated client does.
func (f *fixture) post(t *testing.T, path, body string) answer {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	a := answer{status: rec.Code, raw: rec.Body.String()}
	if strings.TrimSpace(a.raw) != "" {
		if err := json.Unmarshal(rec.Body.Bytes(), &a.body); err != nil {
			t.Fatalf("POST %s answered %d with %q, not a JSON object", path, rec.Code, a.raw)
		}
	}
	return a
}
