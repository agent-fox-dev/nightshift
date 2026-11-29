package impl

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/agent-fox-dev/nightshift/internal/event"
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

// storeVersion notes the version of the change of the item n with its
// head as one nightshift has to deal with: not evaluated, and without a
// verdict. A version that is noted already is left as it is.
func (s *Service) storeVersion(ctx context.Context, n, change int64, version int, head string) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO impl_versions (item, change_number, version, head) VALUES (?, ?, ?, ?)
			ON CONFLICT (item, change_number, version) DO NOTHING`, n, change, version, head)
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
// change: whether it was evaluated, and the gate's verdict on it, empty
// until there is one.
type versionState struct {
	evaluated bool
	gate      string
}

// version is what the store holds of the version of the change of the
// item n, the zero value for a version nothing was stored of.
func (s *Service) version(ctx context.Context, n, change int64, version int) (versionState, error) {
	var v versionState
	err := s.db.QueryRowContext(ctx, `SELECT evaluated, gate_verdict FROM impl_versions
		WHERE item = ? AND change_number = ? AND version = ?`, n, change, version).Scan(&v.evaluated, &v.gate)
	if errors.Is(err, sql.ErrNoRows) {
		return versionState{}, nil
	}
	if err != nil {
		return versionState{}, fmt.Errorf("item %d: reading version %d of its change: %w", n, version, err)
	}
	return v, nil
}

// setEvaluated notes the version of the change of the item n with its
// head as evaluated: what the hub's policy asks of it was read and dealt
// with.
func (s *Service) setEvaluated(ctx context.Context, n, change int64, version int, head string) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO impl_versions (item, change_number, version, head, evaluated) VALUES (?, ?, ?, ?, 1)
			ON CONFLICT (item, change_number, version) DO UPDATE SET evaluated = 1`, n, change, version, head)
		return err
	})
}

// setGate stores the gate's verdict on the version of the change of the
// item n with its head, gatePassed or gateFailed, with the gate's summary
// and the end of its output.
func (s *Service) setGate(ctx context.Context, n, change int64, version int, head, verdict, summary, tail string) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO impl_versions (item, change_number, version, head, gate_verdict, gate_summary, gate_tail)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (item, change_number, version) DO UPDATE SET gate_verdict = excluded.gate_verdict,
				gate_summary = excluded.gate_summary, gate_tail = excluded.gate_tail`, n, change, version, head, verdict, summary, tail)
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
