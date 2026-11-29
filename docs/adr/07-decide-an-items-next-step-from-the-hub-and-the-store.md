# 07. Decide an item's next step from the hub and the store

## Status

Accepted, 2026-11-29, with the implementation and the review.

## Context

Implementation and review (`internal/impl`, `internal/gate`,
`internal/review`) were built from a spec package. The package's own
decision is that what a step does follows from the hub's change, the
package at its head and the store, not from where the previous call
stopped. In several places the code does something the package said
otherwise or left open, each time for that rule, for an earlier decision,
or for what the code it builds on offers. This record names them, so that
the code is not read as drift from the package.

## Decision

- **The gate's clone is fetched with a token minted for that fetch**
  (`hub.Client.WithFetchToken`, bound to the fork, `git:read` alone), not
  with the worker token the package names: git of that clone runs as the
  session user, and ADR 05 gives no such process a credential of the
  daemon (`internal/impl/evaluate.go`,
  `TestGate_PassesAVersionOnACloneAtItsHead`).
- **A daemon can be started without the steps of this package**
  (`daemon.Env.NoImplSteps`): the steps of `ready`, `implementing` and
  `reviewing`, the start guard, the prepare function `fork`, the restore on
  `decision.answered` and the fork pass are registered together or not at
  all, while the decision kinds and their handlers are always there. Tests
  that walk items through those states with steps of their own need it; a
  daemon an operator starts never sets it.
- **An item whose package is not known is not held back by the start
  guard**: it has no dependency to wait for. Its `ready` step returns
  `impl.ErrNoPackage` instead.
- **The step moves an item that is still `ready` to `implementing` once
  its implementer session completed**, with the reason the event follower
  gives. The move normally comes from the event `session.started`; a step
  that went on before that event was read would ask for a second session.
- **The accept function keeps the result document of the session it
  accepts** (`impl_items.accepted_result`), a rework's in the transaction
  that moves its findings to the history, and the step forgets it once the
  open items it lists are linked items. The package asks for the open
  items to be made after the accept function returned nil; the session is
  recorded as completed by then, and the hub's state does not tell that a
  result is still to be read. A daemon that stopped between the two reads
  the kept document first of all at the item's next step, and moves an
  item that is still `ready` to `implementing` as the step that asked for
  the session would have. A kept document whose `open_items` cannot be
  read is forgotten with the step's error: the session's account holds no
  item up.
- **After an accepted session its new version is evaluated at once**,
  before the fixed order is consulted again. A finding stored while the
  session ran therefore starts its rework after that evaluation, not
  before it.
- **Findings a part of nightshift stores for a version carry an id derived
  from it**: `gate-<change>-<version>` for a failed gate,
  `review-<change>-<version>-<index>` for an objection,
  `blocked-<decision>` and `review-<decision>-<index>` for an answer. A
  follower or a handler called twice then stores each once. Only a finding
  given without an id gets `f<n>`.
- **`History` holds the findings an accepted rework was given.** A reply
  of a rework that was refused is written to the thread and kept with its
  finding, which goes on waiting; it shows in the history once a later
  rework is accepted.
- **A reviewer's verdict on a version that is no longer the change's
  current one is dropped**: a verdict is reported for the version it was
  reached on (`impl.Service.ReportCheckOn`, which refuses with
  `impl.ErrStale` and stores and sends nothing), and the newer version is
  gated and reviewed by itself.
- **The answer `side_with_implementer` passes the review of the version
  the decision was opened for, not of whatever is current.** The package
  says the check is reported "on the current version"; a version a person
  pushed while the decision was open was neither gated nor reviewed, and
  the person was not asked about it. When the change's current version is
  not the decision's, or has no passed gate, the handler reports nothing
  and moves the item to `implementing` with the review step's reason
  `version <v> is not gated`, so that the version is evaluated, gated and
  reviewed (`internal/review/decision.go`).
- **The step of an implementing item sets a draft change open** before it
  decides anything from it: a change the accept function opened and could
  not set open would otherwise stay a draft up to landing.
- **A refusal of the hub that asking again does not change is taken to
  the person once.** The package names the cases in which a check report
  is kept and sent again (the hub unreachable, the token not accepted, a
  5xx) and says nothing of a 4xx. A check report, or the setting open of a
  draft change, that the hub answers with a 4xx other than `401`, `403`,
  `408` and `429` opens a `session_failed` decision with the hub's error
  as its one failure (`impl.Service.refusal`), unless one is open for the
  item, and the step returns nil. The report stays stored and the change a
  draft: no step of an item with an open decision is called, so the call
  is made again only on the answer `retry`, and `abandon` ends the item.
  `ReportCheck` returns nil for such a report, though the hub does not
  hold it; what follows its verdict is still done only once the hub took
  it.
- **A reviewer's objection with a finding without a text is refused**
  (`finding has no text`), beside the one that names no place: `Rework`
  takes no such finding, so the objection could never be sent back.
- **An answer kept for a paused item is carried out by the item's next
  step where its resume did not** (`impl.Service.CarryOutKept`, called by
  the steps of `ready`, `implementing` and `reviewing`, and by the answer's
  handler when the item was resumed while the answer was being kept). An
  answer is forgotten only once its handler returned nil. The scheduler
  calls the step of an item with an answered decision, so nothing else has
  to look for what a resume left.
- **`Rework` called again with findings it has moves the item only while
  one of them still waits**: the call after a move that failed makes the
  move, the call after an accepted rework was given them moves nothing and
  wakes no one.
- **A failed gate is counted once for its version, and counted before the
  scheduler is told** (`impl_items.counted_change`, `counted_version`):
  what follows a report twice neither counts nor records twice. Where the
  scheduler returns an error the count is taken back, and the next step
  counts and tells it again.
