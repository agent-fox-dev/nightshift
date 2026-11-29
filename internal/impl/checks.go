package impl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/agent-fox-dev/nightshift/internal/event"
	"github.com/agent-fox-dev/nightshift/internal/hub"
	"github.com/agent-fox-dev/nightshift/internal/inbox"
	"github.com/agent-fox-dev/nightshift/internal/sched"
)

// checkKind is the kind of the thread entry of a check report the hub
// took.
const checkKind = "check"

// summaryLength is how many code points the summary of a check report has
// at most: what the hub takes.
const summaryLength = 2000

// statuses are the results a check is reported with.
var statuses = []string{hub.CheckPassed, hub.CheckFailed, "pending"}

var (
	// ErrNoChange is the error for an item that has no change on the hub
	// yet.
	ErrNoChange = errors.New("the item has no change")
	// ErrReport is the error for a check report that is not stored: it
	// names no check, or a status the hub does not take.
	ErrReport = errors.New("invalid check report")
	// ErrStale is the error for a check report for a version that is not
	// the current one of the item's change any more: nothing is stored or
	// sent, and the newer version gets its own verdicts.
	ErrStale = errors.New("the version is no longer the change's current one")
)

// Report is the result of a check of one version of an item's change, as
// it is reported to the hub: the change and its version, the check's
// name, its status, passed or failed, and its summary.
type Report struct {
	Change  int64
	Version int
	Name    string
	Status  string
	Summary string
}

// Follower does what follows the verdict of a check of the item n, once
// the hub took its report r. It may be called twice for one report, after
// a restart, so it has to allow for that.
type Follower func(ctx context.Context, n int64, r Report) error

// OnReported registers fn as what follows a report of the check name once
// the hub took it: a verdict moves an item on only when the hub holds it.
// fn is called once the report was taken, at the call that reported it or
// at a later step of the item, and the report is settled when it returns
// nil. A check without one is settled when the hub took its report.
func (s *Service) OnReported(name string, fn Follower) {
	s.registered.Lock()
	defer s.registered.Unlock()
	s.followers[name] = fn
}

// follower is what follows a report of the check name, nil for none.
func (s *Service) follower(name string) Follower {
	s.registered.Lock()
	defer s.registered.Unlock()
	return s.followers[name]
}

// ReportCheck reports the result of the check name, with status and
// summary, for the current version of the item n's change. The report is
// stored before it is sent, with its summary cut to what the hub takes;
// once the hub took it, it is written to the item's thread and what
// follows its verdict is done. A report the hub did not take is kept, the
// error returned, and the report sent again at the item's next step, before
// anything else; one the hub refuses for good is kept too, and taken to
// the person instead of returned (refusal). A report that says what the one stored for the version
// and the name says is that one: it is not sent twice.
func (s *Service) ReportCheck(ctx context.Context, n int64, name, status, summary string) error {
	return s.reportCheck(ctx, n, 0, 0, name, status, summary)
}

// ReportCheckOn reports the result of the check name as ReportCheck does,
// for the version of the change of the item n its caller reached the
// verdict on. A version that is not the current one of the item's change
// any more is ErrStale, and nothing is stored or sent: a verdict is never
// reported on a version it was not reached on.
func (s *Service) ReportCheckOn(ctx context.Context, n, change int64, version int, name, status, summary string) error {
	if change == 0 || version == 0 {
		return fmt.Errorf("item %d: %w: it names no version of a change", n, ErrReport)
	}
	return s.reportCheck(ctx, n, change, version, name, status, summary)
}

// reportCheck stores and sends the report of the check name for the
// current version of the item n's change, which has to be version of
// change unless version is 0.
func (s *Service) reportCheck(ctx context.Context, n, change int64, version int, name, status, summary string) error {
	if name == "" || !slices.Contains(statuses, status) {
		return fmt.Errorf("item %d: %w: it needs a name and one of the statuses %s, got %q and %q", n, ErrReport,
			strings.Join(statuses, ", "), name, status)
	}
	rec, err := s.changes.Get(ctx, n)
	if err != nil {
		return err
	}
	if rec.Change == 0 {
		return fmt.Errorf("item %d: %w", n, ErrNoChange)
	}
	ch, err := s.hub.Change(ctx, rec.Workspace, rec.Change)
	if err != nil {
		return err
	}
	if version != 0 && (ch.Number != change || ch.Version != version) {
		return fmt.Errorf("item %d: the check %s of version %d of the change %d: %w, which is version %d of the change %d", n, name,
			version, change, ErrStale, ch.Version, ch.Number)
	}
	r := Report{Change: ch.Number, Version: ch.Version, Name: name, Status: status, Summary: cutRunes(summary, summaryLength)}
	if err := s.log.Tx(ctx, func(tx *event.Tx) error { return storeReport(ctx, tx, n, r) }); err != nil {
		return err
	}
	return s.reporting(ctx, n)
}

// SendReports sends the check reports of the item n the hub has not
// taken, does what follows the verdict of each it took, and returns how
// many are left: the step of a state sends them before anything else, and
// does nothing else while one is left.
func (s *Service) SendReports(ctx context.Context, n int64) (int, error) {
	if err := s.reporting(ctx, n); err != nil {
		return 0, err
	}
	return s.unsettled(ctx, n)
}

