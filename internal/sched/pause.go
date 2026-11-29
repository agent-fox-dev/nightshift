package sched

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// MarkerPaused is the marker of an item a pause flag holds, its own or
// its workspace's.
const MarkerPaused = "paused"

// ReasonPaused is what a session of an item a pause holds waits for.
const ReasonPaused = "the resume"

// ErrConflict is the error of a pause or a resume the state of the item
// or the workspace refuses; its text says why.
var ErrConflict = errors.New("conflict")

// conflictError is an ErrConflict with its reason.
type conflictError struct{ message string }

func (e *conflictError) Error() string        { return e.message }
func (e *conflictError) Is(target error) bool { return target == ErrConflict }

func conflict(format string, args ...any) error {
	return &conflictError{fmt.Sprintf(format, args...)}
}

// Interrupter ends the running sessions of an item, each recorded as
// interrupted, and waits for their ends; *session.Service is one. A Runner
// that is one has the sessions of an item ended at the item's pause,
// those its step did not ask for among them.
type Interrupter interface {
	Interrupt(ctx context.Context, n int64) error
}

// itemHook is a function registered with OnPause or OnResume.
type itemHook func(ctx context.Context, it item.Item) error

// workspaceEvent is the data of the event workspace.updated of a pause
// and a resume.
type workspaceEvent struct {
	Workspace string `json:"workspace"`
	Paused    bool   `json:"paused"`
}

// loadPauses reads the pause flags the store holds.
func (s *Scheduler) loadPauses(ctx context.Context) error {
	s.pausedItems, s.pausedWorkspaces = map[int64]bool{}, map[string]bool{}
	rows, err := s.db.QueryContext(ctx, `SELECT item FROM sched_paused_items`)
	if err != nil {
		return fmt.Errorf("the paused items: %w", err)
	}
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return fmt.Errorf("the paused items: %w", err)
		}
		s.pausedItems[n] = true
	}
	rows.Close()
	rows, err = s.db.QueryContext(ctx, `SELECT workspace FROM sched_paused_workspaces`)
	if err != nil {
		return fmt.Errorf("the paused workspaces: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return fmt.Errorf("the paused workspaces: %w", err)
		}
		s.pausedWorkspaces[slug] = true
	}
	return rows.Err()
}

// heldLocked reports whether a pause flag holds it; s.mu is held.
func (s *Scheduler) heldLocked(it item.Item) bool {
	return s.pausedItems[it.Number] || s.pausedWorkspaces[it.Workspace]
}

// held reports whether a pause flag holds it.
func (s *Scheduler) held(it item.Item) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heldLocked(it)
}

// Paused reports whether the item n is held by its own pause flag or by
// its workspace's: no step of it is called and no session of it starts,
// of any class, until both are cleared.
func (s *Scheduler) Paused(n int64) bool {
	// The item is read for its workspace only while a workspace is
	// paused: a read works out all of the item's markers.
	s.mu.Lock()
	own, workspaces := s.pausedItems[n], len(s.pausedWorkspaces) > 0
	s.mu.Unlock()
	if own || !workspaces {
		return own
	}
	it, err := s.c.Items.Get(context.Background(), n)
	if err != nil {
		it = item.Item{Number: n}
	}
	return s.held(it)
}

// WorkspacePaused reports whether the workspace slug's pause flag is set.
func (s *Scheduler) WorkspacePaused(slug string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pausedWorkspaces[slug]
}

// OnPause makes fn be called with every item a pause holds from now on,
// once its step and its sessions have ended: at the item's pause, and at
// its workspace's for each of its items no flag held before. An error is
// written to the log. fn must not pause or resume.
func (s *Scheduler) OnPause(fn func(ctx context.Context, it item.Item) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onPause = append(s.onPause, fn)
}

// OnResume makes fn be called with every item a resume lets go from now
// on: at the item's resume, unless its workspace is paused, and at its
// workspace's for each of its items whose own flag is not set. An error is
// written to the log. fn must not pause or resume.
func (s *Scheduler) OnResume(fn func(ctx context.Context, it item.Item) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onResume = append(s.onResume, fn)
}

