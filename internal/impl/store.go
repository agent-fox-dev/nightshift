package impl

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/store"
)

func init() {
	store.Register("impl",
		// Per item: the directory of its package and the packages that one
		// depends on, NULL until they were read; the class its sessions are
		// asked with; the change and its version when the item's last
		// session was asked for; the files outside the plan last written to
		// its thread, NULL until one was; how many gates failed in a row,
		// with the reason of the first, and how many reviews objected since
		// the last that agreed; and the number of its newest finding.
		`CREATE TABLE impl_items (
			item INTEGER PRIMARY KEY,
			package_dir TEXT NOT NULL DEFAULT '',
			dependencies TEXT,
			class INTEGER NOT NULL DEFAULT 0,
			start_change INTEGER NOT NULL DEFAULT 0,
			start_version INTEGER NOT NULL DEFAULT 0,
			outside_plan TEXT,
			failed_gates INTEGER NOT NULL DEFAULT 0,
			gate_failure TEXT NOT NULL DEFAULT '',
			objections INTEGER NOT NULL DEFAULT 0,
			last_finding INTEGER NOT NULL DEFAULT 0
		)`,
		// The findings of an item in the order they were stored: what the
		// implementer has to fix or answer, the session a finding was given
		// to, the reply it got, and whether an accepted rework settled it.
		`CREATE TABLE impl_findings (
			item INTEGER NOT NULL,
			id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			source TEXT NOT NULL,
			text TEXT NOT NULL,
			file TEXT NOT NULL DEFAULT '',
			line INTEGER NOT NULL DEFAULT 0,
			criterion TEXT NOT NULL DEFAULT '',
			output TEXT NOT NULL DEFAULT '',
			binding INTEGER NOT NULL DEFAULT 0,
			session TEXT NOT NULL DEFAULT '',
			reply_action TEXT NOT NULL DEFAULT '',
			reply_text TEXT NOT NULL DEFAULT '',
			history INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (item, id)
		)`,
		// The versions of an item's change nightshift has dealt with:
		// whether the version was evaluated and the decision its blocked
		// paths opened, the gate's verdict with its summary and the end of
		// its output, and the reviewer's verdict; a verdict is empty until
		// there is one.
		`CREATE TABLE impl_versions (
			item INTEGER NOT NULL,
			change_number INTEGER NOT NULL,
			version INTEGER NOT NULL,
			head TEXT NOT NULL DEFAULT '',
			evaluated INTEGER NOT NULL DEFAULT 0,
			blocked_decision INTEGER NOT NULL DEFAULT 0,
			gate_verdict TEXT NOT NULL DEFAULT '',
			gate_summary TEXT NOT NULL DEFAULT '',
			gate_tail TEXT NOT NULL DEFAULT '',
			review_verdict TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (item, change_number, version)
		)`,
		// The results of a version's checks, each kept until the hub took
		// it and what follows its verdict was done.
		`CREATE TABLE impl_checks (
			item INTEGER NOT NULL,
			change_number INTEGER NOT NULL,
			version INTEGER NOT NULL,
			name TEXT NOT NULL,
			status TEXT NOT NULL,
			summary TEXT NOT NULL DEFAULT '',
			taken INTEGER NOT NULL DEFAULT 0,
			followed INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (item, change_number, version, name)
		)`,
		// The other changes whose overlap with an item's change was written
		// to the item's thread, each once.
		`CREATE TABLE impl_overlaps (
			item INTEGER NOT NULL,
			workspace TEXT NOT NULL,
			change_number INTEGER NOT NULL,
			PRIMARY KEY (item, workspace, change_number)
		)`,
		// The answers to this package's decisions given while their item
		// was paused, carried out in their order when it is resumed.
		`CREATE TABLE impl_held_answers (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			item INTEGER NOT NULL,
			decision INTEGER NOT NULL UNIQUE
		)`,
		// The restore of an item's expired fork, as far as it got: what
		// the earlier change was, and the last step that was finished.
		`CREATE TABLE impl_restores (
			item INTEGER PRIMARY KEY,
			fork TEXT NOT NULL,
			change_number INTEGER NOT NULL DEFAULT 0,
			change_ref TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			intent TEXT NOT NULL DEFAULT '',
			head TEXT NOT NULL DEFAULT '',
			step TEXT NOT NULL DEFAULT ''
		)`,
		// The files outside the plan of the version of an item's change
		// that was evaluated last, whether or not they were written to its
		// thread.
		`ALTER TABLE impl_items ADD COLUMN outside_now TEXT NOT NULL DEFAULT '[]'`,
		// The findings a version's review came with, and the decision a
		// disagreement about it opened.
		`ALTER TABLE impl_versions ADD COLUMN review_findings TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE impl_versions ADD COLUMN review_decision INTEGER NOT NULL DEFAULT 0`,
		// The version whose failed gate was counted last for an item, so
		// that what follows a report twice counts its failure once.
		`ALTER TABLE impl_items ADD COLUMN counted_change INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE impl_items ADD COLUMN counted_version INTEGER NOT NULL DEFAULT 0`,
		// Whether the changes a gated version overlaps were read from the
		// hub, which is done once for a version.
		`ALTER TABLE impl_versions ADD COLUMN overlaps_read INTEGER NOT NULL DEFAULT 0`,
		// The result document of an item's session that was accepted, kept
		// until what follows the accept was done; NULL for none.
		`ALTER TABLE impl_items ADD COLUMN accepted_result TEXT`,
		// The directory of the package of another item that the item is
		// implemented with, empty for one that has its own.
		`ALTER TABLE impl_items ADD COLUMN used_package TEXT NOT NULL DEFAULT ''`,
	)
}

