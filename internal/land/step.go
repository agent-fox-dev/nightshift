package land

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/gate"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/review"
	"github.com/agent-fox-dev/nightshift/internal/sched"
)

// ReleaseCheck is the check nightshift reports passed on a version at the
// moment it asks for its land.
const ReleaseCheck = "nightshift-release"

// releaseSummary is the summary of a release check reported passed.
const releaseSummary = "conditions hold"

// entryLand is the kind of the thread entry of a land's answer.
const entryLand = "land"

// changeLanded is the state of a change the hub landed.
const changeLanded = "landed"

// stepLand is the step the decision of lands that failed in a row names.
const stepLand = "land"

// RegisterSteps makes Step the scheduler's step of the items in landing,
// and has the release check of an item withdrawn as soon as a pause holds
// it.
func (s *Service) RegisterSteps() {
	s.cfg.Sessions.RegisterStep(item.StateLanding, s.Step)
	s.cfg.Sessions.OnPause(s.paused)
}

// Step is the step of an item in landing. It carries out first the
// answers kept while the item was paused. A land request sent and not
// answered has the change read before anything else, since the hub may
// have landed it meanwhile. A land that failed is not asked again before
// the retry interval has passed. Then the step evaluates the conditions
// that need no hub and returns while one does not hold, so that an item
// that waits in a red or held workspace costs no request; then, one item
// of the workspace at a time, it restores the item's fork, reads its
// change, and evaluates the policy and the sync. Once every condition
// holds it reports the release check passed, asks the hub to land the
// current version, and follows the hub's answer. An error the hub
// answered while the change or the policy is read makes the item wait
// for the retry interval, and returns nil.
func (s *Service) Step(ctx context.Context, it item.Item) error {
	if _, err := s.cfg.Impl.CarryOutKept(ctx, it.Number); err != nil {
		return err
	}
	// The item is read again whatever was carried out: an answer kept
	// may have moved it, or ended it, and the scheduler's copy may be old.
	it, err := s.cfg.Items.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	if it.State != item.StateLanding {
		return nil
	}
	rec, err := s.Landing(ctx, it.Number)
	if err != nil {
		return err
	}
	switch {
	case rec.LandedSHA != "":
		// The commit was stored and the move to verifying did not follow.
		return s.toVerifying(ctx, it.Number, rec.LandedSHA)
	case rec.FailedLands > s.cfg.RetryCount:
		// The decision of the failures was not opened yet.
		return s.askAboutFailures(ctx, it.Number, rec.FailureReasons)
	case rec.LandSent != 0:
		if done, err := s.readUnanswered(ctx, it); done || err != nil {
			return err
		}
	case s.cfg.Now().Before(rec.NextLand):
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
	chRec, err := s.cfg.Changes.Get(ctx, it.Number)
	if err != nil {
		return err
	}
	ch, err := s.cfg.Hub.Change(ctx, chRec.Workspace, chRec.Change, hub.IncludeChecks)
	if err != nil {
		return s.waitForHub(ctx, it.Number)
	}
	if ch.State == changeLanded {
		return s.landedElsewhere(ctx, it.Number, ch)
	}
	if !gatedAndReviewed(ch) {
		return s.notCurrent(ctx, it, ch.Version)
	}
	if c, err := s.online(ctx, it); c != "" || err != nil {
		return err
	}
	return s.land(ctx, it, chRec, ch)
}

// readUnanswered reads the change of it, for which a land request was
// sent and no answer handled: a change the hub landed moves it to
// verifying, and done is true; otherwise the request is forgotten and the
// step goes on. A read that fails makes the item wait, and is done.
func (s *Service) readUnanswered(ctx context.Context, it item.Item) (done bool, err error) {
	if !s.cfg.Hub.Available(hub.Worker) {
		return true, nil
	}
	chRec, err := s.cfg.Changes.Get(ctx, it.Number)
	if err != nil {
		return true, err
	}
	ch, err := s.cfg.Hub.Change(ctx, chRec.Workspace, chRec.Change, hub.IncludeChecks)
	if err != nil {
		return true, s.waitForHub(ctx, it.Number)
	}
	if ch.State == changeLanded {
		return true, s.landedElsewhere(ctx, it.Number, ch)
	}
	return false, s.updateItem(ctx, it.Number, `land_sent = 0`)
}

// gatedAndReviewed is whether nightshift-gate and nightshift-review were
// reported passed on the current version of ch itself: a result carried
// over from an earlier version is not the verdict on this one.
func gatedAndReviewed(ch hub.Change) bool {
	passed := map[string]bool{}
	for _, c := range ch.Checks {
		if c.Version == ch.Version && c.Status == hub.CheckPassed {
			passed[c.Name] = true
		}
	}
	return passed[gate.CheckName] && passed[review.CheckName]
}

// land reports the release check passed on the current version ch of the
// change rec of it, unless it is stored as reported so, asks the hub to
// land that version, and follows the answer. That a land request is sent
// is stored before it is, so that a step that finds no answer handled
// reads the change first.
func (s *Service) land(ctx context.Context, it item.Item, rec change.Record, ch hub.Change) error {
	stored, err := s.Landing(ctx, it.Number)
	if err != nil {
		return err
	}
	if stored.ReleaseVersion != ch.Version || stored.Release != hub.CheckPassed {
		if err := s.cfg.Impl.ReportCheck(ctx, it.Number, ReleaseCheck, hub.CheckPassed, releaseSummary); err != nil {
			return err
		}
		if err := s.updateItem(ctx, it.Number, `release_version = ?, release_status = ?`, ch.Version, hub.CheckPassed); err != nil {
			return err
		}
	}
	if err := s.updateItem(ctx, it.Number, `land_sent = ?`, ch.Version); err != nil {
		return err
	}
	out, err := s.LandChange(ctx, Request{Workspace: rec.Workspace, Change: rec.Change, Version: ch.Version, SessionID: ch.SessionID})
	if err != nil {
		return err
	}
	return s.handle(ctx, it, rec, ch.Version, stored, out)
}

// handle follows the hub's answer out to the land of the version v of
// the change rec of it, which stored was kept of before the land.
func (s *Service) handle(ctx context.Context, it item.Item, rec change.Record, v int, stored Record, out Outcome) error {
	n := it.Number
	switch {
	case out.Kind == KindLanded:
		if err := s.updateItem(ctx, n, `landed_sha = ?, land_sent = 0, failed_lands = 0, failure_reasons = '[]', next_land_at = ''`, out.LandedSHA); err != nil {
			return err
		}
		if err := s.entry(ctx, it, fmt.Sprintf("land of version %d: landed as %s", v, out.LandedSHA)); err != nil {
			return err
		}
		return s.toVerifying(ctx, n, out.LandedSHA)
	case out.Kind == KindVersionMismatch:
		return s.notCurrent(ctx, it, v)
	case out.Kind == KindPendingApproval && stored.ApprovedVersion != v:
		// The item waits in landing, its release check as reported, for
		// the person's approval of the version.
		if err := s.updateItem(ctx, n, `land_sent = 0`); err != nil {
			return err
		}
		if err := s.entry(ctx, it, fmt.Sprintf("land of version %d: waits for an approval under rule %s", v, strings.Join(lacking(out.Requirements), ", "))); err != nil {
			return err
		}
		_, err := s.OpenApproval(ctx, ApprovalRequest{Item: n, Workspace: rec.Workspace, Change: rec.Change, Version: v, Requirements: out.Requirements})
		return err
	case out.Kind == KindBlocked && len(blocking(out.Requirements)) > 0:
		// The blocked decision is the implementation's, as for a version
		// whose push touched a blocked path; the item waits in landing on
		// it.
		if err := s.updateItem(ctx, n, `land_sent = 0`); err != nil {
			return err
		}
		if err := s.entry(ctx, it, fmt.Sprintf("land of version %d: blocked by rule %s", v, strings.Join(blocking(out.Requirements), ", "))); err != nil {
			return err
		}
		_, err := s.cfg.Impl.OpenBlocked(ctx, n, blockingRequirements(out.Requirements))
		return err
	case out.Kind == KindConflict:
		report, err := json.Marshal(out.Conflict)
		if err != nil {
			return err
		}
		if err := s.updateItem(ctx, n, `land_sent = 0, conflicts = conflicts + 1, last_conflict = ?`, string(report)); err != nil {
			return err
		}
		return s.entry(ctx, it, fmt.Sprintf("land of version %d: conflict in %d files", v, len(out.Conflict.Files)))
	}
	// Every other answer needs time or a person: failed, pending on
	// something else than an approval, blocked by the change itself, or
	// pending on an approval the person gave already.
	return s.failed(ctx, it, v, stored, out.Reason)
}

// failed stores the failed land of the version v of the change of it,
// which stored was kept of before it, with its reason, so that the next
// land is asked no sooner than the retry interval; once the land asked
// for again RetryCount times failed again, it asks the person.
func (s *Service) failed(ctx context.Context, it item.Item, v int, stored Record, reason string) error {
	reasons := append(slices.Clone(stored.FailureReasons), reason)
	text, err := json.Marshal(reasons)
	if err != nil {
		return err
	}
	next := formatTime(s.cfg.Now().Add(s.cfg.RetryInterval))
	if err := s.updateItem(ctx, it.Number, `land_sent = 0, failed_lands = ?, failure_reasons = ?, next_land_at = ?`, len(reasons), string(text), next); err != nil {
		return err
	}
	if err := s.entry(ctx, it, fmt.Sprintf("land of version %d failed: %s", v, reason)); err != nil {
		return err
	}
	if len(reasons) > s.cfg.RetryCount {
		return s.askAboutFailures(ctx, it.Number, reasons)
	}
	return nil
}

// askAboutFailures opens the decision of the lands of the item n that
// failed in a row, with their reasons, and starts the count again, so
// that the answer retry gives the item a land at once and RetryCount
// more.
func (s *Service) askAboutFailures(ctx context.Context, n int64, reasons []string) error {
	failures := make([]sched.Failure, len(reasons))
	for i, r := range reasons {
		failures[i] = sched.Failure{Reason: r}
	}
	if _, err := s.cfg.Sessions.OpenSessionFailed(ctx, n, stepLand, failures); err != nil {
		return err
	}
	return s.updateItem(ctx, n, `failed_lands = 0, failure_reasons = '[]', next_land_at = ''`)
}

// landedElsewhere stores the commit the change ch of the item n landed as
// and moves the item to verifying: the hub landed it without an answer
// the service handled.
func (s *Service) landedElsewhere(ctx context.Context, n int64, ch hub.Change) error {
	var sha string
	if ch.Landed != nil {
		sha = ch.Landed.SHA
	}
	if err := s.updateItem(ctx, n, `landed_sha = ?, land_sent = 0`, sha); err != nil {
		return err
	}
	return s.toVerifying(ctx, n, sha)
}

// toVerifying moves the item n, whose change landed as sha, to verifying.
func (s *Service) toVerifying(ctx context.Context, n int64, sha string) error {
	if _, err := s.cfg.Items.Transition(ctx, n, item.StateVerifying, "landed as "+sha); err != nil {
		return fmt.Errorf("moving item %d to verifying: %w", n, err)
	}
	return nil
}

// notCurrent hands it back to the implementation's step, which gates and
// reviews the current version as any: the version v it was to land is
// not gated and reviewed, or no longer the current one. The failures of
// an earlier version do not count for the next.
func (s *Service) notCurrent(ctx context.Context, it item.Item, v int) error {
	if err := s.updateItem(ctx, it.Number, `land_sent = 0, failed_lands = 0, failure_reasons = '[]', next_land_at = ''`); err != nil {
		return err
	}
	if err := s.entry(ctx, it, fmt.Sprintf("land of version %d: the version is no longer current", v)); err != nil {
		return err
	}
	if _, err := s.cfg.Items.Transition(ctx, it.Number, item.StateImplementing, fmt.Sprintf("version %d is not gated and reviewed", v)); err != nil {
		return fmt.Errorf("moving item %d to implementing: %w", it.Number, err)
	}
	return nil
}

// entry appends text to the thread of it as an entry of the kind land.
func (s *Service) entry(ctx context.Context, it item.Item, text string) error {
	_, err := s.cfg.Inbox.Append(ctx, it.Thread, inbox.Entry{Kind: entryLand, Text: text})
	return err
}

// lacking is the rules of reqs with fewer counted approvals than they
// require.
func lacking(reqs []hub.Requirement) []string {
	var out []string
	for _, r := range reqs {
		if r.Approvals.Counted < r.Approvals.Required {
			out = append(out, r.Rule)
		}
	}
	return out
}

// blocking is the rules of reqs that block.
func blocking(reqs []hub.Requirement) []string {
	var out []string
	for _, r := range reqs {
		if r.Block {
			out = append(out, r.Rule)
		}
	}
	return out
}

// blockingRequirements is the requirements of reqs that block, as the
// implementation's blocked decision takes them.
func blockingRequirements(reqs []hub.Requirement) []impl.Requirement {
	var out []impl.Requirement
	for _, r := range reqs {
		if r.Block {
			out = append(out, impl.Requirement{Rule: r.Rule, Paths: slices.Clone(r.Paths), Block: true})
		}
	}
	return out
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
