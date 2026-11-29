package plan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/gitclone"
)

// ForkReader yields a directory that holds the tree of the fork of rec at
// commit. The directory is the reader's until its next call for the item.
type ForkReader func(ctx context.Context, rec change.Record, commit string) (dir string, err error)

// cloneDir is the directory of nightshift's own clone of the fork slug,
// in which it reads what the hub holds of the fork. The session's clone
// holds what a session left behind, so it is another one.
func (s *Service) cloneDir(fork string) string {
	return filepath.Join(s.clonesDir, fork+".plan")
}

// cloneAt is the ForkReader the daemon uses: it brings nightshift's own
// clone of the fork to commit and returns it. git is given a token minted
// for this one fetch, never the worker token (ADR 05).
func (s *Service) cloneAt(ctx context.Context, rec change.Record, commit string) (string, error) {
	clone, err := s.cloneOf(ctx, rec)
	if err != nil {
		return "", err
	}
	err = s.hub.WithFetchToken(ctx, rec.Fork, func(token string) error {
		return gitclone.Sync(ctx, gitclone.Options{URL: rec.GitURL, Token: token, Dir: clone, Commit: commit, Runner: s.runner})
	})
	if err != nil {
		return "", fmt.Errorf("cannot fetch %s of %s: %w", commit, rec.Fork, err)
	}
	return clone, nil
}

// cloneOf is the directory of the clone of the item's fork, after the
// service noted which fork it is of, and removed the clone of a fork the
// item had before.
func (s *Service) cloneOf(ctx context.Context, rec change.Record) (string, error) {
	known, err := s.dropStaleClone(ctx, rec)
	if err != nil {
		return "", err
	}
	if known != rec.Fork {
		err := s.log.Tx(ctx, func(tx *event.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO plan_clones (item, fork) VALUES (?, ?)
				ON CONFLICT (item) DO UPDATE SET fork = excluded.fork`, rec.Item, rec.Fork)
			return err
		})
		if err != nil {
			return "", fmt.Errorf("item %d: noting the clone of its fork: %w", rec.Item, err)
		}
	}
	return s.cloneDir(rec.Fork), nil
}

// dropStaleClone removes the clone the item has of another fork than
// rec's, which was forgotten since: nothing reads it again, and its name
// is no longer derived from what the item holds. It returns the fork the
// item's clone is of now, empty for none.
func (s *Service) dropStaleClone(ctx context.Context, rec change.Record) (string, error) {
	known, err := s.clonedFork(ctx, rec.Item)
	if err != nil || known == "" || known == rec.Fork {
		return known, err
	}
	if err := s.runner.RemoveAll(ctx, s.cloneDir(known)); err != nil {
		return "", fmt.Errorf("item %d: removing the clone of its fork %s: %w", rec.Item, known, err)
	}
	err = s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM plan_clones WHERE item = ?`, rec.Item)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("item %d: forgetting the clone of its fork %s: %w", rec.Item, known, err)
	}
	return "", nil
}

// clonedFork is the fork the clone of the item n was made of, empty for
// an item without a clone.
func (s *Service) clonedFork(ctx context.Context, n int64) (string, error) {
	var fork string
	err := s.db.QueryRowContext(ctx, `SELECT fork FROM plan_clones WHERE item = ?`, n).Scan(&fork)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("item %d: reading the clone of its fork: %w", n, err)
	}
	return fork, nil
}