// stored is what the store holds of an item beside its findings and
// versions.
type stored struct {
	// packageDir is the directory of the item's package, empty until a
	// step found it.
	packageDir string
	// dependencies are the packages the item's package depends on, in the
	// plan's order; known is false until they were read.
	dependencies []string
	known        bool
	class        sched.Class
	// startChange and startVersion are the change the item had and the
	// version of it when its last session was asked for, 0 for none.
	startChange  int64
	startVersion int
}

// read is what the store holds of the item n, the zero value for an item
// nothing was stored of.
func (s *Service) read(ctx context.Context, n int64) (stored, error) {
	var st stored
	var deps sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT package_dir, dependencies, class, start_change, start_version
		FROM impl_items WHERE item = ?`, n).Scan(&st.packageDir, &deps, &st.class, &st.startChange, &st.startVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return stored{}, nil
	}
	if err != nil {
		return stored{}, fmt.Errorf("item %d: reading its implementation: %w", n, err)
	}
	if deps.Valid {
		if err := json.Unmarshal([]byte(deps.String), &st.dependencies); err != nil {
			return stored{}, fmt.Errorf("item %d: reading its dependencies: %w", n, err)
		}
		st.known = true
	}
	return st, nil
}

// storeDependencies stores the packages the package in dir of the item n
// depends on, which are read once: an item's plan does not change while
// it waits.
func (s *Service) storeDependencies(ctx context.Context, n int64, dir string, deps []string) error {
	if deps == nil {
		deps = []string{}
	}
	text, err := json.Marshal(deps)
	if err != nil {
		return err
	}
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO impl_items (item, package_dir, dependencies) VALUES (?, ?, ?)
			ON CONFLICT (item) DO UPDATE SET package_dir = excluded.package_dir, dependencies = excluded.dependencies`, n, dir, string(text))
		return err
	})
}

// storeStart stores, before a session of the item n is asked for, the
// directory of its package and the change and version the item had: what
// the session did is told from the version the change has after it.
func (s *Service) storeStart(ctx context.Context, n int64, dir string, change int64, version int) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO impl_items (item, package_dir, start_change, start_version) VALUES (?, ?, ?, ?)
			ON CONFLICT (item) DO UPDATE SET package_dir = excluded.package_dir, start_change = excluded.start_change,
				start_version = excluded.start_version`, n, dir, change, version)
		return err
	})
}

// keepResult keeps, in tx, the result document of a session of the item n
// that is accepted, until what follows the accept was done.
func keepResult(ctx context.Context, tx *event.Tx, n int64, result json.RawMessage) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO impl_items (item, accepted_result) VALUES (?, ?)
		ON CONFLICT (item) DO UPDATE SET accepted_result = excluded.accepted_result`, n, string(result))
	return err
}

