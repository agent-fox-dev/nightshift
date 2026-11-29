package impl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// PrepareName is the name under which the service registers the restore
// of an item's fork with the plan service, which calls it before it
// carries out the answer to a plan's decision.
const PrepareName = "fork"

// ForkInterval is how often the lifetime of the running items' forks is
// set, and forkLifetime what it is set to: the hub's default, which is
// inside every maximum a hub can be configured with.
const (
	ForkInterval = 6 * time.Hour
	forkLifetime = "7d"
)

// restoredKind is the kind of the thread entry that names the change an
// expired fork's change continues as.
const restoredKind = "fork_restored"

// restoredReason is the reason of the move back to implementing of an
// item whose fork expired while it was reviewed or landed: the new change
// has no verdict, so the gate and the review run again on it.
const restoredReason = "fork restored"

// The steps of a restore that are recorded once they are finished.
const (
	// restoreBranched: the item's branch is on the new fork.
	restoreBranched = "branched"
	// restoreNoted: the new change is opened and written to the thread.
	restoreNoted = "noted"
)

// ExtendForks sets the lifetime of the fork of every item that has one,
// is neither done nor abandoned and waits on no decision, so that the hub
// does not remove a fork under running work; an item that waits on the
// person is left to the hub's lifetime, and restored when they answer. A
// paused item's fork is extended like any other. A fork the hub refuses
// is written to the log with its item, and the pass goes on.
func (s *Service) ExtendForks(ctx context.Context) error {
	items, err := s.items.List(ctx, item.Filter{})
	if err != nil {
		return fmt.Errorf("extending the forks: %w", err)
	}
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if it.State == item.StateDone || it.State == item.StateAbandoned || it.WaitingOn != nil {
			continue
		}
		rec, err := s.changes.Get(ctx, it.Number)
		if errors.Is(err, change.ErrNotFound) {
			continue
		}
		if err == nil {
			err = s.hub.SetForkTTL(ctx, rec.Fork, forkLifetime)
		}
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(s.logger, "item %d: %s\n", it.Number, refusal(err))
		}
	}
	return nil
}

// refusal is the text of err for the log, with the message of the hub's
// answer where err holds one: the error itself names its status only.
func refusal(err error) string {
	var he *hub.Error
	if errors.As(err, &he) && he.Message != "" {
		return err.Error() + ": " + he.Message
	}
	return err.Error()
}

