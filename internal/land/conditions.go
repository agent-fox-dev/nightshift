package land

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/policy"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/store"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// Condition names a landing condition that does not hold; empty when all
// hold. A condition another package registers goes by its name.
type Condition string

// The landing conditions' names, as an item's markers show them, and the
// name of a hub that cannot be asked.
const (
	CondPaused        Condition = "paused"
	CondWorkspaceRed  Condition = "workspace red"
	CondWorkspaceHeld Condition = "workspace held"
	CondOriginSync    Condition = "origin sync"
	CondHub           Condition = "the hub"
)

// ErrNotLanding is the error of an evaluation of an item that is not in
// landing.
var ErrNotLanding = errors.New("the item is not landing")

// namedCondition is a condition another package registered.
type namedCondition struct {
	name string
	fn   func(ctx context.Context, n int64) bool
}

// AddCondition registers fn as a landing condition named name, evaluated
// for every item in landing after the pause and before the workspace's
// state, in the order of registration: an item for which fn reports false
// waits under name. An empty name, or one registered already, is refused.
func (s *Service) AddCondition(name string, fn func(ctx context.Context, n int64) bool) error {
	if name == "" || fn == nil {
		return errors.New("a landing condition needs a name and a function")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.ContainsFunc(s.conditions, func(c namedCondition) bool { return c.name == name }) {
		return fmt.Errorf("the landing condition %q is registered already", name)
	}
	s.conditions = append(s.conditions, namedCondition{name, fn})
	return nil
}

// Conditions evaluates the landing conditions of the item n as its step
// does and returns the first that does not hold, or the empty Condition
// when all hold: the pause, the registered conditions, the workspace's
// state, then, with the hub, the policy and the sync from origin. The
// first three ask the hub nothing. CondHub is the answer while the hub
// cannot be used with the worker token, or within the wait after an error
// it answered for the item. An item that is not landing is an error.
func (s *Service) Conditions(ctx context.Context, n int64) (Condition, error) {
	it, err := s.cfg.Items.Get(ctx, n)
	if err != nil {
		return "", err
	}
	if it.State != item.StateLanding {
		return "", fmt.Errorf("item %d is %s: %w", n, it.State, ErrNotLanding)
	}
	if c, err := s.offline(ctx, it); c != "" || err != nil {
		return c, err
	}
	if c, err := s.hubWait(ctx, n); c != "" || err != nil {
		return c, err
	}
	unlock, err := s.lock(ctx, it.Workspace)
	if err != nil {
		return "", err
	}
	defer unlock()
	return s.online(ctx, it)
}

// offline is the first of the conditions that need no hub that does not
// hold for it: its pause, the registered conditions and its workspace's
// state.
func (s *Service) offline(ctx context.Context, it item.Item) (Condition, error) {
	if s.cfg.Sessions.Paused(it.Number) {
		return CondPaused, nil
	}
	return s.standing(ctx, it)
}

// standing is the first of the registered conditions and the workspace's
// state that does not hold for it.
func (s *Service) standing(ctx context.Context, it item.Item) (Condition, error) {
	s.mu.Lock()
	registered := slices.Clone(s.conditions)
	s.mu.Unlock()
	for _, c := range registered {
		if !c.fn(ctx, it.Number) {
			return Condition(c.name), nil
		}
	}
	ws, err := s.cfg.Workspaces.Get(ctx, it.Workspace)
	if err != nil {
		return "", err
	}
	switch ws.State {
	case workspace.Held:
		return CondWorkspaceHeld, nil
	case workspace.Red:
		rec, err := s.Landing(ctx, it.Number)
		if err != nil {
			return "", err
		}
		// A repair is what makes a red workspace green again.
		if !rec.Repair {
			return CondWorkspaceRed, nil
		}
	}
	return "", nil
}

// hubWait is CondHub while the hub cannot be used with the worker token,
// or before the time an error it answered for the item n set.
func (s *Service) hubWait(ctx context.Context, n int64) (Condition, error) {
	if !s.cfg.Hub.Available(hub.Worker) {
		return CondHub, nil
	}
	rec, err := s.Landing(ctx, n)
	if err != nil {
		return "", err
	}
	if s.cfg.Now().Before(rec.HubWaitUntil) {
		return CondHub, nil
	}
	return "", nil
}

// waitForHub has the hub asked nothing for the item n for the retry
// interval, after an error it answered.
func (s *Service) waitForHub(ctx context.Context, n int64) error {
	return s.updateItem(ctx, n, `hub_wait_until = ?`, store.FormatTime(s.cfg.Now().Add(s.cfg.RetryInterval)))
}

// online is the first of the conditions that need the hub that does not
// hold for it: the policy, then the sync from origin. A policy that does
// not require nightshift's checks holds the workspace. The caller holds
// the workspace's lock.
func (s *Service) online(ctx context.Context, it item.Item) (Condition, error) {
	doc, err := policy.Read(ctx, s.cfg.Hub, it.Workspace)
	if err != nil {
		return CondHub, s.waitForHub(ctx, it.Number)
	}
	if len(policy.Missing(doc)) > 0 {
		held, err := s.holdForPolicy(ctx, it.Workspace)
		if errors.Is(err, errPolicyUnread) {
			return CondHub, s.waitForHub(ctx, it.Number)
		}
		if held || err != nil {
			return CondWorkspaceHeld, err
		}
	}
	ok, err := s.synced(ctx, it.Workspace)
	if err != nil {
		return "", err
	}
	if !ok {
		return CondOriginSync, nil
	}
	return "", nil
}

// SetRepair marks the item n as a repair, so that its workspace's state
// red holds as green does for it, or removes the mark. An unknown item is
// item.ErrNotFound.
func (s *Service) SetRepair(ctx context.Context, n int64, on bool) error {
	if _, err := s.cfg.Items.Get(ctx, n); err != nil {
		return err
	}
	repair := 0
	if on {
		repair = 1
	}
	return s.updateItem(ctx, n, `repair = ?`, repair)
}

// Waiting names what the item n waits for in landing, from the store
// alone: CondPaused, a registered condition, the workspace's state or a
// sync that did not pass within the retry interval; empty for an item
// that waits for none of them or is not landing. A store that cannot be
// read is written to the logger, and names nothing: what the item waits
// for is not known then, and a name would claim a condition that may hold.
func (s *Service) Waiting(n int64) string {
	ctx := context.Background()
	it, err := s.cfg.Items.Get(ctx, n)
	if err != nil {
		return ""
	}
	return string(s.shown(ctx, it, s.cfg.Sessions.Paused(n)))
}

// shown is what waiting names for it, which paused says is paused or not;
// an error is written to the logger, and names nothing.
func (s *Service) shown(ctx context.Context, it item.Item, paused bool) Condition {
	c, err := s.waiting(ctx, it, paused)
	if err != nil {
		s.logf("item %d: what it waits for: %v", it.Number, err)
		return ""
	}
	return c
}

// waiting is what Waiting names for it, which paused says is paused or
// not, and the error of a store that cannot be read.
func (s *Service) waiting(ctx context.Context, it item.Item, paused bool) (Condition, error) {
	if it.State != item.StateLanding {
		return "", nil
	}
	if paused {
		return CondPaused, nil
	}
	if c, err := s.standing(ctx, it); c != "" || err != nil {
		return c, err
	}
	until, err := s.syncWait(ctx, it.Workspace)
	if err != nil {
		return "", err
	}
	if s.cfg.Now().Before(until) {
		return CondOriginSync, nil
	}
	return "", nil
}

// RegisterMarkers makes the item service show, for an item in landing,
// the marker workspace red, workspace held or origin sync that names what
// it waits for. A paused item's marker is the scheduler's, registered
// before these: they take the pause from it, since the scheduler's Paused
// reads the item, and with it its markers, again.
func (s *Service) RegisterMarkers() {
	s.cfg.Items.RegisterMarkerFunc(func(ctx context.Context, it item.Item) string {
		switch c := s.shown(ctx, it, slices.Contains(it.Markers, sched.MarkerPaused)); c {
		case CondWorkspaceRed, CondWorkspaceHeld, CondOriginSync:
			return string(c)
		}
		return ""
	})
}