// keptResult is the result document kept for the item n, and whether one
// is kept: a session of the item was accepted, and what follows the accept
// is not done.
func (s *Service) keptResult(ctx context.Context, n int64) (json.RawMessage, bool, error) {
	var result sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT accepted_result FROM impl_items WHERE item = ?`, n).Scan(&result)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !result.Valid {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("item %d: reading the result of its accepted session: %w", n, err)
	}
	return json.RawMessage(result.String), true, nil
}

// forgetResult forgets the result document kept for the item n: what
// follows its session's accept was done.
func (s *Service) forgetResult(ctx context.Context, n int64) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE impl_items SET accepted_result = NULL WHERE item = ?`, n)
		return err
	})
}

// SetClass sets the class the sessions of the item n are asked for with
// from now on: a repair goes before the other items' sessions. An item no
// class was set for is asked for with the zero class, by which the
// scheduler places it by its state.
func (s *Service) SetClass(ctx context.Context, n int64, class sched.Class) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO impl_items (item, class) VALUES (?, ?)
			ON CONFLICT (item) DO UPDATE SET class = excluded.class`, n, class)
		return err
	})
}

// Class is the class set for the sessions of the item n, the zero class
// for an item none was set for.
func (s *Service) Class(ctx context.Context, n int64) (sched.Class, error) {
	st, err := s.read(ctx, n)
	return st.class, err
}

// versionState is what the store holds of one version of an item's
// change: whether it was evaluated, the blocked decision its paths opened,
// 0 for none, the gate's verdict on it, empty until there is one, with the
// gate's summary and the end of its output, and whether the changes it
// overlaps were read after its gate.
type versionState struct {
	evaluated bool
	blocked   int64
	gate      string
	summary   string
	tail      string
	overlaps  bool
}

// version is what the store holds of the version of the change of the
// item n, the zero value for a version nothing was stored of.
func (s *Service) version(ctx context.Context, n, change int64, version int) (versionState, error) {
	var v versionState
	err := s.db.QueryRowContext(ctx, `SELECT evaluated, blocked_decision, gate_verdict, gate_summary, gate_tail, overlaps_read FROM impl_versions
		WHERE item = ? AND change_number = ? AND version = ?`, n, change, version).
		Scan(&v.evaluated, &v.blocked, &v.gate, &v.summary, &v.tail, &v.overlaps)
	if errors.Is(err, sql.ErrNoRows) {
		return versionState{}, nil
	}
	if err != nil {
		return versionState{}, fmt.Errorf("item %d: reading version %d of its change: %w", n, version, err)
	}
	return v, nil
}

// markEvaluated notes, in tx, the version of the change of the item n
// with its head as evaluated.
func markEvaluated(ctx context.Context, tx *event.Tx, n, change int64, version int, head string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO impl_versions (item, change_number, version, head, evaluated) VALUES (?, ?, ?, ?, 1)
		ON CONFLICT (item, change_number, version) DO UPDATE SET evaluated = 1`, n, change, version, head)
	return err
}

// setEvaluated notes the version of the change of the item n with its
// head as evaluated: what the hub's policy asks of it was read and dealt
// with.
func (s *Service) setEvaluated(ctx context.Context, n, change int64, version int, head string) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error { return markEvaluated(ctx, tx, n, change, version, head) })
}

