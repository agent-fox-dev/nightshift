# 12. Write back rules and issues and brief the person daily

## Status

Accepted, 2026-11-29, with the rules written from recorded answers.

## Context

A decision the person answers with `record` is written into its
workspace's repository as a rule (`internal/rule`): a planner session that
belongs to no item writes it on a fork of its own, the change it pushed is
checked against the rule's target and proposed to the person with a
decision of the kind `rule`, and the approved change lands, is verified
and is pushed to origin like any other. The rule is no work item, so two
things the code offers for items had to be made to fit it: the push to
origin, which `internal/publish` asks only for an item or an answered
`origin` decision, and the decisions of an item's thread, all of which
held the item until now. In both the code does something the package said
otherwise or left open. This record names them, so that the code is not
read as drift from the package.

## Decision

1. **`publish.Service.PushTip` pushes only a verified head.** ADR 10 holds
   that the push publishes only a head the health command passed on: the
   hub pushes the head of the default branch, whatever it is, and an item
   that landed after the rule would otherwise reach origin unverified.
   So `PushTip(ctx, slug)` takes publish's lock of the workspace and,
   besides the package's refusals (`workspace red`, `workspace held`,
   `tip pending`, `hub unavailable`), refuses without a request to the hub
   while an item of the workspace is `verifying` (`item verifying`) and
   when the hub's head of the default branch is not a commit
   `Health.Verified` knows (`head <sha> not verified`). It never runs the
   health command itself, opens no decision, changes no state, writes no
   entry, counts no failed push and tries nothing again; a push the hub
   answers with an error returns that error, and only `pushed` and
   `up_to_date` return true (`internal/publish/push.go`,
   `TestPushTip_PushesTheDefaultBranchOnceAndOnlyAVerifiedHeadOfAWorkspaceThatMayPublish`).

2. **A decision of a detached kind holds nothing of its item.** The rule
   decision is opened in the thread of the decision it came from, which
   can be an item's, and says it blocks nothing. But
   `inbox.OpenDecisions(ctx, item)` is what the item's `WaitingOn` is read
   from, which the scheduler holds an item's sessions on, and what an
   abandon, a note that withdraws a landing and a give-back close as
   "every open decision of the item". So `inbox.Kind` has the member
   `Detached`, and `OpenDecisions` leaves out the decisions of a kind
   declared detached; the kind `rule` is (`internal/inbox/registry.go`,
   `internal/inbox/decision.go`,
   `TestOpenDecisions_LeavesOutTheDecisionsOfADetachedKind`). Its answers
   hold nothing either: `NotCarriedOut`, which the scheduler holds an
   item's sessions on while an answer of its thread is not carried out,
   leaves out the answers of a detached kind, so that a handler that fails
   and is retried by the inbox holds no item
   (`TestNotCarriedOut_LeavesOutTheAnswersOfADetachedKind`). The person's
   lists, `Decisions` (`GET /api/v1/decisions`), `Decision` and a thread's
   open decisions, show such a decision as any other.

3. **The sync before a rule's landing is handed to publishing under its
   lock.** The package has the rule service sync through
   `publish.Service.Sync(ctx, slug)`, but `Sync` expects its caller to
   hold publishing's lock of the workspace, which only its own step and
   tries hold and which is not exported: two syncs of one workspace
   handled at once could count a failure twice or start the health
   command of a tip twice. So the daemon gives the rule service a sync
   that runs the landing's `SyncOrigin` and hands its result, or its
   error, to `publish.Service.HandleSync`, which takes the lock and does
   what `Sync` does with it: the health command for a `fast_forward`, a
   held workspace for a `diverged` origin, the tries of a failed sync, and
   nil only when a landing may go on (`internal/daemon/run.go`
   `syncBeforeLanding`,
   `TestDaemon_WritesARecordedAnswerAsARuleThatReachesOrigin`). `Sync`
   itself is unchanged.

4. **A write to an imported issue is tried for a day, whatever the hub
   answers.** ADR 07 takes a refusal that asking again does not change
   to the person once, without trying it again. The write-back of
   `internal/forge` tries every failed call again 10 minutes later for 24
   hours from its first try, the forge's permanent refusals
   (`forge_not_found`, `forge_rejected`, `forge_credential_missing`)
   included, and a hub that is not available counts as a failed try; a
   write that still fails then is given up with one `forge_failed` entry,
   `could not write to issue #<N>: <error_type>: <message>`, which does
   not mark the thread unread. The writes of one item go in the order
   recorded, a later one only once the earlier ones were taken or given
   up, and the comment carries the Idempotency-Key
   `nightshift-forge-<write id>`, so that a try repeated after a lost
   answer posts it once (`internal/forge/forge.go`,
   `TestPass_GivesUpAWriteThatStillFailsADayAfterItsFirstTry`). Why: the
   package asks for it; a write holds nothing of the item, so trying it
   again costs only requests, and a forge credential or permission fixed
   on the hub in the meantime lets the write through.

5. **A rule asks the hub nothing from its answer's handler, and a
   failed step of a rule waits a retry interval.** The handlers of a
   `rule` decision only record the answer (`approve`, `revise`) or leave
   it to the pass (`discard`), which reads it from the decision and
   abandons the change, so that no handler fails on the hub. A handling
   of a rule that returns an error, such as a fork the hub refuses or an
   abandon it does not take, is logged and the rule left out of the
   passes for `rule.Config.Retry`, 30 seconds of the injected clock, so
   that an error the hub gives for good is asked and logged at most that
   often, not once a second (`internal/rule/rule.go`,
   `TestPass_TriesARuleWhoseHandlingFailedAgainOnlyAfterTheRetryInterval`).
   The rules of a removed workspace are dropped with its threads.

6. **The brief's entry carries the end of its period.** The next brief's
   period starts at the time of the last `brief` entry, and the entry is
   appended after the brief was built: what happened in between would be
   in neither period. So `inbox.Entry.Time`, where a writer sets it, is
   the entry's time in `AppendTx` (the thread's activity is still the
   clock's), and the brief's entry carries its period's end
   (`internal/brief/daily.go`,
   `TestCheck_StartsTheNextPeriodWhereTheLastBriefEnded`).

## Consequences

- A rule whose commit landed while another item of its workspace is being
  verified, or behind a head no health command passed on yet, is not
  pushed by `PushTip`: its push waits for the next `PublishStep` of an
  item, which pushes the same branch once its head is verified.
- No item waits on a rule decision, and no change of an item's state
  closes one: a rule decision is answered or left open by the person
  alone.
- A kind declared detached is the kind's own business; a package that
  declares one says why its decisions hold nothing of the item.
- A forge that refuses a write for good costs up to 145 requests over a
  day before the write is given up; the item's state and steps are never
  held by it.
