package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/api"
	"github.com/agent-fox-dev/nightshift/internal/cli"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/store/storetest"
)

// watchTimeout bounds how long a test waits for what watch does next.
const watchTimeout = 5 * time.Second

// syncBuffer is a buffer a command writes to while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// eventually fails the test unless cond holds within watchTimeout.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(watchTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// watching is a run of nightshift watch in the background.
type watching struct {
	stdout, stderr *syncBuffer
	interrupt      chan struct{}
	done           chan int
}

func startWatch(c *client, args ...string) *watching {
	w := &watching{stdout: &syncBuffer{}, stderr: &syncBuffer{}, interrupt: make(chan struct{}), done: make(chan int, 1)}
	go func() {
		w.done <- cli.Run(append([]string{"watch"}, args...), cli.Env{
			Home:      c.home,
			Getenv:    func(string) string { return "" },
			Stdout:    w.stdout,
			Stderr:    w.stderr,
			Interrupt: w.interrupt,
		})
	}()
	return w
}

// exit waits for watch to return and gives its exit code.
func (w *watching) exit(t *testing.T) int {
	t.Helper()
	select {
	case code := <-w.done:
		return code
	case <-time.After(watchTimeout):
		t.Fatalf("watch did not return within %v; stdout %q, stderr %q", watchTimeout, w.stdout, w.stderr)
		return 0
	}
}

func (w *watching) lines() []string {
	out := w.stdout.String()
	if out == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(out, "\n"), "\n")
}

// streamServer is the API's event stream over a real event log, whose
// first stream the test can end from the server's side, as the daemon
// does for a client that fell behind.
type streamServer struct {
	addr string
	log  *event.Log

	mu sync.Mutex
	// cursors are the Last-Event-ID of each request, "none" without one.
	cursors []string
	drop    context.CancelFunc
}

func newStreamServer(t *testing.T, token string) *streamServer {
	t.Helper()
	at := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	l, err := event.Open(storetest.Open(t), func() time.Time { return at })
	if err != nil {
		t.Fatalf("event.Open: %v", err)
	}
	s := &streamServer{log: l}
	a := api.New(token, api.HubReporterFunc(func() api.HubState { return api.HubState{} }))
	streams, stop := context.WithCancel(context.Background())
	a.HandleEvents(streams, l)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		cursor := "none"
		if v := r.Header.Values("Last-Event-ID"); len(v) > 0 {
			cursor = v[0]
		}
		s.cursors = append(s.cursors, cursor)
		if len(s.cursors) == 1 {
			ctx, cancel := context.WithCancel(r.Context())
			s.drop, r = cancel, r.WithContext(ctx)
		}
		s.mu.Unlock()
		a.ServeHTTP(w, r)
	}))
	// Cleanups run last first: the streams end before Close waits for them.
	t.Cleanup(srv.Close)
	t.Cleanup(stop)
	s.addr = strings.TrimPrefix(srv.URL, "http://")
	return s
}

func (s *streamServer) seenCursors() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.cursors)
}

func (s *streamServer) dropFirst() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop()
}

func (s *streamServer) append(t *testing.T, typ string, data any) {
	t.Helper()
	if _, err := s.log.Append(context.Background(), typ, data); err != nil {
		t.Fatalf("Append: %v", err)
	}
}

func TestWatch_PrintsEachEventOnceAcrossAReconnect(t *testing.T) {
	t.Parallel()
	want := []string{
		`1 2026-11-28T10:00:00Z item.created {"item":1}`,
		`2 2026-11-28T10:00:00Z decision.opened {"decision":1}`,
		`3 2026-11-28T10:00:00Z item.updated {"item":1}`,
	}
	for _, asJSON := range []bool{false, true} {
		name := "text"
		if asJSON {
			name = "json"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newClient(t)
			s := newStreamServer(t, c.token)
			args := []string{"--addr", s.addr}
			if asJSON {
				args = append(args, "--json")
			}

			w := startWatch(c, args...)
			eventually(t, "watch subscribes", func() bool { return s.log.Subscribers() == 1 })
			s.append(t, "item.created", map[string]int{"item": 1})
			s.append(t, "decision.opened", map[string]int{"decision": 1})
			eventually(t, "two lines", func() bool { return len(w.lines()) == 2 })
			s.dropFirst()
			eventually(t, "watch connects again", func() bool { return len(s.seenCursors()) == 2 && s.log.Subscribers() == 1 })
			s.append(t, "item.updated", map[string]int{"item": 1})
			eventually(t, "three lines", func() bool { return len(w.lines()) >= 3 })
			close(w.interrupt)

			if code := w.exit(t); code != 0 {
				t.Errorf("exit code = %d after the interrupt, want 0 (stderr %q)", code, w.stderr)
			}
			if got := s.seenCursors(); !slices.Equal(got, []string{"none", "2"}) {
				t.Errorf("the requests carried Last-Event-ID %q, want none, then 2", got)
			}
			lines := w.lines()
			if !asJSON {
				if !slices.Equal(lines, want) {
					t.Errorf("watch printed %q, want %q", lines, want)
				}
				return
			}
			if len(lines) != len(want) {
				t.Fatalf("watch printed %q, want %d lines", lines, len(want))
			}
			for n, line := range lines {
				var got map[string]any
				if err := json.Unmarshal([]byte(line), &got); err != nil {
					t.Fatalf("line %d %q is not JSON: %v", n+1, line, err)
				}
				fields := strings.SplitN(want[n], " ", 4)
				var data any
				json.Unmarshal([]byte(fields[3]), &data)
				wantObj := map[string]any{"seq": float64(n + 1), "time": fields[1], "type": fields[2], "data": data}
				if !reflect.DeepEqual(got, wantObj) {
					t.Errorf("line %d = %v, want %v", n+1, got, wantObj)
				}
			}
		})
	}
}

func TestWatch_FailsWhenItCannotStream(t *testing.T) {
	t.Parallel()
	addr := closedAddr(t)
	const expired = `{"error_type":"cursor_expired","message":"events after 3 are no longer kept; the oldest kept is 9","oldest_seq":9}`
	tests := []struct {
		name string
		// addr is the daemon's address; the fake daemon's when empty.
		addr string
		want string
	}{
		{"no daemon", addr, "cannot reach nightshiftd at " + addr + "\n"},
		{"cursor expired", "", "events after 3 are no longer kept; the oldest kept is 9\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			target := tt.addr
			if target == "" {
				target = newFakeDaemon(t, http.StatusGone, expired).addr()
			}

			w := startWatch(newClient(t), "--addr", target)

			if code := w.exit(t); code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			if got := w.stderr.String(); got != tt.want {
				t.Errorf("stderr = %q, want %q", got, tt.want)
			}
			if got := w.stdout.String(); got != "" {
				t.Errorf("stdout = %q, want nothing", got)
			}
		})
	}
}