// setBlocked notes the decision the blocked paths of the version of the
// change of the item n opened, so that the version opens no second one.
func (s *Service) setBlocked(ctx context.Context, n, change int64, version int, head string, decision int64) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO impl_versions (item, change_number, version, head, blocked_decision) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (item, change_number, version) DO UPDATE SET blocked_decision = excluded.blocked_decision`, n, change, version, head, decision)
		return err
	})
}

// storeGate stores, in tx, the gate's verdict on the version of the
// change of the item n with its head, gatePassed or gateFailed, with the
// gate's summary and the end of its output.
func storeGate(ctx context.Context, tx *event.Tx, n, change int64, version int, head, verdict, summary, tail string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO impl_versions (item, change_number, version, head, gate_verdict, gate_summary, gate_tail)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (item, change_number, version) DO UPDATE SET gate_verdict = excluded.gate_verdict,
			gate_summary = excluded.gate_summary, gate_tail = excluded.gate_tail`, n, change, version, head, verdict, summary, tail)
	return err
}

// setOverlapsRead notes that the changes the gated version of the change
// of the item n overlaps were read from the hub.
func (s *Service) setOverlapsRead(ctx context.Context, n, change int64, version int) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE impl_versions SET overlaps_read = 1 WHERE item = ? AND change_number = ? AND version = ?`,
			n, change, version)
		return err
	})
}

// storeReport stores, in tx, the report r of the item n as one the hub
// has not taken. The hub holds one result for a version and a name: a
// report that says what the stored one of its version and name says is
// that one, taken or not, and one that says something else replaces it.
func storeReport(ctx context.Context, tx *event.Tx, n int64, r Report) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO impl_checks (item, change_number, version, name, status, summary) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (item, change_number, version, name) DO UPDATE SET status = excluded.status, summary = excluded.summary,
			taken = 0, followed = 0
		WHERE impl_checks.status <> excluded.status OR impl_checks.summary <> excluded.summary`,
		n, r.Change, r.Version, r.Name, r.Status, r.Summary)
	return err
}

// unsettledReport is a check report of an item that is not settled:
// taken is whether the hub took it.
type unsettledReport struct {
	Report
	taken bool
}

// reports is the check reports of the item n that are not settled, in the
// order they were stored: the hub has not taken them, or what follows
// their verdict is not done.
func (s *Service) reports(ctx context.Context, n int64) ([]unsettledReport, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT change_number, version, name, status, summary, taken FROM impl_checks
		WHERE item = ? AND (taken = 0 OR followed = 0) ORDER BY rowid`, n)
	if err != nil {
		return nil, fmt.Errorf("item %d: reading its check reports: %w", n, err)
	}
	defer rows.Close()
	var out []unsettledReport
	for rows.Next() {
		var r unsettledReport
		if err := rows.Scan(&r.Change, &r.Version, &r.Name, &r.Status, &r.Summary, &r.taken); err != nil {
			return nil, fmt.Errorf("item %d: reading its check reports: %w", n, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("item %d: reading its check reports: %w", n, err)
	}
	return out, nil
}

// reportTaken notes that the hub took the report r of the item n, and
// writes it to the thread of the item, in one transaction. The entry does
// not mark the thread unread: a verdict the person has to act on reaches
// them as a decision.
func (s *Service) reportTaken(ctx context.Context, n, thread int64, r Report) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE impl_checks SET taken = 1 WHERE item = ? AND change_number = ? AND version = ? AND name = ?`,
			n, r.Change, r.Version, r.Name); err != nil {
			return err
		}
		text := fmt.Sprintf("%s %s on version %d: %s", r.Name, r.Status, r.Version, r.Summary)
		_, err := s.inbox.AppendTx(tx, thread, inbox.Entry{Kind: checkKind, Text: text})
		return err
	})
}

// reportFollowed notes that what follows the verdict of the report r of
// the item n is done: the report is settled.
func (s *Service) reportFollowed(ctx context.Context, n int64, r Report) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE impl_checks SET followed = 1 WHERE item = ? AND change_number = ? AND version = ? AND name = ?`,
			n, r.Change, r.Version, r.Name)
		return err
	})
}

// dropReport forgets the report r of the item n.
func (s *Service) dropReport(ctx context.Context, n int64, r Report) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM impl_checks WHERE item = ? AND change_number = ? AND version = ? AND name = ?`,
			n, r.Change, r.Version, r.Name)
		return err
	})
}

