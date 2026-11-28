# Architecture

nightshift owns a project's work on a Parley hub, and a person steers it
through an API. It is written in Go and built as two programs:

- **`nightshiftd`** (`cmd/nightshiftd`), the daemon. It is one process
  holding the controller, its store and the API.
- **`nightshift`** (`cmd/nightshift`), the command-line client. It speaks
  only the daemon's HTTP API.

Each `main` only calls a run function, `daemon.Run` or `cli.Run`, which
takes the arguments, the environment and the output streams and returns the
exit code. That is how the tests run both programs in-process.

## Packages

| Package | What it does |
|---|---|
| `internal/config` | loads the TOML configuration: defaults, `~/` expansion, refusal of unknown and missing keys |
| `internal/store` | the SQLite store (`modernc.org/sqlite`): opens the file and applies each package's numbered migrations |
| `internal/store/storetest` | test helper: a store migrated once per test process and copied per test |
| `internal/hub` | the client of the Parley hub with the two credentials, and its monitor of reachability and refused tokens |
| `internal/hubtest` | test helper: the fake Parley hub every package's tests use |
| `internal/daemon` | `Run`: the start checks, the composition of the parts, signals and shutdown |
| `internal/api` | the HTTP API server: the client token, the error body, the status and the event stream |
| `internal/event` | the event log: gapless `seq`, 7-day retention, subscribers with a bounded buffer, and `Tx`, a store transaction whose events commit with it |
| `internal/cli` | `nightshift`: global flags, the command table, the request function and its exit codes, `nightshift workspace`, `item`, `inbox`, `thread`, `decision`, `decide` and `watch` |
| `internal/command` | runs a shell command line (`sh -c`) in a directory with a timeout, in a process group of its own, keeping the last lines of its output |
| `internal/gitclone` | brings a clone of a hub repository to a commit, the credential, a token minted for the fetch or the session, passed to git only through its environment |
| `internal/policy` | the hub's landing policy: its document, which requirements lack nightshift's three checks, adopting them, the sensitive rules, the next rule name, and reading and writing it on the hub |
| `internal/workspace` | the registered workspaces: registration through its five checks, settings, state, removal, protection of paths, the health run, and their API routes |
| `internal/inbox` | the threads with their entries and unread marks, the decisions with the registry of their kinds, the dispatch of answers to their handlers, the reminders, the hub watch, and their API routes |
| `internal/item` | the work items: creation from a text, an issue or a spec package, the transition table, abandoning, linked items, their ties to the workspaces, and their API routes; it imports `internal/inbox`, never the reverse |
| `internal/session` | the agent sessions: the start checks `roles` and `sessions`, the helper mode and `UserRunner` that run every command as the session user, `Service` (a session's hub record and token, its clone, `claude -p` or the review, its stream, its bounds, its end reports), recovery at start, the log route and the `sessions` status source |
| `internal/session/sessiontest` | test helper: the helper re-executed from a test binary, a fake `claude`, a scripted reviewer's provider (`Faux`) |
| `internal/sched` | the scheduler: the items' steps, the queue of sessions in their start order under the limits, the failures in a row, the decisions `session_failed` and `session_limit`, the daily count, pausing and its routes |
| `internal/notify` | runs the `[notify] command` for an event, with its JSON on standard input, in a process group of its own, with a timeout |
| `internal/buildinfo` | the version, set at link time by `make build` |

## The start sequence

`daemon.Run` (`internal/daemon/run.go`) is the composition root:

1. Parse `--config`.
2. Run the start checks in order, from one list in
   `internal/daemon/checks.go`: `config` (loads the file and makes the hub
   client), `hub` (`GET /readyz`, 10 seconds), `credentials`
   (`CheckCredentials`), `roles` (`session.CheckRoles`) and `sessions`
   (`session.CheckUser`). The first failure prints `<check>: <reason>` and
   returns 1. Nothing has been opened yet. With unisolated sessions the
   warning line follows. `nightshiftd session-helper` returns before all
   this: it is the helper mode (see *Sessions*).
3. Open the store, open the event log over it, ensure the client token, and
   listen. A failure prints `store: `, `token: ` or `listen: ` and returns 1.
   Then build the API, one `command.Runner` and the `workspace.Service`
   (store, hub client, runner, `clones_dir`), and mount the workspace
   routes and the `workspaces` status source. Then the notifier of
   `[notify] command`, the inbox (store, event log, clock, the workspace
   service, the notifier) and the item service (store, inbox, event log,
   the workspace service, the hub client, the checkout of a spec import),
   which registers its removal guard, removal hook and decorator with the
   workspace service; the inbox and item routes are mounted.
   `Env.Wire`, when a test sets it, runs here, once everything is wired.
4. Prune the event log and the streams of old sessions, and remove the
   clones (directories holding `.git`) of no registered workspace
   (a failure prints `workspaces: <error>` and the daemon goes on). Record
   the sessions a daemon that died left running as interrupted
   (`session.Service.Recover`; a failure prints `sessions: <error>` and the
   daemon goes on). Start the inbox's loop, whose first pass carries out
   the answers a stopped daemon left and writes the reminders that fell
   due, and the hub watch, under the shutdown steps `inbox` and
   `hub watch`. Register the shutdown step `sessions`, which stops the
   scheduler's passes and its waiting requests, ends every running session
   as interrupted and waits for their ends and for the steps, then start
   the scheduler's passes under the shutdown step `scheduler`, then
   register the shutdown step `notify`, which ends the notification
   commands still running. Start the hourly prune loop, the daily prune
   loop of the streams and the hub monitor's probe loop. Register the
   event stream and serve.
5. Wait for signals. `SIGHUP` runs `Daemon.Reload` in the background.
   `SIGTERM` or `SIGINT` starts the shutdown: end the streams,
   `http.Server.Shutdown`, run the shutdown steps under a context cancelled
   25 seconds after the signal, stop the loops, close the store and return
   0, at the latest 30 seconds after the signal.

## The hub and its outages

Every request the `hub.Client` sends reports its outcome to the client's
`hub.Monitor`. A request that gets no answer marks the hub unreachable at
the time of that first failure. While the hub is unreachable the monitor
probes `/readyz` every 30 seconds, and the first `200` marks it reachable
again. A `401` answer records that credential's error. `Client.Available(cred)`
is false while the hub is unreachable or while that credential has an
error. The status reads the monitor's state.

The two tokens sit behind a lock in the client. A reload checks new tokens
on a separate client without a monitor, so a refusal of the new tokens is
not recorded against the ones in use, and swaps them in with `SetTokens`
only when they pass.

## Sessions

**Running as the session user.** Every process of a session, and every
command of the daemon's one `command.Runner` (the health command, the gate,
git of the clones), is started as `sudo -n -H -u <user> -- <nightshiftd>
session-helper`, or the helper alone when sessions are unisolated
(`session.HelperArgv`). The helper reads one JSON document from its
standard input (the command, its directory, its variables, a review), runs
the command in a process group of its own with only `HOME`, `USER`,
`LOGNAME`, `PATH`, `PWD` and the given variables, and passes its output
through. When its standard input closes it sends `SIGTERM` to the group,
waits until the group is empty, sends `SIGKILL` 10 seconds later to what
remains, and exits: that is how the daemon ends a
process of another user, and why no session outlives the daemon. The
group's id is the process id of a holder, the helper started a second time,
which leaves the group once the command has joined it and is reaped last:
the id names no other group while the helper still signals it (ADR 04).
`command.Runner`'s identity (`UserRunner.Identity`) turns each command into
a helper call and ends it by closing that pipe; `gitclone` creates, resets
and removes its directories through the same runner
([ADR 04](adr/04-run-every-command-of-a-session-as-its-user-through-the-helper.md)).