// KeepForks runs ExtendForks at once and then at every tick of ticks,
// until ctx ends.
func (s *Service) KeepForks(ctx context.Context, ticks <-chan time.Time) {
	for {
		if err := s.ExtendForks(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(s.logger, "%v\n", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

// restoreLock takes the lock of the restore of the item n and returns its
// release: an item's fork is restored by one caller at a time, and the
// others find it restored.
func (s *Service) restoreLock(n int64) func() {
	s.restoring.Lock()
	l := s.restores[n]
	if l == nil {
		l = &sync.Mutex{}
		s.restores[n] = l
	}
	s.restoring.Unlock()
	l.Lock()
	return l.Unlock
}

// RestoreFork replaces the fork of the item n when the hub no longer has
// it: a fork expires while its item waits on the person. An item without
// a fork, one that is done or abandoned, and one whose fork the hub still
// has are left as they are, with nothing written. The hub answers 404 for
// a fork it removed and for one the worker may not read, alike; a fork
// never opens more than its parent, and the worker owns the forks it
// created, so a 404 is taken for a removal only while the worker can read
// the parent, and the parent's error is returned otherwise.
//
// For an expired fork the item gets a new one, and its change, which the
// hub abandoned with the fork, continues as a new change with the earlier
// one's title and intent, which the thread names. The item's branch is
// created at the head of the earlier change's last version, which the hub
// keeps in the workspace; for an item that awaits the approval of its
// plan it is made of the package text kept for the item, and the plan is
// accepted at its head from then on (ADR 06). The new change is a draft while the item is planned and open once it is
// implemented. An item that was reviewing or landing returns to
// implementing: the new change's version has no verdict, so the gate and
// the review run again on it. An item that had a fork and no change gets
// the fork alone.
//
// What the earlier change was is stored before anything is created, and
// each step once it is finished: a restore the hub refused part-way
// returns the hub's error and goes on from there at the next call, with
// no second fork, branch or change.
func (s *Service) RestoreFork(ctx context.Context, n int64) error {
	defer s.restoreLock(n)()
	r, begun, err := s.readRestore(ctx, n)
	if err != nil {
		return err
	}
	if !begun {
		rec, err := s.changes.Get(ctx, n)
		if errors.Is(err, change.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		it, err := s.items.Get(ctx, n)
		if err != nil {
			return err
		}
		if it.State == item.StateDone || it.State == item.StateAbandoned {
			return nil
		}
		if _, err := s.hub.Workspace(ctx, rec.Fork); !removed(err) {
			return err
		}
		if _, err := s.hub.Workspace(ctx, rec.Workspace); err != nil {
			return err
		}
		r = restore{fork: rec.Fork, change: rec.Change}
		if rec.Change != 0 {
			ch, err := s.hub.Change(ctx, rec.Workspace, rec.Change, hub.IncludeVersions)
			if err != nil {
				return err
			}
			r.title, r.intent, r.head = ch.Title, ch.Intent, ch.HeadSHA
			if len(ch.Versions) > 0 {
				r.head = ch.Versions[len(ch.Versions)-1].HeadSHA
			}
		}
		if err := s.beginRestore(ctx, n, r); err != nil {
			return err
		}
	}
	return s.restore(ctx, n, r)
}

// removed reports whether err is the hub's answer for a workspace it does
// not hold, which is what it answers for a fork it removed, and for a
// workspace the caller may not read.
func removed(err error) bool {
	var he *hub.Error
	return errors.As(err, &he) && he.Status == http.StatusNotFound
}

// restore goes on with the restore r of the item n from the step it
// recorded last.
func (s *Service) restore(ctx context.Context, n int64, r restore) error {
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	// The stored fork is forgotten while it is the expired one: once the
	// item has its new fork, forgetting would lose that one.
	rec, err := s.changes.Get(ctx, n)
	switch {
	case errors.Is(err, change.ErrNotFound):
	case err != nil:
		return err
	case rec.Fork == r.fork:
		if err := s.changes.Forget(ctx, n); err != nil {
			return err
		}
	}
	if rec, err = s.changes.EnsureFork(ctx, n); err != nil {
		return err
	}
	if r.change == 0 {
		return s.endRestore(ctx, n)
	}
	if r.step == "" {
		if it.State == item.StateAwaitingApproval {
			err = s.commitPlan(ctx, n, rec)
		} else if err = s.hub.CreateRef(ctx, rec.Fork, rec.Branch, r.head); exists(err) {
			// A call the daemon did not live to record created it.
			err = nil
		}
		if err != nil {
			return err
		}
		if err := s.setRestoreStep(ctx, n, restoreBranched); err != nil {
			return err
		}
		r.step = restoreBranched
	}
	if it.State == item.StateAwaitingApproval {
		// The plan was accepted at a commit of the expired fork, and only
		// what was accepted is activated (ADR 06): the plan takes the head
		// of the branch that holds the kept text, at every call until the
		// restore has ended.
		if err := s.plans.TakeRestored(ctx, n); err != nil {
			return err
		}
	}
	if r.step == restoreBranched {
		if rec, err = s.changes.OpenDraft(ctx, n, r.title, r.intent, ""); err != nil {
			return err
		}
		switch it.State {
		case item.StateImplementing, item.StateReviewing, item.StateLanding:
			if _, err := s.hub.SetChangeState(ctx, rec.Workspace, rec.Change, hub.ChangeOpen); err != nil {
				return err
			}
		}
		text := fmt.Sprintf("fork expired: change %s#%d continues as %s#%d", rec.Workspace, r.change, rec.Workspace, rec.Change)
		err := s.log.Tx(ctx, func(tx *event.Tx) error {
			if _, err := s.inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: restoredKind, Text: text}); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE impl_restores SET step = ? WHERE item = ?`, restoreNoted, n)
			return err
		})
		if err != nil {
			return err
		}
	}
	if it.State == item.StateReviewing || it.State == item.StateLanding {
		// A move that is refused was made meanwhile.
		if _, err := s.items.Transition(ctx, n, item.StateImplementing, restoredReason); err != nil && !errors.Is(err, item.ErrTransition) {
			return err
		}
	}
	return s.endRestore(ctx, n)
}

// absent reports whether err is the hub's answer for a ref the workspace
// does not have.
func absent(err error) bool {
	var he *hub.Error
	return errors.As(err, &he) && he.Status == http.StatusNotFound && he.Named("ref_not_found")
}

// exists reports whether err is the hub's answer for a branch that is
// there already.
func exists(err error) bool {
	var he *hub.Error
	return errors.As(err, &he) && he.Status == http.StatusConflict && he.Named("ref_exists")
}

// commitPlan commits the package text kept for the item n to the item's
// branch on its new fork, which rec names, on top of the fork's default
// branch: every file that was kept, as it was kept (ADR 06). The branch
// is on the new fork only through that commit, so a branch that is there
// is a commit a call the daemon did not live to record made; the hub
// would refuse a second one.
func (s *Service) commitPlan(ctx context.Context, n int64, rec change.Record) error {
	if _, err := s.hub.Ref(ctx, rec.Fork, rec.Branch); err == nil || !absent(err) {
		return err
	}
	kept, err := s.plans.Kept(ctx, n)
	if err != nil {
		return fmt.Errorf("item %d: the plan to restore its fork with: %w", n, err)
	}
	if len(kept.Files) == 0 {
		return fmt.Errorf("item %d: no file of its plan is kept to restore its fork with", n)
	}
	fork, err := s.hub.Workspace(ctx, rec.Fork)
	if err != nil {
		return err
	}
	files := make(map[string][]byte, len(kept.Files))
	for name, content := range kept.Files {
		files[kept.Dir+"/"+name] = content
	}
	return s.hub.Commit(ctx, rec.Fork, rec.Branch, fork.DefaultBranch, fmt.Sprintf("plan for item %d", n), files)
}

// decisionAnswered restores the fork of the item whose decision the
// event ev says was answered, unless the answer abandons the item: the
// answer of a kind another package declared has to find the fork there
// too.
func (s *Service) decisionAnswered(ctx context.Context, ev event.Event) {
	var data struct {
		Item   *int64 `json:"item"`
		Option string `json:"option"`
	}
	if err := json.Unmarshal(ev.Data, &data); err != nil || data.Item == nil || data.Option == OptionAbandon {
		return
	}
	if err := s.RestoreFork(ctx, *data.Item); err != nil && ctx.Err() == nil {
		fmt.Fprintf(s.logger, "item %d: restoring its fork: %s\n", *data.Item, refusal(err))
	}
}
