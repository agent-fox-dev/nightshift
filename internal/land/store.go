package land

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

func init() {
	store.Register("land",
		// Per item: the version the release check was last reported on
		// and its status; the version of a land request sent and not yet
		// answered, 0 for none; the commit the change landed as; the
		// failed lands in a row with their reasons, as a JSON array, and
		// the time before which no land is asked again; the conflicts in
		// a row with the last report, as JSON; the version the person
		// approved; whether the item is a repair; and the time before
		// which the hub is not asked for it after an error. A time is
		// RFC 3339 in UTC, empty for none.
		`CREATE TABLE land_items (
			item INTEGER PRIMARY KEY,
			release_version INTEGER NOT NULL DEFAULT 0,
			release_status TEXT NOT NULL DEFAULT '',
			land_sent INTEGER NOT NULL DEFAULT 0,
			landed_sha TEXT NOT NULL DEFAULT '',
			failed_lands INTEGER NOT NULL DEFAULT 0,
			failure_reasons TEXT NOT NULL DEFAULT '[]',
			next_land_at TEXT NOT NULL DEFAULT '',
			conflicts INTEGER NOT NULL DEFAULT 0,
			last_conflict TEXT NOT NULL DEFAULT '',
			approved_version INTEGER NOT NULL DEFAULT 0,
			repair INTEGER NOT NULL DEFAULT 0,
			hub_wait_until TEXT NOT NULL DEFAULT ''
		)`,
		// Per workspace: the time before which it is not synced again.
		`CREATE TABLE land_workspaces (
			slug TEXT PRIMARY KEY,
			sync_wait_until TEXT NOT NULL DEFAULT ''
		)`,
		// Per workspace: the policy decision opened last, 0 for none.
		`ALTER TABLE land_workspaces ADD COLUMN policy_decision INTEGER NOT NULL DEFAULT 0`,
		// Per approval decision: the item it was opened on, the change and
		// the version it asks about, the package it was opened for, empty
		// for the item's own landing, and whether the rework of its
		// rejection was started.
		`CREATE TABLE land_approvals (
			decision INTEGER PRIMARY KEY,
			item INTEGER NOT NULL,
			workspace TEXT NOT NULL,
			change_number INTEGER NOT NULL,
			version INTEGER NOT NULL,
			owner TEXT NOT NULL DEFAULT '',
			reworked INTEGER NOT NULL DEFAULT 0
		)`,
		// Per item: the version of the conflict stored last, and the
		// conflict decision whose answer retry was carried out last, 0
		// for none.
		`ALTER TABLE land_items ADD COLUMN conflict_version INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE land_items ADD COLUMN retried_decision INTEGER NOT NULL DEFAULT 0`,
		// Per approval request whose decision is being opened: kept until
		// the decision is, so that a decision a stop left unkept is found
		// from the request it was opened for.
		`CREATE TABLE land_approval_requests (
			item INTEGER NOT NULL,
			workspace TEXT NOT NULL,
			change_number INTEGER NOT NULL,
			version INTEGER NOT NULL,
			owner TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (item, workspace, change_number, version, owner)
		)`,
		// Per item: the conflict decision opened last, 0 for none.
		`ALTER TABLE land_items ADD COLUMN conflict_decision INTEGER NOT NULL DEFAULT 0`,
	)
}

// Record is what the service keeps of an item's landing: the version
// its release check was last reported on and the status reported, the
// version of a land request sent and not yet answered (0 for none), the
// commit its change landed as, the failed lands in a row with their
// reasons and the time before which no land is asked again, the
// conflicts in a row with the last report and the version it was for,
// the conflict decision opened last and the one whose answer retry was
// carried out last, the version the person approved, whether it is a
// repair, and the time before which the hub is not asked for it after an
// error.
type Record struct {
	Item             int64
	ReleaseVersion   int
	Release          string
	LandSent         int
	LandedSHA        string
	FailedLands      int
	FailureReasons   []string
	NextLand         time.Time
	Conflicts        int
	LastConflict     *hub.ConflictReport
	ConflictVersion  int
	ConflictDecision int64
	RetriedDecision  int64
	ApprovedVersion  int
	Repair           bool
	HubWaitUntil     time.Time
}

