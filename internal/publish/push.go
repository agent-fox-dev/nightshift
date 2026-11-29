package publish

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"

	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// The kinds of the entries the service writes to an item's thread. The
// brief repeats the text of EntryPublished for each item done.
const (
	entryPush      = "push"
	EntryPublished = "published"
)

// retried are the error answers of a push that are tried again, after the
// interval, as long as the further tries last: origin could not be
// reached, not that it refused.
var retried = map[string]bool{"origin_unreachable": true, "upstream_error": true, "origin_timeout": true}

// PublishStep is the step of an item in publishing: it pushes the default
// branch of the item's workspace to origin and, once origin has it, writes
// the entries push and published and moves the item to done. It asks
// nothing while the workspace is red or held, an item of it is verifying,
// a tip a sync brought in awaits its health command, the hub is not
// available to the worker token, a push that failed is not yet to be
// tried again, or the head of the branch is not a commit the health
// command passed on: the hub pushes the branch's head, whatever it is, and
// a push then could publish unverified work. A head no item of the
// workspace is landing gets its health command run first. One push per call, and after
// a non_fast_forward one sync and one more push; an item still not on
// origin is tried again at the next call. An answer that is tried again
// is counted per workspace, and the one after the further tries holds the
// workspace, as every refusal of origin does, with an origin decision on
// the item's thread. A push the hub itself could not be asked for counts
// nothing and is the step's error, as is a sync whose error is not what
// origin reported. Nothing is sent about the item's fork: it is left to
// expire.
func (s *Service) PublishStep(ctx context.Context, it item.Item) error {
	unlock, err := s.lock(ctx, it.Workspace)
	if err != nil {
		return err
	}
	defer unlock()
	// Entries written before a stop leave only the move.
	if written, err := s.written(ctx, it.Number); err != nil || written {
		if err != nil {
			return err
		}
		return s.done(ctx, it)
	}
	if ok, err := s.mayPush(ctx, it.Workspace); err != nil || !ok {
		return err
	}
	// What the published entry says is read before the push, so that an
	// item whose change cannot be read pushes nothing.
	number, landed, err := s.landed(ctx, it.Number)
	if err != nil {
		return err
	}
	tokens, err := s.tokens(ctx, it.Number)
	if err != nil {
		return err
	}
	branch, ok, err := s.verifiedHead(ctx, it.Workspace)
	if err != nil || !ok {
		return err
	}
	res, err := s.cfg.Hub.Push(ctx, it.Workspace, branch)
	if named(err, "non_fast_forward") {
		if err := s.setPushes(ctx, it.Workspace, 0, zeroTime); err != nil {
			return err
		}
		// A sync whose result does not let the push go on leaves the item
		// as it is; what the result asks of the workspace is the sync's.
		if err := s.Sync(ctx, it.Workspace); err != nil {
			var stop *syncStop
			if errors.As(err, &stop) {
				return nil
			}
			return fmt.Errorf("item %d: %w", it.Number, err)
		}
		// The sync may have moved the head, and time has passed.
		if branch, ok, err = s.verifiedHead(ctx, it.Workspace); err != nil || !ok {
			return err
		}
		if res, err = s.cfg.Hub.Push(ctx, it.Workspace, branch); named(err, "non_fast_forward") {
			return nil
		}
	}
	var he *hub.Error
	switch {
	case err == nil:
		return s.published(ctx, it, branch, res.Result, number, landed, tokens)
	case !errors.As(err, &he) || he.Status == http.StatusUnauthorized:
		// The hub was not asked, or did not take the worker token: that
		// says nothing of origin.
		return fmt.Errorf("item %d: %w", it.Number, err)
	case retried[nameOf(he)]:
		return s.failed(ctx, it, branch, he)
	}
	if err := s.setPushes(ctx, it.Workspace, 0, zeroTime); err != nil {
		return err
	}
	return s.refused(ctx, it, branch, he)
}

// mayPush reports whether a push of the workspace slug may be asked now.
func (s *Service) mayPush(ctx context.Context, slug string) (bool, error) {
	ws, err := s.cfg.Workspaces.Get(ctx, slug)
	if err != nil || ws.State != workspace.Green {
		return false, err
	}
	if verifying, err := s.holds(ctx, slug, item.StateVerifying); err != nil || verifying {
		return false, err
	}
	if pending, err := s.cfg.Health.TipPending(ctx, slug); err != nil || pending {
		return false, err
	}
	if !s.cfg.Hub.Available(hub.Worker) {
		return false, nil
	}
	row, err := s.row(ctx, slug)
	if err != nil {
		return false, err
	}
	return !s.cfg.Now().Before(row.pushNext), nil
}

