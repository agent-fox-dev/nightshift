package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
)

// endTimeout bounds what a session's end cleans up; the end is carried
// out whether or not the session's context is cancelled.
const endTimeout = 30 * time.Second

// recordTimeout bounds recording a session's end in the store, the tries
// after a write the store refused included. It is below the daemon's
// shutdown step, which waits for the record.
const recordTimeout = 20 * time.Second

// DefaultHubTimeout bounds each call that reports a session's end to the
// hub: a hub that accepts a call and never answers it holds the session's
// reports no longer, and they stay in the store for the next pass.
const DefaultHubTimeout = 10 * time.Second

// DefaultReportWait is how long an interrupt waits for the reports of a
// session whose end is recorded.
const DefaultReportWait = 2 * time.Second

// report is one call to the hub at a session's end.
type report struct {
	Kind string `json:"-"`
	// Usage, Completion and TokenID are the body of a usage, complete and
	// revoke report.
	Usage      *hub.UsageRecord `json:"usage,omitempty"`
	Completion *hub.Completion  `json:"completion,omitempty"`
	TokenID    string           `json:"token_id,omitempty"`
}

// end records how the session ended, with its session_ended entry, the
// event session.ended and its reports to the hub: its usage, its complete
// and its token's revocation. Once that is in the store the session has
// ended for who waits for it, and only then are the reports sent; those
// the hub does not take stay stored for FlushReports.
func (r *run) end(ctx context.Context, outcome, reason string) {
	s := r.s
	ctx = context.WithoutCancel(ctx)
	r.res.Outcome, r.res.Reason = outcome, reason
	r.fillResult()
	recorded := r.record(ctx, outcome, reason, s.now())
	s.untrack(r)
	if recorded {
		s.flushSession(ctx, r.id)
	}
}

// record writes the session's end and its reports to the store, and
// reports whether it did. A write the store refuses, as one that waited
// too long for another writer, is tried again until recordTimeout has
// passed: a session whose end is not recorded stays running in the store,
// with its token live, until the next start ends it.
func (r *run) record(ctx context.Context, outcome, reason string, ended time.Time) bool {
	s := r.s
	reports, err := r.reports(outcome, reason, ended)
	if err != nil {
		fmt.Fprintf(s.d.Logger, "session %s: recording its end: %v\n", r.id, err)
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, recordTimeout)
	defer cancel()
	for wait := 50 * time.Millisecond; ; wait = min(2*wait, time.Second) {
		err := s.d.Log.Tx(ctx, func(tx *event.Tx) error {
			if err := r.writeEnd(tx, outcome, reason, ended); err != nil {
				return err
			}
			for _, rep := range reports {
				body, err := json.Marshal(rep)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(tx.Context(), `INSERT INTO session_reports (session, kind, body) VALUES (?, ?, ?)`,
					r.id, rep.Kind, string(body)); err != nil {
					return err
				}
			}
			return nil
		})
		if err == nil {
			return true
		}
		fmt.Fprintf(s.d.Logger, "session %s: recording its end: %v\n", r.id, err)
		select {
		case <-ctx.Done():
			fmt.Fprintf(s.d.Logger, "session %s: its end is not recorded; the next start ends it as interrupted\n", r.id)
			return false
		case <-time.After(wait):
		}
	}
}

// reports are the hub's calls at the session's end, in the order they are
// sent: the usage before the complete, which ends the session on the hub.
func (r *run) reports(outcome, reason string, ended time.Time) ([]report, error) {
	var out []report
	if r.hubSession {
		usageID, err := newID()
		if err != nil {
			return nil, err
		}
		done := hub.Completion{Status: "completed", DurationMS: ended.Sub(r.started).Milliseconds(),
			CacheCreationInputTokens: r.usage.CacheCreationTokens}
		if outcome != Completed {
			done.Status, done.ErrorMessage = "failed", reason
		}
		out = append(out,
			report{Kind: "usage", Usage: &hub.UsageRecord{ID: usageID, Model: r.model, InputTokens: r.usage.InputTokens,
				OutputTokens: r.usage.OutputTokens, CacheReadTokens: r.usage.CacheReadTokens}},
			report{Kind: "complete", Completion: &done})
	}
	if r.token.TokenID != "" {
		out = append(out, report{Kind: "revoke", TokenID: r.token.TokenID})
	}
	return out, nil
}

