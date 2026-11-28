package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	agentkit "github.com/agent-fox-dev/agentkit-go"
	"github.com/agent-fox-dev/agentkit-go/core"
	"github.com/agent-fox-dev/agentkit-go/tools"
	"github.com/agent-fox-dev/agentkit-go/workspace"

	"github.com/agent-fox-dev/nightshift/internal/gitclone"
)

// providerPrefixes are the names of the daemon's variables a reviewer's
// process gets: its provider's credential and endpoint are among them,
// and nothing else of the daemon's environment.
var providerPrefixes = []string{"ANTHROPIC_", "OPENROUTER_", "OLLAMA_"}

// providerVars are the variables of environ whose names begin with one of
// providerPrefixes.
func providerVars(environ []string) map[string]string {
	vars := map[string]string{}
	for _, kv := range environ {
		name, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		for _, prefix := range providerPrefixes {
			if strings.HasPrefix(name, prefix) {
				vars[name] = value
				break
			}
		}
	}
	return vars
}

// reviewTools are the tools a reviewer is offered: read_file and the six
// file navigation tools. A review reads; a reviewer that could write or
// run the code it reviews would be a second implementer.
func reviewTools() []string {
	return append([]string{"read_file"}, tools.FileNavigationTools()...)
}

// review runs a reviewer session: a clone of the fork at the commit, in a
// directory of the session's own, removed when the session ends, and the
// helper's review mode over it as the session user.
func (r *run) review(ctx context.Context) (outcome, reason string) {
	s := r.s
	dir := filepath.Join(s.itemDir(r.spec.Item), "review", r.id)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), endTimeout)
		defer cancel()
		if err := s.d.Users.RemoveAll(cleanup, dir); err != nil {
			fmt.Fprintf(s.d.Logger, "session %s: removing its clone: %v\n", r.id, err)
		}
	}()
	if r.spec.Commit == "" {
		return Failed, "the review names no commit"
	}
	if s.d.Git == nil {
		return Failed, "the service has no git runner"
	}
	fork, err := s.d.Hub.Workspace(ctx, r.spec.Fork)
	if err != nil {
		return Failed, r.reasonOf(err)
	}
	if fork.HubURL == nil {
		return Failed, fmt.Sprintf("the fork %s has no git URL", r.spec.Fork)
	}
	if err := gitclone.Sync(ctx, gitclone.Options{
		URL: *fork.HubURL, Token: r.token.Secret, Dir: dir, Commit: r.spec.Commit, Runner: s.d.Git, Timeout: gitTimeout,
	}); err != nil {
		return Failed, r.reasonOf(err)
	}
	p, err := s.d.Users.Start(ctx, Command{Dir: dir, Review: &Review{
		Provider: s.d.Roles.Reviewer.Provider, Model: r.model, Prompt: r.prompt, Vars: providerVars(s.d.Environ()),
	}})
	if err != nil {
		return Failed, r.reasonOf(err)
	}
	st, err := s.follow(p, r.id, secretForms(r.token.Secret), r.observe)
	if err != nil {
		return Failed, r.reasonOf(err)
	}
	r.usage = st.usage()
	if outcome, reason, ok := r.bounded(st); ok {
		return outcome, reason
	}
	switch {
	case st.result != nil && st.result.IsError:
		if line := r.reason(st.result.Result); line != "" {
			return Failed, line
		}
		return Failed, "the review reported an error"
	case st.result == nil && st.outcome.ExitCode != 0:
		return Failed, r.reason(failureOf(st.stderr, st.outcome.ExitCode))
	case st.result == nil:
		return Failed, "no verdict"
	}
	v, ok := ParseVerdict(st.result.Result)
	if !ok {
		return Failed, "no verdict"
	}
	r.res.Verdict = &v
	return r.accept(ctx)
}

// usageOf is a reviewer's usage in the shape of claude's stream, which
// the session reads for every role: cache writes count as cache creation.
func usageOf(u core.Usage) claudeUsage {
	return claudeUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		CacheCreationInputTokens: u.CacheWriteTokens, CacheReadInputTokens: u.CacheReadTokens}
}

