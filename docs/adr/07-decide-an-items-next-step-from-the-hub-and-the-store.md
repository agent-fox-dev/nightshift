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
  current one is dropped**: a check is reported for the current version,
  and the newer version is gated and reviewed by itself.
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
- **Two things of the hub are assumed, not read**: a removed fork answers
  `GET /api/v1/workspaces/{slug}` with `404`, and `GET …/scm/tree` answers
  `{"items": […], "next_cursor": …}` with the entries' `name` and `type`.
  The fake hub was built to both.

## Consequences

- A failed gate's count and its failure for the scheduler are two writes;
  a daemon that stops between them counts that failure twice, which opens
  `session_failed` one gate early at worst.
- A later package that sends work back calls `Rework` with ids of its own
  where its call may repeat, as the gate and the review do.
- The reviewer's prompt differs from the hub's diff where the diff holds
  one of the two placeholders; an escape in the session service's prompt
  expansion would remove the difference.
- `nightshift item show` does not name what a `ready` item waits for: the
  guard's reason is in `sched.Scheduler.Waiting`, which no route reads yet.
- Tests: `TestGate_PassesAVersionOnACloneAtItsHead`,
  `TestGate_SendsAFailedVersionBackAndCountsTheFailuresInARow` and
  `TestEvaluation_OpensOneBlockedDecisionForAVersionOnABlockedPath`
  (`internal/impl/evaluate_test.go`);
  `TestStep_DoesWhatAnImplementingItemNeedsNext`
  (`internal/impl/step_test.go`);
  `TestRework_WritesTheRepliesOfASessionItRefuses` and
  `TestRework_AcceptsASessionThatPushedAVersion`
  (`internal/impl/rework_test.go`);
  `TestDependencyGuard_HoldsAReadyItemUntilItsDependenciesAreFinished`
  (`internal/impl/guard_test.go`);
  `TestRestoreFork_ReplacesAnExpiredForkAndContinuesItsChange`
  (`internal/impl/forks_test.go`);
  `TestStep_AsksForAReviewerOfTheGatedVersion` and
  `TestDisagreement_CarriesOutTheAnswer`
  (`internal/review/review_test.go`).
