package publish

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/health"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/land"
)

// Timer is a timer AfterFunc started, which Stop stops before it fires.
type Timer interface {
	Stop() bool
}

// afterFunc is time.AfterFunc as a Config.AfterFunc.
func afterFunc(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }

// syncResults are the results of a sync for the default branch that are
// no failure of the sync.
var syncResults = map[string]bool{"up_to_date": true, "ahead": true, "created": true, "fast_forward": true, "diverged": true}

// syncTry is the next try of a sync that failed, pending on its timer.
type syncTry struct{ timer Timer }

// syncStop is the error of a sync whose result stops its caller: a sync
// that failed, an origin that diverged, or a tip that failed the health
// command. Any other error of the handling, of the store, of the hub that
// could not be asked or of a health command that could not run, is not
// what origin reported and is not one.
type syncStop struct{ err error }

func (e *syncStop) Error() string { return e.err.Error() }
func (e *syncStop) Unwrap() error { return e.err }

// stop is err as a sync's result that stops the caller, nil for nil.
func stop(err error) error {
	if err == nil {
		return nil
	}
	return &syncStop{err}
}

// HandleSync handles what a sync from origin reported for the default
// branch of a workspace, whoever ran it (the landing before a landing, or
// this service), and returns nil only when work can go on: for
// up_to_date, ahead and created, and for a fast_forward once the health
// command passed on the new tip. A diverged origin holds the workspace,
// with an origin decision on the workspace's thread. A sync that failed
// (an error answer of the hub, the default branch reported reset,
// name_conflict or not at all) is an error with the reason, and is tried
// again by the service a RetryInterval later, for at most Retries further
// tries in a row; a failure handed over while a try is pending is not
// counted, and the one after the last try holds the workspace as a
// refused push does. A sync the hub could not be asked for says nothing
// of origin and counts nothing. Any other result ends the tries.
func (s *Service) HandleSync(ctx context.Context, r land.SyncResult) error {
	unlock, err := s.lock(ctx, r.Workspace)
	if err != nil {
		return err
	}
	defer unlock()
	return s.handle(ctx, r)
}

// Sync syncs the workspace slug from origin through the landing's
// SyncOrigin and handles its result, or its error, as HandleSync does.
// The caller holds the workspace's lock, as the step and a try do.
func (s *Service) Sync(ctx context.Context, slug string) error {
	res, err := s.cfg.Land.SyncOrigin(ctx, slug)
	res.Workspace, res.Err = slug, err
	return s.handle(ctx, res)
}

// handle is HandleSync under the workspace's lock.
func (s *Service) handle(ctx context.Context, r land.SyncResult) error {
	slug := r.Workspace
	var he *hub.Error
	switch {
	case r.Err != nil && (!errors.As(r.Err, &he) || he.Status == http.StatusUnauthorized):
		return s.unanswered(ctx, slug, fmt.Errorf("sync of %s from origin: %w", slug, r.Err))
	case r.Err != nil:
		return s.syncFailed(ctx, slug, nameOf(he)+": "+he.Message, fmt.Errorf("sync of %s from origin: %w", slug, r.Err))
	case r.Result == "":
		reason := "sync did not report " + r.Branch
		return s.syncFailed(ctx, slug, reason, errors.New(reason))
	case !syncResults[r.Result]:
		reason := "sync reported " + r.Result
		return s.syncFailed(ctx, slug, reason, errors.New(reason))
	}
	if err := s.syncsEnded(ctx, slug); err != nil {
		return err
	}
	switch r.Result {
	case "fast_forward":
		return s.verifyTip(ctx, slug, r.LocalSHA)
	case "diverged":
		return s.diverged(ctx, r)
	}
	// A tip whose health command a stop cut off, or could not run, is run
	// before the caller goes on: nothing lands on an unverified tip.
	commit, pending, err := s.cfg.Health.PendingTip(ctx, slug)
	if err != nil || !pending {
		return err
	}
	return s.verifyTip(ctx, slug, commit)
}

