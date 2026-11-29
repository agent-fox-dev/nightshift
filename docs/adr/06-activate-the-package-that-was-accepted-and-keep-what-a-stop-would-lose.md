# 06. Activate the package that was accepted, and keep what a stop would lose

## Status

Accepted, 2026-11-29, with planning.

## Context

Planning (`internal/plan`, `internal/change`) was built from a spec
package. In six places the code does something the package said otherwise
or left open. Each follows from one of two rules the package did not
state: what the person approves is the text that is activated, and a
daemon that stops between two writes must find, at its next start, what
it needs to go on without doing anything twice or dropping anything the
person said. This record names the six, so that the code is not read as
drift from the package.

## Decision

- **An abandon's reason reaches its hooks in the context.**
  `(*item.Service).Abandon` calls its hooks with a context that carries the
  reason, read with `item.AbandonReason(ctx)`; the hook `change` abandons
  the hub's change with it. The hooks' signature of the items package,
  `func(ctx, Item) error`, could not show a hook why the item was stopped,
  and stays as it is.
- **nightshift's own clone of a fork is a cache.** It lies in the clones
  directory as `<fork slug>.plan` and does not outlive a start of the
  daemon, whose sweep (`workspace.RemoveStrayClones`) removes every clone
  that is no registered workspace's. So every reader brings it to its
  commit first (`cloneAt`, the `plan.ForkReader` of the daemon), and
  nothing is kept in it. Which fork an item's clone was made of is stored
  (`plan_clones`), so that the clone of a fork `change.Forget` dropped is
  removed when the next fork is used or the item ends, not at the next
  start.
- **The kept text is every regular file of the package's directory**,
  `progress.json` included: five files for a package afspec saved, where
  the package's check lists four. The kept text restores a fork; a file
  left out would be a file lost.
- **`Reopen` marks the plan before it moves the item**, and puts the plan
  back when the move is refused. The step of `awaiting_approval` may be
  called as soon as the item is there; it must find the further evidence,
  or it would open the decision without it.
- **The activation activates the accepted head only.** `activateOnBranch`
  compares the branch's head with `Plan.Head`. On a branch that moved, by
  a revision that was refused or interrupted after its push, or by anyone
  else, the package is not the text the reviewer and the person read, and
  nothing is activated: the person gets a `plan` decision with `activation
  failed`, naming both commits, and `revise` recommended. The one commit a
  branch may be ahead by is the activation's own (one commit since the
  accepted head touches the package's directory, it lies on that head and
  carries the activation's subject), which is what a daemon that stopped
  between the push and the item's move finds; commits that leave the
  directory alone do not count. Of the activation command's exits only
  code 1 is the spec tool's refusal. A time-out, 126, 127 or 2 says
  nothing of the package: it is the step's error, and the step is called
  again.
- **A fork restored from the kept text is accepted at its branch's head.**
  The commit a plan was accepted at goes with a fork that expires, and the
  fork that replaces it holds the kept text as a commit of its own. The
  restore tells the plan (`plan.Service.TakeRestored`), which takes the
  branch's head as `Plan.Head` when the package's directory there holds
  the kept files byte for byte and no other, and keeps the text for that
  head: the text that is activated is still the text the person approved.
  A branch with any other text is left alone, and its activation refused
  as above. The approval is carried out on the plan as it is read after
  the prepare functions.
- **A plan keeps the history of its findings beside the last review's.**
  `Plan.Findings` is the last objecting review's, which the decision shows
  as open findings. `Plan.History` is every finding since the rounds were
  last counted from zero: the reviewer's of each round, appended when the
  review is stored, and the person's that a revision carried, appended
  with the revision's result, each with the planner's reply or `no reply`.
  The reviewer's prompt is built from the history. `Revise`, which counts
  the rounds from zero, clears it.

Three rules follow from the second principle and are decided with these:

- A plan that records no decision takes the answer of a plan decision
  newer than every one it settled (`Plan.Carried`, `StoreAnswer`): a stop
  between `inbox.Open` and the plan's record leaves such a decision, and
  the scheduler calls no step for an item with an open decision.