- **The overlaps of a gated version are read once**
  (`impl_versions.overlaps_read`): after its gate, or at a later step of
  the implementing item when the hub did not answer then, without a second
  gate.
- **`replies` of a rework's result that are no list are none**, and an
  entry that is no object is left out: the session's account decides
  nothing, the version it pushed does.
- **A reviewer's prompt cannot hold `{result}` or `{input:<name>}`
  verbatim.** The session service replaces both in every prompt and
  refuses an input that was not given, so the diff, the paths, the gate's
  summary and the earlier findings get a zero-width space after the brace
  of either (`internal/review/prompt.go`). A diff that holds one is not
  byte for byte the hub's.
- **The review keeps its rows in the implementation's tables**, through
  `impl.Service` (`StoreReview`, `Reviews`, `Objections`,
  `SetReviewDecision`): a version has one row with its gate's and its
  review's verdict.
- **`OpenBlocked` returns the item's open `blocked` decision** when there
  is one, instead of opening a second for a newer version: no step runs
  for an item with an open decision, so a newer version is evaluated after
  the answer.
- **`RestoreFork` leaves a `done` or `abandoned` item as it is**, and sets
  a restored change open only for `implementing`, `reviewing` and
  `landing`; a `ready` item's is opened by its step.
- **What the code takes from the hub is read in Parley's API
  reference**, and the fake hub follows it: a removed fork answers
  `GET /api/v1/workspaces/{slug}` with `404`; `GET …/scm/tree` is a list
  `{"items": […], "next_cursor": …}` whose entries carry `path`, `name`
  and `type`; `POST …/scm/commits` refuses a commit that changes nothing
  (`400 empty_commit`) and a commit to a branch that exists without its
  `expected_head_sha` (`409 ref_moved`); and every head of a change's
  source branch is a version, recorded in the write that moves it.
- **A fork's `404` is taken for its removal only while the worker can
  read the fork's parent.** The hub answers a workspace the caller may
  not read as one that does not exist, on purpose. A fork never opens
  more than its parent, and the worker owns the forks it created, so a
  fork it cannot read while it can read the parent is gone;
  `RestoreFork` returns the parent's error otherwise, and keeps the fork
  it has.
- **The plan's commit of a restore is not made twice**: the item's branch
  is on the new fork only through it, so a restore that finds the branch
  there goes on as if its commit had been answered.

## Consequences

- A failed gate's count and its failure for the scheduler are two writes,
  the count first. A daemon that stops between them has counted the
  failure and not told the scheduler: a first failure in a row is then not
  in the scheduler's record, and for a second `session_failed` is opened
  at the next failed gate, one gate late at worst. No failure is counted
  or recorded twice.
- `side_with_implementer` given after a newer version was pushed passes
  nothing: the person is asked again if the reviewer objects to that
  version three times too.
- A later package that sends work back calls `Rework` with ids of its own
  where its call may repeat, as the gate and the review do.
- The reviewer's prompt differs from the hub's diff where the diff holds
  one of the two placeholders; an escape in the session service's prompt
  expansion would remove the difference.
- `nightshift item show` names what a `ready` item waits for: the guard's
  reason is in `sched.Scheduler.Waiting`, which the item service reads for
  the item object's `waits_for` (`item.Service.RegisterWaits`).
- Tests: `TestGate_PassesAVersionOnACloneAtItsHead`,
  `TestGate_SendsAFailedVersionBackAndCountsTheFailuresInARow`,
  `TestGate_ReadsTheOverlapsOfAVersionAtALaterStepWhenTheHubFailedAfterItsGate`,
  `TestAnswer_KeptForAPausedItemIsCarriedOutThoughItsResumeDidNot`,
  `TestReportCheckOn_RefusesAVersionThatIsNotTheCurrentOneAnyMore`,
  `TestEvaluation_OpensOneBlockedDecisionForAVersionOnABlockedPath` and
  `TestReport_TheHubRefusesIsTakenToThePersonOnce`
  (`internal/impl/evaluate_test.go`);
  `TestStep_SetsOpenTheDraftChangeOfAnImplementingItem` and
  `TestStep_TakesARefusalToSetTheChangeOpenToThePersonOnce`
  (`internal/impl/start_test.go`);
  `TestStep_DoesWhatAnImplementingItemNeedsNext`,
  `TestStep_LinksTheOpenItemsOfASessionAcceptedBeforeTheDaemonStopped`
  and `TestStep_IsNotHeldUpByAResultWhoseOpenItemsCannotBeRead`
  (`internal/impl/step_test.go`);
  `TestRework_WritesTheRepliesOfASessionItRefuses`,
  `TestRework_CalledAgainMovesTheItemOnlyWhileAFindingOfTheCallWaits`,
  `TestRework_TakesRepliesThatAreNoListAsNone` and
  `TestRework_AcceptsASessionThatPushedAVersion`
  (`internal/impl/rework_test.go`);
  `TestDependencyGuard_HoldsAReadyItemUntilItsDependenciesAreFinished`
  (`internal/impl/guard_test.go`);
  `TestRestoreFork_ReplacesAnExpiredForkAndContinuesItsChange` and
  `TestRestoreFork_GoesOnWhereARestoreTheHubRefusedStopped`
  (`internal/impl/forks_test.go`);
  `TestStep_AsksForAReviewerOfTheGatedVersion`,
  `TestAccept_RefusesAnObjectionWhoseFindingNamesNoPlace`,
  `TestReview_VerdictOnAVersionThatIsNoLongerTheCurrentOneIsNotReported`
  and `TestDisagreement_CarriesOutTheAnswer`
  (`internal/review/review_test.go`).
