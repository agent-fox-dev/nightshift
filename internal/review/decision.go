package review

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/impl"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// KindDisagreement is the kind of the decision that is opened when a
// reviewer and an implementer do not come to terms.
const KindDisagreement = "review_disagreement"

// The options of a review_disagreement decision.
const (
	OptionReviewer    = "side_with_reviewer"
	OptionImplementer = "side_with_implementer"
	OptionAbandon     = "abandon"
)

// abandonedReason is the reason an item is abandoned for at the answer
// abandon of a disagreement.
const abandonedReason = "review disagreement: abandoned by the person"

// owned is the summary of the check of a version that passes its review
// on the person's word.
const owned = "passed by the owner's decision: " + OptionImplementer

// RegisterDecisions declares the kind review_disagreement with the inbox
// and registers the handlers of its answers, through the implementation,
// which keeps the answer of a paused item until its resume. It is called
// once, while the daemon wires its packages; a kind that is declared
// already is the inbox's error.
func (s *Service) RegisterDecisions() error {
	err := s.inbox.RegisterKind(inbox.Kind{Name: KindDisagreement, Options: []inbox.Option{
		{Key: OptionReviewer, Does: "gives the implementer one more session with the findings as binding"},
		{Key: OptionImplementer, Does: "passes the review on your word"},
		{Key: OptionAbandon, Does: "ends the item without landing"},
	}})
	if err != nil {
		return err
	}
	for option, fn := range s.handlers() {
		s.impl.OnAnswer(KindDisagreement, option, fn)
	}
	return nil
}

// handlers is what carries out each answer of a disagreement.
func (s *Service) handlers() map[string]inbox.Handler {
	return map[string]inbox.Handler{
		OptionReviewer:    s.sideWithReviewer,
		OptionImplementer: s.sideWithImplementer,
		OptionAbandon:     s.abandon,
	}
}

// disagree opens the decision of the kind review_disagreement for the
// review rv of the item it, the count-th in a row that objected, on the
// item's thread: the person sees the change, the findings of this review
// and those of the earlier ones with what the implementer replied to
// each. A review has one such decision however often it is asked for,
// and an item one that is open.
func (s *Service) disagree(ctx context.Context, it item.Item, rv impl.Review, count int) error {
	n := it.Number
	s.opening.Lock()
	defer s.opening.Unlock()
	// A decision that was opened and not noted with its review, by a
	// daemon that stopped between the two, is the review's.
	open, err := s.inbox.OpenDecisions(ctx, n)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(open, func(d inbox.Decision) bool { return d.Kind == KindDisagreement }); i >= 0 {
		return s.impl.SetReviewDecision(ctx, n, rv.Change, rv.Version, open[i].ID)
	}
	rec, err := s.changes.Get(ctx, n)
	if err != nil {
		return err
	}
	history, err := s.impl.History(ctx, n)
	if err != nil {
		return err
	}
	evidence := []inbox.Evidence{{Label: "change " + rec.ChangeRef, URL: rec.ChangeURL}}
	for _, f := range rv.Findings {
		evidence = append(evidence, inbox.Evidence{Label: fmt.Sprintf("finding of the review of version %d", rv.Version), Text: located(f)})
	}
	for _, a := range history {
		if a.Source == impl.SourceReview {
			evidence = append(evidence, inbox.Evidence{Label: "earlier finding " + a.ID, Text: described(a)})
		}
	}
	d, err := s.inbox.Open(ctx, inbox.OpenRequest{
		Kind:        KindDisagreement,
		Thread:      it.Thread,
		Question:    fmt.Sprintf("The reviewer objected to item %d %d times. Whose side do you take?", n, count),
		Evidence:    evidence,
		Recommended: OptionReviewer,
		Blocks:      fmt.Sprintf("item %d", n),
	})
	if err != nil {
		return err
	}
	return s.impl.SetReviewDecision(ctx, n, rv.Change, rv.Version, d.ID)
}