// holds reports whether an item of the workspace slug is in state, which
// is not done or abandoned.
func (s *Service) holds(ctx context.Context, slug, state string) (bool, error) {
	counts, err := s.cfg.Items.OpenCounts(ctx, slug)
	return counts[state] > 0, err
}

// verifiedHead reads the workspace slug from the hub, the last read before
// a push, and gives its default branch and whether the branch's head is a
// commit the health command passed on: the hub pushes the head, whatever
// it is, and a landing may have moved it since the item was verified. A
// head no item of the workspace is landing was moved by a land nightshift
// did not ask for, which no step of verifying will ever run on, so the
// health command runs on it here, as on a tip a sync brought in; a
// failure makes the workspace red, and the head is not pushed (ADR 10).
func (s *Service) verifiedHead(ctx context.Context, slug string) (string, bool, error) {
	w, err := s.cfg.Hub.Workspace(ctx, slug)
	if err != nil {
		return "", false, fmt.Errorf("workspace %s: %w", slug, err)
	}
	if ok, err := s.cfg.Health.Verified(ctx, slug, w.HeadSHA); err != nil || ok {
		return w.DefaultBranch, ok, err
	}
	if landing, err := s.holds(ctx, slug, item.StateLanding); err != nil || landing {
		return w.DefaultBranch, false, err
	}
	if err := s.cfg.Health.VerifyTip(ctx, slug, w.HeadSHA); err != nil && !errors.Is(err, health.ErrUnhealthy) {
		return w.DefaultBranch, false, err
	}
	// VerifyTip runs nothing while the workspace has an open incident.
	ok, err := s.cfg.Health.Verified(ctx, slug, w.HeadSHA)
	return w.DefaultBranch, ok, err
}

// tokens is what the sessions of the item n spent, with those of the
// repair items of its incidents.
func (s *Service) tokens(ctx context.Context, n int64) (int64, error) {
	repairs, err := s.cfg.Health.RepairsOf(ctx, n)
	if err != nil {
		return 0, err
	}
	var sum int64
	for _, m := range append([]int64{n}, repairs...) {
		t, err := s.cfg.Sessions.ItemTokens(ctx, m)
		if err != nil {
			return 0, err
		}
		sum += t
	}
	return sum, nil
}