// unsettled is how many check reports of the item n the hub has not
// taken, or took without what follows their verdict being done.
func (s *Service) unsettled(ctx context.Context, n int64) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM impl_checks WHERE item = ? AND (taken = 0 OR followed = 0)`, n).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("item %d: reading its check reports: %w", n, err)
	}
	return count, nil
}

// countFailedGate counts the failed gate of the version of the change of
// the item n, which failed for reason, as one more in a row, and notes the
// version as the one counted last, in one transaction. It returns how many
// gates had failed in a row before it, with the reason of the last of
// them. A version that was counted last already is not counted again, and
// counted is false.
func (s *Service) countFailedGate(ctx context.Context, n, change int64, version int, reason string) (count int, before string, counted bool, err error) {
	err = s.log.Tx(ctx, func(tx *event.Tx) error {
		var lastChange int64
		var lastVersion int
		count, before, counted = 0, "", false
		err := tx.QueryRowContext(ctx, `SELECT failed_gates, gate_failure, counted_change, counted_version FROM impl_items WHERE item = ?`, n).
			Scan(&count, &before, &lastChange, &lastVersion)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if lastChange == change && lastVersion == version {
			return nil
		}
		counted = true
		_, err = tx.ExecContext(ctx, `INSERT INTO impl_items (item, failed_gates, gate_failure, counted_change, counted_version) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (item) DO UPDATE SET failed_gates = excluded.failed_gates, gate_failure = excluded.gate_failure,
				counted_change = excluded.counted_change, counted_version = excluded.counted_version`, n, count+1, reason, change, version)
		return err
	})
	if err != nil {
		return 0, "", false, fmt.Errorf("item %d: counting its failed gate: %w", n, err)
	}
	return count, before, counted, nil
}

// uncountFailedGate takes back the count of the failed gate of the version
// of the change of the item n, while it is the one counted last: count
// gates had failed in a row before it, the last for the reason before.
func (s *Service) uncountFailedGate(ctx context.Context, n, change int64, version, count int, before string) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE impl_items SET failed_gates = ?, gate_failure = ?, counted_change = 0, counted_version = 0
			WHERE item = ? AND counted_change = ? AND counted_version = ?`, count, before, n, change, version)
		return err
	})
}

// setFailedGates stores how many gates of the item n failed in a row, and
// the reason of the last of them.
func (s *Service) setFailedGates(ctx context.Context, n int64, count int, reason string) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO impl_items (item, failed_gates, gate_failure) VALUES (?, ?, ?)
			ON CONFLICT (item) DO UPDATE SET failed_gates = excluded.failed_gates, gate_failure = excluded.gate_failure`, n, count, reason)
		return err
	})
}

// evaluatedOutside stores, in one transaction, the files outside of the
// plan of the version of the change of the item n with its head, notes the
// version as evaluated, and writes the list to the thread of the item when
// it holds a file and is not the list written there last. listed is how
// many files of the version the hub listed when it did not list them all,
// else 0.
func (s *Service) evaluatedOutside(ctx context.Context, n, thread, change int64, version int, head string, outside []string, listed int) error {
	if outside == nil {
		outside = []string{}
	}
	list, err := json.Marshal(outside)
	if err != nil {
		return err
	}
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		var written sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT outside_plan FROM impl_items WHERE item = ?`, n).Scan(&written)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO impl_items (item, outside_now) VALUES (?, ?)
			ON CONFLICT (item) DO UPDATE SET outside_now = excluded.outside_now`, n, string(list)); err != nil {
			return err
		}
		if len(outside) > 0 && (!written.Valid || written.String != string(list)) {
			if _, err := s.inbox.AppendTx(tx, thread, inbox.Entry{Kind: outsideKind, Text: outsideText(outside, listed)}); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE impl_items SET outside_plan = ? WHERE item = ?`, string(list), n); err != nil {
				return err
			}
		}
		return markEvaluated(ctx, tx, n, change, version, head)
	})
}