// disputed is the review the disagreement d was opened for, and whether
// the item has one: the review the decision is noted with, else the
// item's last one that objected.
func (s *Service) disputed(ctx context.Context, d inbox.Decision) (impl.Review, bool, error) {
	reviews, err := s.impl.Reviews(ctx, d.Item)
	if err != nil {
		return impl.Review{}, false, err
	}
	at := slices.IndexFunc(reviews, func(r impl.Review) bool { return r.Decision == d.ID })
	for i := len(reviews) - 1; at < 0 && i >= 0; i-- {
		if reviews[i].Verdict == session.VerdictObject {
			at = i
		}
	}
	if at < 0 {
		return impl.Review{}, false, nil
	}
	return reviews[at], true, nil
}

// sideWithReviewer carries out the answer side_with_reviewer of the
// disagreement d: the findings of the review the decision was opened for
// go back to the implementer as binding ones, which sends the item back
// to implementing. The findings are named after the decision, so that a
// second call stores none.
func (s *Service) sideWithReviewer(ctx context.Context, d inbox.Decision) error {
	rv, found, err := s.disputed(ctx, d)
	if err != nil {
		return err
	}
	if !found || len(rv.Findings) == 0 {
		fmt.Fprintf(s.logger, "item %d: the answer %s of the decision %d is not carried out: no review of the item has a finding\n",
			d.Item, OptionReviewer, d.ID)
		return nil
	}
	findings := make([]impl.Finding, len(rv.Findings))
	for i, f := range rv.Findings {
		f.ID, f.Binding = fmt.Sprintf("review-%d-%d", d.ID, i+1), true
		findings[i] = f
	}
	err = s.impl.Rework(ctx, d.Item, findings)
	if errors.Is(err, impl.ErrState) {
		// The item ended meanwhile; there is no one to send it back to.
		fmt.Fprintf(s.logger, "item %d: the answer %s of the decision %d is not carried out: %v\n", d.Item, OptionReviewer, d.ID, err)
		return nil
	}
	return err
}

// sideWithImplementer carries out the answer side_with_implementer of the
// disagreement d: the review's check of the version the decision was
// opened for is reported as passed on the person's word, and the item
// moves to landing once the hub took it. No approval is recorded: one a
// rule of the policy requires stays to be given. The person's word is for
// the version they were asked about: where the change's current version is
// another one, or one no gate passed on, nothing is reported and the item
// moves to implementing, so that the version is evaluated, gated and
// reviewed (ADR 07). An item that is not reviewing was moved by an earlier
// call, or ended.
func (s *Service) sideWithImplementer(ctx context.Context, d inbox.Decision) error {
	n := d.Item
	it, err := s.items.Get(ctx, n)
	if err != nil || it.State != item.StateReviewing {
		return err
	}
	now, err := s.impl.Version(ctx, n)
	if err != nil {
		return err
	}
	rv, found, err := s.disputed(ctx, d)
	if err != nil {
		return err
	}
	gate, err := s.impl.GateOf(ctx, n, now.Change, now.Number)
	if err != nil {
		return err
	}
	stale := !found || rv.Change != now.Change || rv.Version != now.Number || !gate.Passed
	if !stale {
		err = s.impl.ReportCheckOn(ctx, n, rv.Change, rv.Version, CheckName, hub.CheckPassed, owned)
		if stale = errors.Is(err, impl.ErrStale); err != nil && !stale {
			return err
		}
	}
	if stale {
		// A version pushed since is read again for its number.
		if now, err = s.impl.Version(ctx, n); err != nil {
			return err
		}
		_, err = s.items.Transition(ctx, n, item.StateImplementing, fmt.Sprintf(notGated, now.Number))
		return err
	}
	// The hub may have held the result already, from a call that stopped
	// before the item was moved.
	if it, err = s.items.Get(ctx, d.Item); err != nil || it.State != item.StateReviewing {
		return err
	}
	_, err = s.items.Transition(ctx, d.Item, item.StateLanding, owned)
	return err
}

// abandon carries out the answer abandon of the disagreement d: the item
// is ended. An item that is abandoned already was ended by an earlier
// call.
func (s *Service) abandon(ctx context.Context, d inbox.Decision) error {
	_, err := s.items.Abandon(ctx, d.Item, abandonedReason)
	if errors.Is(err, item.ErrTransition) {
		if it, got := s.items.Get(ctx, d.Item); got == nil && it.State == item.StateAbandoned {
			return nil
		}
	}
	return err
}
