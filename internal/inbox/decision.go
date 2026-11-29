package inbox

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/event"
)

// The states of a decision.
const (
	StateOpen     = "open"
	StateAnswered = "answered"
	StateClosed   = "closed"
)

var (
	// ErrNotOpen is the error for a decision that is answered or closed.
	ErrNotOpen = errors.New("not open")
	// ErrUnknownOption is the error for an answer that names no option of
	// its decision.
	ErrUnknownOption = &failure{is: ErrInvalid, message: "unknown option"}
	// ErrCommentRequired is the error for an answer without the comment its
	// option requires.
	ErrCommentRequired = &failure{is: ErrInvalid, message: "comment required"}
)

// AlreadyAnsweredError is the error for an answer to a decision that was
// answered before; Answer is the first answer.
type AlreadyAnsweredError struct {
	ID     int64
	Answer Answer
}

func (e *AlreadyAnsweredError) Error() string {
	return fmt.Sprintf("decision %d was already answered: %s", e.ID, e.Answer.Option)
}

func (e *AlreadyAnsweredError) Unwrap() error { return ErrNotOpen }

// ClosedError is the error for an answer to a decision that was closed.
type ClosedError struct {
	ID     int64
	Reason string
}

func (e *ClosedError) Error() string {
	return fmt.Sprintf("decision %d was closed: %s", e.ID, e.Reason)
}

func (e *ClosedError) Unwrap() error { return ErrNotOpen }

// Evidence is what a decision shows to support its question: a label and
// a URL or a text.
type Evidence struct {
	Label string
	URL   string
	Text  string
}

// Answer is the answer to a decision.
type Answer struct {
	Option  string
	Comment string
	// Record asks that the answer be kept as a rule for the next case.
	Record bool
	// Time is when the answer was stored; Answer sets it.
	Time time.Time
}

// Decision is a question for the person with fixed options.
type Decision struct {
	ID    int64
	Kind  string
	State string
	// Thread is the id of the thread the decision belongs to.
	Thread int64
	// Workspace and Item are those of the thread, empty and 0 where it has
	// none.
	Workspace string
	Item      int64
	Question  string
	Evidence  []Evidence
	// Options are the kind's options as they were when it was opened.
	Options []Option
	// Recommended is the key of the option recommended.
	Recommended string
	// Blocks says what waits for the answer.
	Blocks   string
	OpenedAt time.Time
	// Answer is nil until the decision is answered.
	Answer       *Answer
	ClosedReason string
	// Urgent is whether the decision is listed before the ones that are
	// not, while it is open.
	Urgent bool
}

// OpenRequest is what Open takes.
type OpenRequest struct {
	Kind        string
	Thread      int64
	Question    string
	Evidence    []Evidence
	Recommended string
	Blocks      string
	// Urgent lists the decision before the ones that are not.
	Urgent bool
}

// DecisionQuery selects the decisions of Decisions.
type DecisionQuery struct {
	// All is every decision; otherwise the open ones.
	All bool
	// Cursor is the Next of the page before, empty for the first page.
	Cursor string
}

// DecisionPage is a page of decisions, oldest first.
type DecisionPage struct {
	Decisions []Decision
	// Next is the cursor of the next page, empty after the last one.
	Next string
}

// storedOption is an option as the store keeps it, in the decision's
// copy of its kind's options.
type storedOption struct {
	Key             string `json:"key"`
	Does            string `json:"does"`
	CommentRequired bool   `json:"comment_required"`
	Recommended     bool   `json:"recommended"`
}

// storedEvidence is evidence as the store keeps it.
type storedEvidence struct {
	Label string `json:"label"`
	URL   string `json:"url,omitempty"`
	Text  string `json:"text,omitempty"`
}

// decisionEvent is the data of the events decision.opened,
// decision.answered and decision.closed.
type decisionEvent struct {
	Decision  int64   `json:"decision"`
	Kind      string  `json:"kind"`
	Option    string  `json:"option,omitempty"`
	Thread    string  `json:"thread"`
	Workspace *string `json:"workspace"`
	Item      *int64  `json:"item"`
	Reason    string  `json:"reason,omitempty"`
}

