package land

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/notify"
	"github.com/agent-fox-dev/nightshift/internal/policy"
	"github.com/agent-fox-dev/nightshift/internal/workspace"
)

// KindPolicy is the kind of the decision about a policy that does not
// require nightshift's checks.
const KindPolicy = "policy"

// The options of a policy decision.
const (
	OptionAdopt   = "adopt"
	OptionRecheck = "recheck"
)

// EventWorkspaceHeld is the notification of a workspace held for its
// policy.
const EventWorkspaceHeld = "workspace_held"

// entryWorkspaceState is the kind of the thread entry of a workspace whose
// state the service changed; the workspace service writes none.
const entryWorkspaceState = "workspace_state"

// RegisterDecisions declares the decision kinds of the service and
// registers their handlers. The daemon calls it whether or not the step
// is registered, so that an answer a stopped daemon left is carried out.
func (s *Service) RegisterDecisions() error {
	err := s.cfg.Inbox.RegisterKind(inbox.Kind{Name: KindPolicy, Options: []inbox.Option{
		{Key: OptionAdopt, Does: "add nightshift's three checks and fresh_checks to the rules that lack them"},
		{Key: OptionRecheck, Does: "read the policy again; choose it after you changed the policy yourself"},
	}})
	if err != nil {
		return err
	}
	// A policy decision is no item's and changes only the policy and the
	// workspace's state, so it is carried out at once, also while the
	// workspace is paused: its handlers go to the inbox itself, not
	// through the implementation's, which keeps a paused item's answers.
	s.cfg.Inbox.OnAnswer(KindPolicy, OptionAdopt, s.adopt)
	s.cfg.Inbox.OnAnswer(KindPolicy, OptionRecheck, s.recheck)
	if err := s.registerApproval(); err != nil {
		return err
	}
	return s.registerConflict()
}

// errPolicyUnread is the error of a policy the hold could not read again.
var errPolicyUnread = errors.New("the policy could not be read")

// holdForPolicy reads the policy of the workspace slug again and, when
// it does not require nightshift's checks, holds the workspace: with no
// policy decision open it asks the person and tells them, and with one
// open it sets a workspace another package made green held again. held
// is whether the policy lacks the checks. The policy is read with
// policyMu held, since an answer carried out after the caller's read may
// have completed it; a read that fails is errPolicyUnread.
func (s *Service) holdForPolicy(ctx context.Context, slug string) (held bool, err error) {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	doc, err := policy.Read(ctx, s.cfg.Hub, slug)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errPolicyUnread, err)
	}
	names := policy.Missing(doc)
	if len(names) == 0 {
		return false, nil
	}
	return true, s.hold(ctx, slug, doc, names, true)
}

// hold is holdForPolicy with policyMu held; tell is whether the person is
// notified of a decision it opens.
func (s *Service) hold(ctx context.Context, slug string, doc policy.Document, names []string, tell bool) error {
	open, kept, err := s.openPolicy(ctx, slug)
	if err != nil {
		return err
	}
	ws, err := s.cfg.Workspaces.Get(ctx, slug)
	if err != nil {
		return err
	}
	if open != nil && kept {
		if ws.State == workspace.Green {
			return s.cfg.Workspaces.SetState(ctx, slug, workspace.Held)
		}
		return nil
	}
	th, err := s.cfg.Inbox.WorkspaceThread(ctx, slug)
	if err != nil {
		return err
	}
	list := strings.Join(names, ", ")
	var d inbox.Decision
	if open != nil {
		// A stop came after the decision's open: what followed it is done
		// now, for that decision.
		d = *open
	} else {
		evidence := make([]inbox.Evidence, 0, len(names))
		for _, name := range names {
			evidence = append(evidence, inbox.Evidence{Label: name, Text: describe(requirementOf(doc, name))})
		}
		// The decision comes first: a workspace held with no decision open
		// would never be evaluated again, while one open in a green
		// workspace holds it at the next evaluation.
		d, err = s.cfg.Inbox.Open(ctx, inbox.OpenRequest{
			Kind:        KindPolicy,
			Thread:      th.ID,
			Question:    fmt.Sprintf("The policy of %s does not require nightshift's checks in: %s. Adopt them?", slug, list),
			Evidence:    evidence,
			Recommended: OptionAdopt,
			Blocks:      "every landing in " + slug,
		})
		if err != nil {
			return err
		}
	}
	if err := s.setPolicyDecision(ctx, slug, d.ID); err != nil {
		return err
	}
	// A red workspace stays red: red is the health's to lift.
	if ws.State == workspace.Green {
		if err := s.cfg.Workspaces.SetState(ctx, slug, workspace.Held); err != nil {
			return err
		}
		text := fmt.Sprintf("%s -> %s: policy does not require nightshift's checks in: %s", workspace.Green, workspace.Held, list)
		if _, err := s.cfg.Inbox.Append(ctx, th.ID, inbox.Entry{Kind: entryWorkspaceState, Text: text}); err != nil {
			return err
		}
	}
	if tell && s.cfg.Notifier != nil {
		s.cfg.Notifier.Notify(notify.Event{Event: EventWorkspaceHeld, Time: s.cfg.Now(), Workspace: slug, Thread: threadPath(th.ID)})
	}
	return nil
}

