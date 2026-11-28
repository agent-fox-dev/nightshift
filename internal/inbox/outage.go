package inbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

const (
	// DefaultOutageThreshold is how long the hub has to be unreachable
	// without a break before the outage is noted, unless
	// WithOutageThreshold says otherwise.
	DefaultOutageThreshold = 15 * time.Minute
	// DefaultWatchInterval is how often Run checks the hub, unless
	// WithWatchInterval says otherwise.
	DefaultWatchInterval = 30 * time.Second
)

// HubMonitor is what the hub watch reads of the hub; *hub.Monitor is one.
type HubMonitor interface {
	// Since is the time of the first failure while the hub is
	// unreachable; zero while it is reachable.
	Since() time.Time
	// CredentialErrors is the error of each token the hub refuses.
	CredentialErrors() []string
}

// WorkspaceLister lists the registered workspaces; *workspace.Service is
// one.
type WorkspaceLister interface {
	List(ctx context.Context) ([]workspace.Workspace, error)
}

// WatchSetting configures a HubWatch.
type WatchSetting func(*HubWatch)

// WithOutageThreshold makes d how long the hub has to be unreachable
// before the outage is noted, instead of DefaultOutageThreshold.
func WithOutageThreshold(d time.Duration) WatchSetting {
	return func(w *HubWatch) {
		if d > 0 {
			w.threshold = d
		}
	}
}

// WithWatchInterval makes Run check the hub every d, instead of
// DefaultWatchInterval.
func WithWatchInterval(d time.Duration) WatchSetting {
	return func(w *HubWatch) {
		if d > 0 {
			w.interval = d
		}
	}
}

// HubWatch writes what the person has to know of the hub to the thread of
// every registered workspace: an outage that lasted the threshold, which
// it also notifies, and a token the hub refuses, which it does not.
type HubWatch struct {
	monitor   HubMonitor
	ws        WorkspaceLister
	inbox     *Inbox
	notifier  Notifier
	clock     func() time.Time
	threshold time.Duration
	interval  time.Duration

	// mu makes checks run one at a time and guards what they remember.
	mu sync.Mutex
	// noted is the Since() of the outage noted last.
	noted time.Time
	// seen is the credential errors of the check before.
	seen []string
}

// NewHubWatch returns the watch of monitor, which writes to the threads of
// the workspaces ws lists in the inbox in, tells notifier of an outage
// (nil tells nobody) and takes the time from clock.
func NewHubWatch(monitor HubMonitor, ws WorkspaceLister, in *Inbox, notifier Notifier, clock func() time.Time, opts ...WatchSetting) *HubWatch {
	w := &HubWatch{
		monitor: monitor, ws: ws, inbox: in, notifier: notifier, clock: clock,
		threshold: DefaultOutageThreshold, interval: DefaultWatchInterval,
	}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

// Check looks at the hub once. An outage that has lasted the threshold and
// was not noted yet for its Since() gets the unread entry hub_outage
// "hub unreachable since <time>" in every workspace's thread and one
// notification hub_unreachable without a workspace or a thread. Each
// credential error that the check before did not see gets the unread entry
// credential with its text in every workspace's thread. What Check writes
// is written in one transaction, so that a failed check writes nothing and
// the next one tries again.
func (w *HubWatch) Check(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.clock()
	since := w.monitor.Since()
	creds := w.monitor.CredentialErrors()

	var entries []Entry
	outage := !since.IsZero() && !since.Equal(w.noted) && now.Sub(since) >= w.threshold
	if outage {
		entries = append(entries, Entry{Kind: "hub_outage", Text: "hub unreachable since " + since.UTC().Format(time.RFC3339), Unread: true})
	}
	for _, e := range creds {
		if !slices.Contains(w.seen, e) {
			entries = append(entries, Entry{Kind: "credential", Text: e, Unread: true})
		}
	}
	if len(entries) > 0 {
		if err := w.write(ctx, entries); err != nil {
			return err
		}
	}
	w.seen = creds
	if outage {
		w.noted = since
		if w.notifier != nil {
			w.notifier.Notify(notify.Event{Event: "hub_unreachable", Time: now})
		}
	}
	return nil
}

// write appends entries to the thread of every registered workspace in
// one transaction.
func (w *HubWatch) write(ctx context.Context, entries []Entry) error {
	list, err := w.ws.List(ctx)
	if err != nil {
		return fmt.Errorf("listing the workspaces: %w", err)
	}
	var threads []int64
	for _, ws := range list {
		th, err := w.inbox.WorkspaceThread(ctx, ws.Slug)
		if errors.Is(err, ErrNotFound) {
			// Removed since it was listed.
			continue
		}
		if err != nil {
			return err
		}
		threads = append(threads, th.ID)
	}
	if len(threads) == 0 {
		return nil
	}
	return w.inbox.log.Tx(ctx, func(tx *event.Tx) error {
		for _, id := range threads {
			for _, e := range entries {
				if _, err := w.inbox.AppendTx(tx, id, e); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Run checks the hub at once, then every interval, until ctx is done,
// writing a failed check's error to the inbox's log.
func (w *HubWatch) Run(ctx context.Context) {
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		if err := w.Check(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(w.inbox.logger, "hub watch: %v\n", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
