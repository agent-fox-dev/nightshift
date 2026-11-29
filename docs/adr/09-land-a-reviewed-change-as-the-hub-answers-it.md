# 09. Land a reviewed change as the hub answers it

## Status

Accepted, 2026-11-29, with the landing.

## Context

Landing (`internal/land`) was built from a spec package. Its rule is the
one of ADR 07: what the step of an item in `landing` does follows from
the hub's change, its answer to the land and the store, not from where
the previous call stopped. In several places the code does something the
package said otherwise or left open, each time for that rule, for an
earlier decision, or for what the code it builds on offers. This record
names them, so that the code is not read as drift from the package.

## Decision

- **A conflict goes to the implementer as a finding of the source
  `conflict`** (`impl.SourceConflict`), not `hub` as the package says:
  `impl.Service.Rework` refuses any source that is not `gate`, `review`,
  `person`, `health` or `conflict`, and `conflict` is the one it has for
  this. The finding is `conflict-<version>`, binding, with the report as
  its text; the answer `retry` sends the stored report of the conflict
  decision with the id of that conflict's version
  (`internal/land/conflict.go`).
- **The markers take the pause from the scheduler's marker `paused`**
  (`sched.MarkerPaused`, registered before them), not from
  `Scheduler.Paused(n)`: that reads the item with its markers again, an
  unbounded recursion. `Waiting`, `Conditions` and the step call
  `Paused(n)` (`internal/land/conditions.go`).
- **A daemon can be started without the step of `landing`**
  (`daemon.Env.NoLandSteps`), the release pass and the function called at
  a pause with it; the decision kinds and their handlers are always there.
  Tests that walk an item up to `landing` and look at it there need it; a
  daemon an operator starts never sets it (`internal/daemon/run.go`).
- **The reason of a land blocked by the change itself is the change's
  `landing.reason`**, read once after the answer, since the land attempt
  carries none; the hub's message stands in when the change cannot be read
  or gives none (`internal/land/land.go`).
- **The hold for the policy does not set a `red` workspace `held`**: the
  `policy` decision opens and the person is told, the state stays `red`,
  which is the repair's, and no `workspace_state` entry is written; an
  answer that completes the policy leaves it `red` too
  (`internal/land/policyhold.go`).
- **`OpenApproval` opens one decision per item, change, version and
  owner**: a request whose decision is open gets that decision back
  (`internal/land/approval.go`).
- **The poll limit of a running land is measured on the real clock**, from
  just before the land request; `Config.Now` is the clock of what the
  service stores (`internal/land/land.go`).
- **The release check is stored as reported per version**: a version on
  which it is stored as passed is landed again without a second report
  (`internal/land/step.go`). Reading the stored status, the report and
  storing its result happen under one lock per item, taken by the step,
  `Pass`, the pause function and `Withdraw`; the status is `reporting`
  while a report is at the hub, which `Pass` withdraws as it would a
  `passed` one, and the result is stored whatever the step's context
  (`internal/land/release.go`,
  `TestStep_KeepsTheStoredReleaseAsTheHubHoldsIt`).
- **A decision a stop left without its record is found again**: an
  `approval` request is stored before its decision is opened
  (`land_approval_requests`), and a handler or a repeated `OpenApproval`
  finds a decision with no row from it; an open `policy` decision with no
  stored id is found among the inbox's open decisions of the workspace, and
  the hold it belongs to is finished
  (`TestApprovalAnswers_AreCarriedOutForADecisionOpenedJustBeforeAStop`,
  `TestStep_FindsThePolicyDecisionAStopLeftUnkept`).
- **The step lands nothing while an answer of the item's own decisions
  waits to be carried out.** A step of `landing` run between the answer
  to an `approval` or `conflict` decision and its handler would open a
  second decision, or land an item the person is abandoning. The scheduler
  holds an item's step while any answer of the item is not carried out
  (`internal/sched/decisions.go`, which at first held back only the
  decisions the scheduler opened itself); the step keeps its own guard,
  which also reads the land's own record of what an answer carried out. While the item's `approval`
  decision for the version is answered and its answer not stored as
  carried out (the approved version, the rejection's rework), or its
  `conflict` decision is answered and not carried out
  (`land_items.conflict_decision`, `retried_decision`), the step returns
  nil with no failure counted
  (`TestStep_LandsNothingWhileTheAnswerToTheApprovalIsNotCarriedOut`,
  `TestStep_LandsNothingWhileTheAnswerToTheConflictIsNotCarriedOut`).
- **The hold reads the policy again under the policy lock**, so that an
  `adopt` or `recheck` carried out between the step's read and its hold
  holds nothing (`TestStep_HoldsNothingForAPolicyAdoptedAfterItsRead`).
- **A conflict decision is opened once per item while one is open**, and
  the answer `retry` is carried out once per decision
  (`land_items.retried_decision`), so that a handler called twice starts
  one rework (`internal/land/conflict.go`).

## Consequences

- A later package that reads an item's findings sees a conflict under the
  source `conflict`.
- Package 08 sets a workspace `red` without the landing setting it
  `held` over it; the conditions are evaluated again before the next
  landing.
- Tests: `TestStep_SendsAFirstConflictBackToTheImplementer`,
  `TestStep_AsksThePersonAfterASecondConflictInARow` and
  `TestRetry_StartsTheImplementerOnceOnTheStoredConflict`
  (`internal/land/conflict_test.go`);
  `TestMarkers_NameTheConditionAnItemWaitsFor`
  (`internal/land/conditions_test.go`);
  `TestLandChange_MapsEveryAnswerOfTheHubToAnOutcome` and
  `TestLandChange_FollowsARunningAttemptToItsEnd`
  (`internal/land/land_test.go`);
  `TestAdopt_WritesTheChecksIntoThePolicyAndReleasesTheWorkspace`
  (`internal/land/policyhold_test.go`);
  `TestStep_AsksThePersonForTheApprovalALandIsPendingOn` and
  `TestOpenApproval_HandsTheAnswerToItsOwner`
  (`internal/land/approval_test.go`);
  `TestStep_ReportsTheReleaseAndLandsTheVersionItRead`
  (`internal/land/step_test.go`);
  `TestDaemon_ImplementsGatesAndReviewsAReadyItemUpToLanding` and
  `TestDaemon_LandsAChangeOnASensitivePathOnceThePersonApprovesIt`
  (`internal/daemon/e2e_test.go`).
