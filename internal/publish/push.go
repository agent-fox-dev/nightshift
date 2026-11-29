package publish

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// The kinds of the entries the service writes to an item's thread.
const (
	entryPush      = "push"
	entryPublished = "published"
)

// retried are the error answers of a push that are tried again, after the
// interval, as long as the further tries last: origin could not be
// reached, not that it refused.
var retried = map[string]bool{"origin_unreachable": true, "upstream_error": true, "origin_timeout": true}

// PublishStep is the step of an item in publishing: it pushes the default
// branch of the item's workspace to origin and, once origin has it, moves
// the item to done with the entry published. It asks nothing while the
// workspace is red or held, an item of it is verifying, a tip a sync
// brought in awaits its health command, the hub is not available to the
// worker token, or a push that failed is not yet to be tried again: the
// hub pushes the branch's head, whatever it is, and a push then could
// publish unverified work. One push per call, and after a
// non_fast_forward one sync and one more push; an item still not on
// origin is tried again at the next call. An answer that is tried again
// is counted per workspace, and the one after the further tries holds the
// workspace, as every refusal of origin does, with an origin decision on
// the item's thread. A push the hub itself could not be asked for counts
// nothing and is the step's error. Nothing is sent about the item's fork:
// it is left to expire.
func (s *Service) PublishStep(ctx context.Context, it item.Item) error {
	unlock, err := s.lock(ctx, it.Workspace)
	if err != nil {
		return err
	}
	defer unlock()
	if ok, err := s.mayPush(ctx, it.Workspace); err != nil || !ok {
		return err
	}
	// What the published entry says is read before the push, so that an
	// item whose change cannot be read pushes nothing.
	number, landed, err := s.landed(ctx, it.Number)
	if err != nil {
		return err
	}
	tokens, err := s.cfg.Sessions.ItemTokens(ctx, it.Number)
	if err != nil {
		return err
	}
	w, err := s.cfg.Hub.Workspace(ctx, it.Workspace)
	if err != nil {
		return fmt.Errorf("item %d: %w", it.Number, err)
	}
	branch := w.DefaultBranch
	res, err := s.cfg.Hub.Push(ctx, it.Workspace, branch)
	if named(err, "non_fast_forward") {
		if err := s.setPushes(ctx, it.Workspace, 0, zeroTime); err != nil {
			return err
		}
		// A sync that does not let the push go on leaves the item as it
		// is; what its result asks of the workspace is the sync's.
		if s.Sync(ctx, it.Workspace) != nil {
			return nil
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
	verifying, err := s.cfg.Items.List(ctx, item.Filter{Workspace: slug, State: item.StateVerifying})
	if err != nil || len(verifying) > 0 {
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
// has: the count of failed pushes starts again, the entry push is
// written, the item moves to done, and the entry published names its
// change, the commit the change landed as (not the pushed head, which
// after a repair is another commit) and the tokens its sessions spent.
func (s *Service) published(ctx context.Context, it item.Item, branch, result string, number int64, landed string, tokens int64) error {
	if err := s.setPushes(ctx, it.Workspace, 0, zeroTime); err != nil {
		return err
	}
	if _, err := s.cfg.Inbox.Append(ctx, it.Thread, inbox.Entry{Kind: entryPush, Text: "push of " + branch + " to origin: " + result}); err != nil {
		return err
	}
	if _, err := s.cfg.Items.Transition(ctx, it.Number, item.StateDone, ""); err != nil {
		return err
	}
	text := fmt.Sprintf("change %d is on origin as %s; %d tokens spent", number, landed, tokens)
	_, err := s.cfg.Inbox.Append(ctx, it.Thread, inbox.Entry{Kind: entryPublished, Text: text, Unread: true})
	return err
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

// Sync syncs the workspace slug from origin through the landing's
// SyncOrigin and reports whether work can go on: nil for a default branch
// the sync left up_to_date, ahead or created, an error for any other
// result, for one the sync did not report and for a sync that failed.
func (s *Service) Sync(ctx context.Context, slug string) error {
	res, err := s.cfg.Land.SyncOrigin(ctx, slug)
	if err != nil {
		return err
	}
	switch res.Result {
	case "up_to_date", "ahead", "created":
		return nil
	case "":
		return fmt.Errorf("sync did not report %s", res.Branch)
	}
	return fmt.Errorf("sync reported %s", res.Result)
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