// written reports whether the entries push and published of the item n
// were written.
func (s *Service) written(ctx context.Context, n int64) (bool, error) {
	var one int
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT 1 FROM publish_items WHERE item = ?`, n).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("item %d: its entries: %w", n, err)
	}
	return true, nil
}

// done moves the item it, whose entries are written, to done.
func (s *Service) done(ctx context.Context, it item.Item) error {
	_, err := s.cfg.Items.Transition(ctx, it.Number, item.StateDone, "")
	return err
}

// landed is the number of the change of the item n and the commit it
// landed as; a change that cannot be read or has not landed is an error.
func (s *Service) landed(ctx context.Context, n int64) (int64, string, error) {
	rec, err := s.cfg.Changes.Get(ctx, n)
	if err != nil {
		return 0, "", fmt.Errorf("item %d: the change: %w", n, err)
	}
	ch, err := s.cfg.Hub.Change(ctx, rec.Workspace, rec.Change)
	if err != nil {
		return 0, "", fmt.Errorf("item %d: %w", n, err)
	}
	if ch.Landed == nil || ch.Landed.SHA == "" {
		return 0, "", fmt.Errorf("item %d: the change %s#%d is %s, not landed", n, rec.Workspace, rec.Change, ch.State)
	}
	return rec.Change, ch.Landed.SHA, nil
}

// published finishes the item it whose workspace's branch origin now
// has: the count of failed pushes starts again, and the entry push and
// the entry published, which names its change, the commit the change
// landed as (not the pushed head, which after a repair is another commit)
// and the tokens its sessions spent, are written with the record that
// they were, in one transaction; then the item moves to done. A stop
// before the move leaves an item in publishing whose step only moves it,
// rather than a done item without its entry (ADR 10).
func (s *Service) published(ctx context.Context, it item.Item, branch, result string, number int64, landed string, tokens int64) error {
	err := s.cfg.Log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO publish_workspaces (workspace) VALUES (?)
			ON CONFLICT (workspace) DO UPDATE SET push_failures = 0, push_next = ''`, it.Workspace); err != nil {
			return err
		}
		if _, err := s.cfg.Inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: entryPush, Text: "push of " + branch + " to origin: " + result}); err != nil {
			return err
		}
		text := fmt.Sprintf("change %d is on origin as %s; %d tokens spent", number, landed, tokens)
		if _, err := s.cfg.Inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: EntryPublished, Text: text, Unread: true}); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO publish_items (item, written_at) VALUES (?, ?) ON CONFLICT (item) DO NOTHING`,
			it.Number, s.cfg.Now().UTC().Format(time.RFC3339Nano))
		return err
	})
	if err != nil {
		return fmt.Errorf("item %d: writing its entries: %w", it.Number, err)
	}
	return s.done(ctx, it)
}

// failed counts a push answered with an error that is tried again: the
// next try may be asked after the interval, and the answer after the
// further tries is a refused push, after which the count starts again.
func (s *Service) failed(ctx context.Context, it item.Item, branch string, he *hub.Error) error {
	row, err := s.row(ctx, it.Workspace)
	if err != nil {
		return err
	}
	if failures := row.pushFailures + 1; failures <= s.cfg.Retries {
		return s.setPushes(ctx, it.Workspace, failures, s.cfg.Now().Add(s.cfg.RetryInterval))
	}
	if err := s.refused(ctx, it, branch, he); err != nil {
		return err
	}
	return s.setPushes(ctx, it.Workspace, 0, zeroTime)
}

// refused holds the workspace of the item it for a push of branch that
// origin refused with he, with the decision on the item's thread.
func (s *Service) refused(ctx context.Context, it item.Item, branch string, he *hub.Error) error {
	question := fmt.Sprintf("Origin refused the push of %s of %s: %s; retry?", branch, it.Workspace, he.Message)
	evidence := []inbox.Evidence{{Label: "reason", Text: nameOf(he) + ": " + he.Message}}
	return s.hold(ctx, it.Workspace, it.Number, it.Thread, question, evidence)
}

// named reports whether err is an answer of the hub that names name.
func named(err error, name string) bool {
	var he *hub.Error
	return errors.As(err, &he) && he.Named(name)
}

// nameOf is the name of the hub's error answer: its error type, else its
// code.
func nameOf(he *hub.Error) string {
	if he.ErrorType != "" {
		return he.ErrorType
	}
	return he.Code
}

// PushTip pushes the default branch of the workspace slug to origin once,
// for a part of nightshift that landed a commit no item carries, and
// reports whether origin has it now: true for pushed and up_to_date. It
// asks nothing and returns false with the reason while the workspace is
// red or held, a tip a sync brought in awaits its health command, the hub
// is not available to the worker token, an item of the workspace is
// verifying or the branch's head is not a commit the health command
// passed on, which it does not run itself: the hub pushes the head,
// whatever it is (ADR 10, ADR 12). A push the hub answers with an error
// returns false and that error. It opens no decision, changes no state,
// writes no entry, counts no failed push and tries nothing again; what
// PublishStep and Retry count of a workspace's pushes is theirs alone.
func (s *Service) PushTip(ctx context.Context, slug string) (bool, error) {
	unlock, err := s.lock(ctx, slug)
	if err != nil {
		return false, err
	}
	defer unlock()
	ws, err := s.cfg.Workspaces.Get(ctx, slug)
	if err != nil {
		return false, err
	}
	switch ws.State {
	case workspace.Red:
		return false, errors.New("workspace red")
	case workspace.Held:
		return false, errors.New("workspace held")
	}
	if pending, err := s.cfg.Health.TipPending(ctx, slug); err != nil || pending {
		if err == nil {
			err = errors.New("tip pending")
		}
		return false, err
	}
	if !s.cfg.Hub.Available(hub.Worker) {
		return false, errors.New("hub unavailable")
	}
	verifying, err := s.holds(ctx, slug, item.StateVerifying)
	if err != nil {
		return false, err
	}
	if verifying {
		return false, errors.New("item verifying")
	}
	w, err := s.cfg.Hub.Workspace(ctx, slug)
	if err != nil {
		return false, fmt.Errorf("workspace %s: %w", slug, err)
	}
	if ok, err := s.cfg.Health.Verified(ctx, slug, w.HeadSHA); err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("head %s not verified", w.HeadSHA)
		}
		return false, err
	}
	res, err := s.cfg.Hub.Push(ctx, slug, w.DefaultBranch)
	if err != nil {
		return false, err
	}
	if res.Result != "pushed" && res.Result != "up_to_date" {
		return false, fmt.Errorf("the push of %s of %s answered %q", w.DefaultBranch, slug, res.Result)
	}
	return true, nil
}
