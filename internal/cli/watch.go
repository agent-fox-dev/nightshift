package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
)

// maxEventLine bounds one line of the event stream: an event's data is
// written on one line.
const maxEventLine = 16 << 20

func init() {
	Register(Command{
		Name:     "watch",
		Synopsis: "watch",
		Summary:  "print the daemon's events as they happen, until interrupted",
		Setup: func(*flag.FlagSet) func(*Call, []string) int {
			return runWatch
		},
	})
}

// cursor is the last event watch printed.
type cursor struct {
	seq     int64
	printed bool
}

// runWatch prints the events of the daemon's stream until it is
// interrupted, connecting again after the last event printed whenever the
// daemon ends the stream, as it does for a client that fell behind.
func runWatch(c *Call, args []string) int {
	if len(args) > 0 {
		return c.UsageError("unexpected argument %q", args[0])
	}
	ctx, stop := c.interrupted()
	defer stop()
	var cur cursor
	for {
		code := c.stream(ctx, &cur)
		if ctx.Err() != nil {
			return 0
		}
		if code != 0 {
			return code
		}
	}
}

// interrupted is a context that ends at the call's interrupt or, when it
// has none, at SIGINT or SIGTERM, which watch takes from the process only
// while it runs.
func (c *Call) interrupted() (context.Context, context.CancelFunc) {
	if c.interrupt == nil {
		return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-c.interrupt:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// stream prints the events of one connection to GET /api/v1/events, those
// after cur when an event was printed already, and returns 0 once the
// stream ends, or the exit code of a failure, printed here.
func (c *Call) stream(ctx context.Context, cur *cursor) int {
	req, code := c.newRequest(ctx, http.MethodGet, "/api/v1/events", nil)
	if code != 0 {
		return code
	}
	req.Header.Set("Accept", "text/event-stream")
	if cur.printed {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(cur.seq, 10))
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		fmt.Fprintf(c.Stderr, "cannot reach nightshiftd at %s\n", c.addr)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		c.reportError(reply{status: resp.StatusCode, statusLine: resp.Status, body: body})
		return 1
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), maxEventLine)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimPrefix(data, " ")
		var ev struct {
			Seq  int64           `json:"seq"`
			Time string          `json:"time"`
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		// A replay after a reconnect starts after the cursor; an event at
		// or before it was printed already.
		if cur.printed && ev.Seq <= cur.seq {
			continue
		}
		if c.JSON {
			fmt.Fprintln(c.Stdout, data)
		} else {
			var compact bytes.Buffer
			if json.Compact(&compact, ev.Data) != nil {
				compact.Reset()
				compact.Write(ev.Data)
			}
			fmt.Fprintf(c.Stdout, "%d %s %s %s\n", ev.Seq, ev.Time, ev.Type, compact.Bytes())
		}
		cur.seq, cur.printed = ev.Seq, true
	}
	return 0
}
