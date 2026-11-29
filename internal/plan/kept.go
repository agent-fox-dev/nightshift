package plan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// prdFile is the file of a package that holds its PRD.
const prdFile = "prd.md"

// Package is the text of a package as it was read from an item's fork.
type Package struct {
	// Number is the package's number, as its directory's prefix.
	Number string
	// Dir is the package's directory in the repository, slash-separated,
	// and Head the commit of the item's branch it was read at.
	Dir  string
	Head string
	// Files are the regular files of the directory, each by its
	// slash-separated path below it.
	Files map[string][]byte
}

// Kept returns the package text stored last for the item n: the files of
// its accepted package as the fork held them, which the store keeps until
// the item is done or abandoned, so that the package can be shown and
// restored without the fork. An item with none is ErrNotFound.
func (s *Service) Kept(ctx context.Context, n int64) (Package, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.number, p.package_dir, p.head, t.path, t.content
		FROM plans p JOIN plan_texts t ON t.item = p.item AND t.head = p.head WHERE p.item = ?`, n)
	if err != nil {
		return Package{}, fmt.Errorf("item %d: reading its kept package: %w", n, err)
	}
	defer rows.Close()
	pkg := Package{Files: map[string][]byte{}}
	for rows.Next() {
		var number int
		var name string
		var content []byte
		if err := rows.Scan(&number, &pkg.Dir, &pkg.Head, &name, &content); err != nil {
			return Package{}, fmt.Errorf("item %d: reading its kept package: %w", n, err)
		}
		pkg.Number, pkg.Files[name] = formatNumber(number), content
	}
	if err := rows.Err(); err != nil {
		return Package{}, fmt.Errorf("item %d: reading its kept package: %w", n, err)
	}
	if len(pkg.Files) == 0 {
		return Package{}, &failure{is: ErrNotFound, message: fmt.Sprintf("item %d has no kept package", n)}
	}
	return pkg, nil
}

// TakeRestored makes the head of the item n's branch the commit its plan
// is accepted at, when the package's directory there holds the kept files
// byte for byte and no other: a fork that replaced an expired one holds
// the kept text as a commit of its own, and the commit the plan was
// accepted at went with the fork that expired. The kept text is kept for
// the new head. A branch at the accepted head, and one whose package is
// another text, are left as they are with nothing written: what such a
// branch holds was not accepted, and its activation is refused (ADR 06).
func (s *Service) TakeRestored(ctx context.Context, n int64) error {
	kept, err := s.Kept(ctx, n)
	if err != nil {
		return err
	}
	rec, err := s.changes.Get(ctx, n)
	if err != nil {
		return err
	}
	head, err := s.changes.Head(ctx, n)
	if err != nil {
		return err
	}
	if head == kept.Head {
		return nil
	}
	tree, err := s.fork(ctx, rec, head)
	if err != nil {
		return fmt.Errorf("%s of %s: %w", rec.Branch, rec.Fork, err)
	}
	files, err := readFiles(filepath.Join(tree, filepath.FromSlash(kept.Dir)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("item %d: reading the package %s of %s: %w", n, path.Base(kept.Dir), rec.Fork, err)
	}
	if !maps.EqualFunc(files, kept.Files, bytes.Equal) {
		return nil
	}
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	_, err = s.update(ctx, it, func(tx *event.Tx, p *Plan) error {
		if p.Head != kept.Head {
			// The plan was accepted anew meanwhile.
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM plan_texts WHERE item = ? AND head = ?`, n, head); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE plan_texts SET head = ? WHERE item = ? AND head = ?`, head, n, kept.Head); err != nil {
			return err
		}
		p.Head = head
		return nil
	})
	if err != nil {
		return fmt.Errorf("item %d: taking the head of its restored branch: %w", n, err)
	}
	return nil
}

// keep makes got the accepted package of it, in one transaction: the
// plan holds its directory and head and waits for its review, the parts
// the planner left out are listed, each name once, the package's text is
// kept beside the texts of the commits before, and the item's thread says
// that the package was written. What round changes of the plan, when it
// is not nil, is stored with it: a revision's replies and where its round
// goes on.
func (s *Service) keep(ctx context.Context, it item.Item, got *accepted, round func(p *Plan)) error {
	pkg := got.pkg
	_, err := s.update(ctx, it, func(tx *event.Tx, p *Plan) error {
		p.PackageDir, p.Head, p.Phase = pkg.Dir, pkg.Head, PhaseReview
		for i, sc := range got.scopes {
			// A part the planner gave no name is told from the others by
			// its place in the list.
			if strings.TrimSpace(sc.Name) == "" {
				sc.Name = fmt.Sprintf("part-%d", i+1)
			}
			if slices.ContainsFunc(p.Parts, func(part Part) bool { return part.Name == sc.Name }) {
				continue
			}
			if strings.TrimSpace(sc.Text+sc.Summary) == "" {
				// Nothing to make an item from: the person reads that the
				// part was left out.
				_, err := s.inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: "plan_part_dropped",
					Text: "part " + sc.Name + " of the plan has no text: no item is made of it"})
				if err != nil {
					return err
				}
				continue
			}
			p.Parts = append(p.Parts, Part{Name: sc.Name, Summary: sc.Summary, Text: sc.Text})
		}
		if round != nil {
			round(p)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM plan_texts WHERE item = ? AND head = ?`, it.Number, pkg.Head); err != nil {
			return err
		}
		for name, content := range pkg.Files {
			if _, err := tx.ExecContext(ctx, `INSERT INTO plan_texts (item, head, path, content) VALUES (?, ?, ?, ?)`,
				it.Number, pkg.Head, name, content); err != nil {
				return err
			}
		}
		_, err := s.inbox.AppendTx(tx, it.Thread, inbox.Entry{Kind: "plan_written", Text: "package " + path.Base(pkg.Dir) + " written"})
		return err
	})
	if err != nil {
		return fmt.Errorf("item %d: keeping its package: %w", it.Number, err)
	}
	return nil
}

