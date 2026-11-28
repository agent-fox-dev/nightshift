package item

import (
	"context"
	"fmt"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// RegisterWith ties the items to the workspaces of ws: a workspace with an
// item that is neither done nor abandoned is not removed (RemoveGuard), a
// removed workspace takes its items and its threads with it
// (RemoveWorkspace), and every workspace object the API answers carries
// the member items, its open items by state (OpenCounts).
func (s *Service) RegisterWith(ws *workspace.Service) {
	ws.AddRemoveGuard(s.RemoveGuard)
	ws.OnRemoved(func(ctx context.Context, slug string) {
		// The workspace is gone once the hook runs, so the removal of what
		// was its own finishes even when the client that asked went away.
		if err := s.RemoveWorkspace(context.WithoutCancel(ctx), slug); err != nil {
			fmt.Fprintf(s.logger, "workspace %s: removing its items: %v\n", slug, err)
		}
	})
	ws.Decorate(s.decorateWorkspace)
}

// RemoveGuard returns an error naming every item of the workspace slug
// that is neither done nor abandoned, with its state, ascending by number,
// and nil when there is none.
func (s *Service) RemoveGuard(ctx context.Context, slug string) error {
	rows, err := s.db.QueryContext(ctx, `SELECT number, state FROM items WHERE workspace = ? AND state NOT IN (?, ?) ORDER BY number`,
		slug, StateDone, StateAbandoned)
	if err != nil {
		return err
	}
	defer rows.Close()
	var open []string
	for rows.Next() {
		var number int64
		var state string
		if err := rows.Scan(&number, &state); err != nil {
			return err
		}
		open = append(open, fmt.Sprintf("%d (%s)", number, state))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(open) == 0 {
		return nil
	}
	return fmt.Errorf("workspace %s has open work items: %s", slug, strings.Join(open, ", "))
}

// RemoveWorkspace removes every item of the workspace slug and, through
// the inbox, every thread of the workspace with its entries and its
// decisions, appending thread.removed for each thread, in one transaction.
// The numbers of the removed items are not given again.
func (s *Service) RemoveWorkspace(ctx context.Context, slug string) error {
	return s.log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM items WHERE workspace = ?`, slug); err != nil {
			return err
		}
		return s.inbox.RemoveWorkspace(tx, slug)
	})
}

// decorateWorkspace adds to the workspace object of slug the member items,
// its open items by state; a failure to count them is written to the log
// and answers no open item, since a decoration cannot fail the answer.
func (s *Service) decorateWorkspace(slug string, obj map[string]any) {
	counts, err := s.OpenCounts(context.Background(), slug)
	if err != nil {
		fmt.Fprintf(s.logger, "workspace %s: counting its open items: %v\n", slug, err)
		counts = map[string]int{}
	}
	obj["items"] = counts
}