// OutsidePlan is the files outside the plan of the version of the item
// n's change that was evaluated last, in path order: those no task of the
// item's package touches. An item no version was evaluated of has none.
func (s *Service) OutsidePlan(ctx context.Context, n int64) ([]string, error) {
	var list string
	err := s.db.QueryRowContext(ctx, `SELECT outside_now FROM impl_items WHERE item = ?`, n).Scan(&list)
	if errors.Is(err, sql.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("item %d: reading its files outside the plan: %w", n, err)
	}
	out := []string{}
	if err := json.Unmarshal([]byte(list), &out); err != nil {
		return nil, fmt.Errorf("item %d: reading its files outside the plan: %w", n, err)
	}
	return out, nil
}

// noteOverlap notes that the change number of workspace overlaps the
// change of the item n, and writes it to the thread of the item, unless it
// was noted for the item before. The entry does not mark the thread
// unread: an overlap holds nothing.
func (s *Service) noteOverlap(ctx context.Context, n, thread int64, workspace string, number int64) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO impl_overlaps (item, workspace, change_number) VALUES (?, ?, ?)
			ON CONFLICT (item, workspace, change_number) DO NOTHING`, n, workspace, number)
		if err != nil {
			return err
		}
		if added, err := res.RowsAffected(); err != nil || added == 0 {
			return err
		}
		_, err = s.inbox.AppendTx(tx, thread, inbox.Entry{Kind: overlapKind, Text: fmt.Sprintf("overlaps change %s#%d", workspace, number)})
		return err
	})
}

// hold keeps the answer of the decision of the item n to be carried out
// when the item is resumed; an answer that is kept is not kept twice.
func (s *Service) hold(ctx context.Context, n, decision int64) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO impl_held_answers (item, decision) VALUES (?, ?) ON CONFLICT (decision) DO NOTHING`, n, decision)
		return err
	})
}

// held is the decisions of the item n whose answers are kept, in the
// order the answers were kept.
func (s *Service) held(ctx context.Context, n int64) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT decision FROM impl_held_answers WHERE item = ? ORDER BY seq`, n)
	if err != nil {
		return nil, fmt.Errorf("item %d: reading its kept answers: %w", n, err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("item %d: reading its kept answers: %w", n, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("item %d: reading its kept answers: %w", n, err)
	}
	return out, nil
}

// release forgets the kept answer of the decision: it was carried out.
func (s *Service) release(ctx context.Context, decision int64) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM impl_held_answers WHERE decision = ?`, decision)
		return err
	})
}

// restore is the restore of an item's expired fork as far as it got: the
// fork that expired, the change the item had in it, 0 for none, with its
// title, its intent and the head of its last version, and the last step
// that was finished, empty for none.
type restore struct {
	fork   string
	change int64
	title  string
	intent string
	head   string
	step   string
}

// readRestore is the restore of the fork of the item n that was begun and
// is not finished, and whether there is one.
func (s *Service) readRestore(ctx context.Context, n int64) (restore, bool, error) {
	var r restore
	err := s.db.QueryRowContext(ctx, `SELECT fork, change_number, title, intent, head, step FROM impl_restores WHERE item = ?`, n).
		Scan(&r.fork, &r.change, &r.title, &r.intent, &r.head, &r.step)
	if errors.Is(err, sql.ErrNoRows) {
		return restore{}, false, nil
	}
	if err != nil {
		return restore{}, false, fmt.Errorf("item %d: reading the restore of its fork: %w", n, err)
	}
	return r, true, nil
}

// beginRestore stores what the restore r of the fork of the item n
// starts from, before anything is created.
func (s *Service) beginRestore(ctx context.Context, n int64, r restore) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO impl_restores (item, fork, change_number, title, intent, head) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (item) DO NOTHING`, n, r.fork, r.change, r.title, r.intent, r.head)
		return err
	})
}

// setRestoreStep records step as the last step finished of the restore of
// the fork of the item n.
func (s *Service) setRestoreStep(ctx context.Context, n int64, step string) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE impl_restores SET step = ? WHERE item = ?`, step, n)
		return err
	})
}

// endRestore forgets the restore of the fork of the item n: it is
// finished.
func (s *Service) endRestore(ctx context.Context, n int64) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM impl_restores WHERE item = ?`, n)
		return err
	})
}
