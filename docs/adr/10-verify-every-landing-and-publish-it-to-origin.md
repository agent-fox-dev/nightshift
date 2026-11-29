# 10. Verify every landing and publish it to origin

## Status

Accepted, 2026-11-29, with the health command after a landing.

## Context

The health command after a landing (`internal/health`) and the push to
origin (`internal/publish`) were built from a spec package. Their rule is
the one of ADRs 07 and 09: what the step of an item in `verifying` or
`publishing` does follows from the hub's change, the workspace's state and
the store, not from where the previous call stopped, so that a step called
again after a pause, an error or a restart goes on where the record says. In several places the code does something the package said
otherwise or left open, each time for that rule or for what the code it
builds on offers. This record names them, so that the code is not read as
drift from the package.

## Decision

- **A daemon can be started without the steps of `verifying` and
  `publishing`** (`daemon.Env.NoPublishSteps`), as `NoLandSteps` before it:
  an item that landed stays `verifying`. Tests that walk an item up to `verifying` and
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
- **The revert begins at the call after the one that moved the incident
  to `reverting`**, of the item's step or of the repair item's, which both
  carry it on under the workspace's lock: the call that ends the repair,
  or records the failed run on the repair's commit, stores that and
  returns (`internal/health/repair.go`,
  `TestVerifyStep_EndsARepairThatWaitsOnADecisionOrIsAbandoned`).
- **The reverting changes are planned once**, the repair's change first
  where the hub answers it `landed`, then the item's, stored with the
  `revert` entry in one transaction; then, per change, the revert, the
  three checks and the land are each stored before the next is asked
  (`reverts`), so that a step called again after a pause or a restart asks
  the hub for nothing the record holds
  (`TestVerifyStep_GoesOnWithAnIncidentAfterARestart`).
- **A reverting change is read before its land is asked**, and one the hub
  holds `landed` is taken as landed: a stop between the hub's land and the
  store would otherwise ask a land the hub refuses as `change_not_open`,
  and turn a healed branch to `main_red` (`internal/health/revert.go`).
- **`reverted_by` of `409 already_reverted` is read as a number or as a
  change object with its `number`**: Parley's API names the member and
  not its form (`internal/health/revert.go`).
- **The answer to the approval of a reverting change is kept by its change
  and version**, under the workspace's lock, whether or not the decision's
  id was stored, and wakes the scheduler; `approve` asks the same land
  again, `reject` and `abandon` are a refused land. The decision is marked
  urgent with `inbox.SetUrgent` once the landing returns it
  (`TestVerifyStep_AsksAnUrgentApprovalOfAReversionThePolicyHolds`).
- **A land outcome `pending` is a refused land**, as every kind but
  `landed` and `pending_approval` is: it is a policy that waits on a check
  this package does not report.
