package impl

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/gate"
	"github.com/agent-fox-dev/nightshift/internal/gitclone"
	"github.com/agent-fox-dev/nightshift/internal/hub"
)

// The kinds of the thread entries of the files outside an item's plan
// and of a change that overlaps the item's.
const (
	outsideKind = "outside_plan"
	overlapKind = "overlap"
)

// outsideListed is how many files outside the plan a thread entry names.
const outsideListed = 50

// Overlap is another change that changes a file an item's change changes
// too: its workspace and its number there.
type Overlap struct {
	Workspace string
	Change    int64
}

// Version is the current version of an item's change, as the hub holds
// it.
type Version struct {
	// Workspace is the workspace the change is to land in, Change its
	// number there and Number the version's.
	Workspace string
	Change    int64
	Number    int
	HeadSHA   string
	BaseSHA   string
	// State is the change's: draft, open, landed or abandoned.
	State string
	// Paths are the files the version changes, the first of them when
	// PathsTruncated says that the hub listed no more.
	Paths          []string
	PathsTruncated bool
	// Requirements is what the workspace's policy asks of the version, and
	// Overlaps the other changes that change a file of it.
	Requirements []Requirement
	Overlaps     []Overlap
}

// Gate is the verdict of the gate on a version, as it is stored: whether
// the gate ran, whether it passed, its summary and the end of the output
// of what failed.
type Gate struct {
	Ran     bool
	Passed  bool
	Summary string
	Tail    string
}

// Version reads the current version of the item n's change from the hub,
// with what the policy asks of it and the changes it overlaps. An item
// without a change is ErrNoChange.
func (s *Service) Version(ctx context.Context, n int64) (Version, error) {
	rec, err := s.changes.Get(ctx, n)
	if err != nil {
		return Version{}, err
	}
	if rec.Change == 0 {
		return Version{}, fmt.Errorf("item %d: %w", n, ErrNoChange)
	}
	ch, err := s.hub.Change(ctx, rec.Workspace, rec.Change, hub.IncludeOverlaps)
	if err != nil {
		return Version{}, err
	}
	v := Version{Workspace: rec.Workspace, Change: ch.Number, Number: ch.Version, HeadSHA: ch.HeadSHA, BaseSHA: ch.BaseSHA,
		State: ch.State, Paths: ch.Paths, PathsTruncated: ch.PathsTruncated}
	for _, r := range ch.Landing.Requirements {
		v.Requirements = append(v.Requirements, Requirement{Rule: r.Rule, Paths: r.Paths, Block: r.Block})
	}
	for _, o := range ch.Overlaps {
		ws := o.Change.WorkspaceSlug
		if ws == "" {
			ws = rec.Workspace
		}
		v.Overlaps = append(v.Overlaps, Overlap{Workspace: ws, Change: o.Change.Number})
	}
	return v, nil
}

// GateOf is the verdict of the gate stored for the version of the change
// of the item n; a version no gate ran on has the zero Gate.
func (s *Service) GateOf(ctx context.Context, n, change int64, version int) (Gate, error) {
	v, err := s.version(ctx, n, change, version)
	return Gate{Ran: v.gate != "", Passed: v.gate == gatePassed, Summary: v.summary, Tail: v.tail}, err
}

// evaluation evaluates the current version of the item n's change, which
// ch was read as, once: what the hub's policy asks of it is read, and a
// version a rule blocks opens the blocked decision and gets no gate, for
// it can never land. Of any other version the files outside the item's
// plan are stored, and written to the thread when they are not the list
// written last; they hold nothing. Where the hub listed only the first
// files of the version, the entry says how many. A version whose package
// does not load is left for the step, which has it implemented.
func (s *Service) evaluation(ctx context.Context, n int64, _ hub.Change) error {
	v, err := s.Version(ctx, n)
	if err != nil {
		return err
	}
	st, err := s.version(ctx, n, v.Change, v.Number)
	if err != nil || st.evaluated {
		return err
	}
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	var blocking []Requirement
	for _, r := range v.Requirements {
		if r.Block {
			blocking = append(blocking, r)
		}
	}
	if len(blocking) > 0 {
		rec, err := s.changes.Get(ctx, n)
		if err != nil {
			return err
		}
		if _, err := s.openBlocked(ctx, it, rec, v.Number, v.HeadSHA, blocking); err != nil {
			return err
		}
		return s.setEvaluated(ctx, n, v.Change, v.Number, v.HeadSHA)
	}
	dir, err := s.packageDir(ctx, it)
	if err != nil {
		return err
	}
	spec, err := s.LoadPackage(ctx, v.Workspace, v.HeadSHA, dir)
	if errors.Is(err, ErrPackage) {
		return nil
	}
	if err != nil {
		return err
	}
	var touches []string
	if spec.Tasks != nil {
		for _, task := range spec.Tasks.Tasks {
			touches = append(touches, task.Touches...)
		}
	}
	listed := 0
	if v.PathsTruncated {
		listed = len(v.Paths)
	}
	return s.evaluatedOutside(ctx, n, it.Thread, v.Change, v.Number, v.HeadSHA, outsidePlan(v.Paths, touches, dir), listed)
}