func eventOf(d Decision) decisionEvent {
	ev := decisionEvent{Decision: d.ID, Kind: d.Kind, Thread: threadPath(d.Thread)}
	if d.Workspace != "" {
		ev.Workspace = &d.Workspace
	}
	if d.Item != 0 {
		ev.Item = &d.Item
	}
	return ev
}

// threadPath is the API's path of the thread id.
func threadPath(id int64) string { return "/api/v1/threads/" + strconv.FormatInt(id, 10) }

const decisionColumns = `d.id, d.kind, d.state, d.thread_id, COALESCE(t.workspace, ''),
	CASE WHEN t.kind = 'item' THEN t.item ELSE 0 END, d.question, d.evidence, d.options, d.blocks,
	d.opened_at, d.answer_option, d.answer_comment, d.answer_record, d.answered_at, COALESCE(d.closed_reason, ''), d.urgent`

const decisionsFrom = ` FROM decisions d JOIN threads t ON t.id = d.thread_id`

func scanDecision(s scanner) (Decision, error) {
	var d Decision
	var evidence, options string
	var opened int64
	var option, comment sql.NullString
	var record sql.NullBool
	var answered sql.NullInt64
	if err := s.Scan(&d.ID, &d.Kind, &d.State, &d.Thread, &d.Workspace, &d.Item, &d.Question, &evidence, &options, &d.Blocks,
		&opened, &option, &comment, &record, &answered, &d.ClosedReason, &d.Urgent); err != nil {
		return Decision{}, err
	}
	d.OpenedAt = time.Unix(0, opened).UTC()
	var stored []storedEvidence
	if err := json.Unmarshal([]byte(evidence), &stored); err != nil {
		return Decision{}, fmt.Errorf("decision %d: evidence: %w", d.ID, err)
	}
	d.Evidence = make([]Evidence, 0, len(stored))
	for _, e := range stored {
		d.Evidence = append(d.Evidence, Evidence(e))
	}
	var opts []storedOption
	if err := json.Unmarshal([]byte(options), &opts); err != nil {
		return Decision{}, fmt.Errorf("decision %d: options: %w", d.ID, err)
	}
	for _, o := range opts {
		d.Options = append(d.Options, Option{Key: o.Key, Does: o.Does, CommentRequired: o.CommentRequired})
		if o.Recommended {
			d.Recommended = o.Key
		}
	}
	if answered.Valid {
		d.Answer = &Answer{Option: option.String, Comment: comment.String, Record: record.Bool, Time: time.Unix(0, answered.Int64).UTC()}
	}
	return d, nil
}

