package impl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// KindBlocked is the kind of the decision a version opens that touches a
// path the workspace's policy blocks.
const KindBlocked = "blocked"

// The options of a blocked decision.
const (
	OptionRevise  = "revise"
	OptionAbandon = "abandon"
)

// abandonedReason is the reason an item is abandoned for at the answer
// abandon of a blocked decision.
const abandonedReason = "blocked: abandoned by the person"

// Requirement is what one rule of a workspace's policy asks of a version:
// the rule's name, the files of the version that selected it, and whether
// it keeps such a version from landing at all.
type Requirement struct {
	Rule  string
	Paths []string
	Block bool
}

// answerKey is the kind and the option an answer's handler is registered
// for.
type answerKey struct{ kind, option string }

// RegisterDecisions declares the kind blocked with the inbox and
// registers the handlers of its answers, and has the answers kept for a
// paused item carried out at its resume, or by the item's next step where
// the resume did not. It is called once, while the
// daemon wires its packages; a kind that is declared already is the
// inbox's error.
func (s *Service) RegisterDecisions() error {
	err := s.inbox.RegisterKind(inbox.Kind{Name: KindBlocked, Options: []inbox.Option{
		{Key: OptionRevise, Does: "starts the implementer with your comment", CommentRequired: true},
		{Key: OptionAbandon, Does: "ends the item without landing"},
	}})
	if err != nil {
		return err
	}
	s.OnAnswer(KindBlocked, OptionRevise, s.revise)
	s.OnAnswer(KindBlocked, OptionAbandon, s.abandon)
	s.sessions.OnResume(s.resume)
	return nil
}

// OnAnswer registers fn with the inbox as what carries out the answer
// option of a decision of the kind kind, for the kinds of decisions about
// an item's implementation and review. An answer is carried out at once;
// the answer for an item that is paused is kept, with nothing done, and
// carried out when the item is resumed, in the order of the answers. As
// the inbox may, the service may call fn twice for one answer.
func (s *Service) OnAnswer(kind, option string, fn inbox.Handler) {
	s.registered.Lock()
	s.handlers[answerKey{kind, option}] = fn
	s.registered.Unlock()
	s.inbox.OnAnswer(kind, option, s.answered(kind, option))
}

// handler is what was registered for kind and option, nil for nothing.
func (s *Service) handler(kind, option string) inbox.Handler {
	s.registered.Lock()
	defer s.registered.Unlock()
	return s.handlers[answerKey{kind, option}]
}

// answered is the handler the inbox calls for kind and option: it keeps
// the answer of a paused item, and carries out any other. An item that
// was resumed while its answer was being kept has had its resume find
// nothing: the answer is carried out here.
func (s *Service) answered(kind, option string) inbox.Handler {
	return func(ctx context.Context, d inbox.Decision) error {
		if d.Item != 0 && s.sessions.Paused(d.Item) {
			if err := s.hold(ctx, d.Item, d.ID); err != nil {
				return err
			}
			_, err := s.CarryOutKept(ctx, d.Item)
			return err
		}
		if fn := s.handler(kind, option); fn != nil {
			return fn(ctx, d)
		}
		return nil
	}
}

// resume carries out the answers kept for the item it while it was
// paused: it is what the scheduler calls when the item is let go.
func (s *Service) resume(ctx context.Context, it item.Item) error {
	_, err := s.carryOut(ctx, it.Number)
	return err
}

// CarryOutKept carries out the answers kept for the item n while it was
// paused, unless it still is, and returns how many it carried out. The
// resume of an item does that; an answer it left, because its handler
// failed, because the answer was kept only after it, or because the
// daemon stopped before it, is carried out by the step of the item's
// state, which calls this before anything else.
func (s *Service) CarryOutKept(ctx context.Context, n int64) (int, error) {
	if s.sessions.Paused(n) {
		return 0, nil
	}
	return s.carryOut(ctx, n)
}

// carryOut carries out the answers kept for the item n, in the order they
// were given, one caller at a time for an item, and returns how many it
// carried out. An answer is forgotten once its handler returned nil; one
// that fails stays, with those after it, for the next call.
func (s *Service) carryOut(ctx context.Context, n int64) (int, error) {
	lock := s.carrying(n)
	lock.Lock()
	defer lock.Unlock()
	kept, err := s.held(ctx, n)
	if err != nil {
		return 0, err
	}
	carried := 0
	for _, id := range kept {
		d, err := s.inbox.Decision(ctx, id)
		if err != nil && !errors.Is(err, inbox.ErrNotFound) {
			return carried, err
		}
		if err == nil && d.Answer != nil {
			if fn := s.handler(d.Kind, d.Answer.Option); fn != nil {
				if err := fn(ctx, d); err != nil {
					return carried, fmt.Errorf("item %d: carrying out the answer %s of the decision %d: %w", n, d.Answer.Option, id, err)
				}
			}
		}
		if err := s.release(ctx, id); err != nil {
			return carried, err
		}
		carried++
	}
	return carried, nil
}