// Landing returns what the service keeps of the landing of the item n;
// an item it keeps nothing of has an empty record.
func (s *Service) Landing(ctx context.Context, n int64) (Record, error) {
	rec := Record{Item: n}
	var reasons, nextLand, conflict, hubWait string
	var repair int
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT release_version, release_status, land_sent, landed_sha,
		failed_lands, failure_reasons, next_land_at, conflicts, last_conflict, conflict_version, conflict_decision, retried_decision,
		approved_version, repair, hub_wait_until
		FROM land_items WHERE item = ?`, n).Scan(&rec.ReleaseVersion, &rec.Release, &rec.LandSent, &rec.LandedSHA,
		&rec.FailedLands, &reasons, &nextLand, &rec.Conflicts, &conflict, &rec.ConflictVersion, &rec.ConflictDecision, &rec.RetriedDecision,
		&rec.ApprovedVersion, &repair, &hubWait)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, nil
	}
	if err != nil {
		return Record{}, fmt.Errorf("reading the landing of item %d: %w", n, err)
	}
	rec.Repair = repair != 0
	if err := json.Unmarshal([]byte(reasons), &rec.FailureReasons); err != nil {
		return Record{}, fmt.Errorf("the stored failures of item %d: %w", n, err)
	}
	if conflict != "" {
		rec.LastConflict = &hub.ConflictReport{}
		if err := json.Unmarshal([]byte(conflict), rec.LastConflict); err != nil {
			return Record{}, fmt.Errorf("the stored conflict of item %d: %w", n, err)
		}
	}
	if rec.NextLand, err = parseTime(nextLand); err != nil {
		return Record{}, fmt.Errorf("the stored next land of item %d: %w", n, err)
	}
	if rec.HubWaitUntil, err = parseTime(hubWait); err != nil {
		return Record{}, fmt.Errorf("the stored wait of item %d: %w", n, err)
	}
	return rec, nil
}

// updateItem sets the columns set names, with args, in the row of the
// item n, which it creates when there is none.
func (s *Service) updateItem(ctx context.Context, n int64, set string, args ...any) error {
	tx, err := s.cfg.Store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO land_items (item) VALUES (?)`, n); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE land_items SET `+set+` WHERE item = ?`, append(args, n)...); err != nil {
		return err
	}
	return tx.Commit()
}

// syncWait is the time before which the workspace slug is not synced
// again; zero for none.
func (s *Service) syncWait(ctx context.Context, slug string) (time.Time, error) {
	var until string
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT sync_wait_until FROM land_workspaces WHERE slug = ?`, slug).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("reading the sync of %s: %w", slug, err)
	}
	return parseTime(until)
}

// setSyncWait stores until as the time before which the workspace slug
// is not synced again.
func (s *Service) setSyncWait(ctx context.Context, slug string, until time.Time) error {
	_, err := s.cfg.Store.DB().ExecContext(ctx, `INSERT INTO land_workspaces (slug, sync_wait_until) VALUES (?, ?)
		ON CONFLICT (slug) DO UPDATE SET sync_wait_until = excluded.sync_wait_until`, slug, formatTime(until))
	return err
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, s)
}

