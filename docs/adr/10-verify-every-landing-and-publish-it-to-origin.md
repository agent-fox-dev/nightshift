# 10. Verify every landing and publish it to origin

## Status

Accepted, 2026-11-29, with the health command after a landing.

## Context

The health command after a landing (`internal/health`) was built from a
spec package. Its rule is the one of ADRs 07 and 09: what the step of an
item in `verifying` does follows from the hub's change, the workspace's
state and the store, not from where the previous call stopped, so that a
step called again after a pause, an error or a restart goes on where the
record says. In several places the code does something the package said
otherwise or left open, each time for that rule or for what the code it
builds on offers. This record names them, so that the code is not read as
drift from the package.

## Decision

- **A daemon can be started without the step of `verifying`**
  (`daemon.Env.NoPublishSteps`), as `NoLandSteps` before it: an item that
  landed stays `verifying`. Tests that walk an item up to `verifying` and
  look at it there need it, the tests of the landing among them
  (`landsItems` in `internal/daemon/e2e_test.go`); a daemon an operator
  starts never sets it (`internal/daemon/run.go`).
- **An item of a `held` workspace is left as it is**: the step runs
  nothing and records no wait, since only `red` makes an item wait; once
  the workspace is `green` the item is verified on its own landed commit
  (`internal/health/verify.go`).
- **The incident is stored before the workspace is set `red`**, together
  with the `health_failed` entry in one transaction, and the person is told
  once per incident, which the incident records (`notified`): a stop after
  the store leaves an open incident, which the next step of its item turns
  `red` and announces, rather than a `red` workspace with no incident that
  would ever make it `green` again (`internal/health/verify.go`).
- **One step at a time per workspace**, under a lock of the service, and
  one open incident per workspace in the store
  (`health_incidents_open`): two items of one workspace that fail at once
  make one incident, and the other waits as any item of a `red` workspace
  does (`internal/health/verify.go`).
- **An open incident makes every other item of its workspace wait**,
  whatever the workspace's stored state: the workspace is unhealthy from
  the incident's store on, before its state is set `red`.
- **The interfaces of `health.Config` hold the methods that exist**:
  `Impl.UsePackageOf` and `Hub.Revert` are added by the changes that add
  them to `internal/impl` and to the hub client, so that the daemon passes
  its real services from the start (`internal/health/health.go`).
- **A repair item is moved to `ready` before it gets its finding, and a
  start guard holds its sessions until it has it.** `impl.Rework` refuses
  an item in `new`, as its tests require, so the repair is asked in the
  order `CreateLinked`, `UsePackageOf`, `SetClass`, `SetRepair`, the move
  from `new` to `ready`, `Rework`, each recorded with the incident when it
  succeeded (`repair_done`). The guard `repair`
  (`health.Service.RepairGuard`, registered in `internal/daemon/run.go`)
  refuses a session of the repair item of an open incident until `Rework`
  is recorded, so that no implementer starts on a repair without its
  finding (`internal/health/repair.go`,
  `TestVerifyStep_StartsOneRepairItemForTheFailedLanding`).
- **A repair item a stop left without its record is found again**: before
  creating one, the step takes a linked defect of the item whose text is
  the incident's, so that a stop between `CreateLinked` and the store
  makes no second repair item (`internal/health/repair.go`).
- **`UsePackageOf` stores the directory it resolves for the other item**
  (`impl_items.used_package`), which `packageDir` takes before the item's
  own source and plan. **An item that uses another item's package and has
  no change is given its waiting findings as a rework**, and the accept of
  that rework opens its change from the branch it pushed: the package is
  implemented already, so a session asked to implement it would find
  nothing to do (`internal/impl/step.go`, `internal/impl/rework.go`,
  `TestStep_ReworksTheParentsPackageForALinkedItemThatUsesIt`).
- **A repair that ends stores its reason first**, as the incident's
  `reason`, then closes the decisions its item waits on (an `approval`
  excepted) and abandons the item, and only then moves the incident to
  `reverting`: a stop in between ends the repair with the same reason
  (`TestVerifyStep_EndsARepairThatWaitsOnADecisionOrIsAbandoned`). The
  output of the failed health command stays in the incident's runs.
- **A health command that fails on the commit the repair landed as moves
  the incident to `reverting`** with the reason `health command exited
  <N>` or `health command timed out`, in the store of the run itself, as a
  repair that ended does: the revert reads the phase and the reason, and
  the run is not asked again. The run on that commit is recorded once, and
  a step called again after a pass goes on from it rather than running the
  command a second time
  (`TestVerifyStep_VerifiesTheCommitTheRepairLandedAs`).
- **The lock per workspace is the lock per incident**: a workspace has
  one open incident at most, so the steps of the item and of its repair
  item never advance it at once (`internal/health/verify.go`).
- **The repair item's text is cut to what an item takes**
  (`item.MaxText`) by leaving out the oldest lines of the output; the
  finding carries the whole tail of 200 lines.

## Consequences

- A later change of the package extends the incident through
  `health_incidents`, whose columns for the repair, the reverting changes
  and the `main_red` decision are there from the first migration.
- A test runs the health command on a landed commit with
  `hubtest.Hub.LandOnDefault`, which moves the default branch to it as a
  land does; the fake hub's land itself does not move it.
- Tests: `TestVerifyStep_MovesAHealthyLandingToPublishing`,
  `TestVerifyStep_TurnsTheWorkspaceRedWhenTheHealthCommandFails`,
  `TestVerifyStep_DecidesNothingWhenTheHealthCommandCannotRun` and
  `TestVerifyStep_WaitsWhileTheWorkspaceIsRedAndThenRunsOnTheHead`
  (`internal/health/verify_test.go`);
  `TestVerifyStep_StartsOneRepairItemForTheFailedLanding`,
  `TestVerifyStep_VerifiesTheCommitTheRepairLandedAs` and
  `TestVerifyStep_EndsARepairThatWaitsOnADecisionOrIsAbandoned`
  (`internal/health/repair_test.go`);
  `TestStep_ReworksTheParentsPackageForALinkedItemThatUsesIt`
  (`internal/impl/start_test.go`);
  `TestDaemon_RunsTheHealthCommandOnTheLandedCommitOfAVerifyingItem`
  (`internal/daemon/e2e_test.go`).
