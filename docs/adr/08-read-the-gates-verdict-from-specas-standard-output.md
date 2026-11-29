# 08. Read the gate's verdict from speca's standard output

## Status

Accepted, 2026-11-29, with the repair of issue 34.

## Context

The gate runs `speca <package> --gate full` as the session user (ADR 04),
and `speca` runs the package's linter and tests, which a session wrote, as
that user in the same run. The package of implementation and review asked
for `speca`'s JSON to be written to a file under
`<sessions.dir>/items/<N>/` and read through the session user's file read.
That directory is the session user's, so the gated code could replace the
file with a pass of its own; `speca` exits with 0 for every verdict, and
the forged file was read as the verdict. The empty `XDG_STATE_HOME` of a
run closes only `speca`'s reuse of a recorded pass.

## Decision

- **The verdict is what the `speca` process the runner started printed on
  its standard output**, read by the daemon through a pipe
  (`command.Spec.StdoutBytes`, `command.Result.Stdout`). No file of the
  session user carries it, and `gate.Options` takes no file read.
- **Standard output that is kept has a pipe of its own**: with
  `StdoutBytes` a command's `Tail` is its standard error alone, and
  `Stdout` the first `StdoutBytes` bytes of what it printed, the rest read
  and dropped (`StdoutCut`).
- **The answer is exactly one JSON object with a verdict, within 1 MiB.**
  Output that was cut, or that holds anything beside the one object, is
  `gate did not run: no verdict in speca's output`: text another process
  managed to put on the pipe beside `speca`'s answer makes the gate fail,
  it does not pass it.

## Consequences

- This departs from the package's design decision 9 (the JSON in a file
  read through the file read of sessions); the criteria that the gate's
  verdict is `speca`'s are what it serves.
- The gated commands do not inherit the pipe: `speca` keeps their output
  in its logs. A process of the session user can still reach another
  process of that user by the system's own means (on Linux,
  `/proc/<pid>/fd` and, where it is allowed, `ptrace`). What it writes to
  the pipe beside `speca`'s answer fails the gate; a process that controls
  `speca` itself is outside what a gate run as the session user can
  exclude, and would need the gate to run as a third user.
- Tests: `TestRun_TakesTheVerdictSpecaPrintedWhateverTheGatedCommandsWrote`
  and the cases `a pass beside a second answer` and `a pass after more
  output than an answer has` of `TestRun_TakesEverythingButAPassAsAFailure`
  in `internal/gate`; `TestRun_KeepsTheStartOfStandardOutputApartFromTheTail`
  in `internal/command`.
