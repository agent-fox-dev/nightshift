package impl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
	"github.com/agent-fox-dev/nightshift/internal/runes"
	"github.com/agent-fox-dev/nightshift/internal/sched"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// replyKind is the kind of the thread entry of an implementer's reply to
// a finding.
const replyKind = "reply"

// replyLength is how many code points the thread entry of a reply has at
// most.
const replyLength = 2000

// reply is one reply of a rework session's result document: the finding
// it answers, what the implementer did about it, and its words.
type reply struct {
	ID     string
	Action string
	Text   string
	// given is whether the session was given the finding the reply names.
	given bool
}

// entry is the thread entry of the reply. It does not mark the thread
// unread: a reply is read with the version it comes with.
func (r reply) entry() inbox.Entry {
	return inbox.Entry{Kind: replyKind, Text: runes.Cut(fmt.Sprintf("%s %s: %s", r.ID, r.Action, r.Text), replyLength)}
}

// repliesOf is the replies the result document of a rework session lists,
// in the document's order, given those whose finding is one of ids. What
// the session wrote of itself decides nothing: replies that are no list
// are none, and an entry of the list that is no object is left out.
func repliesOf(result json.RawMessage, ids []string) []reply {
	var doc struct {
		Replies json.RawMessage `json:"replies"`
	}
	var entries []json.RawMessage
	if json.Unmarshal(result, &doc) != nil || json.Unmarshal(doc.Replies, &entries) != nil {
		return nil
	}
	var out []reply
	for _, entry := range entries {
		var r struct {
			ID     json.RawMessage `json:"id"`
			Action json.RawMessage `json:"action"`
			Text   json.RawMessage `json:"text"`
		}
		if json.Unmarshal(entry, &r) != nil {
			continue
		}
		id := textOf(r.ID)
		out = append(out, reply{ID: id, Action: textOf(r.Action), Text: textOf(r.Text), given: slices.Contains(ids, id)})
	}
	return out
}

// rework asks for the implementer session that reworks the item it, whose
// change ch has the finished package in dir at its head, with the findings
// waiting: the session is given them as one file and answers each in its
// result. It reports whether the step goes on: a session that completed
// was accepted, and what follows it was done.
func (s *Service) rework(ctx context.Context, it item.Item, rec change.Record, dir string, ch hub.Change, waiting []Finding) (bool, error) {
	file, err := json.Marshal(waiting)
	if err != nil {
		return false, err
	}
	ids := make([]string, len(waiting))
	for i, f := range waiting {
		ids[i] = f.ID
	}
	return s.session(ctx, it.Number, dir, rec.Change, ch.Version, session.Spec{
		Item: it.Number, Role: session.RoleImplementer, Step: StepName, Fork: rec.Fork, Branch: rec.Branch,
		Prompt: "/af-impl " + dir + " --unattended --rework {input:findings} --result {result}",
		Inputs: map[string]string{"findings": string(file)},
		Accept: func(ctx context.Context, res session.RunResult) error { return s.acceptRework(ctx, it, ids, res) },
	})
}

// acceptRework is the accept function of a rework session of the item it
// that was given the findings ids. Its replies are written to the item's
// thread and kept with their findings first, whatever becomes of the
// session: a finding the implementer declined is an answer a person
// should see. The session counts when the item's change has a version it
// did not have when the session was asked for; then the findings it was
// given are the item's history, and its result is kept with them for the
// step, which links its open items. A session after which the change has no
// new version is refused, and its findings keep waiting. An item that had
// no change, one that uses another item's package, gets one first, opened
// from the branch the session pushed and set open. A rework is asked of a
// finished package only, so its tasks are not read again.
func (s *Service) acceptRework(ctx context.Context, it item.Item, ids []string, res session.RunResult) error {
	n := it.Number
	if err := s.storeReplies(ctx, n, it.Thread, repliesOf(res.ResultFile, ids)); err != nil {
		return err
	}
	st, err := s.read(ctx, n)
	if err != nil {
		return err
	}
	rec, err := s.changes.Get(ctx, n)
	if err != nil {
		return err
	}
	if rec.Change == 0 {
		if st.packageDir == "" {
			return errNoNewVersion
		}
		if rec, err = s.openChange(ctx, rec, st.packageDir, res.ID); err != nil {
			return err
		}
	}
	ch, err := s.hub.Change(ctx, rec.Workspace, rec.Change)
	if err != nil {
		return err
	}
	if st.startChange == rec.Change && ch.Version <= st.startVersion {
		return errNoNewVersion
	}
	if ch.State == hub.ChangeDraft {
		if _, err := s.hub.SetChangeState(ctx, rec.Workspace, rec.Change, hub.ChangeOpen); err != nil {
			return err
		}
	}
	return s.settle(ctx, n, ids, res.ID, res.ResultFile)
}

// session asks the scheduler for the session spec of the item n, with the
// class set for the item, after storing the directory of the item's
// package and the change and version the item has: what the session did
// is told from the version the change has after it. It reports whether
// the step goes on. A session that was not started or did not complete
// ends the step, which is called again; one that completed was accepted,
// and its open items are linked and the version it pushed is evaluated.
func (s *Service) session(ctx context.Context, n int64, dir string, change int64, version int, spec session.Spec) (bool, error) {
	st, err := s.read(ctx, n)
	if err != nil {
		return false, err
	}
	if err := s.storeStart(ctx, n, dir, change, version); err != nil {
		return false, err
	}
	res, err := s.sessions.RunSession(ctx, sched.Request{Spec: spec, Class: st.class})
	switch {
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.Is(err, sched.ErrNotStarted):
		return false, nil
	case err != nil:
		return false, err
	}
	if res.Outcome != session.Completed {
		return false, nil
	}
	return s.implemented(ctx, n)
}