// writeEnd records the session's end in its row, which a session that
// failed before it started gets here, and writes its entry and event.
func (r *run) writeEnd(tx *event.Tx, outcome, reason string, ended time.Time) error {
	ctx := tx.Context()
	u := r.usage
	if r.rowWritten {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET status = ?, reason = ?, input_tokens = ?, output_tokens = ?,
			cache_creation_tokens = ?, cache_read_tokens = ?, ended_at = ? WHERE id = ?`,
			outcome, reason, u.InputTokens, u.OutputTokens, u.CacheCreationTokens, u.CacheReadTokens, ended.UnixNano(), r.id); err != nil {
			return err
		}
	} else {
		var tokenID any
		if r.token.TokenID != "" {
			tokenID = r.token.TokenID
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions
			(id, item, workspace, fork, role, model, step, status, reason, hub_token_id, started_at, ended_at, thread, scope)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.id, r.spec.Item, r.item.Workspace, r.spec.Fork, r.spec.Role, r.model, r.spec.Step, outcome, reason,
			tokenID, r.started.UnixNano(), ended.UnixNano(), r.storedThread(), r.spec.Scope.Key); err != nil {
			return err
		}
	}
	if r.item.Thread != 0 {
		text := fmt.Sprintf("%s session %s %s, %d tokens", r.spec.Role, r.id, outcome, u.Tokens())
		if reason != "" {
			text = fmt.Sprintf("%s session %s %s: %s, %d tokens", r.spec.Role, r.id, outcome, reason, u.Tokens())
		}
		if _, err := r.s.d.Inbox.AppendTx(tx, r.item.Thread, inbox.Entry{Kind: "session_ended", Text: text}); err != nil {
			return err
		}
	}
	return tx.Append("session.ended", r.event(outcome, reason))
}

// FlushReports sends the reports the hub has not taken yet, each session's
// in order, once; the scheduler calls it at each pass. A report the hub
// takes, or refuses for good, is dropped; the others stay for the next
// call (see retry).
func (s *Service) FlushReports(ctx context.Context) {
	rows, err := s.db.QueryContext(ctx, `SELECT session FROM session_reports GROUP BY session ORDER BY MIN(seq)`)
	if err != nil {
		fmt.Fprintf(s.d.Logger, "sessions: reading the reports: %v\n", err)
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		s.flushSession(ctx, id)
	}
}

// claim makes the caller the one sender of the session id's reports,
// waiting while another sends them, so that no report goes out twice at
// once and none out of order. It returns what gives the session up again,
// or false when ctx ended first. The sessions do not wait for each other:
// a hub that answers one slowly holds only that one's reports.
func (s *Service) claim(ctx context.Context, id string) (release func(), ok bool) {
	for {
		s.mu.Lock()
		busy, held := s.sending[id]
		if !held {
			done := make(chan struct{})
			s.sending[id] = done
			s.mu.Unlock()
			return func() {
				s.mu.Lock()
				delete(s.sending, id)
				s.mu.Unlock()
				close(done)
			}, true
		}
		s.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, false
		}
	}
}

// flushSession sends the stored reports of the session id in order, and
// stops at the first the hub did not take, so that a usage report never
// comes after the complete.
func (s *Service) flushSession(ctx context.Context, id string) {
	release, ok := s.claim(ctx, id)
	if !ok {
		return
	}
	defer release()
	rows, err := s.db.QueryContext(ctx, `SELECT seq, kind, body FROM session_reports WHERE session = ? ORDER BY seq`, id)
	if err != nil {
		fmt.Fprintf(s.d.Logger, "session %s: reading its reports: %v\n", id, err)
		return
	}
	type stored struct {
		seq  int64
		kind string
		rep  report
	}
	var pending []stored
	for rows.Next() {
		var st stored
		var body string
		if err := rows.Scan(&st.seq, &st.kind, &body); err != nil {
			continue
		}
		if json.Unmarshal([]byte(body), &st.rep) != nil {
			continue
		}
		pending = append(pending, st)
	}
	rows.Close()
	for _, p := range pending {
		err := s.send(ctx, id, p.kind, p.rep)
		if err != nil && retry(err) {
			return
		}
		if err != nil && !(p.kind == "usage" && notActive(err)) {
			fmt.Fprintf(s.d.Logger, "session %s: the hub refused the %s report for good: %v\n", id, p.kind, err)
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM session_reports WHERE seq = ?`, p.seq); err != nil {
			fmt.Fprintf(s.d.Logger, "session %s: %v\n", id, err)
			return
		}
	}
}

// send makes one report's call to the hub, within the hub timeout.
func (s *Service) send(ctx context.Context, id, kind string, rep report) error {
	ctx, cancel := context.WithTimeout(ctx, s.d.HubTimeout)
	defer cancel()
	switch {
	case kind == "usage" && rep.Usage != nil:
		return s.d.Hub.ReportUsage(ctx, id, *rep.Usage)
	case kind == "complete" && rep.Completion != nil:
		return s.d.Hub.CompleteSession(ctx, id, *rep.Completion)
	case kind == "revoke" && rep.TokenID != "":
		return s.d.Hub.RevokeToken(ctx, rep.TokenID)
	}
	return fmt.Errorf("a %s report without its body", kind)
}

// retry reports whether a report the hub did not take is kept and sent
// again: when the hub gave no answer, failed itself, or refused in a way
// that says nothing about the report, as it refuses the worker token (401),
// what the token may do (403), a slow request (408) or too many (429). A
// complete or a revocation dropped on such an answer would leave the hub's
// session active, or the session's token live until it expires. Any other
// refusal says that the report is done or can never be taken, as 404, 409
// or a request the hub finds invalid, and ends its tries.
func retry(err error) bool {
	var he *hub.Error
	if !errors.As(err, &he) {
		return true
	}
	switch he.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	}
	return he.Status >= 500
}

// notActive reports whether the hub answered that the session has ended,
// which ends the tries of its usage report.
func notActive(err error) bool {
	var he *hub.Error
	return errors.As(err, &he) && he.Status == http.StatusConflict && he.Named("session_not_active")
}
