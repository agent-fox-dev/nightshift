package impl

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// Review is a reviewer's verdict on one version of an item's change, as
// it is stored with the version: the verdict, agree or object, the
// findings it came with, and the decision a disagreement about it opened,
// 0 for none.
type Review struct {
	Change   int64
	Version  int
	Verdict  string
	Findings []Finding
	Decision int64
}

// PackageDir is the directory of the package the item n implements, as
// the steps of the item read it: a reviewer is told where the plan of
// what it reviews is.
func (s *Service) PackageDir(ctx context.Context, n int64) (string, error) {
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return "", err
	}
	return s.packageDir(ctx, it)
}

// StoreReview stores a reviewer's verdict on the version of the change of
// the item n, with its findings, and counts it, in one transaction: an
// agreement ends the item's reviews without one, an objection is one
// more. A version has one verdict, the first that is stored: a call
// repeated for it changes and counts nothing. A verdict that is neither
// agree nor object is ErrInvalid.
func (s *Service) StoreReview(ctx context.Context, n, change int64, version int, verdict string, findings []Finding) error {
	if verdict != session.VerdictAgree && verdict != session.VerdictObject {
		return fmt.Errorf("item %d: %w: a review's verdict is %s or %s, not %q", n, ErrInvalid, session.VerdictAgree, session.VerdictObject, verdict)
	}
	if findings == nil {
		findings = []Finding{}
	}
	list, err := json.Marshal(findings)
	if err != nil {
		return err
	}
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		var stored string
		err := tx.QueryRowContext(ctx, `SELECT review_verdict FROM impl_versions WHERE item = ? AND change_number = ? AND version = ?`,
			n, change, version).Scan(&stored)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if stored != "" {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO impl_versions (item, change_number, version, review_verdict, review_findings) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (item, change_number, version) DO UPDATE SET review_verdict = excluded.review_verdict,
				review_findings = excluded.review_findings`, n, change, version, verdict, string(list)); err != nil {
			return err
		}
		count := `impl_items.objections + 1`
		first := 1
		if verdict == session.VerdictAgree {
			count, first = `0`, 0
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO impl_items (item, objections) VALUES (?, ?)
			ON CONFLICT (item) DO UPDATE SET objections = `+count, n, first)
		return err
	})
}

// Reviews is the verdicts the reviewers gave on the versions of the
// changes of the item n, in the order the versions were first dealt
// with.
func (s *Service) Reviews(ctx context.Context, n int64) ([]Review, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT change_number, version, review_verdict, review_findings, review_decision FROM impl_versions
		WHERE item = ? AND review_verdict <> '' ORDER BY rowid`, n)
	if err != nil {
		return nil, fmt.Errorf("item %d: reading its reviews: %w", n, err)
	}
	defer rows.Close()
	var out []Review
	for rows.Next() {
		var r Review
		var list string
		if err := rows.Scan(&r.Change, &r.Version, &r.Verdict, &list, &r.Decision); err != nil {
			return nil, fmt.Errorf("item %d: reading its reviews: %w", n, err)
		}
		if err := json.Unmarshal([]byte(list), &r.Findings); err != nil {
			return nil, fmt.Errorf("item %d: reading the findings of the review of version %d: %w", n, r.Version, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("item %d: reading its reviews: %w", n, err)
	}
	return out, nil
}

// Objections is how many reviews of the item n objected since the last
// that agreed. An answer to a disagreement does not set it back.
func (s *Service) Objections(ctx context.Context, n int64) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT objections FROM impl_items WHERE item = ?`, n).Scan(&count)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("item %d: reading its reviews without an agreement: %w", n, err)
	}
	return count, nil
}

// SetReviewDecision notes the decision the review of the version of the
// change of the item n opened, so that the review opens no second one.
func (s *Service) SetReviewDecision(ctx context.Context, n, change int64, version int, decision int64) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE impl_versions SET review_decision = ? WHERE item = ? AND change_number = ? AND version = ?`,
			decision, n, change, version)
		return err
	})
}
