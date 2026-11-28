# 02. Take a work item's title from its first line that is not blank

## Status

Accepted, 2026-11-28, with the work items and the inbox.

## Context

A work item created from a text, through `nightshift item new` or another
item, has the first line of its text as its title, cut to 80 code points.
A text may begin with an empty line, or with one of white space alone,
while holding words further down. Its first line is then an empty title,
which `item list`, `inbox` and the thread's title would print as nothing,
and every item has a thread, which needs a title.

Separately, the notification command runs in a process group of its own,
and the group must be ended before the shell is reaped, so that its id
cannot name another group (the fault fixed in 26b1bd5 for
`internal/command`). The wait that does not reap a process, on kqueue and
`waitid(WNOWAIT)`, exists once, in `internal/command`, while the command
must not run through `command.Runner`, which later runs commands as the
session's user.

## Decision

- The title of a text item is its **first line that is not blank**, cut to
  80 Unicode code points, and `untitled` when every line is blank
  (`internal/item/item.go`,
  `TestCreateItem_StoresTheItemWithItsThreadAndEvent/a_blank_first_line`).
  A text whose first line holds anything gets exactly that line.
- `internal/command` exports its wait as `command.AwaitExit(pid)`, and
  `internal/notify` calls it, and nothing else of `internal/command`: the
  command is started by `internal/notify` with `sh -c`, as the daemon's
  user (`internal/notify/notify.go`, `TestNotify_LogsOneLineForACommandThatFails`).

## Consequences

A text that begins with blank lines gets a title the person can read. One
wait function serves both packages, so a fix to it reaches both; a change
to how `internal/command` waits is a change to `internal/notify` as well.