**A session** (`(*session.Service).Run(ctx, Spec)`) gets a UUID, is
created on the hub on the item's workspace (archetype, model, `{"item":
N}`), gets a token minted on the item's fork (`git:write`, a reviewer's
`git:read`, `expires` 30 days) and a `running` row, then:

- a planner or an implementer brings `<sessions.dir>/items/<N>/clone` to
  its branch of the fork (cloned, or fetched; the branch created from the
  default branch, moved to the fork's head when the fork has commits it
  lacks, left otherwise; untracked files kept), writes its inputs to
  `<sessions.dir>/items/<N>/run/<id>/` and runs `claude -p <prompt> --model
  <m> --output-format stream-json --verbose --permission-mode
  bypassPermissions --disallowedTools ScheduleWakeup,CronCreate` there.
  git gets the token only through `GIT_CONFIG_COUNT` (an
  `http.<origin>.extraHeader`) and every push carries
  `parley.session=<id>`; `CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS` is the stall
  time. Its result is `result.json` in the run directory, one JSON
  document.
- a reviewer gets a clone of its own at the commit,
  `<sessions.dir>/items/<N>/review/<id>/`, removed when it ends, and runs in
  the helper's review mode: an `agentkit-go` agent on the role's provider
  and model, with no earlier message, the prompt as its one message, and
  `read_file` and the six file navigation tools over that clone, no shell or
  write tool ([ADR 03](adr/03-give-the-reviewer-read-file-beside-the-navigation-tools.md)).
  Its verdict is the object from the first `{` to the last `}` of its last
  message: `{"verdict": "agree" | "object", "findings": [{"text", "file",
  "line", "criterion"}]}`, with at least one finding for `object`.

Every line of standard output goes to `<dir of store.path>/streams/<id>.jsonl`
as it arrives (standard error to `<id>.stderr`), with `<redacted>` in place
of the session's token and of its HTTP Basic value; a line over 8 MiB is
written but not read for usage or a result. Both files are removed 30 days
after the session ended, at start and once a day. The tokens are counted
from the stream (input + cache creation + output, cache reads apart), and
the session is ended at `[sessions] stall` without output (`stalled`) or at
`[sessions] max_tokens` (`token limit`). At its end, whatever its outcome
(`completed`, `failed` with a reason, `interrupted`), one usage record and
the complete are sent to the hub and the token is revoked. The end is
recorded first (the row, the `session_ended` entry, the event
`session.ended` and the reports in `session_reports`), then the reports are
sent, each request bounded by 10 seconds. A report the hub did not take (no
answer, `401`, `403`, `408`, `429` or a 5xx) stays in `session_reports` and
is sent again at each pass of the scheduler; any other 4xx drops it with a
line in the log, and `409 session_not_active` ends the tries of a usage
record. `Interrupt` and `InterruptAll` wait for the record and then at most
2 seconds for the reports. `Interrupt(ctx, item)` ends an item's sessions as
interrupted; `EndItem` also removes `<sessions.dir>/items/<N>`, on the
item's abandon and its move to `done`. `Recover`, at start, records every
session still `running` as interrupted and reports it to the hub.

**The scheduler** (`internal/sched`) runs a pass once a second and at every
`item.*`, `decision.*` and `session.*` event. A pass calls, each in a
goroutine of its own, the step registered for the state of every item that
is not done or abandoned or being abandoned, is not paused, waits on no
decision, has no answer to one of the scheduler's decisions that is not
carried out yet (stored, or held by a pause) and has no step running; an
item whose step returned after the pass listed the items is left to the
next pass, which reads it as that step left it. A step asks for a session
with `RunSession`, which waits for its turn. A waiting request starts once
it passes the start checks in order, each asked about the item as it is
then: the hub is available for the worker token (`the hub`), its item is
not `done` or `abandoned` (the request returns `sched.ErrNotStarted`), its
item is not paused (`the resume`), no decision of its item is open
(`the answer to decision <id>`), no answer to one of the scheduler's
decisions of its item waits to be carried out
(`the carrying out of decision <id>`), its workspace is below its daily
limit unless it is a repair (`the daily limit`), every guard allows it
(the guard's reason, `the start guard <name>` for one that gives none,
`the start guard <name> panicked: <value>` for one that panics), a place
is free among `[sessions] max_parallel` (`a free session`). The free
places are counted at the start of a pass; one that becomes free during
it is taken in the next pass, which the session's end wakes. As a request
takes its place, the pause and the abandon of its item are looked at
again. Waiting requests start in the order repairs, `implementing` or
`reviewing` items, `ready` items by the time they became ready, then the
rest by creation. `Waiting(item)` gives the reason.

An item's abandon ends its step and its sessions and fails its waiting
requests with `sched.ErrNotStarted` before the session service removes its
directory (the scheduler's `OnAbandon` hook is registered before the
session service's); so does its move to `done` or `abandoned`, which also
clears its pause flag and the answers held for it. An abandon that does
not go through holds its item for 5 minutes. The removal of a workspace
clears its pause flag. At each pass the held answers of the items no
pause holds are carried out, those a resume could not carry out among
them, and a workspace whose count of the day is at or above its daily
limit without the day's entry gets it.

A failed session (or `RecordFailure`) adds one to the failures in a row of
its item and step, a completed one clears them, an interrupted one changes
nothing; at the second failure in a row the decision `session_failed` opens
(`retry`, recommended: the step's failures go to zero; `abandon`), its
evidence both reasons and both stream paths. An implementer or reviewer
session asked for at `[items] max_sessions`, counting the sessions the item
started and its requests that have started none yet, returns
`sched.ErrNotStarted` and opens `session_limit` (`continue`, recommended: the count starts again
at the answer; `abandon`), its evidence each counted session's role,
outcome and tokens. `abandon` goes through `items.Abandon`. Each session's
growing count is added to its workspace's count for the local day; the
first time a day's count reaches the limit, the workspace's thread gets the
unread entry `daily limit reached: <count> of <limit> tokens`.

**Pausing** is two flags, one per item and one per workspace; an item is
held while either is set. A pause cancels the item's running step, ends its
sessions as interrupted, one that took its place a moment before among
them, and calls the `OnPause` hooks, also when the caller of the pause has
gone away since the flag was set; a resume calls the `OnResume` hooks and
lets the step run again. Answers to `session_failed` and `session_limit`
of a held item are kept and carried out at its release, in the order
given, before its step is called or a session of it starts.

**Stopping.** The shutdown steps run in the order `inbox`, `hub watch`,
`sessions` (stop the scheduler's passes and queue, whose requests return
`sched.ErrStopped`, interrupt every running session, wait for the steps
and the sessions), `scheduler` and `notify`.

## Work items and the inbox

An item's state changes only through `(*item.Service).Transition`, which
holds the transition table; the move, its thread entry and the event
`item.updated` are one transaction (`event.Log.Tx`), and an update that
applies only where the item is still in the state it moves from lets one
of two concurrent moves through. Every inbox and item write goes through
`event.Log.Tx`, so they run one at a time and their events reach the
stream only once committed. `waiting_on` is not stored: it is read from the
inbox, the item's oldest open decision.

A decision kind is declared by the package that owns it
(`RegisterKind`), with its options; another package may add an option
(`AddOption`) and registers the handler of an answer
(`OnAnswer(kind, option, handler)`). A decision copies its kind's options
when it is opened. An answer is stored first and carried out by its
handler outside any transaction, at once, at the next start when the
daemon stopped before, and every 30 seconds while the handler returns an
error, so **a handler may be called twice for one answer** and has to
allow for it. The inbox's loop runs the dispatch and, once a minute, the
reminders.

The hub watch asks the monitor every 30 seconds: once the hub has been
unreachable for 15 minutes it writes `hub unreachable since <time>` to
every workspace's thread and notifies `hub_unreachable`, once per outage;
each newly refused token is written the same way, without a notification.

## Workspaces

A registration (`POST /api/v1/workspaces`) is one request that stays open
until it is decided. `Service.Register` holds a lock per slug and runs the
checks in order with the worker token: `hub.Client.Workspace` (the owner,
by `access`), the `sync_enabled` setting, `hub.Client.Sync` (the default
branch's result), `policy.Read` and `policy.Missing`, then the health
command: `gitclone.Sync` brings `<clones_dir>/<slug>` to the default
branch's `local_sha`, with a token minted for that fetch, and `command.Runner.Run` runs the command there with
the workspace's timeout, keeping 50 lines. With `adopt_policy`,
`policy.Adopt` and `policy.Write` follow the health command, so that a
refused registration leaves the hub's policy as it was. Only then is the
workspace stored, `green`. The request's context reaches the health
command, so a client that goes away ends it. A refused registration
removes its clone.

`protect` reads the policy, puts the new rule at index 0 and writes it with
`If-Match` set to the revision it read; only after the hub accepted it is
the rule's name recorded for the workspace. `unprotect` refuses a name not
recorded for that workspace before it asks the hub. A `412` from the hub is
`policy changed meanwhile; run the command again`, and no write is sent
twice.

The runner starts every command with `sh -c` in a process group of its own,
both output streams through one pipe into a ring of the last lines, each
cut at 4,096 bytes as it is read. On the timeout or a cancelled context it
kills the whole group, and once the shell has exited it kills the group
again, so that nothing the command left behind runs on. It waits for the
shell's exit without reaping it (`waitid` with `WNOWAIT` on Linux, a
kqueue's `NOTE_EXIT` on macOS and the BSDs) and reaps it only after that
kill: until then the shell's process id, which is the group's, cannot be
given to another group. git runs through the same runner, as the session
user, so it is never given the worker token: a fetch of a workspace's clone
or of its import clone uses a token `hub.Client.WithFetchToken` mints for
it, bound to the workspace with `git:read` alone, and revokes once git has
returned, before the health command runs (ADR 05). The token reaches git
only as an `http.extraHeader` in `GIT_CONFIG_*` variables of its
environment, never on a command line, in the remote's URL or in the clone's
configuration, and it is stripped from every error text. Every git command
runs with `core.hooksPath=/dev/null` and `core.fsmonitor=false`, and a kept
clone's `.git/config` is written anew and its hooks removed before git
reads them: a health command runs in the clone and may write into `.git`.

Each request to the hub is bounded by `Service.HubTimeout` (30 seconds); a
hub that gives no answer within it is unavailable (`503`). Once a
registration's health command passed, or a protection is checked, the
policy write and the store write after it run to their end without the
client. A workspace's clone is taken by one health run at a time, and its
record of rules by one protection, unprotection or removal at a time; a
removal waits for both.

## Data

The store is one SQLite file. Each package registers its migrations with
`store.Register(component, migrations...)`, and the store records the
applied versions per component in `schema_migrations`, so the order in which
packages register does not matter. The event log keeps `events(seq, time,
type, data)` and the one-row `event_counter(last_seq)`. The counter holds
the highest `seq` ever given, so that `seq` continues after a prune or a
restart. The workspace service keeps `workspaces(slug, git_url,
health_command, health_timeout_ns, daily_tokens, state, created_at)`, where
`git_url` is the `hub_url` the hub reported at registration, and
`workspace_rules(slug, name)`, the rules `protect` wrote, removed with
their workspace. The inbox keeps `threads` (one per item, one per
workspace, one brief, by partial unique indexes), `entries(thread_id, seq,
time, kind, text)` and `decisions` (options and evidence as JSON, the
answer, whether it was carried out, the next attempt and the last
reminder); the item service keeps `items` (the source as JSON, the parent,
the thread). The session service keeps `sessions` (role, model, step,
outcome, reason, the four token counts, the hub token's id, never its
value) and `session_reports`; the scheduler keeps `sched_failures`,
`sched_ready`, `sched_decisions`, `sched_daily`, `sched_paused_items`,
`sched_paused_workspaces` and `sched_held_answers`. Streams are files beside
the store, under `streams/`. Thread ids, decision ids and item numbers come from
`AUTOINCREMENT` and are never given twice; removing a workspace deletes its
items and threads, and the entries and decisions go with their threads.

## Extension points

A later package wires its part in `internal/daemon/run.go` through these:

| Extension point | Where |
|---|---|
| a start check after `credentials` | append to `startChecks()` in `internal/daemon/checks.go` |
| an API route | `(*api.Server).Handle(pattern, handler)` with a method pattern; the helpers `api.WriteJSON`, `api.WriteError`, `api.WriteErrorWith` |
| a status member (`sessions`, `workspaces`) | `(*api.Server).SetStatusSource(member, source)` |
| a client command | `cli.Register(cli.Command{…})` from an `init`, using `(*cli.Call).Request` |
| tables in the store | `store.Register(component, migrations...)` |
| a shutdown step | `(*daemon.Daemon).OnShutdown(name, fn)` |
| an event | `(*event.Log).Append(ctx, type, data)`, on `Daemon.Log()`; a change and its events in one transaction with `(*event.Log).Tx(ctx, func(*event.Tx) error)` and `(*event.Tx).Append` |
| whether work needing the hub may start | `(*hub.Client).Available(hub.Worker)`, on `Daemon.Hub()` |
| run a command (the gate, a session's command) | `(*command.Runner).Run(ctx, command.Spec{Dir, Line, Timeout, TailLines, Env})`, on `Daemon.Runner()` |
| the operating-system user commands run as | `(*command.Runner).SetIdentity(command.Identity)`: called with each `*exec.Cmd` before it starts |
| bring a clone of a hub repository to a commit | `gitclone.Sync(ctx, gitclone.Options{URL, Token, Dir, Commit, Runner})` |
| the registered workspaces | `Daemon.Workspaces()`: `Get`, `List` (`workspace.ErrNotFound` for an unregistered slug) |
| a workspace's state | `(*workspace.Service).SetState(ctx, slug, workspace.Green|Red|Held)`; it appends no event |
| run a workspace's health command at a commit | `(*workspace.Service).RunHealth(ctx, slug, commit, tailLines)` |
| the default daily limit of a registration | `(*workspace.Service).DefaultDailyTokens` (50,000,000) |
| the tokens a workspace used today | `(*workspace.Service).SetTokensUsed(func(slug) int64)`; `0` without one |
| members of the workspace object | `(*workspace.Service).Decorate(func(slug, obj map[string]any))` |
| refuse a removal, or act on one | `(*workspace.Service).AddRemoveGuard(func(ctx, slug) error)` (the first error refuses it with its text), `OnRemoved(func(ctx, slug))` |
| a column of `nightshift workspace list` | `cli.AddWorkspaceListColumn(header, func(obj map[string]any) string)` from an `init` |
| move a work item | `(*item.Service).Transition(ctx, number, to, reason)` (`item.ErrTransition` for a move the table does not allow), on `Daemon.Items()` |
| end a work item | `(*item.Service).Abandon(ctx, number, reason)`; `OnAbandon(name, func(ctx, item.Item) error)` for what an abandon has to end, called in the order registered |
| create an item from another | `(*item.Service).CreateLinked(ctx, parent, kind, text)` |
| act on an item's creation or move | `(*item.Service).OnCreated(func(ctx, item.Item) error)`, `OnChange(func(ctx, before, after item.Item) error)` |
| a marker of an item (`paused`) | `(*item.Service).RegisterMarker(name, func(ctx, item.Item) bool)` |
| an entry in a thread | `(*inbox.Inbox).Append(ctx, threadID, inbox.Entry{Kind, Text, Unread})`; `WorkspaceThread(ctx, slug)` and `BriefThread(ctx)` give the threads of no item; on `Daemon.Inbox()` |
| a decision kind and its answers | `(*inbox.Inbox).RegisterKind(inbox.Kind{Name, Options})`, `AddOption(kind, option)`, `OnAnswer(kind, option, handler)`, then `Open(ctx, inbox.OpenRequest{…})` and `Close(ctx, id, reason)` |
| the step of an item's state | `(*sched.Scheduler).RegisterStep(state, func(ctx, item.Item) error)`, on `Daemon.Scheduler()`; the context ends at a pause and at the stop |
| ask for a session and wait for its end | `(*sched.Scheduler).RunSession(ctx, sched.Request{Spec: session.Spec{Item, Role, Step, Fork, Branch, Commit, Prompt, Inputs, Accept}, Class})` gives a `session.RunResult` (`Outcome` `completed`, `failed` or `interrupted`); `sched.ErrNotStarted` at the limit per item and for an item that is done, abandoned or being abandoned; `sched.ErrStopped` for a request asked, or still waiting, once the scheduler was stopped; `sched.ClassRepair` for a repair |
| hold an item's sessions | `(*sched.Scheduler).RegisterGuard(name, guard)`; `Waiting(item)` gives what an item waits for |
| a failure that was not a session's, or the decision opened directly | `(*sched.Scheduler).RecordFailure(ctx, item, step, reason, streamPath)`, `OpenSessionFailed(ctx, item, step, failures)` |
| pausing | `(*sched.Scheduler).Paused(item)`, `OnPause(fn)`, `OnResume(fn)` |
| run a command as the session user | `Daemon.Runner()`: from this package on it runs every command through the helper |
| tell the person | `(*notify.Notifier).Notify(notify.Event{…})`, on `Daemon.Notifier()`; it returns at once |
