# 11. Queue a note for the next session and hold a taken-over item with the pause

## Status

Accepted, 2026-11-29, with the notes to a running item.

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
package.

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
- **Notes are marked delivered from the oldest on.** `MarkDelivered`
  marks every pending note up to an id, so the delivery stops at the first
  pending note no completed session was given, and the notes after it wait
  with it.
- **A note to a spec item before it is ready waits for its
  implementation.** The planning takes no finding for an item of kind
  `spec` in any state (`plan.ErrNotPlanning`); such a note is kept, handed
  to nobody, and handed to `Rework` in id order when the item becomes
  `ready`, by a hook of the item service's `OnChange`
  (`TestNoteRoute_KeepsTheNoteOfASpecItemForItsImplementation`).
- **The planning counts the person's findings itself**
  (`plan.Service.PendingFindings`, the length of the plan's `Pending`,
  every entry of which is the person's; 0 for an item with no plan).
- **A hand-over that fails removes the note**: its row is deleted, no
  entry is written, and its id is not given again; the route answers `503
  hub_unavailable` while the hub is unavailable to the worker token, else
  `500 internal`.

## Consequences

- The thread says which session a note reached, at the latest when the
  item next changes or another of its sessions ends.
- A note to an item in `awaiting_approval` or `landing` is refused with
  `409 conflict` until what a note starts there is built.
- Tests: `internal/note/note_test.go`, `internal/note/routes_test.go`,
  `TestItemNote_PrintsTheNoteOrTheRefusal` and
  `TestItemNote_RefusesAWrongCommandLine` (`internal/cli/cli_test.go`),
  `TestPendingFindings_CountsThePersonsFindingsNoRevisionWasGivenYet`
  (`internal/plan/review_test.go`).