// verifyTip runs the health command on the tip commit of the workspace
// slug; a tip that fails it is a result that stops the caller.
func (s *Service) verifyTip(ctx context.Context, slug, commit string) error {
	err := s.cfg.Health.VerifyTip(ctx, slug, commit)
	if errors.Is(err, health.ErrUnhealthy) {
		return stop(err)
	}
	return err
}

// diverged holds the workspace of the sync r, whose origin and hub have
// diverged on the default branch, with the decision on the workspace's
// thread naming both heads, and returns the error that stops the caller.
func (s *Service) diverged(ctx context.Context, r land.SyncResult) error {
	th, err := s.cfg.Inbox.WorkspaceThread(ctx, r.Workspace)
	if err != nil {
		return err
	}
	question := fmt.Sprintf("Origin and the hub have diverged on %s of %s; retry when they are reconciled?", r.Branch, r.Workspace)
	evidence := []inbox.Evidence{{Label: "hub head", Text: r.LocalSHA}, {Label: "origin head", Text: r.OriginSHA}}
	if err := s.hold(ctx, r.Workspace, 0, th.ID, question, evidence); err != nil {
		return err
	}
	return stop(fmt.Errorf("origin and the hub have diverged on %s of %s", r.Branch, r.Workspace))
}

// syncFailed counts a failed sync of the workspace slug with reason and
// returns err. A failure while a try is pending is not counted. Otherwise
// the count grows by one and the next try is started for the interval,
// or, past the further tries, the workspace is held and the count starts
// again.
func (s *Service) syncFailed(ctx context.Context, slug, reason string, err error) error {
	err = stop(err)
	if s.tryPending(slug) {
		return err
	}
	row, rerr := s.row(ctx, slug)
	if rerr != nil {
		return rerr
	}
	failures := row.syncFailures + 1
	if failures > s.cfg.Retries {
		th, herr := s.cfg.Inbox.WorkspaceThread(ctx, slug)
		if herr != nil {
			return herr
		}
		question := fmt.Sprintf("The sync of %s from origin failed %d times in a row: %s; retry?", slug, failures, reason)
		if herr := s.hold(ctx, slug, 0, th.ID, question, []inbox.Evidence{{Label: "reason", Text: reason}}); herr != nil {
			return herr
		}
		if serr := s.setSyncs(ctx, slug, 0, zeroTime); serr != nil {
			return serr
		}
		return err
	}
	if serr := s.setSyncs(ctx, slug, failures, s.cfg.Now().Add(s.cfg.RetryInterval)); serr != nil {
		return serr
	}
	s.schedule(slug, s.cfg.RetryInterval)
	return err
}

// unanswered returns err, the error of a sync of the workspace slug the hub
// could not be asked for, and keeps tries that are under way going without
// counting it: it says nothing of origin.
func (s *Service) unanswered(ctx context.Context, slug string, err error) error {
	row, rerr := s.row(ctx, slug)
	if rerr != nil {
		return rerr
	}
	if row.syncFailures > 0 {
		s.schedule(slug, s.cfg.RetryInterval)
	}
	return err
}

// syncsEnded ends the tries of the syncs of the workspace slug, after a
// sync that did not fail: a pending try is stopped and the count starts
// again. A workspace with nothing counted is left as it is in the store.
func (s *Service) syncsEnded(ctx context.Context, slug string) error {
	s.mu.Lock()
	if t := s.tries[slug]; t != nil {
		t.timer.Stop()
		delete(s.tries, slug)
	}
	s.mu.Unlock()
	row, err := s.row(ctx, slug)
	if err != nil || (row.syncFailures == 0 && row.syncNext.IsZero()) {
		return err
	}
	return s.setSyncs(ctx, slug, 0, zeroTime)
}

// tryPending reports whether a try of the sync of the workspace slug is
// pending.
func (s *Service) tryPending(slug string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tries[slug] != nil
}

