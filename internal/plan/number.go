package plan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/spec/afspec"
)

// Number returns the package number of the item n, as two digits, three
// from 100 on. An item gets it once: one above the greater of the highest
// number among the package directories under .specs and .specs/archive
// at the tip of its workspace's default branch, and the highest number
// held by another item of the workspace that is neither done nor
// abandoned. Later calls return the stored number without reading the
// branch. The numbers of one workspace are given one at a time, so that
// two planners at work in it never write the same package.
func (s *Service) Number(ctx context.Context, n int64) (string, error) {
	if p, err := s.Get(ctx, n); err != nil || p.Number != "" {
		return p.Number, err
	}
	it, err := s.item(ctx, n)
	if err != nil {
		return "", err
	}
	defer s.lockNumbers(it.Workspace)()
	// Asked again under the lock: another call for the item may have
	// stored its number while this one waited.
	if p, err := s.Get(ctx, n); err != nil || p.Number != "" {
		return p.Number, err
	}
	dir, err := s.tree(ctx, it)
	if err != nil {
		return "", err
	}
	highest, err := highestPackage(dir)
	if err != nil {
		return "", fmt.Errorf("item %d: the packages of the default branch of %s: %w", n, it.Workspace, err)
	}
	items, err := s.items.List(ctx, item.Filter{Workspace: it.Workspace})
	if err != nil {
		return "", err
	}
	open := map[int64]bool{}
	for _, other := range items {
		open[other.Number] = other.State != item.StateDone && other.State != item.StateAbandoned
	}
	// The numbers held are read in the transaction that stores this one:
	// the store has one writer, so none is given between the two.
	p, err := s.update(ctx, it, func(tx *event.Tx, p *Plan) error {
		rows, err := tx.QueryContext(ctx, `SELECT item, number FROM plans WHERE workspace = ? AND number > 0 AND item <> ?`, it.Workspace, n)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var holder int64
			var held int
			if err := rows.Scan(&holder, &held); err != nil {
				return err
			}
			if open[holder] && held > highest {
				highest = held
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		p.Number = formatNumber(highest + 1)
		return nil
	})
	if err != nil {
		return "", err
	}
	return p.Number, nil
}

// formatNumber is a package number as its directory's prefix.
func formatNumber(n int) string { return fmt.Sprintf("%02d", n) }

// lockNumbers takes the lock under which the package numbers of
// workspace are given and returns its release.
func (s *Service) lockNumbers(workspace string) func() {
	s.mu.Lock()
	l := s.numbering[workspace]
	if l == nil {
		l = &sync.Mutex{}
		s.numbering[workspace] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// packageDir is a numbered package directory: its name and its numeric
// prefix as a number.
type packageDir struct {
	name   string
	number int
}

// packageDirs lists the package directories directly under root whose
// names carry a numeric prefix, whether or not they hold a package that
// loads. A root that does not exist holds none.
func packageDirs(root string) ([]packageDir, error) {
	if _, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	names, err := afspec.ListSpecDirs(root)
	if err != nil {
		return nil, err
	}
	var dirs []packageDir
	for _, name := range names {
		prefix, _, err := afspec.ParseSpecDirName(name)
		if err != nil {
			continue
		}
		if number, err := strconv.Atoi(prefix); err == nil {
			dirs = append(dirs, packageDir{name: name, number: number})
		}
	}
	return dirs, nil
}

// highestPackage is the highest number among the package directories
// under .specs and .specs/archive of the tree in dir: af-spec refuses a
// number that is not above every one of them. A tree without either gives
// 0.
func highestPackage(dir string) (int, error) {
	highest := 0
	specs := filepath.Join(dir, afspec.DefaultSpecDirName)
	for _, root := range []string{specs, filepath.Join(specs, "archive")} {
		dirs, err := packageDirs(root)
		if err != nil {
			return 0, err
		}
		for _, d := range dirs {
			highest = max(highest, d.number)
		}
	}
	return highest, nil
}

// defaultBranch is the TreeReader the daemon uses: it creates the item's
// fork where it has none, reads the head of the workspace's default
// branch from the hub, and brings the item's clone of its fork, which
// reads its parent's history, to that commit. git is given a token
// minted for this one fetch, never the worker token (ADR 05). While the
// hub is not available it is ErrHubUnavailable and nothing is sent.
func (s *Service) defaultBranch(ctx context.Context, it item.Item) (string, error) {
	if !s.hub.Available(hub.Worker) {
		return "", ErrHubUnavailable
	}
	rec, err := s.changes.EnsureFork(ctx, it.Number)
	if err != nil {
		return "", err
	}
	ws, err := s.hub.Workspace(ctx, it.Workspace)
	if err != nil {
		return "", err
	}
	if ws.HeadSHA == "" {
		return "", fmt.Errorf("the hub names no head of the default branch of %s", it.Workspace)
	}
	dir, err := s.cloneAt(ctx, rec, ws.HeadSHA)
	if err != nil {
		return "", fmt.Errorf("the default branch of %s through %s: %w", it.Workspace, rec.Fork, err)
	}
	return dir, nil
}