// reviewLine is a line the review mode writes beside the agent's events:
// the usage so far after each turn, and the result at the end.
type reviewLine struct {
	Type    string       `json:"type"`
	IsError *bool        `json:"is_error,omitempty"`
	Result  *string      `json:"result,omitempty"`
	Usage   *claudeUsage `json:"usage,omitempty"`
}

// runReview is the helper's review mode. It runs the review's agent in the
// request's directory and writes each event of the run as one JSON line
// to stdout, after each turn a line {"type":"usage"} with the usage so
// far, and as its last line {"type":"result"} with is_error, the final
// text or the error, and the usage, as claude's stream ends. When rest,
// the helper's standard input, reaches its end, the run is cancelled, and
// the helper exits once it stopped or the grace has passed.
func runReview(req request, rest io.Reader, stdout, stderr io.Writer, grace time.Duration, client core.ProviderClient) int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan struct{})
	go func() {
		io.Copy(io.Discard, rest)
		close(ended)
		cancel()
	}()
	done := make(chan int, 1)
	go func() { done <- reviewAgent(ctx, req, stdout, client) }()
	select {
	case code := <-done:
		return code
	case <-ended:
	}
	select {
	case code := <-done:
		return code
	case <-time.After(grace):
		fmt.Fprintf(stderr, "%s: the review did not stop\n", HelperArg)
		return 1
	}
}

// reviewAgent builds the review's agent and runs it, writing its lines to
// out. Its exit code is 0 once the result line is written, 1 when the
// agent could not be built.
func reviewAgent(ctx context.Context, req request, out io.Writer, client core.ProviderClient) int {
	rv := req.Review
	write := func(v any) {
		data, err := json.Marshal(v)
		if err == nil {
			out.Write(append(data, '\n'))
		}
	}
	result := func(err error, text string, u core.Usage) {
		isError := err != nil
		if isError {
			text = err.Error()
		}
		usage := usageOf(u)
		write(reviewLine{Type: "result", IsError: &isError, Result: &text, Usage: &usage})
	}
	agent, err := newReviewAgent(req.Dir, rv, client)
	if err != nil {
		result(err, "", core.Usage{})
		return 1
	}
	stream, err := agent.Stream(ctx, rv.Prompt)
	if err != nil {
		result(err, "", core.Usage{})
		return 1
	}
	var used core.Usage
	for ev := range stream.Events() {
		line, err := core.MarshalEvent(ev, encodeMessage)
		if err != nil {
			line, _ = json.Marshal(map[string]string{"type": string(ev.EventType())})
		}
		out.Write(append(line, '\n'))
		if turn, ok := ev.(core.TurnEndEvent); ok {
			used = used.Add(turn.Usage)
			usage := usageOf(used)
			write(reviewLine{Type: "usage", Usage: &usage})
		}
	}
	res, err := stream.RunResult()
	result(err, res.FinalText(), used)
	return 0
}

// newReviewAgent is the review's agent: the provider and model the review
// names, the review tools over dir and no other, and the review's
// variables as the only source of the provider's credential.
func newReviewAgent(dir string, rv *Review, client core.ProviderClient) (*agentkit.Agent, error) {
	if dir == "" {
		return nil, errors.New("the review names no directory")
	}
	ws, err := workspace.Open(dir, workspace.Options{Ignore: workspace.NoGlobalExcludes()})
	if err != nil {
		return nil, err
	}
	all, err := tools.For(ws, tools.Options{DisableSpill: true})
	if err != nil {
		return nil, err
	}
	vars := rv.Vars
	return agentkit.New(agentkit.Config{
		Client: client, Provider: rv.Provider, Model: rv.Model,
		Getenv:  func(name string) string { return vars[name] },
		Toolset: agentkit.Toolset{Tools: all, Policy: core.ToolPolicy{ToolNames: reviewTools()}},
	})
}

// encodeMessage is the JSON of a message inside an event of the stream.
func encodeMessage(m core.Message) (json.RawMessage, error) {
	data, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}