func decision(ctx context.Context, q querier, id int64) (Decision, error) {
	d, err := scanDecision(q.QueryRowContext(ctx, `SELECT `+decisionColumns+decisionsFrom+` WHERE d.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Decision{}, notFound("decision %d does not exist", id)
	}
	return d, err
}

// decisions is the decisions a query of the decisions joined with their
// threads selects.
func decisions(ctx context.Context, q querier, where string, args ...any) ([]Decision, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+decisionColumns+decisionsFrom+` WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Decision{}
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Open opens a decision of the declared kind req.Kind in the thread
// req.Thread, with a copy of the kind's options as they are now and
// req.Recommended marked, appends the unread entry decision_opened and the
// event decision.opened, all in one transaction, tells the notifier once it
// committed, and returns it. A thread
// that does not exist is ErrNotFound; a kind not declared, an empty
// question or a recommended key that is no option of the kind is
// ErrInvalid. Either stores nothing.
func (i *Inbox) Open(ctx context.Context, req OpenRequest) (Decision, error) {
	k, ok := i.Kind(req.Kind)
	if !ok {
		return Decision{}, invalid("decision kind %q is not declared", req.Kind)
	}
	if req.Question == "" {
		return Decision{}, invalid("decision kind %s: the question is empty", k.Name)
	}
	if !slices.ContainsFunc(k.Options, func(o Option) bool { return o.Key == req.Recommended }) {
		return Decision{}, invalid("decision kind %s has no option %q to recommend", k.Name, req.Recommended)
	}
	options := make([]storedOption, 0, len(k.Options))
	for _, o := range k.Options {
		options = append(options, storedOption{Key: o.Key, Does: o.Does, CommentRequired: o.CommentRequired, Recommended: o.Key == req.Recommended})
	}
	evidence := make([]storedEvidence, 0, len(req.Evidence))
	for _, e := range req.Evidence {
		evidence = append(evidence, storedEvidence(e))
	}
	rawOptions, err := json.Marshal(options)
	if err != nil {
		return Decision{}, err
	}
	rawEvidence, err := json.Marshal(evidence)
	if err != nil {
		return Decision{}, err
	}
	var d Decision
	err = i.log.Tx(ctx, func(tx *event.Tx) error {
		if _, err := thread(ctx, tx, req.Thread); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO decisions (kind, state, thread_id, question, evidence, options, blocks, opened_at, urgent)
			VALUES (?, 'open', ?, ?, ?, ?, ?, ?, ?)`,
			k.Name, req.Thread, req.Question, string(rawEvidence), string(rawOptions), req.Blocks, i.now().UnixNano(), req.Urgent)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if d, err = decision(ctx, tx, id); err != nil {
			return err
		}
		if _, err := i.AppendTx(tx, d.Thread, Entry{Kind: "decision_opened", Text: d.Kind + ": " + d.Question, Unread: true}); err != nil {
			return err
		}
		return tx.Append("decision.opened", eventOf(d))
	})
	if err != nil {
		return Decision{}, err
	}
	i.notifyDecision("decision_opened", d, d.OpenedAt)
	return d, nil
}

// Answer stores a as the answer to the open decision id, with the
// clock's time, appends the entry decision_answered and the event
// decision.answered in the same transaction, and returns the decision.
// The answer's handler is called afterwards by the dispatch pass, which
// Answer wakes without waiting for it. The checks run in this order: a
// decision that does not exist is ErrNotFound; one already answered is an
// *AlreadyAnsweredError carrying the first answer, whatever a names; one
// closed is a *ClosedError; an option that is not the decision's own is
// ErrUnknownOption; a blank comment where the option requires one is
// ErrCommentRequired. Each stores nothing.
func (i *Inbox) Answer(ctx context.Context, id int64, a Answer) (Decision, error) {
	var d Decision
	err := i.log.Tx(ctx, func(tx *event.Tx) error {
		cur, err := decision(ctx, tx, id)
		if err != nil {
			return err
		}
		switch cur.State {
		case StateAnswered:
			return &AlreadyAnsweredError{ID: id, Answer: *cur.Answer}
		case StateClosed:
			return &ClosedError{ID: id, Reason: cur.ClosedReason}
		}
		n := slices.IndexFunc(cur.Options, func(o Option) bool { return o.Key == a.Option })
		switch {
		case a.Option == "":
			return &failure{is: ErrUnknownOption, message: fmt.Sprintf("decision %d: the answer names no option", id)}
		case n < 0:
			return &failure{is: ErrUnknownOption, message: fmt.Sprintf("decision %d has no option %q", id, a.Option)}
		case cur.Options[n].CommentRequired && strings.TrimSpace(a.Comment) == "":
			return &failure{is: ErrCommentRequired, message: fmt.Sprintf("decision %d: the option %s requires a comment", id, a.Option)}
		}
		now := i.now().UnixNano()
		// The update applies to an open decision only, so that of two
		// answers one is stored even if they were not run one at a time.
		res, err := tx.ExecContext(ctx, `UPDATE decisions SET state = 'answered', answer_option = ?, answer_comment = ?,
				answer_record = ?, answered_at = ?, next_attempt = ? WHERE id = ? AND state = 'open'`,
			a.Option, a.Comment, a.Record, now, now, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("decision %d changed while it was answered", id)
		}
		if d, err = decision(ctx, tx, id); err != nil {
			return err
		}
		text := d.Kind + ": " + a.Option
		if strings.TrimSpace(a.Comment) != "" {
			text += ": " + a.Comment
		}
		if _, err := i.AppendTx(tx, d.Thread, Entry{Kind: "decision_answered", Text: text}); err != nil {
			return err
		}
		ev := eventOf(d)
		ev.Option = a.Option
		return tx.Append("decision.answered", ev)
	})
	if err != nil {
		return Decision{}, err
	}
	i.poke()
	return d, nil
}

// Close closes the open decision id with reason, appends the entry
// decision_closed and the event decision.closed in one transaction, and
// returns the decision; no handler is called. A decision answered or
// closed is ErrNotOpen, one that does not exist ErrNotFound, an empty
// reason ErrInvalid; each changes nothing.
func (i *Inbox) Close(ctx context.Context, id int64, reason string) (Decision, error) {
	var d Decision
	err := i.log.Tx(ctx, func(tx *event.Tx) error {
		var err error
		d, err = i.CloseTx(tx, id, reason)
		return err
	})
	if err != nil {
		return Decision{}, err
	}
	return d, nil
}

// CloseTx is Close in the caller's transaction tx, so that the close is
// kept only with what the caller changes beside it.
func (i *Inbox) CloseTx(tx *event.Tx, id int64, reason string) (Decision, error) {
	if reason == "" {
		return Decision{}, invalid("decision %d: the reason for closing it is empty", id)
	}
	ctx := tx.Context()
	cur, err := decision(ctx, tx, id)
	if err != nil {
		return Decision{}, err
	}
	if cur.State != StateOpen {
		return Decision{}, &failure{is: ErrNotOpen, message: fmt.Sprintf("decision %d is %s, not open", id, cur.State)}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE decisions SET state = 'closed', closed_reason = ? WHERE id = ? AND state = 'open'`, reason, id); err != nil {
		return Decision{}, err
	}
	d, err := decision(ctx, tx, id)
	if err != nil {
		return Decision{}, err
	}
	if _, err := i.AppendTx(tx, d.Thread, Entry{Kind: "decision_closed", Text: d.Kind + ": closed: " + reason}); err != nil {
		return Decision{}, err
	}
	ev := eventOf(d)
	ev.Reason = reason
	if err := tx.Append("decision.closed", ev); err != nil {
		return Decision{}, err
	}
	return d, nil
}

// Decision returns the decision id; one that does not exist is
// ErrNotFound.
func (i *Inbox) Decision(ctx context.Context, id int64) (Decision, error) {
	return decision(ctx, i.db, id)
}

// rankOf is the rank of a decision in the list of decisions: 1 for one
// that is open and urgent, which comes first, else 0.
const rankOf = `(d.state = 'open' AND d.urgent <> 0)`

// Decisions returns a page of the open decisions, or with q.All of every
// decision: the open urgent ones first, then the others, each in the
// order they were opened, oldest first. A cursor Decisions did not give is
// ErrInvalid.
func (i *Inbox) Decisions(ctx context.Context, q DecisionQuery) (DecisionPage, error) {
	c, err := decodeDecisionCursor(q.Cursor)
	if err != nil {
		return DecisionPage{}, err
	}
	where, args := []string{"1"}, []any{}
	if !q.All {
		where = append(where, "d.state = 'open'")
	}
	if c != nil {
		where = append(where, "("+rankOf+" < ? OR ("+rankOf+" = ? AND (d.opened_at > ? OR (d.opened_at = ? AND d.id > ?))))")
		args = append(args, c.rank, c.rank, c.nanos, c.nanos, c.id)
	}
	// One more than a page is read, so that a page knows whether another
	// follows it.
	list, err := decisions(ctx, i.db, strings.Join(where, " AND ")+` ORDER BY `+rankOf+` DESC, d.opened_at, d.id LIMIT ?`,
		append(args, i.pageSize+1)...)
	if err != nil {
		return DecisionPage{}, err
	}
	page := DecisionPage{Decisions: list}
	if len(list) > i.pageSize {
		page.Decisions = list[:i.pageSize]
		last := page.Decisions[i.pageSize-1]
		rank := 0
		if last.State == StateOpen && last.Urgent {
			rank = 1
		}
		page.Next = encodeDecisionCursor(rank, last.OpenedAt.UnixNano(), last.ID)
	}
	return page, nil
}

// decisionCursor is the position after the last decision of a page: its
// rank, when it was opened and its id.
type decisionCursor struct {
	rank      int
	nanos, id int64
}

// encodeDecisionCursor is the cursor after a decision of rank, opened at
// nanos, with the id. A decision of rank 0 has the cursor of a thread, as
// every decision had before the urgent ones.
func encodeDecisionCursor(rank int, nanos, id int64) string {
	if rank == 0 {
		return encodeCursor(nanos, id)
	}
	return base64.RawURLEncoding.EncodeToString([]byte("u:" + strconv.FormatInt(nanos, 10) + ":" + strconv.FormatInt(id, 10)))
}

// decodeDecisionCursor reads a cursor encodeDecisionCursor gave; empty is
// the first page.
func decodeDecisionCursor(s string) (*decisionCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		if rest, urgent := strings.CutPrefix(string(raw), "u:"); urgent {
			c, err := decodeCursor(base64.RawURLEncoding.EncodeToString([]byte(rest)))
			if err != nil || c == nil {
				return nil, invalid("the cursor is not one this API gave")
			}
			return &decisionCursor{rank: 1, nanos: c.nanos, id: c.id}, nil
		}
	}
	c, err := decodeCursor(s)
	if err != nil || c == nil {
		return nil, err
	}
	return &decisionCursor{nanos: c.nanos, id: c.id}, nil
}

// SetUrgent marks the decision id urgent, so that it is listed before the
// decisions that are not while it is open, or not urgent. A decision that
// does not exist is ErrNotFound. It appends no entry and no event: the
// decision asks the same question.
func (i *Inbox) SetUrgent(ctx context.Context, id int64, urgent bool) error {
	res, err := i.db.ExecContext(ctx, `UPDATE decisions SET urgent = ? WHERE id = ?`, urgent, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return notFound("decision %d does not exist", id)
	}
	return nil
}

// OpenDecisions returns the open decisions in the thread of the work item
// item that hold it, oldest first: those of a detached kind are left out.
func (i *Inbox) OpenDecisions(ctx context.Context, item int64) ([]Decision, error) {
	where, args := i.holding(`d.state = 'open' AND t.kind = 'item' AND t.item = ?`, item)
	return decisions(ctx, i.db, where+` ORDER BY d.opened_at, d.id`, args...)
}

// holding is where, with its args, narrowed to the decisions that hold
// their item: those of a detached kind are left out (ADR 12).
func (i *Inbox) holding(where string, args ...any) (string, []any) {
	if kinds := i.detached(); len(kinds) > 0 {
		where += ` AND d.kind NOT IN (?` + strings.Repeat(", ?", len(kinds)-1) + `)`
		for _, k := range kinds {
			args = append(args, k)
		}
	}
	return where, args
}

// WorkspaceDecisions returns every decision of the threads of the
// workspace slug, those of its items and its own, in every state, oldest
// first.
func (i *Inbox) WorkspaceDecisions(ctx context.Context, slug string) ([]Decision, error) {
	return decisions(ctx, i.db, `t.workspace = ? ORDER BY d.opened_at, d.id`, slug)
}

// openDecisionsOf returns the open decisions of each of the threads ids,
// oldest first.
func openDecisionsOf(ctx context.Context, q querier, ids []int64) (map[int64][]Decision, error) {
	out := map[int64][]Decision{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for n, id := range ids {
		args[n] = id
	}
	list, err := decisions(ctx, q, `d.state = 'open' AND d.thread_id IN (?`+strings.Repeat(", ?", len(ids)-1)+`) ORDER BY d.opened_at, d.id`, args...)
	if err != nil {
		return nil, err
	}
	for _, d := range list {
		out[d.Thread] = append(out[d.Thread], d)
	}
	return out, nil
}