- **The `main_red` decision is found again by its kind on its thread**
  before one is opened, for a stop between the inbox's open and the
  incident's store; its `commits tried` is one line per run (`<commit>:
  <result>`) and then one per refusal (`revert of change <n> refused:
  <status> <name>: <message>`, `land of change <n> answered <kind>:
  <reason>`, `land of change <n>: approval answered <option>`), and its
  `health command output` the output of the last failed run
  (`internal/health/mainred.go`,
  `TestVerifyStep_AsksThePersonWhenTheRevertsDoNotHealMain`). An incident
  with no item opens it on the workspace's thread.
- **The entry for an item whose package was imported is written before the
  item is moved to `awaiting_approval`**, and recorded (`imported`), so
  that a stop in between writes it once
  (`TestVerifyStep_MakesTheWorkspaceGreenOnceTheRevertsHealIt`).
- **The step of another item of the workspace closes an incident whose
  reverts healed the branch and whose item has left `verifying`**: after a
  stop between `plan.Reopen`, or the move, and the close, neither the
  item's step nor its abandoned repair item's is called again, and the
  open incident would hold every item of the workspace. The item that
  closes it waits one more call and is then verified on the head
  (`TestVerifyStep_ClosesAnIncidentWhoseItemsLeftVerifying`).
- **Urgency orders the open decisions alone**: `GET /api/v1/decisions`, with
  `state=all` too, lists the open urgent decisions first, then every other
  one, each group oldest first; the cursor of a page that ends on an urgent
  decision carries it, and a cursor given before stays valid. `SetUrgent`
  appends no entry and no event (`internal/inbox/decision.go`,
  `TestDecisions_ListsTheUrgentOpenDecisionsFirst`,
  `TestListDecisions_AnswersTheUrgentOnesFirst`). `nightshift inbox` prints
  the order served, as it did.
- **The fake hub builds a revert on the head of the default branch** (the
  files the landed commit changed given their content before it, `409
  revert_conflict` for one the branch changed since), and the land of a
  reverting change moves the default branch to it when it is ahead, so
  that a health command run on a clone sees the revert
  (`internal/hubtest/revert.go`, `TestClient_RevertsALandedChange`).
- **The origin decision is opened before the workspace is held**, and its
  id is stored per workspace (`publish_workspaces.origin_decision`): a
  workspace held with no decision open would wait for nobody, while a
  decision open in a workspace a stop left `green` holds it at the next
  refusal. A hold while the workspace has an open `origin` decision (its
  stored id, else one found among the open decisions by kind and
  workspace) opens no second one and tells nobody; it only sets a `green`
  workspace `held` again. A `red` workspace stays `red`: red is the
  health's to lift (`internal/publish/publish.go`,
  `TestPublishStep_HoldsTheWorkspaceWhenOriginRefusesThePush`).
- **A push the hub was not asked for counts nothing**: no answer, or `401`
  to the worker token, is the step's error, and the next call pushes
  again; every other error answer but `non_fast_forward` and the three
  that are tried again is a refusal (`internal/publish/push.go`).
- **`non_fast_forward` starts the count of failed pushes again**, as any
  answer but the three that are tried again does, and a sync after it
  that does not let work go on leaves the item `publishing` and the step
  returns nil: what the sync's result asks of the workspace is the sync's,
  handled as every sync's result is (`HandleSync`), so a `diverged` origin
  holds the workspace with the decision on the workspace's thread
  (`TestPublishStep_SyncsOnceAndPushesAgainAfterANonFastForward`).
- **What the `published` entry says is read before the push**: the
  change's number and landed commit and the item's tokens, so that an
  item whose change cannot be read pushes nothing; the pushes of one
  workspace run one at a time, under a lock of the service, so that its
  count stays one count.
- **The service reads and verifies a tip through an interface of its
  own** (`publish.Health`: `TipPending`, `PendingTip` and `VerifyTip`),
  which the daemon fills with the health service.
- **A sync's result is handled under the publishing's lock of the
  workspace**: `HandleSync`, which the landing is given with
  `OnSyncResult`, takes it; `Sync` does not, since its callers (the step
  and a try) hold it already. A try of a sync is pending until it holds
  the lock, so that a failure the landing hands over meanwhile is not
  counted, while the try's own failure is (`internal/publish/sync.go`).
- **Every result of a sync that is not a failure ends the tries**:
  `up_to_date`, `ahead`, `created`, `fast_forward` and `diverged` stop a
  pending try and start the count of failed syncs again. A workspace with
  nothing counted is left as it is in the store, so that a sync that
  brought nothing in writes nothing
  (`TestHandleSync_LetsTheCallerGoOnWhenOriginBroughtNothingIn`,
  `TestHandleSync_TriesAFailedSyncAgainAMinuteApartAndThenHolds`).
- **A sync the hub could not be asked for counts nothing**, as a push the
  hub was not asked for does: no answer, or `401` to the worker token, is
  the caller's error, and a try under way is started again for the
  interval without a count; it says nothing of origin
  (`internal/publish/sync.go`).
- **The sixth failed sync in a row asks** `The sync of <slug> from origin
  failed <N> times in a row: <reason>; retry?`, with the evidence `reason`,
  on the workspace's thread, as a refused push asks on the item's; the
  criterion gives the reason and not the question. The count starts again
  after the hold.
- **The tries run on a timer of the service** (`Config.AfterFunc`,
  `time.AfterFunc` by default, a fake one in the tests), stopped by the
  daemon's shutdown step `syncs` (`StopSyncs`), which ends a try under
  way through its context; at the start `ResumeSyncs` begins a try for
  every workspace with a count above zero, at the stored `sync_next`, or at
  once when it has passed (`internal/daemon/run.go`).
- **A tip still pending is run again by the next sync that brings nothing
  in**, before its caller goes on, not only by `Recover` at the start: a
  health command that could not run on the tip leaves the mark, and the
  landing's next sync, a minute later, reports `up_to_date`; letting it
  land then would land on an unverified tip
  (`TestHandleSync_RunsAPendingTipAgainAfterARestart`). `Recover` reports
  its errors and the daemon goes on, as `recoverSessions` does; an
  unhealthy tip is no error of it (`health.ErrUnhealthy`).
- **The incident of an unhealthy tip is stored, with the removal of the
  tip's mark, in one transaction before the workspace is set `red`**; the
  person is told once and the `main_red` decision opened on the workspace's
  thread after it. `Recover` finishes such an incident a stop left before
  its state, its notification or its decision
  (`internal/health/tip.go`,
  `TestRecover_FinishesTheIncidentOfATipAStopLeftBeforeItsDecision`).
- **A tip is not run while its workspace has an open incident**: the mark
  is dropped and the caller goes on. The landing syncs a `red` workspace
  only before the land of a repair item, and the incident's own health
  runs, on the commits the repair or the revert land on top of the tip,
  decide; a second incident is not opened (one per workspace) and the
  repair is not held back by a tip it lands on (`internal/health/tip.go`).
- **The fake hub keeps an origin head per workspace**, the head of its
  repository's default branch when it was added, and works out a push's
  answer from it (`up_to_date`, `pushed`, which moves it, or `409
  non_fast_forward` for an origin the hub's head does not descend from),
  unless `ScriptPush` queued answers or `SetError(RoutePush, …)` scripts
  one for every workspace (`internal/hubtest/push.go`,
  `TestClient_PushesTheDefaultBranchToOrigin`).
- **An answer to `main_red` or `origin` is recorded carried out in a
  table of its package** (`health_answers`, `publish_answers`), in the
  transaction of the last write of its effect: the close of the incident,
  the store of the new decision's id, or the entries `push` and
  `workspace_green`. A handler called again for a recorded answer returns
  nil and changes nothing; one called again after a stop before that write
  does the effect again, which asks the hub and runs the health command
  once more, and opens no second decision, since the open one is found by
  its kind (`internal/health/mainred.go`, `internal/publish/decision.go`,
  `TestResume_ChangesNothingWhenCalledAgainForAnAnswer`,
  `TestRetry_ChangesNothingWhenCalledAgainForAnAnswer`).
- **The answer for a paused item is kept in the same table, not carried
  out, until the item's resume**: the function each package registers with
  `Scheduler.OnResume` carries out the kept answers of the item, reading
  each from the inbox. The scheduler's own keeping of answers serves its
  own decision kinds only. A decision on the workspace's thread is carried
  out at once (`TestResume_CarriesOutTheAnswerOfAPausedItemAtItsResume`,
  `TestRetry_CarriesOutTheAnswerOfAPausedItemAtItsResume`).
- **`resume` carries out nothing but its record for a decision that is no
  longer the incident's**: an incident that is closed, out of `main_red`,
  or whose decision is another one. It removes the repair mark whenever the
  incident has a repair item, as the revert's end does, and moves on only
  an item or repair item still `verifying`: through `awaiting_approval` and
  `plan.Reopen` (or the imported entry), or abandoned for a repair item,
  where the revert of its own change landed, else to `publishing`
  (`TestResume_MakesTheWorkspaceGreenWhenTheHeadIsHealthy`).
- **A run of the health command for `resume` is marked `answered`**, and
  `commits tried` lists it after the refusals, so that the evidence keeps
  the order things happened in and ends with the new run; its lines keep
  the form `<commit>: <result>`, so the new run reads `<head>: exited 4`
  (`TestResume_AsksAgainWhenTheHeadIsStillUnhealthy`).
- **`retry` ends the tries of the syncs first** (a pending try stopped,
  the count at zero), then judges the one sync without them. A sync or a
  push the hub could not be asked for (no answer, `401`) is the handler's
  error, which the inbox tries again: it says nothing of origin, as for
  the step. Every error answer of the push, `non_fast_forward` and the
  three that the step tries again among them, asks again. The new
  decision's question is the one its cause asks elsewhere, and for a sync
  that failed `The sync of <slug> from origin failed: <reason>; retry?`
  (`TestRetry_AsksAgainWhenOriginIsStillNotInOrder`).
- **A `fast_forward` whose tip fails the health command on `retry` asks
  again for origin** with the reason `health command failed on <tip>`,
  beside the `main_red` decision `VerifyTip` opened; the workspace stays
  `red`. After a `retry` whose sync passed a `red` workspace stays `red`,
  with no push and no `workspace_green`: red is the health's to lift.
- **`publish.Config` takes the event log** (`Log`), for the transaction of
  the entries and the record, **and both services the scheduler**
  (`Sched`: `Paused`, `OnResume`, and for publishing `Wake`).
- **The fake hub lands on the default branch where a workspace asks for
  it** (`hubtest.Workspace.LandsOnDefault`): its land then moves the branch
  to the change's head when the branch is an ancestor of it, and otherwise
  leaves the branch where it is while the change is landed at its head
  (`advanceDefault`), so that a repair
  lands on top of what broke the branch and a revert finds the landing
  there. Without it only the land of a reverting change moves the branch,
  as the tests before it expect (`internal/hubtest/land.go`).
- **The end-to-end flow of a repair plans its item** through the real
  planning, as a defect without a plan approval, rather than walking it to
  `verifying` with `verifyingItem`: `plan.Reopen` needs the package that
  package 05 kept, which only a plan keeps. The item's land is held
  (`ScriptLand` with `Hold`) until the daily limit is set to one token, so
  that every session of the repair starts under it
  (`TestDaemon_RepairsAMainBranchALandingBrokeOnceAndThenRevertsTheLanding`).
- **The push publishes only a head the health command passed on.** The
  health service records every commit its command passed on per workspace
  (`health_passes`, a migration of its own): the item's landed commit, a
  waited item's head, a repair's and the last revert's landed commit, a tip
  and the head of a `resume`, each in the transaction of its entry, and
  answers `Verified(slug, commit)`. The step of `publishing` reads the
  workspace from the hub last before the push, and again before the push
  after a `non_fast_forward`, and pushes only when its `head_sha` is such a
  commit; otherwise it returns nil, counts nothing and the item stays
  `publishing`: a landing that moved `main` while it ran (an item in
  `landing` is neither `verifying` nor verified) would otherwise have
  origin take a commit no health command ran on. That wait holds only
  while an item of the workspace is `landing`, whose own step of
  `verifying` runs on what it landed. A head no item is landing was moved
  by a land nightshift did not ask for (a person landing on the hub,
  another tool), which no step of `verifying` would ever run on: the step
  runs the health command on it through `Health.VerifyTip`, as on a tip a
  sync brought in, and pushes it once it passed; a failure makes the
  workspace `red`, an incident without an item with its `main_red`
  decision on the workspace's thread, and the item stays `publishing`.
  `retry` does the same, through the same read of the head
  (`internal/publish/push.go`,
  `TestPublishStep_SendsNoPushWhileTheWorkspaceCannotPublish`,
  `TestPublishStep_VerifiesAHeadALandOutsideNightshiftMovedBeforePushingIt`).
- **`retry` pushes under the step's conditions.** After a sync that passed,
  no push is sent while the workspace is `red`, an item of it is
  `verifying` or the head is not verified; the answer is then carried out
  without the push: a `held` workspace is set `green` with
  `workspace_green`, the counts end, the scheduler is woken and the push is
  left to the step of `publishing`. A `red` workspace stays `red` and no new
  `origin` decision is opened for it: its `main_red` decision holds it
  (`internal/publish/decision.go`,
  `TestRetry_LeavesThePushToTheStepWhileTheWorkspaceCannotPublish`).
- **An incident records that its branch is healthy before the workspace is
  set `green`**: a repair's or a revert's pass writes `health` and
  `workspace_green` with the pass and the mark `green` of `repair_done` in
  one transaction, then sets the state, removes the repair mark and moves
  the items. From that mark on `announce` sets nothing `red` for the
  incident, the step of its item or repair item goes straight on to its
  close (`finish`), and the step of any other item of the workspace, or a
  tip's health run, closes it once both items have left `verifying`: a stop
  between the moves and the close would otherwise leave an open
  `repairing` incident that makes every later item wait and drops every
  tip (`internal/health/repair.go`, `internal/health/revert.go`,
  `TestVerifyStep_VerifiesTheCommitTheRepairLandedAs`,
  `TestVerifyStep_MakesTheWorkspaceGreenOnceTheRevertsHealIt`,
  `TestVerifyStep_ClosesAnIncidentWhoseItemsLeftVerifying`).
- **What a step writes before a move is recorded with it, and a step called
  again only moves the item.** The `health` entry of an item's pass is
  written with its record in `health_passes`; the entries `push` and
  `published` with the reset count and a row of `publish_items` (a
  migration of publish), before the move to `done`. A stop between the
  entries and the move leaves the item in its state with the record, and
  its next step neither runs the health command, pushes nor writes again
  (`TestVerifyStep_PassesOnceWhenTheMoveToPublishingIsAskedAgain`,
  `TestPublishStep_FinishesAnItemOnceAfterAStop`).
- **A sync's error that is not its result is the caller's error.** A failed
  sync, a diverged origin and a tip that fails the health command are the
  sync's result (`syncStop`), after which the step of `publishing` returns
  nil; the store, a hub that could not be asked and a health command that
  could not run are the step's error
  (`TestPublishStep_ReturnsTheErrorOfASyncThatSaysNothingOfOrigin`). A
  timed try writes its error to `Config.Logger` (the daemon's standard
  error), and one whose error is not the sync's result, a count the store
  did not keep among them, starts the next try after the interval
  (`TestHandleSync_TriesAFailedSyncAgainAMinuteApartAndThenHolds`).
- **The tokens of `published` are the item's and its repairs'**: the health
  service gives the repair items of the item's incidents
  (`RepairsOf`), and their sessions' tokens are added to the item's
  (`TestPublishStep_CountsTheTokensOfTheItemsRepairs`).
- **The summary of a reverting change's checks names the commit the
  incident failed on** (`revert after failed health command on <commit>`):
  the item's landed commit, or, for an item verified on the head after it
  waited while the workspace was `red`, that head.

## Consequences

- A later change of the package extends the incident through
  `health_incidents`, whose columns for the repair, the reverting changes
  and the `main_red` decision are there from the first migration.
- The `resume` of a `main_red` decision reads the incident's `Decision`,
  its `Reverts` (a reverting change of the item's change with a
  `LandedSHA` is a revert that landed) and its `Runs`.
- A test runs the health command on a landed commit with
  `hubtest.Hub.LandOnDefault`, which moves the default branch to it as a
  land does; the fake hub's land itself does not move it.
- Tests: `TestVerifyStep_MovesAHealthyLandingToPublishing`,
  `TestVerifyStep_PassesOnceWhenTheMoveToPublishingIsAskedAgain`,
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
  `TestVerifyStep_RevertsTheLandingTheRepairDidNotHeal`,
  `TestVerifyStep_ReportsTheChecksOfAReversionBeforeItsLand`,
  `TestVerifyStep_AsksAnUrgentApprovalOfAReversionThePolicyHolds`,
  `TestVerifyStep_MakesTheWorkspaceGreenOnceTheRevertsHealIt`,
  `TestVerifyStep_GoesOnWithAnIncidentAfterARestart` and
  `TestVerifyStep_ClosesAnIncidentWhoseItemsLeftVerifying`
  (`internal/health/revert_test.go`);
  `TestVerifyStep_AsksThePersonWhenTheRevertsDoNotHealMain`
  (`internal/health/mainred_test.go`);
  `TestDaemon_VerifiesALandedChangeAndPublishesItToOrigin`
  (`internal/daemon/e2e_test.go`), whose item the step of `publishing`
  takes on to `done`;
  `TestPublishStep_PushesTheDefaultBranchAndFinishesTheItem`,
  `TestPublishStep_SyncsOnceAndPushesAgainAfterANonFastForward`,
  `TestPublishStep_HoldsTheWorkspaceWhenOriginRefusesThePush`,
  `TestPublishStep_TriesAFailedPushAgainAMinuteApartAndThenHolds`,
  `TestPublishStep_KeepsTheCountOfFailedPushesAcrossARestart`,
  `TestPublishStep_SendsNoPushWhileTheWorkspaceCannotPublish`,
  `TestPublishStep_VerifiesAHeadALandOutsideNightshiftMovedBeforePushingIt`,
  `TestPublishStep_CountsTheTokensOfTheItemsRepairs`,
  `TestPublishStep_FinishesAnItemOnceAfterAStop` and
  `TestPublishStep_ReturnsTheErrorOfASyncThatSaysNothingOfOrigin`
  (`internal/publish/push_test.go`);
  `TestClient_PushesTheDefaultBranchToOrigin`
  (`internal/hub/client_test.go`);
  `TestItemTokens_SumsTheCountedTokensOfEverySessionOfTheItem`
  (`internal/session/session_test.go`);
  `TestHandleSync_LetsTheCallerGoOnWhenOriginBroughtNothingIn`,
  `TestHandleSync_RunsTheHealthCommandOnAFastForwardedTipBeforeGoingOn`,
  `TestHandleSync_RunsAPendingTipAgainAfterARestart`,
  `TestHandleSync_TurnsTheWorkspaceRedWhenAFastForwardedTipIsUnhealthy`,
  `TestHandleSync_HoldsTheWorkspaceWhenOriginHasDiverged` and
  `TestHandleSync_TriesAFailedSyncAgainAMinuteApartAndThenHolds`
  (`internal/publish/sync_test.go`);
  `TestRecover_FinishesTheIncidentOfATipAStopLeftBeforeItsDecision`
  (`internal/health/tip_test.go`);
  `TestResume_MakesTheWorkspaceGreenWhenTheHeadIsHealthy`,
  `TestResume_AsksAgainWhenTheHeadIsStillUnhealthy`,
  `TestResume_CarriesOutTheAnswerOfAPausedItemAtItsResume` and
  `TestResume_ChangesNothingWhenCalledAgainForAnAnswer`
  (`internal/health/mainred_test.go`);
  `TestRetry_PublishesOnceOriginIsInOrder`,
  `TestRetry_AsksAgainWhenOriginIsStillNotInOrder`,
  `TestRetry_LeavesThePushToTheStepWhileTheWorkspaceCannotPublish`,
  `TestRetry_CarriesOutTheAnswerOfAPausedItemAtItsResume` and
  `TestRetry_ChangesNothingWhenCalledAgainForAnAnswer`
  (`internal/publish/decision_test.go`);
  `TestDaemon_RepairsAMainBranchALandingBrokeOnceAndThenRevertsTheLanding`
  and `TestDaemon_HoldsAWorkspaceWhoseOriginRefusesThePushUntilThePersonRetries`
  (`internal/daemon/e2e_test.go`), the flows of a repair and a revert and
  of a refused push and its `retry`.
- The answer `retry` of an `origin` decision reads the decision's id from
  `publish_workspaces.origin_decision`; the sync's tries are counted in
  `sync_failures` and `sync_next` beside the push's `push_failures` and
  `push_next`. An `origin` decision of a sync's result is on the
  workspace's thread (no item), one of a refused push on the item's.
- The `resume` of a `main_red` decision of a tip finds an incident without
  an item (`Incident.Item == 0`) whose decision is on the workspace's
  thread.
