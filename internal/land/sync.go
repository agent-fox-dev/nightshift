package land

import "context"

// SyncResult is what a sync from origin reported for a workspace's
// default branch: Branch is the branch, Result how the sync left it
// (empty for a branch the sync did not report), LocalSHA and OriginSHA
// its heads on the hub and at origin, and Err the error of a sync the hub
// did not answer with a result.
type SyncResult struct {
	Workspace, Branch, Result, LocalSHA, OriginSHA string
	Err                                            error
}

// The results of a sync that let a landing go on when no function is
// registered with OnSyncResult.
var passingSyncs = map[string]bool{"up_to_date": true, "ahead": true, "fast_forward": true}

// SyncOrigin syncs the workspace slug from origin with the worker token
// and returns what the sync reported for its default branch. It calls no
// function registered with OnSyncResult. The error is the sync's.
func (s *Service) SyncOrigin(ctx context.Context, slug string) (SyncResult, error) {
	res, err := s.cfg.Hub.Sync(ctx, slug)
	if err != nil {
		return SyncResult{Workspace: slug}, err
	}
	out := SyncResult{Workspace: slug, Branch: res.DefaultBranch}
	for _, b := range res.Branches {
		if b.Name == res.DefaultBranch {
			out.Result, out.LocalSHA, out.OriginSHA = b.Result, b.LocalSHA, b.OriginSHA
			break
		}
	}
	return out, nil
}

// OnSyncResult makes fn decide, from now on, whether the sync before a
// landing lets it go on: fn is given the result of every such sync, a
// failed one with Err set, before anything is reported, and the landing
// goes on only when it returns nil. It replaces the function registered
// before.
func (s *Service) OnSyncResult(fn func(ctx context.Context, res SyncResult) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onSync = fn
}

// synced runs the sync of the workspace slug before a landing and reports
// whether it lets the landing go on. A sync that does not is not sent
// again for the workspace for the retry interval, which answers false
// without a request. The caller holds the workspace's lock.
func (s *Service) synced(ctx context.Context, slug string) (bool, error) {
	until, err := s.syncWait(ctx, slug)
	if err != nil {
		return false, err
	}
	if s.cfg.Now().Before(until) {
		return false, nil
	}
	res, err := s.SyncOrigin(ctx, slug)
	res.Err = err
	s.mu.Lock()
	fn := s.onSync
	s.mu.Unlock()
	var ok bool
	if fn != nil {
		ok = fn(ctx, res) == nil
	} else {
		ok = err == nil && passingSyncs[res.Result]
	}
	if !ok {
		return false, s.setSyncWait(ctx, slug, s.cfg.Now().Add(s.cfg.RetryInterval))
	}
	return true, nil
}
