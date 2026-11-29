package land

import (
	"context"
	"fmt"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// ReleaseCheck is the check nightshift reports passed on a version at the
// moment it asks for its land.
const ReleaseCheck = "nightshift-release"

// releaseSummary is the summary of a release check reported passed.
const releaseSummary = "the landing conditions hold"

// RegisterSteps makes Step the scheduler's step of the items in landing.
func (s *Service) RegisterSteps() { s.cfg.Sessions.RegisterStep(item.StateLanding, s.Step) }

// Step is the step of an item in landing. It evaluates the conditions
// that need no hub and returns while one does not hold, so that an item
// that waits in a red or held workspace costs no request; then, one item
// of the workspace at a time, it restores the item's fork, reads its
// change, and evaluates the policy and the sync. Once every condition
// holds it reports the release check passed, asks the hub to land the
// current version, and moves the item to verifying when the hub landed
// it. An error the hub answered while the change or the policy is read
// makes the item wait for the retry interval, and returns nil.
func (s *Service) Step(ctx context.Context, it item.Item) error {
	it, err := s.cfg.Items.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	if it.State != item.StateLanding {
		return nil
	}
	if c, err := s.offline(ctx, it); c != "" || err != nil {
		return err
	}
	if c, err := s.hubWait(ctx, it.Number); c != "" || err != nil {
		return err
	}
	// From the sync to the hub's answer the landing is the workspace's:
	// the sync belongs to it.
	unlock, err := s.lock(ctx, it.Workspace)
	if err != nil {
		return nil
	}
	defer unlock()
	// A fork that expired is restored before its change is used: the
	// restored change is another one. A restore that fails asks the hub
	// again no sooner than a read that fails.
	if err := s.cfg.Impl.RestoreFork(ctx, it.Number); err != nil {
		return s.waitForHub(ctx, it.Number)
	}
	if it, err = s.cfg.Items.Get(ctx, it.Number); err != nil || it.State != item.StateLanding {
		return err
	}
	rec, err := s.cfg.Changes.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	ch, err := s.cfg.Hub.Change(ctx, rec.Workspace, rec.Change, hub.IncludeChecks)
	if err != nil {
		return s.waitForHub(ctx, it.Number)
	}
	if c, err := s.online(ctx, it); c != "" || err != nil {
		return err
	}
	return s.land(ctx, it, rec, ch)
}

// land reports the release check passed on the current version ch of the
// change rec of it, asks the hub to land that version, and moves it to
// verifying when the hub landed it.
func (s *Service) land(ctx context.Context, it item.Item, rec change.Record, ch hub.Change) error {
	if err := s.cfg.Impl.ReportCheck(ctx, it.Number, ReleaseCheck, hub.CheckPassed, releaseSummary); err != nil {
		return err
	}
	if err := s.updateItem(ctx, it.Number, `release_version = ?, release_status = ?`, ch.Version, hub.CheckPassed); err != nil {
		return err
	}
	out, err := s.LandChange(ctx, Request{Workspace: rec.Workspace, Change: rec.Change, Version: ch.Version, SessionID: ch.SessionID})
	if err != nil {
		return err
	}
	if out.Kind != KindLanded {
		return nil
	}
	if err := s.updateItem(ctx, it.Number, `landed_sha = ?`, out.LandedSHA); err != nil {
		return err
	}
	if _, err := s.cfg.Items.Transition(ctx, it.Number, item.StateVerifying, "landed as "+out.LandedSHA); err != nil {
		return fmt.Errorf("moving item %d to verifying: %w", it.Number, err)
	}
	return nil
}

// lock takes the landing of the workspace slug, waiting while another
// item has it, and returns what gives it back; a wait the context ends
// returns its error.
func (s *Service) lock(ctx context.Context, slug string) (func(), error) {
	s.mu.Lock()
	ch, ok := s.locks[slug]
	if !ok {
		ch = make(chan struct{}, 1)
		s.locks[slug] = ch
	}
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
