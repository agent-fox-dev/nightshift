# 04. Run every command of a session as its user through the helper

## Status

Accepted, 2026-11-28, with the sessions and the scheduler.

## Context

Agent sessions run without permission prompts, and the gate and the health
command run the code they wrote. None of them may read the daemon's
configuration, its client token or its store. The daemon is not root, and a
process of one user cannot signal a process of another, so the daemon cannot
end a session by a signal once it runs as the session user. Secrets on a
command line can be read by any user who lists processes.

## Decision

- Every process of a session, and every command of the daemon's
  `command.Runner` (the health command, the gate, git), is started as
  `sudo -n -H -u <user> -- <nightshiftd> session-helper`, on Linux and on
  macOS, or the helper alone when sessions are unisolated
  (`session.HelperArgv`, `session.UserRunner`).
- The helper reads the command, its directory and its variables as one JSON
  document on its standard input, never on its command line, and gives the
  command only `HOME`, `USER`, `LOGNAME`, `PATH`, `PWD` and those variables.
- The daemon ends a command by closing the helper's standard input: the
  helper sends `SIGTERM` to the command's process group, `SIGKILL` 10 seconds
  later, and exits. A daemon that dies closes the pipe too, so no session
  outlives it. `command.Identity` returns the function that closes it, and
  `command.Runner` calls that function where it would signal the group.
- The id of the command's process group is the process id of a holder, not
  of the command: the helper starts itself a second time as the leader of a
  new group, starts the command in that group, and has the holder leave the
  group and exit. The helper reaps the holder last, after its last signal to
  the group. Until then the system gives that process id to no new process,
  and so the group's id to no other group, even when the group has become
  empty: the `SIGKILL` at the grace reaches only processes of the command.
  The command cannot hold the id itself, because the helper has to reap it
  to see that the group is empty (`holdGroup` in `internal/session`).
- The directories of the session user (the clones of `gitclone`, the
  workspaces' clones under `<sessions.dir>/workspaces`) are created, reset and
  removed by commands through the same runner, not by the daemon's own file
  calls (`gitclone.Sync`, `command.Runner.MkdirAll`, `RemoveAll`).

## Consequences

`sudoers` must let the daemon's user run exactly that command as the session
user without a password. The daemon still lists the workspaces' clone
directory and reads the import clone as its own user, so those directories
must stay readable by it. git of the workspaces' clones runs as the session
user, so another process of that user, such as a running session, can read
what git is given while it runs: it is given a token minted for the one
fetch, never the worker token (ADR 05).
