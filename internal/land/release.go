package land

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// ErrLanded is the error of a withdrawal of the release check of an item
// whose change has landed.
var ErrLanded = errors.New("the item's change has landed")

// releaseReporting is the stored status of a release check while a report
// of it is at the hub, and after one whose answer was lost: the hub may
// hold it passed, so a withdrawal takes it for passed, and a land reports
// it passed first.
const releaseReporting = "reporting"

// Run calls Pass at once and then every pass interval until ctx ends. A
// pass that fails is written to the logger; the next one tries again.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.PassInterval)
	defer ticker.Stop()
	for {
		if err := s.Pass(ctx); err != nil && ctx.Err() == nil && s.cfg.Logger != nil {
			fmt.Fprintf(s.cfg.Logger, "landing: %v\n", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Pass evaluates again the conditions of the items in landing whose
// release check is stored as passed, or as being reported, and whose
// change has not landed, and
// reports the release check failed, with the condition's name as the
// summary, for each that waits paused, for its workspace's state or for a
// registered condition, so that the hub refuses a land asked for by other
// means. The release check of each is reported failed once: its stored
// status is failed from then on. A sync that does not pass withdraws
// nothing, since it is the sync of the next landing. A store that cannot
// be read for an item is the pass's error, and withdraws nothing for it.
func (s *Service) Pass(ctx context.Context) error {
	rows, err := s.cfg.Store.DB().QueryContext(ctx, `SELECT item FROM land_items
		WHERE release_status IN (?, ?) AND landed_sha = '' ORDER BY item`, hub.CheckPassed, releaseReporting)
	if err != nil {
		return fmt.Errorf("reading the released items: %w", err)
	}
	var numbers []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		numbers = append(numbers, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, n := range numbers {
		it, err := s.cfg.Items.Get(ctx, n)
		if errors.Is(err, item.ErrNotFound) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		c, err := s.waiting(ctx, it, s.cfg.Sessions.Paused(n))
		if err != nil {
			errs = append(errs, fmt.Errorf("item %d: %w", n, err))
			continue
		}
		if c == "" || c == CondOriginSync {
			continue
		}
		if err := s.withdrawReleased(ctx, n, string(c)); err != nil {
			errs = append(errs, fmt.Errorf("item %d: %w", n, err))
		}
	}
	return errors.Join(errs...)
}

// paused reports the release check of the item it, which a pause now
// holds, failed at once, when it is stored as passed, or as being
// reported, and its change has not landed.
func (s *Service) paused(ctx context.Context, it item.Item) error {
	it, err := s.cfg.Items.Get(ctx, it.Number)
	if err != nil || it.State != item.StateLanding {
		return err
	}
	return s.withdrawReleased(ctx, it.Number, string(CondPaused))
}

// withdrawReleased reports the release check of the item n failed with
// summary when it is stored as passed, or as being reported, and its
// change has not landed. The stored status is read with the release lock
// held, so that a report of the step that runs meanwhile is stored first.
func (s *Service) withdrawReleased(ctx context.Context, n int64, summary string) error {
	unlock, err := s.lockRelease(ctx, n)
	if err != nil {
		return err
	}
	defer unlock()
	rec, err := s.Landing(ctx, n)
	if err != nil {
		return err
	}
	if rec.LandedSHA != "" || (rec.Release != hub.CheckPassed && rec.Release != releaseReporting) {
		return nil
	}
	return s.reportRelease(ctx, n, 0, hub.CheckFailed, summary)
}

// Withdraw reports the release check of the item n failed with summary,
// whether or not it was reported passed, once no land of the item is
// being answered, and stores it so, so that the next land of the item
// reports it passed first. An item whose change landed, or lands while
// the call waits, is ErrLanded, and an item that is not landing yet
// another error; neither reports anything.
func (s *Service) Withdraw(ctx context.Context, n int64, summary string) error {
	it, err := s.withdrawable(ctx, n)
	if err != nil {
		return err
	}
	// A land of the item is answered under its workspace's lock.
	unlock, err := s.lock(ctx, it.Workspace)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := s.withdrawable(ctx, n); err != nil {
		return err
	}
	unlockRelease, err := s.lockRelease(ctx, n)
	if err != nil {
		return err
	}
	defer unlockRelease()
	return s.reportRelease(ctx, n, 0, hub.CheckFailed, summary)
}

// withdrawable returns the item n when its release check may be
// withdrawn: it is landing and its change has not landed.
func (s *Service) withdrawable(ctx context.Context, n int64) (item.Item, error) {
	it, err := s.cfg.Items.Get(ctx, n)
	if err != nil {
		return item.Item{}, err
	}
	switch it.State {
	case item.StateVerifying, item.StatePublishing, item.StateDone:
		return item.Item{}, fmt.Errorf("item %d is %s: %w", n, it.State, ErrLanded)
	case item.StateLanding:
	default:
		return item.Item{}, fmt.Errorf("item %d is %s: %w", n, it.State, ErrNotLanding)
	}
	rec, err := s.Landing(ctx, n)
	if err != nil {
		return item.Item{}, err
	}
	if rec.LandedSHA != "" {
		return item.Item{}, fmt.Errorf("item %d landed as %s: %w", n, rec.LandedSHA, ErrLanded)
	}
	return it, nil
}

// reportRelease reports the release check of the item n with status and
// summary and stores it so, on the version v, or on the version stored
// for 0; the caller holds the item's release lock, so that the hub and the
// store take the reports in one order. The status is stored as reporting
// while the report is at the hub, and as reported once the hub took it,
// whether or not the caller's context ended meanwhile.
func (s *Service) reportRelease(ctx context.Context, n int64, v int, status, summary string) error {
	set := func(ctx context.Context, status string) error {
		if v == 0 {
			return s.updateItem(ctx, n, `release_status = ?`, status)
		}
		return s.updateItem(ctx, n, `release_version = ?, release_status = ?`, v, status)
	}
	if err := set(ctx, releaseReporting); err != nil {
		return err
	}
	if err := s.cfg.Impl.ReportCheck(ctx, n, ReleaseCheck, status, summary); err != nil {
		return err
	}
	return set(context.WithoutCancel(ctx), status)
}
