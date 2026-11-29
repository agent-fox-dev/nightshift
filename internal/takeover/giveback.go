package takeover

import (
	"context"
	"errors"
	"fmt"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// EntryGivenBack is the kind of the thread entry of a take-over's end.
const EntryGivenBack = "given_back"

// GiveBack ends the take-over of the item it, which a resume lets go; the
// daemon registers it with the scheduler's OnResume, so that `item
// resume` gives a taken-over item back (ADR 11). For an item that is not
// taken over it reads nothing and writes nothing.
//
// It reads the number of the current version of the item's change. A
// greater number than at the take-over is the person's version: for an
// item that is implementing, reviewing or landing every open decision of
// it is closed as superseded by that version, since it asks about one
// that will not land, and the steps of those states gate and review the
// version, which has no gate verdict. It starts nothing itself. Before an
// implementation, an item goes on with its step on the branch as the
// person left it. A version that cannot be read ends the take-over all
// the same, with no version and no decision closed: the pause is cleared
// by then, and the steps find a version that is not gated by themselves.
//
// The take-over is ended with the time and the version where it was read,
// a given_back entry that does not mark the thread unread is appended to
// the item's thread, and the event item.updated, in one transaction. It
// must not pause or resume: the scheduler calls it under its pause lock.
func (s *Service) GiveBack(ctx context.Context, it item.Item) error {
	n := it.Number
	rec, lasting, err := s.Lasting(ctx, n)
	if err != nil || !lasting {
		return err
	}
	var version *int
	if s.hub.Available(hub.Worker) {
		if v, err := s.versions.Version(ctx, n); err == nil {
			version = &v.Number
		}
	}
	var text string
	var closeErr error
	switch newer := version != nil && *version > rec.Version; {
	case version == nil:
		text = fmt.Sprintf("given back; the hub could not be asked for the version; continuing with %s", it.State)
	case newer && gatedHere(it.State):
		// A decision that could not be closed is the error, and the
		// take-over ends all the same: the pause is cleared already.
		closeErr = s.supersede(ctx, n, *version)
		text = fmt.Sprintf("given back with version %d (taken over at version %d); it is gated and reviewed", *version, rec.Version)
	case newer:
		text = fmt.Sprintf("given back with version %d; continuing with %s", *version, it.State)
	default:
		text = fmt.Sprintf("given back; continuing with %s", it.State)
	}
	err = s.log.Tx(ctx, func(tx *event.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE takeovers SET ended = ?, end_version = ? WHERE id = ? AND ended IS NULL`,
			s.clock().UnixNano(), version, rec.ID)
		if err != nil {
			return err
		}
		if ended, err := res.RowsAffected(); err != nil || ended == 0 {
			return err
		}
		if _, err := s.inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: EntryGivenBack, Text: text}); err != nil {
			return err
		}
		return item.AppendUpdated(tx, it)
	})
	if err != nil {
		err = fmt.Errorf("item %d: ending its take-over: %w", n, err)
	}
	return errors.Join(closeErr, err)
}

// gatedHere reports whether the step of state gates and reviews a version
// that has no gate verdict: those of implementing, reviewing and landing.
func gatedHere(state string) bool {
	return state == item.StateImplementing || state == item.StateReviewing || state == item.StateLanding
}

// supersede closes every open decision of the item n as superseded by
// the version; one closed meanwhile is left as it is.
func (s *Service) supersede(ctx context.Context, n int64, version int) error {
	open, err := s.inbox.OpenDecisions(ctx, n)
	if err != nil {
		return fmt.Errorf("item %d: reading its decisions: %w", n, err)
	}
	reason := fmt.Sprintf("superseded by version %d", version)
	for _, d := range open {
		if _, err := s.inbox.Close(ctx, d.ID, reason); err != nil && !errors.Is(err, inbox.ErrNotOpen) {
			return fmt.Errorf("item %d: closing decision %d: %w", n, d.ID, err)
		}
	}
	return nil
}