// RegisterWith makes items tell the service of every move of an item, so
// that the kept texts and the clone of an item that became done or
// abandoned are removed: nothing reads them after that.
func (s *Service) RegisterWith(items *item.Service) {
	items.OnChange(func(ctx context.Context, _, after item.Item) error {
		if after.State != item.StateDone && after.State != item.StateAbandoned {
			return nil
		}
		// The item has ended whatever becomes of the caller's context.
		return s.discard(context.WithoutCancel(ctx), after.Number)
	})
}

// discard removes every kept text of the item n and nightshift's clone of
// its fork, by the fork the clone was made of: the item may hold that
// fork no longer. The clone is removed through the runner, as the user
// its files belong to (ADR 04); one that is gone already is no error.
func (s *Service) discard(ctx context.Context, n int64) error {
	err := s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM plan_texts WHERE item = ?`, n)
		return err
	})
	fork, ferr := s.clonedFork(ctx, n)
	if ferr != nil || fork == "" {
		return errors.Join(err, ferr)
	}
	if rerr := s.runner.RemoveAll(ctx, s.cloneDir(fork)); rerr != nil {
		return errors.Join(err, rerr)
	}
	return errors.Join(err, s.log.Tx(ctx, func(tx *event.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM plan_clones WHERE item = ?`, n)
		return err
	}))
}

// intentSection is the section Intent of a PRD up to its next section, as
// afspec reads it for the package's intent hash.
var intentSection = regexp.MustCompile(`(?m)^## Intent\s*\n([\s\S]*?)(?:^## |\z)`)

// intentOf is the text of the section Intent of the PRD prd without its
// heading and the blank lines around it, empty for a PRD without one.
func intentOf(prd string) string {
	m := intentSection.FindStringSubmatch(prd)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}
