package health

import (
	"context"
	"fmt"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/item"
)

// KindMainRed is the kind of the decision that asks the person to repair
// a main branch the service could not make healthy.
const KindMainRed = "main_red"

// OptionResume is the one option of a main_red decision.
const OptionResume = "resume"

// openMainRed opens the main_red decision of the incident inc, in
// main_red, and stores its id with the incident, unless it has one: on
// the thread of the incident's item, or on the workspace's thread for an
// incident no item is to blame for. A decision a stop left without its
// record is found on the thread by its kind, so that a workspace has one
// at most. While it is open no repair, revert or land is asked.
func (s *Service) openMainRed(ctx context.Context, inc Incident) error {
	if inc.Decision != 0 {
		return nil
	}
	var thread int64
	if inc.Item != 0 {
		it, err := s.cfg.Items.Get(ctx, inc.Item)
		if err != nil {
			return err
		}
		thread = it.Thread
	} else {
		th, err := s.cfg.Inbox.WorkspaceThread(ctx, inc.Workspace)
		if err != nil {
			return err
		}
		thread = th.ID
	}
	d, found, err := s.openOn(ctx, thread, KindMainRed)
	if err != nil {
		return err
	}
	if !found {
		output, tried := mainRedEvidence(inc)
		d, err = s.cfg.Inbox.Open(ctx, inbox.OpenRequest{
			Kind:     KindMainRed,
			Thread:   thread,
			Question: fmt.Sprintf("Main branch of %s is unhealthy; resume when it is repaired?", inc.Workspace),
			Evidence: []inbox.Evidence{
				{Label: "health command output", Text: output},
				{Label: "commits tried", Text: tried},
			},
			Recommended: OptionResume,
			Blocks:      "workspace " + inc.Workspace,
		})
		if err != nil {
			return fmt.Errorf("incident %d: opening its main_red decision: %w", inc.ID, err)
		}
	}
	_, err = s.cfg.Store.DB().ExecContext(ctx, `UPDATE health_incidents SET main_red_decision = ? WHERE id = ?`, d.ID, inc.ID)
	return err
}

// mainRedOfTip makes the workspace of the incident inc of a tip red, tells
// the person once, and opens its main_red decision on the workspace's
// thread, each skipped where a stop left it done.
func (s *Service) mainRedOfTip(ctx context.Context, inc Incident) error {
	th, err := s.cfg.Inbox.WorkspaceThread(ctx, inc.Workspace)
	if err != nil {
		return err
	}
	if err := s.announce(ctx, inc, item.Item{Workspace: inc.Workspace, Thread: th.ID}); err != nil {
		return err
	}
	return s.openMainRed(ctx, inc)
}

// openOn is the open decision of kind on the thread, and whether there is
// one.
func (s *Service) openOn(ctx context.Context, thread int64, kind string) (inbox.Decision, bool, error) {
	cursor := ""
	for {
		page, err := s.cfg.Inbox.Decisions(ctx, inbox.DecisionQuery{Cursor: cursor})
		if err != nil {
			return inbox.Decision{}, false, err
		}
		for _, d := range page.Decisions {
			if d.Thread == thread && d.Kind == kind {
				return d, true, nil
			}
		}
		if cursor = page.Next; cursor == "" {
			return inbox.Decision{}, false, nil
		}
	}
}

// mainRedEvidence is what the main_red decision of the incident inc
// shows: the output of its last failed health command, and every commit a
// health command ran on with its result, one per line, followed by every
// refusal of a revert or of its land.
func mainRedEvidence(inc Incident) (output, tried string) {
	var lines []string
	for _, r := range inc.Runs {
		lines = append(lines, r.Commit+": "+r.Result)
		if r.Result != resultPassed {
			output = strings.Join(r.Output, "\n")
		}
	}
	for _, rv := range inc.Reverts {
		if rv.Refusal != "" {
			lines = append(lines, rv.Refusal)
		}
	}
	return output, strings.Join(lines, "\n")
}
