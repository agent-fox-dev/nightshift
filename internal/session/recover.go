package session

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

// Recover ends the sessions a daemon that died left running in the store,
// before the scheduler starts: each is recorded as interrupted, with its
// session_ended entry and the event session.ended, and its token's
// revocation and its complete as failed with "interrupted" are stored as
// its reports, then sent while the hub is available; otherwise each pass
// of the scheduler sends them, as it sends every report the hub has not
// taken. An interrupted session is no failure of its step. The reports a
// shutdown had no time to send go out with them.
func (s *Service) Recover(ctx context.Context) error {
	type left struct {
		id, workspace, role, model, step, scope string
		item, started, thread                   int64
		tokenID                                 *string
		u                                       Usage
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, item, workspace, role, model, step, hub_token_id, started_at,
		input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens, thread, scope
		FROM sessions WHERE status = 'running' ORDER BY started_at, rowid`)
	if err != nil {
		return fmt.Errorf("the running sessions: %w", err)
	}
	var stale []left
	for rows.Next() {
		var l left
		if err := rows.Scan(&l.id, &l.item, &l.workspace, &l.role, &l.model, &l.step, &l.tokenID, &l.started,
			&l.u.InputTokens, &l.u.OutputTokens, &l.u.CacheCreationTokens, &l.u.CacheReadTokens, &l.thread, &l.scope); err != nil {
			rows.Close()
			return fmt.Errorf("the running sessions: %w", err)
		}
		stale = append(stale, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("the running sessions: %w", err)
	}
	ended := s.now()
	for _, l := range stale {
		// The hub holds the session, since the row is written once it was
		// created there.
		done := hub.Completion{Status: "failed", ErrorMessage: Interrupted,
			DurationMS: ended.UnixNano()/1e6 - l.started/1e6, CacheCreationInputTokens: l.u.CacheCreationTokens}
		reports := []report{{Kind: "complete", Completion: &done}}
		if l.tokenID != nil && *l.tokenID != "" {
			reports = append(reports, report{Kind: "revoke", TokenID: *l.tokenID})
		}
		// A scope's session keeps its thread; an item's is the item's.
		thread := l.thread
		if l.scope == "" {
			thread = 0
			if it, err := s.d.Items.Get(ctx, l.item); err == nil {
				thread = it.Thread
			}
		}
		err := s.d.Log.Tx(ctx, func(tx *event.Tx) error {
			res, err := tx.ExecContext(tx.Context(), `UPDATE sessions SET status = 'interrupted', reason = ?, ended_at = ?
				WHERE id = ? AND status = 'running'`, Interrupted, ended.UnixNano(), l.id)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n == 0 {
				return err
			}
			for _, rep := range reports {
				body, err := json.Marshal(rep)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(tx.Context(), `INSERT INTO session_reports (session, kind, body) VALUES (?, ?, ?)`,
					l.id, rep.Kind, string(body)); err != nil {
					return err
				}
			}
			if thread != 0 {
				if _, err := s.d.Inbox.AppendTx(tx, thread, inbox.Entry{Kind: "session_ended",
					Text: fmt.Sprintf("%s session %s %s: %s, %d tokens", l.role, l.id, Interrupted, Interrupted, l.u.Tokens())}); err != nil {
					return err
				}
			}
			tokens := l.u.Tokens()
			return tx.Append("session.ended", sessionEvent{Session: l.id, Item: l.item, Workspace: l.workspace, Role: l.role,
				Model: l.model, Step: l.step, Outcome: Interrupted, Reason: Interrupted, Tokens: &tokens})
		})
		if err != nil {
			return fmt.Errorf("session %s: recording its interruption: %w", l.id, err)
		}
	}
	if s.d.Hub != nil && s.d.Hub.Available(hub.Worker) {
		s.FlushReports(ctx)
	}
	return nil
}

// InterruptAll ends every running session, each recorded as interrupted
// and reported to the hub as failed with "interrupted", and waits until
// their ends are recorded or ctx ends, as Interrupt does: the daemon's
// shutdown step "sessions".
func (s *Service) InterruptAll(ctx context.Context) error {
	s.mu.Lock()
	var runs []*run
	for _, item := range s.running {
		for r := range item {
			r.cancel()
			runs = append(runs, r)
		}
	}
	s.mu.Unlock()
	return s.await(ctx, runs)
}
