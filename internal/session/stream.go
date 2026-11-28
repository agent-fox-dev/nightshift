package session

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// streamRetention is how long the streams of a session are kept after it
// ended.
const streamRetention = 30 * 24 * time.Hour

// stderrKept is how much of a session's standard error is kept for its
// reason; all of it goes to the file.
const stderrKept = 64 << 10

// streamPath is the file of the session id's standard output.
func (s *Service) streamPath(id string) string { return filepath.Join(s.d.Streams, id+".jsonl") }

// stderrPath is the file of the session id's standard error.
func (s *Service) stderrPath(id string) string { return filepath.Join(s.d.Streams, id+".stderr") }

// claudeUsage is the usage member of claude's stream events. Its fields
// are where claude -p is assumed to report tokens, which its documentation
// does not state; this is the one place that assumption lives.
type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

func (u claudeUsage) usage() Usage {
	return Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		CacheCreationTokens: u.CacheCreationInputTokens, CacheReadTokens: u.CacheReadInputTokens}
}

// streamEvent is the part of an event of a session's stream that is
// read: an assistant event's message and its usage, the result event, and
// the usage so far a review reports after each turn.
type streamEvent struct {
	Type    string `json:"type"`
	Message struct {
		ID    string       `json:"id"`
		Usage *claudeUsage `json:"usage"`
	} `json:"message"`
	IsError bool         `json:"is_error"`
	Result  string       `json:"result"`
	Usage   *claudeUsage `json:"usage"`
}

// streamState is what a session's output said.
type streamState struct {
	outcome Outcome
	// result is the last result event, nil when there was none.
	result *streamEvent
	// messages is the usage of each assistant message, by id: claude
	// repeats a message's usage with each of its content blocks.
	messages map[string]Usage
	// total is the last usage so far a review reported.
	total  Usage
	stderr []byte
	// limited is set once the count reached the token limit, which
	// limitUsage is the count at; stalled once the stall time ran out.
	limited    bool
	limitUsage Usage
	stalled    bool
}

// usage is the session's tokens: the assistant messages' summed, replaced
// by a review's usage so far or the result event's totals when those are
// greater.
func (st *streamState) usage() Usage {
	var sum Usage
	for _, u := range st.messages {
		sum.InputTokens += u.InputTokens
		sum.OutputTokens += u.OutputTokens
		sum.CacheCreationTokens += u.CacheCreationTokens
		sum.CacheReadTokens += u.CacheReadTokens
	}
	if st.total.Tokens() > sum.Tokens() {
		sum = st.total
	}
	if st.result != nil && st.result.Usage != nil {
		if total := st.result.Usage.usage(); total.Tokens() > sum.Tokens() {
			return total
		}
	}
	return sum
}

// take reads one line of the stream.
func (st *streamState) take(line []byte) {
	var ev streamEvent
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	switch ev.Type {
	case "assistant":
		if ev.Message.Usage != nil {
			st.messages[ev.Message.ID] = ev.Message.Usage.usage()
		}
	case "result":
		st.result = &ev
	case "usage":
		if ev.Usage != nil {
			st.total = ev.Usage.usage()
		}
	}
}

// follow appends every line of p's standard output to the session's
// stream as it arrives and its standard error to the file beside it, and
// returns, once p has ended, what the output said. It ends p when it
// writes nothing for the stall time, or when its count reaches the token
// limit. observe is given the session's count after every line of its
// standard output, from one goroutine.
func (s *Service) follow(p *Process, id string, observe func(Usage)) (*streamState, error) {
	defer p.Stdout().Close()
	defer p.Stderr().Close()
	st := &streamState{messages: map[string]Usage{}}
	if err := os.MkdirAll(s.d.Streams, 0o700); err != nil {
		p.End()
		p.Wait()
		return nil, err
	}
	stream, err := os.OpenFile(s.streamPath(id), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		p.End()
		p.Wait()
		return nil, err
	}
	defer stream.Close()
	errFile, err := os.OpenFile(s.stderrPath(id), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		p.End()
		p.Wait()
		return nil, err
	}
	defer errFile.Close()

	var mu sync.Mutex
	var reading sync.WaitGroup
	stall := watchStall(s.d.Stall, p.End)
	reading.Go(func() {
		in := bufio.NewReader(p.Stdout())
		for {
			line, err := in.ReadBytes('\n')
			if len(line) > 0 {
				stall.touch()
				if line[len(line)-1] != '\n' {
					line = append(line, '\n')
				}
				stream.Write(line)
				mu.Lock()
				st.take(line)
				over := st.overLimit(s.d.MaxTokens)
				u := st.usage()
				mu.Unlock()
				observe(u)
				if over {
					p.End()
				}
			}
			if err != nil {
				return
			}
		}
	})
	reading.Go(func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := p.Stderr().Read(buf)
			if n > 0 {
				stall.touch()
				errFile.Write(buf[:n])
				mu.Lock()
				if keep := stderrKept - len(st.stderr); keep > 0 {
					st.stderr = append(st.stderr, buf[:min(n, keep)]...)
				}
				mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	})
	outcome, err := p.Wait()
	st.stalled = stall.stop()
	read := make(chan struct{})
	go func() {
		reading.Wait()
		close(read)
	}()
	select {
	case <-read:
	case <-time.After(readDelay):
		// A process that left the session's group still holds the output.
	}
	p.Stdout().Close()
	p.Stderr().Close()
	<-read
	if err != nil {
		return nil, err
	}
	st.outcome = outcome
	return st, nil
}

// PruneStreams removes the two files of every session that ended more
// than 30 days ago; the session's row stays, marked as without stream.
func (s *Service) PruneStreams(ctx context.Context) error {
	cutoff := s.now().Add(-streamRetention).UnixNano()
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM sessions
		WHERE stream_removed = 0 AND ended_at IS NOT NULL AND ended_at < ?`, cutoff)
	if err != nil {
		return fmt.Errorf("pruning the streams: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("pruning the streams: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("pruning the streams: %w", err)
	}
	for _, id := range ids {
		for _, path := range []string{s.streamPath(id), s.stderrPath(id)} {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("pruning the streams: %w", err)
			}
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET stream_removed = 1 WHERE id = ?`, id); err != nil {
			return fmt.Errorf("pruning the streams: %w", err)
		}
	}
	return nil
}

// openStream opens the stream of the session id for reading. It reports
// whether the store knows the session and whether its stream was removed;
// a known session whose stream was never written reads empty.
func (s *Service) openStream(ctx context.Context, id string) (io.ReadCloser, bool, bool, error) {
	var removed bool
	err := s.db.QueryRowContext(ctx, `SELECT stream_removed FROM sessions WHERE id = ?`, id).Scan(&removed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, false, nil
	}
	if err != nil {
		return nil, false, false, err
	}
	if removed {
		return nil, true, true, nil
	}
	f, err := os.Open(s.streamPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return io.NopCloser(strings.NewReader("")), true, false, nil
	}
	if err != nil {
		return nil, true, false, err
	}
	return f, true, false, nil
}