// pausedCheck holds a session of an item a pause flag holds, whatever
// its class.
func (s *Scheduler) pausedCheck(_ context.Context, _ *request, it item.Item) (string, error) {
	if s.held(it) {
		return ReasonPaused, nil
	}
	return "", nil
}

// ended reports whether the item is done or abandoned, which no pause
// changes.
func ended(it item.Item) bool { return it.State == item.StateDone || it.State == item.StateAbandoned }

// PauseItem sets the item n's pause flag and appends item.updated, then
// cancels its running step, ends its running sessions as interrupted and
// calls the OnPause hooks; its state is kept. It returns the item as it
// is then. An unknown item is an error wrapping item.ErrNotFound; an item
// that is done or abandoned, or that a pause flag holds already, is
// refused with ErrConflict, and nothing changes. Once the flag is set the
// pause goes on to its hooks though ctx ends, which PauseItem then
// returns the error of.
func (s *Scheduler) PauseItem(ctx context.Context, n int64) (item.Item, error) {
	if err := s.pauseItem(ctx, n, false, nil); err != nil {
		return item.Item{}, err
	}
	return s.c.Items.Get(ctx, n)
}

// HoldItem is the pause of the item n for a part of the daemon that must
// hold it whatever holds it already, such as a take-over (ADR 11): it sets
// the item's own pause flag with every effect PauseItem has, also while
// its workspace's flag holds it, so that the workspace's resume does not
// let it go; where the item's own flag is set already it sets nothing.
// with, when it is not nil, writes what the hold is for in the
// transaction that sets the flag, or in one of its own where the flag is
// set already, under the lock a pause and a resume take, so that a resume
// finds both or neither. An unknown item is an error wrapping
// item.ErrNotFound, one that is done or abandoned ErrConflict, and an
// error of with is returned; nothing changes then.
func (s *Scheduler) HoldItem(ctx context.Context, n int64, with func(tx *event.Tx) error) error {
	return s.pauseItem(ctx, n, true, with)
}

// pauseItem sets the item n's own pause flag and holds the item, as
// PauseItem does; hold is whether an item a flag holds already is held
// all the same, and one its own flag holds left as it is, rather than
// refused, and with, when not nil, is written with the flag, as HoldItem
// says.
func (s *Scheduler) pauseItem(ctx context.Context, n int64, hold bool, with func(tx *event.Tx) error) error {
	s.pausing.Lock()
	locked := true
	defer func() {
		if locked {
			s.pausing.Unlock()
		}
	}()
	it, err := s.c.Items.Get(ctx, n)
	if err != nil {
		return err
	}
	s.mu.Lock()
	own := s.pausedItems[n]
	s.mu.Unlock()
	switch {
	case ended(it):
		return conflict("item %d is %s", n, it.State)
	case hold && own && with == nil:
		return nil
	case hold && own:
		return s.c.Log.Tx(ctx, with)
	case !hold && s.held(it):
		return conflict("item %d is already paused", n)
	}
	err = s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sched_paused_items (item) VALUES (?)`, n); err != nil {
			return err
		}
		if with != nil {
			if err := with(tx); err != nil {
				return err
			}
		}
		return item.AppendUpdated(tx, it)
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.pausedItems[n] = true
	s.mu.Unlock()
	locked = false
	return s.holdAndUnlock(ctx, func(context.Context) []item.Item { return []item.Item{it} })
}

// ResumeItem clears the item n's pause flag and appends item.updated;
// unless its workspace is paused, it then calls the OnResume hooks,
// carries out the answers held while it was paused, in the order they
// were given, and wakes a pass, which calls the step of its state: the
// item is held until its held answers are carried out. It returns the
// item as it is then. An unknown item is an error wrapping
// item.ErrNotFound; an item whose own flag is not set is refused with
// ErrConflict, and nothing changes.
func (s *Scheduler) ResumeItem(ctx context.Context, n int64) (item.Item, error) {
	s.pausing.Lock()
	defer s.pausing.Unlock()
	it, err := s.c.Items.Get(ctx, n)
	if err != nil {
		return item.Item{}, err
	}
	s.mu.Lock()
	own, withWorkspace := s.pausedItems[n], s.pausedWorkspaces[it.Workspace]
	s.mu.Unlock()
	switch {
	case !own && withWorkspace:
		return item.Item{}, conflict("item %d is paused with its workspace %s", n, it.Workspace)
	case !own:
		return item.Item{}, conflict("item %d is not paused", n)
	}
	err = s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sched_paused_items WHERE item = ?`, n); err != nil {
			return err
		}
		return item.AppendUpdated(tx, it)
	})
	if err != nil {
		return item.Item{}, err
	}
	s.mu.Lock()
	delete(s.pausedItems, n)
	s.mu.Unlock()
	if !withWorkspace {
		// The flag is cleared: what follows it is done though the caller
		// goes away.
		s.release(context.WithoutCancel(ctx), []item.Item{it})
	}
	return s.c.Items.Get(ctx, n)
}