// outsidePlan is the files of paths that are outside the plan, in path
// order. A file is inside when an entry of touches is its path or names a
// directory above it, or when it lies in the package's own directory dir,
// which every implementation writes. A directory is above a file by whole
// path segments: internal/greet is not above internal/greeting/x.go.
func outsidePlan(paths, touches []string, dir string) []string {
	above := []string{strings.TrimRight(dir, "/")}
	for _, t := range touches {
		above = append(above, strings.TrimRight(strings.TrimPrefix(t, "./"), "/"))
	}
	outside := []string{}
	for _, p := range paths {
		inside := slices.ContainsFunc(above, func(a string) bool {
			return a != "" && (p == a || strings.HasPrefix(p, a+"/"))
		})
		if !inside {
			outside = append(outside, p)
		}
	}
	slices.Sort(outside)
	return slices.Compact(outside)
}

// outsideText is the text of the thread entry of the files outside the
// plan: the first of them, and how many more there are. listed, when not
// 0, is how many files of the version the hub listed, which were not all:
// the entry says so, for there may be more outside than it counts.
func outsideText(outside []string, listed int) string {
	named, more := outside, ""
	if len(outside) > outsideListed {
		named, more = outside[:outsideListed], fmt.Sprintf(" and %d more", len(outside)-outsideListed)
	}
	if listed > 0 {
		more += fmt.Sprintf(" (the hub listed the first %d files)", listed)
	}
	return "outside the plan: " + strings.Join(named, ", ") + more
}

// gating runs the gate of the item n's package on the version ch has, and
// stores its verdict with the version, together with the report of the
// check the verdict is: the step sends the report next, and what follows
// the verdict is done once the hub took it. The gate runs as the session
// user in a clone of the item's own, brought to the version's head with a
// token minted for this fetch, never the worker token (ADR 05). After the
// gate, the changes the hub has found to overlap the item's by then are
// noted, each once; where the hub cannot be read then, a later step reads
// them.
func (s *Service) gating(ctx context.Context, n int64, ch hub.Change) error {
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	rec, err := s.changes.Get(ctx, n)
	if err != nil {
		return err
	}
	dir, err := s.packageDir(ctx, it)
	if err != nil {
		return err
	}
	// The item's directory is removed with its sessions' files when the
	// item ends, and the clone with it.
	own := filepath.Join(s.dir, "items", strconv.FormatInt(n, 10))
	clone := filepath.Join(own, "gate")
	err = s.hub.WithFetchToken(ctx, rec.Fork, func(token string) error {
		return gitclone.Sync(ctx, gitclone.Options{URL: rec.GitURL, Token: token, Dir: clone, Commit: ch.HeadSHA, Runner: s.runner})
	})
	if err != nil {
		return fmt.Errorf("item %d: cannot fetch %s of %s for the gate: %w", n, ch.HeadSHA, rec.Fork, err)
	}
	verdict, err := gate.Run(ctx, gate.Options{Runner: s.runner, Dir: clone, Package: dir, Timeout: s.timeout, StateDir: own, ReadFile: s.readFile})
	if err != nil {
		return err
	}
	stored, status := gateFailed, hub.CheckFailed
	if verdict.Passed {
		stored, status = gatePassed, hub.CheckPassed
	}
	err = s.log.Tx(ctx, func(tx *event.Tx) error {
		if err := storeGate(ctx, tx, n, ch.Number, ch.Version, ch.HeadSHA, stored, verdict.Summary, verdict.Tail); err != nil {
			return err
		}
		return storeReport(ctx, tx, n, Report{Change: ch.Number, Version: ch.Version, Name: gate.CheckName, Status: status, Summary: verdict.Summary})
	})
	if err != nil {
		return err
	}
	// The hub finds an overlap some time after a push; the gate gave it
	// that time.
	return s.noteOverlaps(ctx, n, it.Thread, ch.Number, ch.Version)
}

// noteOverlaps reads the changes the hub has found to overlap the change
// of the item n, notes each that was not noted for the item before on the
// item's thread, and notes the version of the change, which was gated, as
// one whose overlaps were read: they are read once for a version, and
// again at a later step while the hub could not be read.
func (s *Service) noteOverlaps(ctx context.Context, n, thread, change int64, version int) error {
	v, err := s.Version(ctx, n)
	if err != nil {
		return err
	}
	for _, o := range v.Overlaps {
		if err := s.noteOverlap(ctx, n, thread, o.Workspace, o.Change); err != nil {
			return err
		}
	}
	return s.setOverlapsRead(ctx, n, change, version)
}
