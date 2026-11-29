package impl

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/change"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/session"
)

// The reasons a session is refused for. The session service records the
// first line of the accept function's error as the reason the session
// failed for, so these are the texts a person reads.
var (
	// errNoNewVersion refuses a session after which the item's change has
	// no version it did not have before.
	errNoNewVersion = errors.New("no new version")
	// errTasksOpen refuses a session that pushed a package with a task
	// still to do.
	errTasksOpen = errors.New("tasks still open")
)

// notLoading is what the reason of a session starts with whose package
// could not be read from the hub or does not load.
const notLoading = "package does not load: "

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

// firstLine is the first line of the text of err.
func firstLine(err error) string {
	line, _, _ := strings.Cut(strings.TrimSpace(err.Error()), "\n")
	return strings.TrimSpace(line)
}

// unloadable is the refusal of a session whose package failed to load
// with err.
func unloadable(err error) error {
	return errors.New(notLoading + strings.TrimPrefix(firstLine(err), ErrPackage.Error()+": "))
}

// accept is the accept function of an implementer session of the item n
// that was asked to implement the item's package: what decides whether
// the session res counts. It counts when the item's change on the hub has
// a version it did not have when the session was asked for, and the
// package at that version's head has no task left to do; what the session
// says of itself in its result is not read. An item that had no change
// gets one first, opened from the branch the session pushed. A session
// that is refused is told why by the error.
func (s *Service) accept(ctx context.Context, n int64, res session.RunResult) error {
	st, err := s.read(ctx, n)
	if err != nil {
		return err
	}
	rec, err := s.changes.Get(ctx, n)
	if err != nil {
		return err
	}
	dir := st.packageDir
	if dir == "" {
		it, err := s.items.Get(ctx, n)
		if err != nil {
			return err
		}
		if dir, err = s.packageDir(ctx, it); err != nil {
			return err
		}
	}
	if rec.Change == 0 {
		if rec, err = s.openChange(ctx, rec, dir, res.ID); err != nil {
			return err
		}
	}
	ch, err := s.hub.Change(ctx, rec.Workspace, rec.Change)
	if err != nil {
		return err
	}
	// The version stored at the start is one of the change the item had
	// then: a change it got since has every version new.
	before := 0
	if st.startChange == rec.Change {
		before = st.startVersion
	}
	if ch.Version <= before {
		return errNoNewVersion
	}
	if ch.State == hub.ChangeDraft {
		if _, err := s.hub.SetChangeState(ctx, rec.Workspace, rec.Change, hub.ChangeOpen); err != nil {
			return err
		}
	}
	// The version's head is read from the workspace the change is to land
	// in, which keeps it whatever becomes of the fork.
	spec, err := s.LoadPackage(ctx, rec.Workspace, ch.HeadSHA, dir)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return unloadable(err)
	}
	if !spec.IsFinished() {
		return errTasksOpen
	}
	return nil
}

// openChange opens the change of an item that has none, whose fork and
// branch rec names, from the branch its session pushed: with the item's
// title, the intent of the package in dir on that branch, and the id of
// the session. A change is opened as a draft, and set open by the caller.
// A branch that is not on the fork, or holds nothing the workspace lacks,
// is a session that pushed no version.
func (s *Service) openChange(ctx context.Context, rec change.Record, dir, sessionID string) (change.Record, error) {
	it, err := s.items.Get(ctx, rec.Item)
	if err != nil {
		return change.Record{}, err
	}
	prd, err := s.hub.File(ctx, rec.Fork, rec.Branch, dir+"/prd.md")
	var he *hub.Error
	switch {
	case err == nil:
	case errors.As(err, &he) && he.Named("ref_not_found"):
		return change.Record{}, errNoNewVersion
	case ctx.Err() != nil:
		return change.Record{}, ctx.Err()
	default:
		return change.Record{}, unloadable(err)
	}
	opened, err := s.changes.OpenDraft(ctx, rec.Item, it.Title, intentOf(string(prd)), sessionID)
	if errors.As(err, &he) && (he.Named("source_not_found") || he.Named("nothing_to_land")) {
		return change.Record{}, errNoNewVersion
	}
	return opened, err
}

// implemented is what follows an implementer session of the item n that
// completed, and so was accepted: the open items its result names become
// linked items, and the version it pushed is evaluated.
func (s *Service) implemented(ctx context.Context, n int64, res session.RunResult) error {
	if err := s.HandleResult(ctx, n, res.ResultFile); err != nil {
		return err
	}
	rec, err := s.changes.Get(ctx, n)
	if err != nil {
		return err
	}
	ch, err := s.hub.Change(ctx, rec.Workspace, rec.Change)
	if err != nil {
		return err
	}
	return s.evaluate(ctx, n, ch)
}

// evaluation is the evaluation of the current version of the item n's
// change ch. Until what the hub's policy asks of a version is read, it
// notes the version as one that is not evaluated.
func (s *Service) evaluation(ctx context.Context, n int64, ch hub.Change) error {
	return s.storeVersion(ctx, n, ch.Number, ch.Version, ch.HeadSHA)
}
