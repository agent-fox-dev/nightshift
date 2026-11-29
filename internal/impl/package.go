package impl

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"

	"github.com/agent-fox-dev/spec/afspec"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/plan"
)

var (
	// ErrNoPackage is the error for an item no package is known of: it was
	// not imported from one, and its plan kept none.
	ErrNoPackage = errors.New("the item has no package")
	// ErrPackage is the error for a package the hub holds no loadable text
	// of at a revision: a file it needs is not there, or what is there
	// does not load. A hub that could not be asked is not this error.
	ErrPackage = errors.New("the package does not load")
)

// packageFiles are the files of a package the service reads, and whether
// a package cannot be loaded without each.
var packageFiles = []struct {
	name     string
	required bool
}{
	{"prd.md", true},
	{"requirements.json", true},
	{"tasks.json", true},
	{"progress.json", false},
	{"architecture.md", false},
}

// LoadPackage reads the package in the directory dir of the repository of
// the workspace slug at the revision ref from the hub, and loads it: the
// hub's files, not a session's clone, say what a package holds. A package
// that cannot be loaded from what the hub holds is ErrPackage; an error
// of the hub that is no missing file is the hub client's.
func (s *Service) LoadPackage(ctx context.Context, slug, ref, dir string) (*afspec.Spec, error) {
	// The directory is the daemon's own and named like the package's,
	// whose name later checks of the package read.
	tmp, err := os.MkdirTemp("", "nightshift-package-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	local := filepath.Join(tmp, path.Base(dir))
	if err := os.Mkdir(local, 0o700); err != nil {
		return nil, err
	}
	for _, f := range packageFiles {
		data, err := s.hub.File(ctx, slug, ref, path.Join(dir, f.name))
		switch {
		case err == nil:
		case !notThere(err):
			return nil, err
		case f.required:
			return nil, fmt.Errorf("%w: %s at %s has no %s", ErrPackage, dir, ref, f.name)
		default:
			continue
		}
		if err := os.WriteFile(filepath.Join(local, f.name), data, 0o600); err != nil {
			return nil, err
		}
	}
	spec, err := afspec.LoadSpec(local)
	if err != nil {
		return nil, fmt.Errorf("%w: %s at %s: %v", ErrPackage, dir, ref, err)
	}
	return spec, nil
}

// notThere reports whether err is the hub's answer that a path or a
// revision does not exist.
func notThere(err error) bool {
	var he *hub.Error
	return errors.As(err, &he) && he.Status == http.StatusNotFound && (he.Named("path_not_found") || he.Named("ref_not_found"))
}

// packageDir is the directory of the package the item it implements: the
// one of another item it was given with UsePackageOf, else the one it was
// imported from for an imported package, else the one of the package its
// plan kept. An item with none of them is ErrNoPackage.
func (s *Service) packageDir(ctx context.Context, it item.Item) (string, error) {
	used, err := s.usedPackage(ctx, it.Number)
	if err != nil || used != "" {
		return used, err
	}
	if it.Kind == item.KindSpec {
		if it.Source.Dir == "" {
			return "", fmt.Errorf("item %d: %w: its imported package names no directory", it.Number, ErrNoPackage)
		}
		return it.Source.Dir, nil
	}
	kept, err := s.plans.Kept(ctx, it.Number)
	if errors.Is(err, plan.ErrNotFound) {
		return "", fmt.Errorf("item %d: %w", it.Number, ErrNoPackage)
	}
	if err != nil {
		return "", err
	}
	return kept.Dir, nil
}

// UsePackageOf makes the item n implemented, gated and reviewed with the
// package of the item of, as it is resolved now: an item that has no
// package of its own, such as the repair of a landing, works on the
// package of the item it was made from. An item that is not known is the
// item service's ErrNotFound, and an item of with no package
// ErrNoPackage; either stores nothing.
func (s *Service) UsePackageOf(ctx context.Context, n, of int64) error {
	if _, err := s.items.Get(ctx, n); err != nil {
		return err
	}
	from, err := s.items.Get(ctx, of)
	if err != nil {
		return err
	}
	dir, err := s.packageDir(ctx, from)
	if err != nil {
		return err
	}
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO impl_items (item, used_package) VALUES (?, ?)
			ON CONFLICT (item) DO UPDATE SET used_package = excluded.used_package`, n, dir)
		return err
	})
}

// usedPackage is the directory of the package of another item the item n
// is implemented with, empty for none.
func (s *Service) usedPackage(ctx context.Context, n int64) (string, error) {
	var dir string
	err := s.db.QueryRowContext(ctx, `SELECT used_package FROM impl_items WHERE item = ?`, n).Scan(&dir)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("item %d: reading the package it uses: %w", n, err)
	}
	return dir, nil
}