// PauseWorkspace sets the workspace slug's pause flag and appends
// workspace.updated, then holds every item of it no flag held before, as
// PauseItem does. It returns the workspace. A workspace that is not
// registered is an error wrapping workspace.ErrNotFound; a paused one is
// refused with ErrConflict, and nothing changes.
func (s *Scheduler) PauseWorkspace(ctx context.Context, slug string) (workspace.Workspace, error) {
	return s.setWorkspacePaused(ctx, slug, true)
}

// ResumeWorkspace clears the workspace slug's pause flag and appends
// workspace.updated, then lets go every item of it whose own flag is not
// set, as ResumeItem does; an item paused by itself stays paused. It
// returns the workspace. A workspace that is not registered is an error
// wrapping workspace.ErrNotFound; one that is not paused is refused with
// ErrConflict, and nothing changes.
func (s *Scheduler) ResumeWorkspace(ctx context.Context, slug string) (workspace.Workspace, error) {
	return s.setWorkspacePaused(ctx, slug, false)
}

// setWorkspacePaused sets or clears the workspace slug's pause flag, and
// holds or lets go the items of it that only its flag changes.
func (s *Scheduler) setWorkspacePaused(ctx context.Context, slug string, paused bool) (workspace.Workspace, error) {
	s.pausing.Lock()
	locked := true
	defer func() {
		if locked {
			s.pausing.Unlock()
		}
	}()
	if s.c.Workspaces == nil {
		return workspace.Workspace{}, fmt.Errorf("%s: %w", slug, workspace.ErrNotFound)
	}
	w, err := s.c.Workspaces.Get(ctx, slug)
	if err != nil {
		return workspace.Workspace{}, err
	}
	switch was := s.WorkspacePaused(slug); {
	case was && paused:
		return workspace.Workspace{}, conflict("workspace %s is already paused", slug)
	case !was && !paused:
		return workspace.Workspace{}, conflict("workspace %s is not paused", slug)
	}
	err = s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		query := `DELETE FROM sched_paused_workspaces WHERE workspace = ?`
		if paused {
			query = `INSERT INTO sched_paused_workspaces (workspace) VALUES (?)`
		}
		if _, err := tx.ExecContext(ctx, query, slug); err != nil {
			return err
		}
		return tx.Append("workspace.updated", workspaceEvent{Workspace: slug, Paused: paused})
	})
	if err != nil {
		return workspace.Workspace{}, err
	}
	s.mu.Lock()
	if paused {
		s.pausedWorkspaces[slug] = true
	} else {
		delete(s.pausedWorkspaces, slug)
	}
	s.mu.Unlock()
	// The items are listed once the flag is set: one created since is
	// held from its creation, and every other is in the list.
	changed := func(ctx context.Context) []item.Item {
		items, err := s.c.Items.List(ctx, item.Filter{Workspace: slug})
		if err != nil {
			fmt.Fprintf(s.c.Logger, "workspace %s: listing its items: %v\n", slug, err)
			return nil
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return slices.DeleteFunc(items, func(it item.Item) bool { return ended(it) || s.pausedItems[it.Number] })
	}
	if paused {
		locked = false
		return w, s.holdAndUnlock(ctx, changed)
	}
	detached := context.WithoutCancel(ctx)
	s.release(detached, changed(detached))
	return w, nil
}