// openPolicy is the policy decision open for the workspace slug, nil for
// none, and whether its id is kept. A decision whose id a stop did not
// keep is found among the inbox's open decisions: the workspace's thread
// holds one at most.
func (s *Service) openPolicy(ctx context.Context, slug string) (*inbox.Decision, bool, error) {
	id, err := s.policyDecision(ctx, slug)
	if err != nil {
		return nil, false, err
	}
	if id != 0 {
		d, err := s.cfg.Inbox.Decision(ctx, id)
		if err != nil && !errors.Is(err, inbox.ErrNotFound) {
			return nil, false, err
		}
		if err == nil && d.State == inbox.StateOpen {
			return &d, true, nil
		}
	}
	q := inbox.DecisionQuery{}
	for {
		page, err := s.cfg.Inbox.Decisions(ctx, q)
		if err != nil {
			return nil, false, err
		}
		for _, d := range page.Decisions {
			if d.Kind == KindPolicy && d.Workspace == slug && d.Item == 0 && d.State == inbox.StateOpen {
				return &d, false, nil
			}
		}
		if page.Next == "" {
			return nil, false, nil
		}
		q.Cursor = page.Next
	}
}

// adopt carries out the answer adopt of the policy decision d: it writes
// nightshift's checks into the requirements of the workspace's policy
// that lack them, against the revision it read, reads the policy again
// and settles the workspace's state on it. A write the hub refuses
// because the policy changed meanwhile, as every error of the hub,
// changes nothing and is the handler's error, so that the inbox calls it
// again on the policy as it then is.
func (s *Service) adopt(ctx context.Context, d inbox.Decision) error {
	doc, err := s.readPolicy(ctx, d.Workspace)
	if err != nil {
		return err
	}
	written := 0
	if len(policy.Missing(doc)) > 0 {
		if written, err = policy.Write(ctx, s.cfg.Hub, d.Workspace, policy.Adopt(doc), doc.Revision); err != nil {
			return err
		}
		if doc, err = s.readPolicy(ctx, d.Workspace); err != nil {
			return err
		}
	}
	return s.settle(ctx, d.Workspace, doc, written)
}

// recheck carries out the answer recheck of the policy decision d: it
// reads the workspace's policy again and settles the workspace's state on
// it, writing nothing to the hub.
func (s *Service) recheck(ctx context.Context, d inbox.Decision) error {
	doc, err := s.readPolicy(ctx, d.Workspace)
	if err != nil {
		return err
	}
	return s.settle(ctx, d.Workspace, doc, 0)
}

// readPolicy reads the policy of the workspace slug with the worker
// token.
func (s *Service) readPolicy(ctx context.Context, slug string) (policy.Document, error) {
	if !s.cfg.Hub.Available(hub.Worker) {
		return policy.Document{}, fmt.Errorf("reading the policy of %s: the hub cannot be used with the worker token", slug)
	}
	return policy.Read(ctx, s.cfg.Hub, slug)
}

// settle makes the workspace slug green when its policy doc requires
// nightshift's checks and it is held, saying why (written is the revision
// the service wrote, 0 for none), and leaves a red one alone. A policy
// that still lacks them keeps the workspace held and asks the person
// again, with the requirements lacking them now, without telling them
// again.
func (s *Service) settle(ctx context.Context, slug string, doc policy.Document, written int) error {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	if names := policy.Missing(doc); len(names) > 0 {
		return s.hold(ctx, slug, doc, names, false)
	}
	// A decision a step opened while the answer was carried out asks
	// about a policy that is complete now.
	open, _, err := s.openPolicy(ctx, slug)
	if err != nil {
		return err
	}
	if open != nil {
		if _, err := s.cfg.Inbox.Close(ctx, open.ID, "the policy requires nightshift's checks"); err != nil && !errors.Is(err, inbox.ErrNotOpen) {
			return err
		}
	}
	ws, err := s.cfg.Workspaces.Get(ctx, slug)
	if err != nil {
		return err
	}
	if ws.State != workspace.Held {
		return nil
	}
	if err := s.cfg.Workspaces.SetState(ctx, slug, workspace.Green); err != nil {
		return err
	}
	why := "policy requires nightshift's checks"
	if written > 0 {
		why = fmt.Sprintf("policy adopted at revision %d", written)
	}
	th, err := s.cfg.Inbox.WorkspaceThread(ctx, slug)
	if err != nil {
		return err
	}
	_, err = s.cfg.Inbox.Append(ctx, th.ID, inbox.Entry{Kind: entryWorkspaceState, Text: fmt.Sprintf("%s -> %s: %s", workspace.Held, workspace.Green, why)})
	return err
}

// requirementOf is the requirement of doc that name names: the default or
// a rule.
func requirementOf(doc policy.Document, name string) policy.Requirement {
	if name == policy.DefaultName {
		return doc.Default
	}
	for _, r := range doc.Rules {
		if r.Name == name {
			return r.Require
		}
	}
	return policy.Requirement{}
}

// describe says which checks req requires and whether on the version
// itself.
func describe(req policy.Requirement) string {
	checks := "none"
	if len(req.Checks) > 0 {
		checks = strings.Join(req.Checks, ", ")
	}
	return fmt.Sprintf("checks: %s; fresh_checks: %t", checks, req.FreshChecks)
}

// threadPath is the API path of the thread id.
func threadPath(id int64) string { return "/api/v1/threads/" + strconv.FormatInt(id, 10) }