// policyDecision is the id of the policy decision opened last for the
// workspace slug, 0 for none.
func (s *Service) policyDecision(ctx context.Context, slug string) (int64, error) {
	var id int64
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT policy_decision FROM land_workspaces WHERE slug = ?`, slug).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading the policy decision of %s: %w", slug, err)
	}
	return id, nil
}

// setPolicyDecision stores id as the policy decision opened last for the
// workspace slug.
func (s *Service) setPolicyDecision(ctx context.Context, slug string, id int64) error {
	_, err := s.cfg.Store.DB().ExecContext(ctx, `INSERT INTO land_workspaces (slug, policy_decision) VALUES (?, ?)
		ON CONFLICT (slug) DO UPDATE SET policy_decision = excluded.policy_decision`, slug, id)
	return err
}

// approvalRow is what the service keeps of an approval decision: the
// decision, the item it was opened on, the change and the version it
// asks about, its owner, empty for the item's own landing, and whether
// the rework of its rejection was started.
type approvalRow struct {
	decision  int64
	item      int64
	workspace string
	change    int64
	version   int
	owner     string
	reworked  bool
}

// putRequest keeps a, a request whose approval decision is about to be
// opened; its decision is not set.
func (s *Service) putRequest(ctx context.Context, a approvalRow) error {
	_, err := s.cfg.Store.DB().ExecContext(ctx, `INSERT OR IGNORE INTO land_approval_requests
		(item, workspace, change_number, version, owner) VALUES (?, ?, ?, ?, ?)`, a.item, a.workspace, a.change, a.version, a.owner)
	return err
}

// requestsOf is the requests of the item n whose decisions are not kept.
func (s *Service) requestsOf(ctx context.Context, n int64) ([]approvalRow, error) {
	rows, err := s.cfg.Store.DB().QueryContext(ctx, `SELECT workspace, change_number, version, owner
		FROM land_approval_requests WHERE item = ? ORDER BY workspace, change_number, version, owner`, n)
	if err != nil {
		return nil, fmt.Errorf("reading the approval requests of item %d: %w", n, err)
	}
	defer rows.Close()
	var out []approvalRow
	for rows.Next() {
		a := approvalRow{item: n}
		if err := rows.Scan(&a.workspace, &a.change, &a.version, &a.owner); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// keepApproval keeps a, an approval decision opened for its request, and
// forgets the request, in one transaction.
func (s *Service) keepApproval(ctx context.Context, a approvalRow) error {
	tx, err := s.cfg.Store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO land_approvals (decision, item, workspace, change_number, version, owner)
		VALUES (?, ?, ?, ?, ?, ?)`, a.decision, a.item, a.workspace, a.change, a.version, a.owner); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM land_approval_requests
		WHERE item = ? AND workspace = ? AND change_number = ? AND version = ? AND owner = ?`,
		a.item, a.workspace, a.change, a.version, a.owner); err != nil {
		return err
	}
	return tx.Commit()
}

// approvalOf is what the service keeps of the approval decision id, and
// whether it keeps anything.
func (s *Service) approvalOf(ctx context.Context, id int64) (approvalRow, bool, error) {
	a := approvalRow{decision: id}
	var reworked int
	err := s.cfg.Store.DB().QueryRowContext(ctx, `SELECT item, workspace, change_number, version, owner, reworked
		FROM land_approvals WHERE decision = ?`, id).Scan(&a.item, &a.workspace, &a.change, &a.version, &a.owner, &reworked)
	if errors.Is(err, sql.ErrNoRows) {
		return approvalRow{}, false, nil
	}
	if err != nil {
		return approvalRow{}, false, fmt.Errorf("reading the approval decision %d: %w", id, err)
	}
	a.reworked = reworked != 0
	return a, true, nil
}

// approvalsFor is the approval decisions kept for the version of the
// change of the workspace slug on the item n for owner, newest first.
func (s *Service) approvalsFor(ctx context.Context, n int64, slug string, change int64, version int, owner string) ([]int64, error) {
	rows, err := s.cfg.Store.DB().QueryContext(ctx, `SELECT decision FROM land_approvals
		WHERE item = ? AND workspace = ? AND change_number = ? AND version = ? AND owner = ? ORDER BY decision DESC`,
		n, slug, change, version, owner)
	if err != nil {
		return nil, fmt.Errorf("reading the approval decisions of item %d: %w", n, err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// setReworked stores that the rework of the rejection of the approval
// decision id was started.
func (s *Service) setReworked(ctx context.Context, id int64) error {
	_, err := s.cfg.Store.DB().ExecContext(ctx, `UPDATE land_approvals SET reworked = 1 WHERE decision = ?`, id)
	return err
}