// holdAndUnlock holds the items that items gives, then unlocks s.pausing,
// which is held. It returns once that is done, or with ctx's error when
// ctx ends before: the hold goes on then, since the flag is set and the
// hooks of every held item are due whatever became of the caller.
func (s *Scheduler) holdAndUnlock(ctx context.Context, items func(context.Context) []item.Item) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer s.pausing.Unlock()
		detached := context.WithoutCancel(ctx)
		s.hold(detached, items(detached))
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// hold ends what runs of the items a flag now holds: it cancels each
// one's step, ends its sessions as interrupted, waits until the step and
// the sessions have returned, then calls the OnPause hooks. No step of
// them starts once the flag is set.
func (s *Scheduler) hold(ctx context.Context, items []item.Item) {
	numbers := make([]int64, len(items))
	for i, it := range items {
		numbers[i] = it.Number
	}
	s.quiesce(ctx, numbers, nil, true)
	s.mu.Lock()
	hooks := slices.Clone(s.onPause)
	s.mu.Unlock()
	for _, it := range items {
		s.callHooks(ctx, "pause", hooks, it)
	}
}

// release lets go the items no flag holds any more: it calls the
// OnResume hooks, carries out the answers held for each, and wakes a
// pass. An item whose held answers are not all carried out stays held,
// and the passes go on with them. s.pausing is held.
func (s *Scheduler) release(ctx context.Context, items []item.Item) {
	s.mu.Lock()
	hooks := slices.Clone(s.onResume)
	s.mu.Unlock()
	for _, it := range items {
		s.callHooks(ctx, "resume", hooks, it)
		if err := s.carryOutHeld(ctx, it.Number); err != nil {
			fmt.Fprintf(s.c.Logger, "item %d: carrying out the answers held while it was paused: %v\n", it.Number, err)
		}
	}
	s.Wake()
}

// carryOutLeft carries out the held answers of the items no pause holds:
// those a resume could not carry out, and those a daemon that died after
// it cleared the flag left. A pause or a resume under way is not waited
// for; the next pass comes back to them.
func (s *Scheduler) carryOutLeft(ctx context.Context) {
	if !s.pausing.TryLock() {
		return
	}
	defer s.pausing.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT item FROM sched_held_answers ORDER BY item`)
	if err != nil {
		return
	}
	var numbers []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			break
		}
		numbers = append(numbers, n)
	}
	rows.Close()
	for _, n := range numbers {
		it, err := s.c.Items.Get(ctx, n)
		switch {
		case errors.Is(err, item.ErrNotFound):
			_, err = s.db.ExecContext(ctx, `DELETE FROM sched_held_answers WHERE item = ?`, n)
		case err == nil && !s.held(it):
			err = s.carryOutHeld(ctx, n)
		}
		// An answer that cannot be carried out is tried at every pass and
		// written to the log once.
		switch text := fmt.Sprint(err); {
		case err == nil:
			delete(s.heldErrors, n)
		case ctx.Err() == nil && s.heldErrors[n] != text:
			s.heldErrors[n] = text
			fmt.Fprintf(s.c.Logger, "item %d: carrying out the answers held while it was paused: %v\n", n, err)
		}
	}
}

// callHooks calls each of hooks with it, and writes an error to the log.
func (s *Scheduler) callHooks(ctx context.Context, what string, hooks []itemHook, it item.Item) {
	for _, fn := range hooks {
		if err := fn(ctx, it); err != nil {
			fmt.Fprintf(s.c.Logger, "item %d: a %s hook: %v\n", it.Number, what, err)
		}
	}
}

// holdAnswer keeps the answer of the decision d when a pause flag holds
// its item, and reports whether it did; a second call for the answer
// keeps it once.
func (s *Scheduler) holdAnswer(ctx context.Context, d inbox.Decision) (bool, error) {
	s.pausing.Lock()
	defer s.pausing.Unlock()
	it, err := s.c.Items.Get(ctx, d.Item)
	if err != nil || !s.held(it) {
		return false, nil
	}
	err = s.c.Log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sched_held_answers (decision, item) VALUES (?, ?) ON CONFLICT (decision) DO NOTHING`, d.ID, d.Item)
		return err
	})
	return err == nil, err
}

