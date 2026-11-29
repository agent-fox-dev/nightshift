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
  `TestDaemon_RunsTheHealthCommandOnTheLandedCommitOfAVerifyingItem`
  (`internal/daemon/e2e_test.go`).
