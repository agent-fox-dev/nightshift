package impl

import (
	"context"
	"errors"
	"path"
	"time"

	"github.com/agent-fox-dev/spec/afspec"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// GuardName is the name the dependency guard is registered under.
const GuardName = "dependency"

// guardInterval is how long the guard takes the head of a workspace's
// default branch to be the one it read.
const guardInterval = 30 * time.Second

// branchState is what the guard read of a workspace's default branch.
type branchState struct {
	// read is when the hub was last asked for the branch's head.
	read time.Time
	// name is the branch, and head its tip then.
	name, head string
	// finished is whether the package of each number asked for is
	// finished at head; a commit never changes, so it holds for as long
	// as head is the tip.
	finished map[string]bool
}

// DependencyGuard is the start guard of the packages an item's package
// depends on: it refuses a ready item, with the reason "package <NN> on
// <default branch>", while a package its tasks.json names as a dependency
// is not finished at the tip of the workspace's default branch: its
// directory is not there, it does not load, or it has an open task. The
// first such dependency in the plan's order is named. Any other item is
// allowed, a ready item without a package or a dependency too, and one
// that touches the files of another: items never wait for each other on
// files.
//
// The dependencies of an item are read once, from its change's head, or
// from the default branch for an item without a change. The hub is asked
// for the default branch's head at most once in 30 seconds per workspace,
// and for the packages at a head once. An error of the hub is the
// guard's error, which the scheduler treats as a refusal.
func (s *Service) DependencyGuard(ctx context.Context, it item.Item) (allowed bool, reason string, err error) {
	if it.State != item.StateReady {
		return true, "", nil
	}
	release := s.guarding.lock(it.Number)
	deps, err := s.dependencies(ctx, it)
	release()
	if err != nil || len(deps) == 0 {
		return err == nil, "", err
	}
	defer s.reading.lock(it.Workspace)()
	b, err := s.branch(ctx, it.Workspace)
	if err != nil {
		return false, "", err
	}
	for _, dep := range deps {
		done, known := b.finished[dep]
		if !known {
			if done, err = s.finished(ctx, it.Workspace, b.head, dep); err != nil {
				return false, "", err
			}
			b.finished[dep] = done
		}
		if !done {
			return false, "package " + dep + " on " + b.name, nil
		}
	}
	return true, "", nil
}

// branch is the default branch of the workspace slug as the guard last
// read it, read again from the hub when that is 30 seconds ago. The
// caller holds the workspace's lock of s.reading.
func (s *Service) branch(ctx context.Context, slug string) (*branchState, error) {
	now := s.clock()
	s.guard.Lock()
	b := s.branches[slug]
	s.guard.Unlock()
	if b != nil && now.Sub(b.read) < guardInterval {
		return b, nil
	}
	ws, err := s.hub.Workspace(ctx, slug)
	if err != nil {
		return nil, err
	}
	if b == nil || b.head != ws.HeadSHA {
		b = &branchState{head: ws.HeadSHA, finished: map[string]bool{}}
		s.guard.Lock()
		s.branches[slug] = b
		s.guard.Unlock()
	}
	b.read, b.name = now, ws.DefaultBranch
	return b, nil
}

// dependencies is the numbers of the packages the package of the item it
// depends on, in the plan's order, read from the hub and stored at the
// first call: none for an item no package is known of. The caller holds
// the item's lock of s.guarding.
func (s *Service) dependencies(ctx context.Context, it item.Item) ([]string, error) {
	st, err := s.read(ctx, it.Number)
	if err != nil || st.known {
		return st.dependencies, err
	}
	dir, err := s.packageDir(ctx, it)
	if errors.Is(err, ErrNoPackage) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// A planned item's package is on its change's branch alone; the hub
	// keeps a version's head readable in the workspace the change lands
	// in. An imported package is on the default branch.
	var ref string
	rec, err := s.changes.Get(ctx, it.Number)
	switch {
	case err == nil && rec.Change != 0:
		ch, err := s.hub.Change(ctx, rec.Workspace, rec.Change)
		if err != nil {
			return nil, err
		}
		ref = ch.HeadSHA
	case err == nil || errors.Is(err, change.ErrNotFound):
		release := s.reading.lock(it.Workspace)
		b, err := s.branch(ctx, it.Workspace)
		release()
		if err != nil {
			return nil, err
		}
		// The head of a branch state never changes: a new head is a new
		// state.
		ref = b.head
	default:
		return nil, err
	}
	spec, err := s.LoadPackage(ctx, it.Workspace, ref, dir)
	if err != nil {
		return nil, err
	}
	var deps []string
	if spec.Tasks != nil {
		for _, d := range spec.Tasks.Dependencies {
			deps = append(deps, d.Spec)
		}
	}
	return deps, s.storeDependencies(ctx, it.Number, dir, deps)
}

// finished reports whether the package with the number dep is finished
// in the repository of the workspace slug at the commit head: .specs
// holds a directory of that number there, the package in it loads, and it
// has no open task or its status ends its work.
func (s *Service) finished(ctx context.Context, slug, head, dep string) (bool, error) {
	entries, err := s.hub.Tree(ctx, slug, head, afspec.DefaultSpecDirName)
	if notThere(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Type != "tree" {
			continue
		}
		if number, _, err := afspec.ParseSpecDirName(e.Name); err != nil || number != dep {
			continue
		}
		spec, err := s.LoadPackage(ctx, slug, head, path.Join(afspec.DefaultSpecDirName, e.Name))
		if errors.Is(err, ErrPackage) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return spec.IsFinished(), nil
	}
	return false, nil
}