// reporting sends the check reports of the item n the hub has not taken,
// in the order they were stored, and does what follows the verdict of each
// one the hub took. It stops at the first the hub does not take, which
// stays as it is: one the hub may take later is the error, and one it
// refuses for good is taken to the person (refusal). A report of a change the item no longer has is
// forgotten: its fork was replaced, and the verdicts of the new change are
// its own.
func (s *Service) reporting(ctx context.Context, n int64) error {
	s.sending.Lock()
	defer s.sending.Unlock()
	pending, err := s.reports(ctx, n)
	if err != nil || len(pending) == 0 {
		return err
	}
	it, err := s.items.Get(ctx, n)
	if err != nil {
		return err
	}
	rec, err := s.changes.Get(ctx, n)
	if err != nil {
		return err
	}
	for _, p := range pending {
		if p.Change != rec.Change {
			if err := s.dropReport(ctx, n, p.Report); err != nil {
				return err
			}
			continue
		}
		if !p.taken {
			if err := s.hub.ReportCheck(ctx, rec.Workspace, p.Change, p.Name, p.Status, p.Version, p.Summary); err != nil {
				// The report stays stored either way: the answer retry
				// sends it again.
				return s.refusal(ctx, n, err)
			}
			if err := s.reportTaken(ctx, n, it.Thread, p.Report); err != nil {
				return err
			}
		}
		if follow := s.follower(p.Name); follow != nil {
			if err := follow(ctx, n, p.Report); err != nil {
				return err
			}
		}
		if err := s.reportFollowed(ctx, n, p.Report); err != nil {
			return err
		}
	}
	return nil
}

// refused reports whether err is an answer of the hub that asking again
// does not change: a 4xx other than the ones for a token that is not
// accepted (401, 403), a request that took too long (408) and too many
// requests (429).
func refused(err error) bool {
	var he *hub.Error
	if !errors.As(err, &he) || he.Status < 400 || he.Status >= 500 {
		return false
	}
	switch he.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}
	return true
}

// refusal is what a step of the item n does with the error err of a call
// to the hub it makes at every pass. An answer that asking again does not
// change is taken to the person once, as a session_failed decision with
// the error as its one failure, and the step ends without an error: no
// step of an item with an open decision is called, so the call is made
// again only on the answer retry. Where a session_failed decision of the
// item is open already, the person is asked by it. Any other error is
// returned, and the call made again at the item's next step (ADR 07).
func (s *Service) refusal(ctx context.Context, n int64, err error) error {
	if !refused(err) {
		return err
	}
	open, oerr := s.inbox.OpenDecisions(ctx, n)
	if oerr != nil {
		return oerr
	}
	if slices.ContainsFunc(open, func(d inbox.Decision) bool { return d.Kind == sched.KindSessionFailed }) {
		return nil
	}
	_, oerr = s.sessions.OpenSessionFailed(ctx, n, StepName, []sched.Failure{{Reason: "the hub refused it: " + err.Error()}})
	return oerr
}

// gateReported is what follows the gate's verdict on a version of the
// item n's change, once the hub took its report r. A gate that passed
// ends the item's failed gates in a row; the step then moves the item to
// reviewing. A gate that failed sends the item back to its implementer
// with one finding, the summary's first line with the end of the output,
// and counts: the first failure in a row is the scheduler's to record, and
// at the second the person is asked. The scheduler's own count starts
// again with every rework session that completes, so two failed gates
// would never be two failures in a row to it. A version is counted once,
// and its count stored before the scheduler is told: a call repeated for
// it neither counts nor tells the scheduler again (ADR 07).
func (s *Service) gateReported(ctx context.Context, n int64, r Report) error {
	if r.Status == hub.CheckPassed {
		return s.setFailedGates(ctx, n, 0, "")
	}
	v, err := s.version(ctx, n, r.Change, r.Version)
	if err != nil {
		return err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(r.Summary), "\n")
	if line = strings.TrimSpace(line); line == "" {
		line = "the gate failed"
	}
	// The finding is named after its version, so that a call repeated
	// after a restart stores it once.
	err = s.Rework(ctx, n, []Finding{{ID: fmt.Sprintf("gate-%d-%d", r.Change, r.Version), Source: SourceGate, Text: line, Output: v.tail}})
	if errors.Is(err, ErrState) {
		// The item is no longer one that is implemented: nothing is sent
		// back.
		return nil
	}
	if err != nil {
		return err
	}
	reason := "gate failed: " + line
	count, before, counted, err := s.countFailedGate(ctx, n, r.Change, r.Version, reason)
	if err != nil || !counted {
		return err
	}
	if count == 0 {
		err = s.sessions.RecordFailure(ctx, n, StepName, reason, "")
	} else {
		_, err = s.sessions.OpenSessionFailed(ctx, n, StepName, []sched.Failure{{Reason: before}, {Reason: reason}})
	}
	if err == nil {
		return nil
	}
	// The scheduler was not told: the count is taken back, so that the
	// call repeated at the item's next step counts and tells it again.
	if undo := s.uncountFailedGate(context.WithoutCancel(ctx), n, r.Change, r.Version, count, before); undo != nil {
		fmt.Fprintf(s.logger, "item %d: taking back the count of the failed gate of version %d: %v\n", n, r.Version, undo)
	}
	return err
}