// carrying is the lock of the item n's kept answers.
func (s *Service) carrying(n int64) *sync.Mutex {
	s.registered.Lock()
	defer s.registered.Unlock()
	lock, ok := s.carries[n]
	if !ok {
		lock = &sync.Mutex{}
		s.carries[n] = lock
	}
	return lock
}

// revise carries out the answer revise of the blocked decision d: the
// person's comment is a finding for the implementer, which sends an item
// that was landing back to implementing. The finding is named after the
// decision, so that a second call stores none.
func (s *Service) revise(ctx context.Context, d inbox.Decision) error {
	err := s.Rework(ctx, d.Item, []Finding{{ID: fmt.Sprintf("blocked-%d", d.ID), Source: SourcePerson, Text: d.Answer.Comment}})
	if errors.Is(err, ErrState) {
		// The item ended meanwhile; there is no one to send it back to.
		fmt.Fprintf(s.logger, "item %d: the answer revise of the decision %d is not carried out: %v\n", d.Item, d.ID, err)
		return nil
	}
	return err
}

// abandon carries out the answer abandon of the blocked decision d: the
// item is ended. An item that is abandoned already was ended by an
// earlier call.
func (s *Service) abandon(ctx context.Context, d inbox.Decision) error {
	_, err := s.items.Abandon(ctx, d.Item, abandonedReason)
	if errors.Is(err, item.ErrTransition) {
		if it, got := s.items.Get(ctx, d.Item); got == nil && it.State == item.StateAbandoned {
			return nil
		}
	}
	return err
}

// OpenBlocked opens the decision of the kind blocked for the current
// version of the item n's change, which the requirements reqs keep from
// landing, on the item's thread, and returns it. A version has one such
// decision however often it is asked for, and an item one that is open.
// The evaluation of a pushed version calls it, and a land the hub refused
// for a blocked path does.
func (s *Service) OpenBlocked(ctx context.Context, n int64, reqs []Requirement) (inbox.Decision, error) {
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return inbox.Decision{}, err
	}
	rec, err := s.changes.Get(ctx, n)
	if err != nil {
		return inbox.Decision{}, err
	}
	if rec.Change == 0 {
		return inbox.Decision{}, fmt.Errorf("item %d: %w", n, ErrNoChange)
	}
	ch, err := s.hub.Change(ctx, rec.Workspace, rec.Change)
	if err != nil {
		return inbox.Decision{}, err
	}
	return s.openBlocked(ctx, it, rec, ch.Version, ch.HeadSHA, reqs)
}

// openBlocked opens the blocked decision of the version of the change rec
// names of the item it, with its head, unless the version has one or one
// of the item is open.
func (s *Service) openBlocked(ctx context.Context, it item.Item, rec change.Record, version int, head string, reqs []Requirement) (inbox.Decision, error) {
	n := it.Number
	if len(reqs) == 0 {
		return inbox.Decision{}, fmt.Errorf("item %d: %w: no requirement blocks version %d", n, ErrInvalid, version)
	}
	s.blocking.Lock()
	defer s.blocking.Unlock()
	v, err := s.version(ctx, n, rec.Change, version)
	if err != nil {
		return inbox.Decision{}, err
	}
	if v.blocked != 0 {
		return s.inbox.Decision(ctx, v.blocked)
	}
	// A decision that was opened and not noted with its version, by a
	// daemon that stopped between the two, is the version's.
	open, err := s.inbox.OpenDecisions(ctx, n)
	if err != nil {
		return inbox.Decision{}, err
	}
	var d inbox.Decision
	if i := slices.IndexFunc(open, func(d inbox.Decision) bool { return d.Kind == KindBlocked }); i >= 0 {
		d = open[i]
	} else {
		var rules []string
		evidence := []inbox.Evidence{{Label: "change " + rec.ChangeRef, URL: rec.ChangeURL}}
		for _, r := range reqs {
			if !slices.Contains(rules, r.Rule) {
				rules = append(rules, r.Rule)
			}
			evidence = append(evidence, inbox.Evidence{Label: "rule " + r.Rule, Text: strings.Join(r.Paths, "\n")})
		}
		d, err = s.inbox.Open(ctx, inbox.OpenRequest{
			Kind:   KindBlocked,
			Thread: it.Thread,
			Question: fmt.Sprintf("Version %d of item %d touches paths that rule %s blocks. Revise it or abandon the item?",
				version, n, strings.Join(rules, ", ")),
			Evidence:    evidence,
			Recommended: OptionRevise,
			Blocks:      fmt.Sprintf("item %d", n),
		})
		if err != nil {
			return inbox.Decision{}, err
		}
	}
	return d, s.setBlocked(ctx, n, rec.Change, version, head, d.ID)
}
