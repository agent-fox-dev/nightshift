package sessiontest

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/agent-fox-dev/agentkit-go/core"
	"github.com/agent-fox-dev/agentkit-go/provider/faux"
)

// FauxEnv names, in the helper's environment, the directory of the Faux
// its reviews run on.
const FauxEnv = "NIGHTSHIFT_TEST_FAUX"

// Faux is a scripted provider for the reviews of a test. The helper, a
// process of its own, reads the script from the Faux's directory when it
// starts and records there every request the review made.
type Faux struct {
	dir string
}

// Turn is one scripted assistant turn: a text, or a call of one tool, with
// the usage the turn reports.
type Turn struct {
	Text     string     `json:"text,omitempty"`
	ToolCall *ToolCall  `json:"tool_call,omitempty"`
	Usage    core.Usage `json:"usage"`
}

// ToolCall is a turn's call of the tool Name with the JSON object Args.
type ToolCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Args string `json:"args"`
}

// Request is what a review asked the provider: the messages it sent and
// the names of the tools it offered.
type Request struct {
	Messages []Message `json:"messages"`
	Tools    []string  `json:"tools"`
}

// Message is one message of a request, its role and its text.
type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// Users is the texts of the request's user messages.
func (r Request) Users() []string {
	var out []string
	for _, m := range r.Messages {
		if m.Role == string(core.RoleUser) {
			out = append(out, m.Text)
		}
	}
	return out
}

// NewFaux makes a Faux in a directory of the test's own, with an empty
// script.
func NewFaux(t testing.TB) *Faux {
	t.Helper()
	f := &Faux{dir: t.TempDir()}
	f.Script(t)
	return f
}

// Env is the variable that gives a helper this Faux.
func (f *Faux) Env() string { return FauxEnv + "=" + f.dir }

// Script sets the turns the next reviews answer with, each review from
// the first turn on.
func (f *Faux) Script(t testing.TB, turns ...Turn) {
	t.Helper()
	data, err := json.Marshal(turns)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "script.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Requests is every request the reviews made, in order.
func (f *Faux) Requests(t testing.TB) []Request {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "requests.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []Request
	for line := range strings.Lines(string(data)) {
		var r Request
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("request %q: %v", line, err)
		}
		out = append(out, r)
	}
	return out
}

// fauxClient is the provider of a helper: the script of the Faux in dir,
// recording each request.
func fauxClient(dir string) (core.ProviderClient, error) {
	data, err := os.ReadFile(filepath.Join(dir, "script.json"))
	if err != nil {
		return nil, err
	}
	var turns []Turn
	if err := json.Unmarshal(data, &turns); err != nil {
		return nil, err
	}
	scripted := make([]faux.Turn, len(turns))
	for i, turn := range turns {
		if turn.ToolCall != nil {
			scripted[i] = faux.ToolCall(turn.ToolCall.ID, turn.ToolCall.Name, turn.ToolCall.Args)
		} else {
			scripted[i] = faux.Text(turn.Text)
		}
		scripted[i].Usage = turn.Usage
	}
	return &recorder{p: faux.New(scripted...), path: filepath.Join(dir, "requests.jsonl")}, nil
}

// recorder appends each request to a file before the provider answers it.
type recorder struct {
	p    *faux.Provider
	path string
	mu   sync.Mutex
}

func (r *recorder) Stream(ctx context.Context, req core.Request) (<-chan core.StreamEvent, error) {
	rec := Request{Messages: []Message{}, Tools: []string{}}
	for _, m := range append(append(core.Messages{}, req.Prefix...), req.Messages...) {
		switch m := m.(type) {
		case core.UserMessage:
			rec.Messages = append(rec.Messages, Message{string(m.Role()), m.Content.Text()})
		case core.AssistantMessage:
			rec.Messages = append(rec.Messages, Message{string(m.Role()), m.Content.Text()})
		case core.ToolResultMessage:
			rec.Messages = append(rec.Messages, Message{string(m.Role()), m.Content.Text()})
		}
	}
	for _, tool := range req.Tools {
		rec.Tools = append(rec.Tools, tool.Name)
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	f, err := os.OpenFile(r.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err == nil {
		_, err = f.Write(append(line, '\n'))
		f.Close()
	}
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return r.p.Stream(ctx, req)
}