// carryOutHeld carries out the answers held for the item n, in the order
// they were given, reading each from the inbox; one that fails stops the
// rest, which the next pass comes back to. s.pausing is held.
func (s *Scheduler) carryOutHeld(ctx context.Context, n int64) error {
	type heldAnswer struct {
		seq int64
		d   inbox.Decision
	}
	rows, err := s.db.QueryContext(ctx, `SELECT seq, decision FROM sched_held_answers WHERE item = ? ORDER BY seq`, n)
	if err != nil {
		return err
	}
	var held []heldAnswer
	for rows.Next() {
		var h heldAnswer
		if err := rows.Scan(&h.seq, &h.d.ID); err != nil {
			rows.Close()
			return err
		}
		held = append(held, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for i, h := range held {
		// A decision that is gone, with its workspace, has no answer and
		// only its row is removed.
		if d, err := s.c.Inbox.Decision(ctx, h.d.ID); err == nil {
			held[i].d = d
		} else if !errors.Is(err, inbox.ErrNotFound) {
			return err
		}
	}
	slices.SortStableFunc(held, func(a, b heldAnswer) int {
		return cmp.Or(answerTime(a.d).Compare(answerTime(b.d)), cmp.Compare(a.seq, b.seq))
	})
	for _, h := range held {
		if h.d.Answer != nil {
			if fn := s.answers[answerKey{h.d.Kind, h.d.Answer.Option}]; fn != nil {
				if err := fn(ctx, h.d); err != nil {
					return fmt.Errorf("decision %d: %w", h.d.ID, err)
				}
			}
		}
		if err := s.settle(ctx, h.d.ID); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM sched_held_answers WHERE seq = ?`, h.seq); err != nil {
			return err
		}
	}
	return nil
}

// answerTime is the time d was answered, zero for none.
func answerTime(d inbox.Decision) time.Time {
	if d.Answer == nil {
		return time.Time{}
	}
	return d.Answer.Time
}

// DecorateWorkspace adds the member paused, whether the workspace's pause
// flag is set, to the workspace object of slug; the daemon registers it
// with workspace.Service.Decorate.
func (s *Scheduler) DecorateWorkspace(slug string, obj map[string]any) {
	obj["paused"] = s.WorkspacePaused(slug)
}

// WorkspaceRemoved clears the pause flag of the workspace slug, which is
// no longer registered: one added again under its slug is not paused. The
// daemon registers it with workspace.Service.OnRemoved.
func (s *Scheduler) WorkspaceRemoved(ctx context.Context, slug string) {
	s.pausing.Lock()
	defer s.pausing.Unlock()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sched_paused_workspaces WHERE workspace = ?`, slug); err != nil {
		fmt.Fprintf(s.c.Logger, "workspace %s: clearing its pause flag: %v\n", slug, err)
		return
	}
	s.mu.Lock()
	delete(s.pausedWorkspaces, slug)
	s.mu.Unlock()
}

// Stop ends the passes, so that no step is called and no session starts
// any more, ends the context of the running steps and of the started
// sessions, which end as interrupted, and fails every waiting request
// with ErrStopped: the daemon's shutdown step "sessions". It does not
// wait; Wait does.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	s.stop()
	for _, r := range s.queue {
		r.err = ErrStopped
		close(r.start)
	}
	s.queue = nil
	for r := range s.active {
		r.cancel()
	}
}

// Wait waits until every step, the flush and every started session have
// returned, or ctx ends. Once Stop was called none begins after it
// returned.
func (s *Scheduler) Wait(ctx context.Context) error {
	for {
		s.mu.Lock()
		idle := s.idle
		s.mu.Unlock()
		if idle == nil {
			return nil
		}
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