- `Revise` closes the item's open plan decisions before it changes the
  plan, and is `plan.ErrAnswered` while an answer is stored or on its way:
  the answer is what happens to the plan.
- A branch that is ahead of the accepted head and holds another draft of
  the item's package that passes the acceptance is a revision that
  completed and was not stored. It is taken as the revision's result, with
  no reply, in place of a second planner; the person's pending findings
  stay pending, since which of them it carried is not known.

A fourth rule was decided after a revert first re-opened a plan:

- **A revision is given the draft that was accepted.** The planner
  revises a draft alone, and the branch of a plan that `Reopen` brought
  back holds its package activated and implemented. Before it asks for
  the planner's revision, the step of `revise` reads the package at the
  branch's head; where it is anything but a draft, the package's
  directory is made what it was at the accepted head, committed as
  nightshift with the subject `chore: return package <name> to draft`
  and pushed. Every other file of the branch stays as it is, and so does
  the package on a branch at the accepted head, without the package, or
  with a draft of it: a daemon that stopped after the push commits
  nothing again. The implementation's progress, which the active
  package recorded, goes with it, and the approval of the revision
  activates the package anew.

## Consequences

- A package that plans on top of planning reads `item.AbandonReason` in its
  abandon hook where it needs the reason, and does not change the hooks'
  signature.
- A package that restores a fork (`RegisterPrepare`) restores it from the
  kept text, and finds `progress.json` in it.
- A push to an item's branch while the item waits in `awaiting_approval`
  costs the person a decision: the approval does not carry over to what
  was pushed. An implementation's commits after the activation do not,
  as long as they leave the package's directory alone.
- A re-opened plan the person sends back is revised by its planner, not
  taken from the branch: an active package is no revision's result. The
  planner is given the accepted draft, which nightshift commits back on
  the branch in place of the active package.
- The store holds, per plan, the history, the planner's session until the
  change is opened, the newest settled decision, and per item the fork of
  its clone; each was added as a migration of the component `plan`.
- Tests: `TestStepAwaiting_ActivatesNothingOnABranchThatMovedSinceThePlanWasAccepted`,
  `TestStepAwaiting_ActivatesAnApprovedPackageOnTheItemsBranchOnce`,
  `TestStepAwaiting_TriesAgainWhenTheActivationDidNotRun` and
  `TestTakeRestored_AcceptsThePlanAtABranchHeadThatHoldsTheKeptText`
  (`internal/plan/activate_test.go`);
  `TestDaemon_ActivatesAnApprovedPlanOnTheForkThatReplacedAnExpiredOne`
  (`internal/daemon/e2e_test.go`);
  `TestStepPlanning_ShowsALaterReviewEveryEarlierFindingWithItsReply`,
  `TestStepPlanning_ShowsAReviewThePersonsFindingAfterThePlanWasSentBack`,
  `TestStepPlanning_TakesARevisionTheBranchHoldsWithoutASecondPlanner`
  and `TestStepPlanning_GivesTheRevisionOfAReopenedPlanTheDraftThatWasApproved`
  (`internal/plan/review_test.go`);
  `TestStepAwaiting_CarriesOutTheAnswerOfADecisionThePlanDidNotRecord`,
  `TestRevise_LeavesNoOpenDecisionWhoseAnswerNothingTakes` and
  `TestRevise_RefusesAPlanWhoseAnswerIsNotCarriedOutYet`
  (`internal/plan/decision_test.go`);
  `TestItemEnd_RemovesTheCloneOfAForkTheItemHoldsNoLonger` and
  `TestStepPlanning_AcceptsThePackageThePlannerPushed`
  (`internal/plan/accept_test.go`);
  `TestReopen_AsksThePersonAgainWithTheFirstEvidenceAndWhatIsAdded` and
  `TestReopen_RefusesAnItemWithoutAKeptPackageOrInAStateThatDoesNotAllowIt`
  (`internal/plan/plan_test.go`);
  `TestAbandon_AbandonsTheChangeOfAnAbandonedItem`
  (`internal/change/change_test.go`).