// schedule starts the try of the sync of the workspace slug after d,
// unless one is pending or the tries are stopped.
func (s *Service) schedule(slug string, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.tries[slug] != nil {
		return
	}
	t := &syncTry{}
	s.tries[slug] = t
	t.timer = s.cfg.AfterFunc(d, func() { s.runTry(slug, t) })
}

// runTry is the try t of the sync of the workspace slug, when its timer
// fires: under the workspace's lock it stops being pending, so that its
// own failure is counted, and the sync is run and handled. What a sync's
// result says is in the store and the inbox already; any other error, of
// the store among them, is written to the logger, and the next try is
// started for the interval unless the handling started one, so that a
// count the store did not keep still has a try after it.
func (s *Service) runTry(slug string, t *syncTry) {
	s.mu.Lock()
	if s.stopped || s.tries[slug] != t {
		s.mu.Unlock()
		return
	}
	s.running.Add(1)
	ctx := s.triesCtx
	s.mu.Unlock()
	defer s.running.Done()
	unlock, err := s.lock(ctx, slug)
	if err != nil {
		return
	}
	defer unlock()
	s.mu.Lock()
	current := s.tries[slug] == t
	if current {
		delete(s.tries, slug)
	}
	s.mu.Unlock()
	if !current {
		return
	}
	err = s.Sync(ctx, slug)
	if err == nil || ctx.Err() != nil {
		return
	}
	fmt.Fprintf(s.cfg.Logger, "workspace %s: a try of the sync from origin: %v\n", slug, err)
	var stopped *syncStop
	if !errors.As(err, &stopped) {
		s.schedule(slug, s.cfg.RetryInterval)
	}
}

// ResumeSyncs begins, at the start, a try of the sync of every workspace
// whose failed syncs a stopped daemon left counted, at the time stored
// for it, or at once when that time has passed.
func (s *Service) ResumeSyncs(ctx context.Context) error {
	rows, err := s.cfg.Store.DB().QueryContext(ctx, `SELECT workspace, sync_next FROM publish_workspaces WHERE sync_failures > 0`)
	if err != nil {
		return fmt.Errorf("the failed syncs: %w", err)
	}
	defer rows.Close()
	type due struct {
		slug string
		in   time.Duration
	}
	var tries []due
	for rows.Next() {
		var slug, next string
		if err := rows.Scan(&slug, &next); err != nil {
			return err
		}
		var in time.Duration
		if next != "" {
			at, err := time.Parse(time.RFC3339Nano, next)
			if err != nil {
				return fmt.Errorf("the time of the next sync of %s: %w", slug, err)
			}
			in = max(0, at.Sub(s.cfg.Now()))
		}
		tries = append(tries, due{slug, in})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range tries {
		s.schedule(d.slug, d.in)
	}
	return nil
}

// StopSyncs stops the tries of the syncs, at the daemon's stop: no timer
// fires from now on, a try under way is ended through its context and
// waited for while ctx lasts. The counts stay in the store for the next
// start.
func (s *Service) StopSyncs(ctx context.Context) error {
	s.mu.Lock()
	s.stopped = true
	for slug, t := range s.tries {
		t.timer.Stop()
		delete(s.tries, slug)
	}
	s.mu.Unlock()
	s.stopTries()
	done := make(chan struct{})
	go func() {
		s.running.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// setSyncs stores the count of failed syncs in a row of the workspace slug
// and the time of the next try, the zero time for none.
func (s *Service) setSyncs(ctx context.Context, slug string, failures int, next time.Time) error {
	at := ""
	if !next.IsZero() {
		at = next.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.cfg.Store.DB().ExecContext(ctx, `INSERT INTO publish_workspaces (workspace, sync_failures, sync_next) VALUES (?, ?, ?)
		ON CONFLICT (workspace) DO UPDATE SET sync_failures = excluded.sync_failures, sync_next = excluded.sync_next`,
		slug, failures, at)
	if err != nil {
		return fmt.Errorf("storing the failed syncs of %s: %w", slug, err)
	}
	return nil
}
