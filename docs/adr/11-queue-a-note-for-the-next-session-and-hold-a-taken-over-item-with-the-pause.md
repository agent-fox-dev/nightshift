# 11. Queue a note for the next session and hold a taken-over item with the pause

## Status

Accepted, 2026-11-29, with the notes to a running item and the take-over
of an item.

## Context

Notes to a running item (`internal/note`) were built from a spec package.
A note never interrupts a session: it is stored, handed as a finding of
the person to the package that runs the item's next session, the planner
(`plan.Service.AddFinding`) or the implementer (`impl.Service.Rework`),
which already keep such findings in order across failed sessions and
restarts, and it stays pending until a completed session was given it.
Neither package reports a delivery, so the note service finds it out from
the event log. In places the code does something the package said
otherwise or left open, each time for what the code it builds on offers.
This record names them, so that the code is not read as drift from the
package. The take-over of an item (`internal/takeover`) was built from the
same package: it holds the item with the scheduler's pause flag of the
item and keeps beside it the version of the item's change at that moment.

## Decision

- **A note handed to the planner is delivered to its carrier, not to the
  session whose end is being read.** The session service appends
  `session.ended` before the planning settles the findings the session
  carried (`plan`'s reply of a revision runs after `RunSession` returns),
  so at the planner's own end `plan.Service.PendingFindings` can still
  count them. Each completed planner session becomes the carrier of the
  item's pending planner notes (the column `notes.carrier`, kept across a
  restart); at that event and at every later `session.ended` of the item,
  of any role and outcome, and every `item.updated` of it, the notes are
  marked delivered to their carrier once `PendingFindings` answers 0
  (`internal/note/delivery.go`,
  `TestDelivery_MarksThePlannersNotesOnceNoneOfItsFindingsWaits`). The
  implementer settles a rework's findings within the session's accept,
  before its end is logged, so a note handed to it is delivered at the end
  of the completed implementer session whose `History` holds `note-<id>`.
  The carrier is the last completed planner session before
  `PendingFindings` reached 0, so a note can be credited to a later
  planner session than the one that first carried it.
- **Notes are marked delivered from the oldest on.** `MarkDelivered`
  marks every pending note up to an id, so the delivery stops at the first
  pending note no completed session was given, and the notes after it wait
  with it.
- **A note to a spec item before it is ready waits for its
  implementation.** The planning takes no finding for an item of kind
  `spec` in any state (`plan.ErrNotPlanning`); such a note is kept, handed
  to nobody, and handed to the implementer when the item becomes `ready`
  (`TestNoteRoute_KeepsTheNoteOfASpecItemForItsImplementation`).
- **A note no session will carry is handed to the implementer.** A note
  handed to nobody, and one the planner took as the planning ended
  (`AddFinding` accepts it while the item is `planning` or
  `awaiting_approval`, after the planning's last look at its pending
  findings), which no revision is given, would reach no session: nothing
  consumes the plan's pending findings once the item is approved or
  `ready`, and the delivery waits on the oldest pending note. For an item
  in `ready`, `implementing` or `reviewing`, the note service hands, under
  its lock of the item, every pending note handed to nobody, or to the
  planner while `PendingFindings` is above 0, to
  `impl.Service.ReworkUnlessLanding` in id order as `note-<id>` of the
  person, and records it as handed to the implementer; the implementer
  skips an id it holds, so a repeat is safe. It runs at the item's move to
  `ready` (an `OnChange` hook, whose error is only logged and whose context
  the mover's cancel ends), at every `item.updated` of the item the
  reader of the event log sees, and once at the daemon's start for every
  item that has such notes (`note.Service.Recover`, `notes: <error>` on a
  failure, the daemon going on)
  (`TestHandOver_ReworksTheNotesNoSessionWillCarry`,
  `TestHandOver_TriesAgainAtTheNextUpdateOfTheItem`,
  `TestRecover_HandsTheNotesADaemonLeftForNobody`).
- **The planning counts the person's findings itself**
  (`plan.Service.PendingFindings`, the length of the plan's `Pending`,
  every entry of which is the person's; 0 for an item with no plan).
- **A hand-over that fails removes the note**: its row is deleted, no
  entry is written, and its id is not given again; the route answers `503
  hub_unavailable` while the hub is unavailable to the worker token, else
  `500 internal`.
- **A note sends a plan that is before the person back with the reason
  `superseded by a note`.** `plan.Service.Revise` closes the open `plan`
  decisions itself, before it changes the plan, so a close after it would
  find none; `plan.Service.ReviseWith(ctx, n, comment, reason)` is Revise
  with the reason its close writes, and `Revise` is `ReviseWith` with
  `plan sent back`. The note service calls `ReviseWith` and then closes any
  `plan` decision still open with the same reason
  (`TestReviseWith_ClosesThePlanDecisionWithTheReasonGiven`,
  `TestNoteRoute_SendsBackThePlanOfAnItemAwaitingApprovalWithTheNote`).
- **A note to a plan whose decision the person answered is refused with
  `409 conflict`**, the planning's message (`item <N>: its plan decision is
  answered, and the answer is not carried out yet`), and nothing is stored.
  The package counted every failure of the send back as `500 internal`;
  this one is no failure but the person's own answer, which decides, and
  the note is sent again once it is carried out (`internal/note/routes.go`
  `writeError`).
- **Planning does not end while a finding of the person waits**, as far
  as the planning's step sees it; a note it takes after that is handed to
  the implementer as above. A finding
  added during the last round's revision, or after it and before the item
  moved on, stayed pending while the plan went before the person or to
  `ready`. Where the plan has ended with a finding of the person pending,
  the planning's step sends it back to a revision for the pending findings
  alone, with the verdict that ended the rounds dropped, and that revision
  is reviewed as any other (`internal/plan/planning.go` `ended`,
  `TestStepPlanning_RevisesForAFindingOfThePersonBeforePlanningEnds`).
- **The first implementation is given the findings of the person that
  wait**, a note to a `ready` item among them, in the input `notes`: one
  JSON array as a rework's findings file holds them, named in the prompt's
  line `Findings of the person, each of which must be followed:
  {input:notes}`. Their ids are taken when the request is built, and the
  session's accept moves them to the item's history with the reply `given
  with the first implementation`, in the transaction that keeps its
  result; a finding of another source, and one stored during the session,
  waits for the rework after it (`internal/impl/step.go` `implement`,
  `TestStep_TakesThePersonsFindingsGivenWithTheFirstImplementationOutOfTheWaitingOnes`).
- **A note to a `reviewing` item that lands meanwhile withdraws the
  landing too.** The note service hands a note for an item it read as
  `ready`, `implementing` or `reviewing` to
  `impl.Service.ReworkUnlessLanding`, which refuses an item that is
  `landing` with `impl.ErrLanding`, whether it reads it so or the move
  from the state it read, made with `item.Service.TransitionFrom`, finds it
  so; it then removes the findings the call stored. The note service then
  withdraws the landing and reworks the note it stored, as for an item it
  read in `landing`, and an item that has landed since (`impl.ErrState`)
  refuses the note as landed. `Rework` itself still reworks a landing item,
  for the callers that withdraw nothing
  (`TestReworkUnlessLanding_RefusesAnItemThatIsLandingAndStoresNothing`,
  `TestAdd_WithdrawsALandingTheItemReachedWhileTheNoteWasHanded`).
- **A note to a landing item withdraws the landing before anything is
  stored**: `land.Service.Withdraw` reports `nightshift-release` failed with
  `note from the owner`; `land.ErrLanded` refuses the note as for an item
  that is `verifying`, and another error answers `503 hub_unavailable`
  while the hub is unavailable, else `502 hub_error` with its first line.
  Then the note is reworked, which moves the item to `implementing`, and
  every open decision of the item is closed as `superseded by a note`
  (`TestNoteRoute_WithdrawsTheLandingBeforeTheNoteStartsARework`).
- **A close a note could not make is tried again until it is made.**
  The note is answered all the same, since it was stored and handed, but
  an open decision would keep the scheduler from calling the step of the
  rework or the revision. The note is kept with the kind it was to close
  (`plan`, or every kind for a withdrawn landing) and the newest decision
  of the item's thread at its keep (the columns `notes.closes` and
  `notes.closes_through`); at every `item.updated` of the item and at the
  start (`Recover`) the open decisions of that kind up to that one are
  closed as `superseded by a note`, and a decision opened since, about
  what the note led to, stays open (`internal/note/effects.go`
  `closeLeft`, `TestAdd_ClosesTheDecisionsItLeftOpenAtTheNextUpdateOrStart`).

- **A taken-over item is held by its own pause flag, set by
  `Scheduler.HoldItem`**, the pause of an item as a Go function, which
  shares `PauseItem`'s code and has all its effects: the step cancelled,
  the sessions ended as interrupted, the `OnPause` functions and
  `item.updated`. It sets the item's own flag also while the workspace's
  flag holds the item, so that the workspace's resume does not let it go,
  and an item whose own flag is set already is left as it is with no
  error; `item resume` clears the flag as any other
  (`internal/sched/pause.go`, `TestHoldItem_HoldsTheItemAsAPauseDoes`).
  Its `with` writes what the hold is for in the transaction that sets
  the flag, or in one of its own where the flag is set already, under the
  lock a pause and a resume take.
- **The marker `taken over` and the landing condition `taken over` read
  the take-overs alone**, and the marker the item's state it is given: a
  marker or condition that read the item's markers or asked
  `Scheduler.Paused` would read the item again from within its read. The
  condition does not hold while the take-overs cannot be read
  (`TestTakeOver_HoldsTheItemUntilItIsGivenBack`).
- **At most one take-over of an item lasts, which the store ensures** (a
  unique index over the items of the take-overs without an end), and
  `TakeOver` holds no lock of its own across the hold, so that a function
  the scheduler calls at a resume, under its pause lock, can read the
  take-overs. The take-over is stored by the hold's `with`, with the
  item's flag and under the pause lock, so that a resume of an item that
  was paused before, which gives it back under that lock, comes either
  before the take-over, and the item is taken over and held, or after
  it, and gives it back: a take-over stored before its hold was ended by
  a resume between the two, and the hold then left the item paused and
  not taken over
  (`TestTakeOver_OfAPausedItemIsHeldThoughItsResumeComesAsItIsHeld`).
  Once the hold begins it goes on though its caller goes away; a hold
  that fails stores nothing. A close of the five kinds'
  decisions that fails after the hold is written to the log, and the
  take-over goes on to its entry and is answered: the item is held, and a
  retry would only answer `already taken over`
  (`TestTakeOver_GoesOnWhenItsDecisionsCannotBeClosed`). The take-over
  appends `item.updated` itself, since the hold appends none for an item a
  pause held before.
- **A take-over that lasts without its hold is held at the next start**:
  a daemon that stopped after a resume cleared the item's flag and before
  the resume's give back ended the take-over holds, before the scheduler
  starts, the item of every take-over that lasts (`takeover.Service.Recover`,
  `TestRecover_HoldsTheItemsOfTheTakeOversADaemonStoppedBeforeTheirHold`).
- **A take-over whose version cannot be read while the hub is
  unavailable is refused with the message `hub unavailable`**, the text a
  handler of the option `take_over` returns, and with `503
  hub_unavailable` by the route; another error of the version's read with
  its first line, `502 hub_error`
  (`TestTakeOverRoute_RefusesWhileTheVersionCannotBeRead`).
- **The option `take_over` is added to the five kinds only once all five
  are declared.** `takeover.Service.RegisterOption` looks every kind up
  before it adds anything, and the first one missing, in the order
  `session_failed`, `session_limit`, `review_disagreement`, `blocked`,
  `conflict`, ends the start with `take_over: decision kind "<kind>" is not
  declared` (the inbox's `AddOption` names a kind without quotes). The
  daemon calls it at the end of `wireTakeOver`, after every package that
  declares one of them, with or without their steps
  (`TestRegisterOption_RefusesTheFirstKindNotDeclared`).
- **The handler of `take_over` is registered with the inbox itself**, not
  through the scheduler's or the implementation's hold of the answers of a
  paused item, so that a paused item is taken over at once, and it is a
  take-over with the via `decision <id>`, which closes no decision. It sets
  itself no time limit: it reads the hub once and writes the store
  (`TestTakeOverOption_TakesTheItemOverAndLeavesItsOtherDecisionsOpen`).
- **A `take_over` answer that cannot be carried out now is asked again;
  one that never can is only told.** For an item with no change yet the
  handler writes the unread entry `take_over_refused` and opens a decision
  of the answered one's kind again, with its question, evidence,
  recommendation, `blocks` and urgency, unless one of the kind is open for
  the item. An open decision of the kind newer than the answered one is
  the one a first call opened again, which a second call finds, writing
  nothing; with one of the kind open from before, each call writes the
  entry. For an item that
  is verifying, publishing, done or abandoned it writes `take-over
  refused: item <N> is <state>` and asks nothing; for an unknown item or one
  taken over already it does nothing
  (`TestTakeOverOption_TellsTheThreadOfAnItemThatEndedAndAsksNothing`).
  Each returns nil, so the answer is carried out; only a version that
  cannot be read is an error, which the inbox retries at its interval
  (`TestTakeOverOption_OpensTheDecisionAgainForAnItemWithNoChange`,
  `TestTakeOverOption_TriesAgainWhileTheVersionCannotBeRead`).
- **A test hides a kind from the take-over through
  `daemon.Env.TakeOverOptions`**, which is given the kinds `RegisterOption`
  adds the option to and returns those it is to use: `Env.Wire` runs once
  every package is wired, too late to leave a declaration out. And a start
  that fails after the daemon listened closes the listen address with the
  store, as `open` says of every failure
  (`TestRun_AKindOfTheTakeOverThatIsNotDeclaredEndsTheStart`).
- **`item resume` gives a taken-over item back**, through
  `takeover.Service.GiveBack`, which the daemon registers with
  `Scheduler.OnResume`; an item that is not taken over is resumed as any
  paused one, with no version read and nothing written. A current version
  greater than the one stored at the take-over is the person's: for an
  item that is `implementing`, `reviewing` or `landing` every open
  decision of it is closed as `superseded by version <n>`, and the steps
  of those states gate and review that version, which has no gate verdict;
  before an implementation the item goes on with its step. GiveBack starts
  nothing itself. The take-over ends, with its time and the version where
  it was read, in one transaction with the `given_back` entry and
  `item.updated`, so the resume's answer shows no `taken over`
  (`TestGiveBack_ClosesTheDecisionsOfAnItemWithANewerVersionForItsStep`,
  `TestGiveBack_LetsTheItemGoOnWithTheStepOfItsState`,
  `TestGiveBack_ChangesNothingAtTheResumeOfAnItemNotTakenOver`).
- **A take-over ends at the resume whatever fails**: the pause is cleared
  before the functions of the resume run and cannot be set again from
  one. A version that cannot be read ends it with no version and closes
  nothing (`TestGiveBack_EndsTheTakeOverAllTheSameWhenTheVersionCannotBeRead`),
  and so does a hub that has not answered the read within
  `takeover.Config.GiveBackTimeout` (`DefaultGiveBackTimeout`, 5 seconds):
  the give back runs under the scheduler's pause lock, which it needs to
  find a take-over stored with its hold, so a hub that did not answer
  held up every pause and resume of every item for as long as the request
  took (`TestGiveBack_StopsWaitingForAHubThatDoesNotAnswerAndHoldsUpNoPause`);
  a decision that cannot be closed is written to the log and the
  take-over ends all the same, since a take-over that outlived its pause
  would keep the item from landing with nothing left to resume.
- **The scheduler lets go an item whose decision was answered with an
  option another package added**, such as `take_over` on
  `session_failed` and `session_limit`, once the inbox has carried the
  answer out. The scheduler settled only the answers its own handlers
  carry out, so an item whose `session_failed` was answered `take_over`
  was held after its give back for good (`internal/sched/decisions.go`
  `pendingAnswers`, `TestPass_HoldsAnItemWhoseAnswerIsNotCarriedOutYet`).
- **The person's version in the take-over flow finishes the package**:
  the item fails in its first implementation, so the package at its
  branch head still has a task to do, for which the implementation's step
  would start a first implementation rather than gate; the test pushes the
  finished package, as a person who fixes the item does
  (`TestDaemon_LandsTheVersionThePersonPushedToAnItemTheyTookOver`).

## Consequences

- The thread says which session a note reached, at the latest when the
  item next changes or another of its sessions ends.
- A note to an item in `awaiting_approval` closes its `plan` decision and
  has the planner revise the plan with it, and the person is asked again;
  a note to an item in `landing` keeps the version that waited from
  landing and has it reworked, gated and reviewed again
  (`TestDaemon_GivesThePlannerTheNotesOfARunningPlanAndOfOneBeforeThePerson`,
  `TestDaemon_ReworksANoteGivenWhileTheImplementerRunsAndOneThatWithdrawsALanding`).
- A plan whose rounds ended with a finding of the person pending is
  revised and reviewed once more, past its number of rounds.
- A taken-over item carries both markers, `paused` and `taken over`, and
  neither a step, a session nor a landing runs for it until `item resume`,
  after which what the person pushed is gated, reviewed and landed as an
  implementer's version, with no implementer session before the gate.
- Every decision of the five kinds offers `take_over` as its last option,
  never recommended unless its opener says so.
- Tests: `internal/note/note_test.go`, `internal/note/routes_test.go`,
  `internal/takeover/takeover_test.go`, `internal/takeover/routes_test.go`,
  `internal/takeover/decision_test.go`, `internal/takeover/giveback_test.go`,
  `TestItemTakeOver_PrintsWhereToPushOrTheRefusal` and
  `TestItemTakeOver_RefusesAWrongCommandLine` (`internal/cli/cli_test.go`),
  `TestItemNote_PrintsTheNoteOrTheRefusal` and
  `TestItemNote_RefusesAWrongCommandLine` (`internal/cli/cli_test.go`),
  `TestPendingFindings_CountsThePersonsFindingsNoRevisionWasGivenYet`
  (`internal/plan/review_test.go`), and the tests named above.
