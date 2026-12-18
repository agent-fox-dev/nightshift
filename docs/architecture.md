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
| `internal/store` | the SQLite store (`modernc.org/sqlite`): opens the file and applies each package's numbered migrations; `Int64s` reads a column of integers, `FormatTime` and `ParseTime` keep a time as text |
| `internal/store/storetest` | test helper: a store migrated once per test process and copied per test |
| `internal/hub` | the client of the Parley hub with the two credentials, and its monitor of reachability and refused tokens; `Error.Name` and `Error.Reason` name an error answer, `Final` says whether asking again can change it |
| `internal/hubtest` | test helper: the fake Parley hub every package's tests use |
| `internal/daemon` | `Run`: the start checks, the composition of the parts, signals and shutdown |
| `internal/api` | the HTTP API server: the client token, the error body, the status and the event stream |
| `internal/event` | the event log: gapless `seq`, 7-day retention, subscribers with a bounded buffer, `Follow`, which reads on after a dropped subscriber, and `Tx`, a store transaction whose events commit with it |
| `internal/keylock` | a lock per item or workspace (`Map`), and one whose wait a context ends (`Ctx`); a key's lock is kept only while it is held or waited for |
| `internal/runes` | `Cut`: text cut to a number of characters, never inside one |
| `internal/cli` | `nightshift`: global flags, the command table, the request function and its exit codes, `nightshift workspace`, `item`, `inbox`, `thread`, `decision`, `decide`, `stats`, `brief` and `watch`; it imports no internal package but `internal/stats/statsfmt` |
| `internal/command` | runs a shell command line (`sh -c`) in a directory with a timeout, in a process group of its own, keeping the last lines of its output |
| `internal/gitclone` | brings a clone of a hub repository to a commit, the credential, a token minted for the fetch or the session, passed to git only through its environment; `BasicHeader`, `Config` and `Redact` give the plan's and the sessions' git the same credential handling |
| `internal/policy` | the hub's landing policy: its document, which requirements lack nightshift's three checks, adopting them, the sensitive rules, the next rule name, and reading and writing it on the hub |
| `internal/workspace` | the registered workspaces: registration through its five checks, settings, state, removal, protection of paths, the health run, and their API routes |
| `internal/inbox` | the threads with their entries and unread marks, the decisions with the registry of their kinds, the dispatch of answers to their handlers, the reminders, the hub watch, and their API routes |
| `internal/item` | the work items: creation from a text, an issue or a spec package, the transition table, abandoning, linked items, their ties to the workspaces, and their API routes; it imports `internal/inbox`, never the reverse |
| `internal/change` | an item's task fork and its change on the hub: `EnsureFork`, `Head`, `OpenDraft`, `Abandon` (the abandon hook `change`), `Get` and `Forget` |
| `internal/plan` | planning: the steps of `new`, `planning` and `awaiting_approval`, the package number, the planner's and the reviewer's sessions, the acceptance of a package from the fork, the kept package text, the decision kind `plan`, the activation and the `activate-package` mode; it imports `internal/change`, never the reverse |
| `internal/impl` | implementation: the start guard `dependency`, the steps of `ready` and `implementing`, the acceptance of an implementer session from the hub's state, the findings and the rework, the evaluation of every version, the decision kind `blocked`, the gate's run and the check reports, the forks' lifetime and the restore of an expired fork; it imports `internal/change`, `internal/plan` and `internal/gate`, and takes the scheduler and the plan service as interfaces |
| `internal/impl/impltest` | test helper: fixture packages built through afspec, a stub scheduler whose sessions a test scripts, a workspace source |
| `internal/gate` | runs `speca <package> --gate full` in a directory through the `command.Runner` and reads its verdict; the check name `nightshift-gate` |
| `internal/gate/gatetest` | test helper: a fake `speca` that records its runs and prints what the test gives it |
| `internal/review` | the review of every gated version: the step of `reviewing`, the reviewer's prompt, the check `nightshift-review`, the decision kind `review_disagreement`; it imports `internal/impl`, never the reverse |
| `internal/land` | the landing: the step of `landing`, the landing conditions and the markers `workspace red`, `workspace held` and `origin sync`, the sync from origin before a landing, the check `nightshift-release`, the land request and its answers, the hold of a workspace for its policy, the decision kinds `approval`, `conflict` and `policy`; it takes the scheduler, the change service, the implementation and the workspaces as interfaces |
| `internal/health` | the health command after a landing: the step of `verifying`, the incident of a failed run with its repair item, its reverts and the decision kind `main_red`, the start guard `repair`, the health command on a tip a sync brought in; it takes the workspaces, the change, plan, implementation and landing services and the hub client as interfaces |
| `internal/publish` | the push to origin: the step of `publishing`, the result of every sync from origin, the tries of a failed push or sync, the decision kind `origin`; it takes the health and landing services, the workspaces and the hub client as interfaces |
| `internal/note` | notes to a running item: their table, the route and its hand-over of each note to the planner (`AddFinding`, `ReviseWith`) or the implementer (`Rework`), the withdrawal of a landing for a note (`land.Service.Withdraw`), and the reader of the event log that marks a note delivered; it takes the planning, implementation and landing services as interfaces |
| `internal/takeover` | taking an item over: its table, the route, the hold through the scheduler's pause flag, the marker and the landing condition `taken over`, the option `take_over` of five decision kinds, and the give back at the resume; it takes the change service, the implementation, the scheduler and the landing as interfaces |
| `internal/session` | the agent sessions: the start checks `roles` and `sessions`, the helper mode and `UserRunner` that run every command as the session user, `Service` (a session's hub record and token, its clone, `claude -p` or the review, its stream, its bounds, its end reports), recovery at start, the log route and the `sessions` status source |
| `internal/session/sessiontest` | test helper: the helper re-executed from a test binary, a fake `claude`, a scripted reviewer's provider (`Faux`) |
| `internal/sched` | the scheduler: the items' steps, the queue of sessions in their start order under the limits, the failures in a row, the decisions `session_failed` and `session_limit`, the daily count, pausing and its routes, and `HoldItem`, the pause of an item as a function |
| `internal/notify` | runs the `[notify] command` for an event, with its JSON on standard input, in a process group of its own, with a timeout |
| `internal/rule` | a recorded answer written back as a rule: the `rules` table, the fork, the target, the scoped planner session, the hub's diff of its branch, the change, the decision kind `rule` (detached) with its handlers, and landing, verifying and pushing an approved rule through the functions it is given |
| `internal/stats` | the outcome numbers of a workspace (`Compute`) from the items, their threads, the decisions and the session records, and `GET /api/v1/stats` |
| `internal/stats/statsfmt` | the outcome object and its formatting (`Duration`, `Number`, `Lines`), standard library only, for the client and the brief |
| `internal/brief` | the daily brief: `Build` of a period, the daily runner with its `brief_days`, and `GET /api/v1/brief` |
| `internal/forge` | the write-back to an imported issue: the `item.OnChange` hook that records a write, the `forge_writes` table, the passes that send them in order and their tries |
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
   workspace service; the inbox and item routes are mounted. After the
   planning, implementation, landing, health and publishing services, the
   note service and the take-over service are built, with their routes,
   whatever steps a test leaves out; the take-over registers its marker
   after the landing's, its landing condition, its function for a resume,
   and the option `take_over` on the five kinds that declared it. A kind
   that is not declared prints `takeover: take_over: decision kind
   "<kind>" is not declared` and returns 1; any failure after the listen
   closes the listener and the store before it returns.
   `Env.Wire`, when a test sets it, runs here, once everything is wired.
4. Prune the event log and the streams of old sessions, and remove the
   clones (directories holding `.git`) of no registered workspace
   (a failure prints `workspaces: <error>` and the daemon goes on). Record
   the sessions a daemon that died left running as interrupted
   (`session.Service.Recover`; a failure prints `sessions: <error>` and the
   daemon goes on). Run the health command on every tip a sync brought in
   that a stopped daemon left awaiting it (`health.Service.Recover`; a
   failure prints `health: <error>` and the daemon goes on). Hold the item of every take-over a stopped daemon
   left before its hold (`takeover.Service.Recover`; a failure prints
   `takeover: <error>` and the daemon goes on). Hand to the implementer
   the notes no session will carry: those handed to nobody, and those
   handed to the planner while it holds a finding of the person as waiting,
   of every item in `ready`, `implementing` or `reviewing`
   (`note.Service.Recover`; a failure prints `notes: <error>` and the
   daemon goes on). Start the inbox's loop, whose first pass carries out
   the answers a stopped daemon left and writes the reminders that fell
   due, and the hub watch, under the shutdown steps `inbox` and
   `hub watch`. Start the implementation's reader of the event log
   (shutdown step `implementation`), the notes' reader (shutdown step
   `notes`) and the pass that keeps the items'
   forks alive (shutdown step `forks`), the landing's pass (shutdown step
   `landing`), and the tries of the syncs a stopped daemon left counted
   (`publish.Service.ResumeSyncs`; a failure prints `publishing: <error>`),
   whose timers the shutdown step `syncs` stops. Start the rules' passes
   (shutdown step `rules`); make today's brief when its time passed while
   the daemon was stopped and start the brief's runner (shutdown step
   `brief`); record the missing writes of the forge and start its passes
   (shutdown step `forge`). Register the shutdown step `sessions`, which stops the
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

**A session** (`(*session.Service).Run(ctx, Spec)`) is asked with an
item or with a scope (`session.Scope{Workspace, Thread, Key}`), never both
or neither (`a session needs an item or a scope`, before any request). It
gets a UUID, is created on the hub on the item's workspace (archetype,
model, `{"item": N}`), or the scope's (`{"scope": <key>}`), gets a token minted on the item's fork (`git:write`, a reviewer's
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
item's abandon and its move to `done`. A session of a scope works in
`<sessions.dir>/scopes/<key>/clone` with its files in
`<sessions.dir>/scopes/<key>/run/<id>/`, writes its entries to the scope's
thread and is stored with the workspace, the thread and the key and item 0;
`RemoveScope(ctx, key)` removes the scope's directory through the runner. `Recover`, at start, records every
session still `running` as interrupted and reports it to the hub.

**The scheduler** (`internal/sched`) runs a pass once a second and at every
`item.*`, `decision.*` and `session.*` event. A pass calls, each in a
goroutine of its own, the step registered for the state of every item that
is not done or abandoned or being abandoned, is not paused, waits on no
decision, has no answer to one of its decisions that is not carried out
yet (stored and its handler not returned, or held by a pause), whatever
the decision's kind, and has no step running; an
item whose step returned after the pass listed the items is left to the
next pass, which reads it as that step left it. A step asks for a session
with `RunSession`, which waits for its turn. A waiting request starts once
it passes the start checks in order, each asked about the item as it is
then: the hub is available for the worker token (`the hub`), its item is
not `done` or `abandoned` (the request returns `sched.ErrNotStarted`), its
item is not paused (`the resume`), no decision of its item is open
(`the answer to decision <id>`), no answer to a decision of its item
waits to be carried out (`the carrying out of decision <id>`), its workspace is below its daily
limit unless it is a repair (`the daily limit`), every guard allows it
(the guard's reason, `the start guard <name>` for one that gives none,
`the start guard <name> panicked: <value>` for one that panics), a place
is free among `[sessions] max_parallel` (`a free session`). The free
places are counted at the start of a pass; one that becomes free during
it is taken in the next pass, which the session's end wakes. As a request
takes its place, the pause and the abandon of its item are looked at
again. Waiting requests start in the order repairs, `implementing` or
`reviewing` items, `ready` items by the time they became ready, the
requests of a scope in the order asked, then the rest by creation. A
request of a scope is held only while the hub is unavailable, its
workspace is paused or at its daily limit, and for a free place: it asks
no guard, counts no failure and opens neither `session_failed` nor
`session_limit`; its tokens count toward its workspace's day. `Waiting(item)` gives the reason, which the item service
reads for the item object's `waits_for` (`item.Service.RegisterWaits`).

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
the loops of the later packages (`rules`, `brief` and `forge` among them),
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

## Notes and taking over

A note (`internal/note`, ADR 11) is stored and handed, as a finding of the
person, to the package whose session is next, which keeps it for that
session across failed sessions and restarts: `plan.Service.AddFinding` for
an item in `new` or `planning`, `plan.Service.ReviseWith` (Revise with the
reason `superseded by a note` for the decisions it closes) for one in
`awaiting_approval`, `impl.Service.ReworkUnlessLanding` with the finding
`note-<id>` for one in `ready`, `implementing` or `reviewing`, and
`impl.Service.Rework` after `land.Service.Withdraw` for one in `landing`.
`ReworkUnlessLanding` refuses an item that is landing with
`impl.ErrLanding`, also one the review moved to `landing` after it was
read (its move is `item.Service.TransitionFrom`, from the state read), and
removes the findings it stored; the note service then withdraws the
landing and reworks the note as for an item read in `landing`. A note of a
`spec` item before it is ready waits, handed to nobody. The notes no
session will carry, those handed to nobody and those handed to the planner
while `plan.Service.PendingFindings` is above 0 once planning is over, are
handed to `ReworkUnlessLanding` in id order (`handOver`) for an item in
`ready`, `implementing` or `reviewing`: by an `OnChange` hook at `ready`,
by the reader of the event log at each `item.updated` of the item, and at
the start; the implementer skips a finding it holds, so a repeat is safe. The planning does not end while a finding of the
person waits, and runs one more revision for it; the first implementation
is given the waiting findings of the person in its input `notes` (the
prompt line `Findings of the person, each of which must be followed:
{input:notes}`), and its accept moves them to the history with the reply
`given with the first implementation`. A hand-over that fails removes the
note. A close of decisions that fails after the hand-over is kept with the
note (`notes.closes`, bounded by the newest decision of the thread at the
note's keep) and tried again at each `item.updated` of the item and at the
start (`closeLeft`). `ReviseWith` and the part of the `awaiting_approval` step that asks
again run under a lock of the item in the planning service, so that a
plan being sent back is not asked about in between; the note service's
lock of the item is taken before it, never after, and an approval's move
to `ready`, which runs the note's hook, happens outside it.

A note is delivered when a completed session was given it, which the
note service's reader of the event log finds out: at a completed
implementer `session.ended`, the notes whose `note-<id>` is in
`impl.Service.History`; for the planner, whose findings are settled only
after its `session.ended` is logged, each completed planner session is
recorded as the carrier of the item's pending planner notes, and they are
marked delivered to it at the first `session.ended` or `item.updated` of
the item at which `plan.Service.PendingFindings` answers 0.

A take-over (`internal/takeover`, ADR 11) is a row of `takeovers` with the
version read from the hub, and the item's own pause flag, set with
`Scheduler.HoldItem` also while the workspace's flag holds the item; the
row is written in the transaction that sets the flag, under the
scheduler's lock of a pause and a resume, so that a resume racing the
take-over gives back either nothing or the whole take-over. The
pause ends the session, starts none and keeps the item from landing, and
`item resume` is the one command that gives it back; while the item's
workspace is paused, the item's resume clears its own flag and the
give-back runs at the workspace's resume, which lets the item go. The marker and the
landing condition `taken over` read the table alone. The give back is a
function registered with `Scheduler.OnResume`, which runs under the
pause lock, so its read of the version waits for the hub 5 seconds at most
(`takeover.DefaultGiveBackTimeout`) and a version not read in time is none;
it starts nothing, since
the implementation's step gates a current version with no gate verdict and
the review's and the landing's steps move the item to `implementing` for
one. A close of the five kinds' decisions that fails at a take-over by
the command is written to the log, and the take-over is answered all the
same. The option `take_over` is registered with the inbox's plain
`OnAnswer`, so it takes effect at once for a paused item; the scheduler
settles an answer to its own kinds that another package's handler carried
out.

## Planning

A `defect` or a `change_request` is carried by a spec package that a
planner session writes, a reviewer reads and the person approves.
`internal/plan` drives it with three step functions registered with the
scheduler; each does one thing per call and returns, and the scheduler
calls it again. Everything a plan holds is one row of the store, written in
one transaction with the thread entry that belongs to it, so a daemon that
stops between two calls goes on from the stored phase: no second fork,
change, package number, split part or decision is made.

**`new`** (`StepNew`). An imported package (`spec`) moves to `ready`
(`imported package`). A `defect` or `change_request` moves to `planning`
(`planning started`), whether or not the hub is reachable, unless it was
made from another item (source type `item`): that one stays `new` until
`POST /api/v1/items/{number}/plan` asks for its plan.

**`planning`** (`StepPlanning`). While the hub is not available to the
worker token it does nothing. Otherwise it ensures the item's fork, gives
the item its package number and acts on the plan's phase:

| Phase | What the step does |
|---|---|
| `draft` | takes a package the item's branch already holds under its number, or asks for the planner: role `planner`, step name `plan`, the branch `item-<N>`, the input `text` (the item's text; for an issue `# <title>`, the body, and each comment under `## Comment by <author>`), the prompt `/af-spec {input:text} --unattended --number <NN> --no-activate --result {result}`, with ` --defect` for a defect |
| `review` | asks for the reviewer: role `reviewer`, step name `plan_review`, the accepted head as the commit; its prompt holds the item's text, the package's directory, the verdict object and every finding since the rounds were last counted from zero, with its id, its text and the planner's reply or `no reply` |
| `revise` | takes a draft of the package that the branch holds beyond the accepted head and that differs from the kept text, as the result of a revision that was not stored, with no reply; otherwise asks for the planner again with the input `findings` and the prompt `/af-spec <package directory> --unattended --findings {input:findings} --no-activate --result {result}`, after it returned a package the branch holds as anything but a draft (a re-opened plan's, activated and implemented) to the accepted text: the package's directory as it was at the accepted head, committed as `chore: return package <name> to draft` by nightshift and pushed, every other file of the branch left as it is |
| `ended` | moves the item to `awaiting_approval` (`plan ready for approval`) when its plan needs an approval or the reviewer objected to the end; otherwise activates the package, writes `plan approved at creation: <change URL>` and moves it to `ready` (`plan approved at creation`) with no decision |

A session that failed, was interrupted or was not started leaves the plan
as it was; the scheduler counts the failure for the step name, and asks the
person after the second in a row. A review that completed without a
verdict the plan can act on (none, one that is neither `agree` nor
`object`, or an objection that names no finding) is a review that did not
complete: no round is counted, the thread gets `plan_review_unusable`, and
the next call has the package reviewed again. A plan in `revise` with
nothing to answer goes back to `review`.

**The package number** (`Number`) is given once and kept: one above the
greater of the highest numeric prefix among the directories under `.specs/`
and `.specs/archive/` at the tip of the default branch, whether or not they
load, and the highest number held by another item of the workspace that is
neither `done` nor `abandoned`. It is taken under one lock per workspace
and stored in the transaction that read the others; it has two digits,
three from 100 on.

**The acceptance** is the session's `Accept` function, so a refused result
is a failed session with the refusal as its reason. In order: the result
file's `outcome` is `written` (`planner: result has no outcome`, `planner:
<outcome>: <reason>`); the fork has the branch (`branch item-<N> is not on
the fork`); the branch's head holds a directory under `.specs` with the
number, compared as a number (`no package <NN> on the branch`); it loads
(`package <NN> does not load: <error>`); its validation has no error
(`package <NN> does not validate: <check>: <message>`, the first; warnings
do not refuse). After a completed session one transaction records the
package's directory, the head and the phase `review`, keeps the text and
writes `plan_written`; then each `remaining_scopes` entry of the result
whose name the plan does not hold becomes a linked item of the item's kind
(`CreateLinked`), which stays `new`, and the item's change is opened as a
draft with the item's title, the `## Intent` section of the package's
`prd.md` and the planner's session, whose id the plan keeps until the
change is opened. Where one of the last two fails, the next call does what
is left. A scope without a name is named by its place in the list
(`part-<n>`); one with neither a text nor a summary makes no item, and the
thread gets `plan_part_dropped`. Before an item is created for a part, a
child of the item that was made from the part's text and that no part
holds is taken as the part's: it is what a daemon that stopped between the
item's creation and the plan's record left.

**nightshift's own clone.** The package is read in
`<clones_dir>/<fork slug>.plan`, brought to the branch's head with
`gitclone.Sync`, never in the session's clone: what counts is what the hub
holds. git is given a token minted for the one fetch, and for the push of
an activation a token minted for that push ([ADR 05](adr/05-fetch-the-workspaces-clones-with-a-token-minted-for-each-fetch.md)).
The clone does not outlive a start of the daemon, which removes the clones
of no registered workspace; the next use clones it again. The fork a clone
was made of is stored, so that the clone of a fork `Forget` dropped is
removed when the item's next fork is used, and at the item's end
([ADR 06](adr/06-activate-the-package-that-was-accepted-and-keep-what-a-stop-would-lose.md)).

**The kept text** (`Kept`) is every regular file of the package's directory
at each accepted head, in the store, so that a later package can restore a
fork that expired. All of an item's kept texts and its clone are removed
when the item becomes `done` or `abandoned`.

**The rounds.** A round is one review and, when the reviewer objects, the
revision that answers it. The reviewer's findings get the ids `r<round>.<n>`,
the person's `p<n>`. The findings file of a revision is a JSON array: the
last review's findings as `{"id", "source": "review", "text",
"criterion"?}`, then the person's pending findings as `{"id", "source":
"person", "text"}`. The planner's `replies` are stored with the findings of
their ids, the person's too; a finding without one shows `no reply`. The
plan holds the last objecting review's findings (`Plan.Findings`), which
the decision shows, and the history of all of them since the rounds were
last counted from zero (`Plan.History`): the reviewer's of every round and
the person's a revision carried, which the next reviewer is shown. On `agree` planning
ends, unless a finding of the person is pending, which starts one more
revision, carrying the person's findings alone, and review. After the third
objection in a row (`Config.Rounds`, default 3) the planner still revises
and replies, and no fourth review runs: planning ends as objected.
`AddFinding(ctx, item, text)` stores a finding of the person for the next
revision of a `defect` or `change_request` that is `new`, `planning` or
`awaiting_approval` (`ErrInvalid` for an empty text, `ErrNotPlanning`
otherwise); it interrupts no session.

**`awaiting_approval`** (`StepAwaiting`). While the hub is not available it
does nothing. With no decision open it opens the decision `plan`
([api.md](api.md#the-kind-plan)), asking the hub which rules the tasks'
`touches` would select (`POST …/policy/evaluate`, the first 2,000, none
starting with `/`); when that request fails nothing is opened and a later
call tries again. The handlers of the three options only store the answer
with the plan, once; the step carries it out, which is why an answer to a
paused item's decision takes effect at the resume. A plan that records no
decision takes the answer of a plan decision newer than every one it has
settled: a daemon that stopped after it opened the decision and before the
plan recorded it left that one. Before `approve` and
`revise`, not before `abandon`, it calls the functions registered with
`RegisterPrepare(name, fn)` in order; while one returns an error the step
returns `prepare <name>: <error>` and the answer waits. The approval is
carried out on the plan as it is after them: `TakeRestored(ctx, item)`
makes the head of the item's branch the accepted head when the package's
directory there holds the kept files byte for byte, and changes nothing
for any other branch.

- `approve`: the activation, the entry `plan_approved` (`package <NN_name>
  activated`) and the move to `ready` (`plan approved`).
- `revise` (`Revise(ctx, item, comment)`): the comment becomes a pending
  finding of the person, the rounds are counted from zero and the history
  of the findings is dropped, the phase is `revise`, and the item moves to
  `planning` (`plan sent back`). Called by another part of nightshift,
  `Revise` first closes the item's open plan decisions, and changes
  nothing with `ErrAnswered` while the person's answer to the plan's
  decision is not carried out yet. `ErrNotAwaiting` for an item in another
  state, `ErrInvalid` for an empty comment.
- `abandon`: `(*item.Service).Abandon(ctx, item, "plan abandoned")`, whose
  hook `change` abandons the change on the hub with that reason.

**The activation** brings the clone to the branch's head and, when that is
the commit the package was accepted at and the package there is a `draft`,
runs `<nightshiftd> activate-package <package
directory>` in it through `command.Runner`, as the session user, commits
the package's directory as `chore: activate package <NN_name>` with the
author and committer `nightshift <nightshift@localhost>`, and pushes the
commit to `item-<N>` of the fork. A package that is `active` already, on
the activation's own commit on top of the accepted head whatever was
committed outside the package's directory since, is left alone, so an
answer carried out twice leaves one commit. When the command exits with 1,
the spec tool's refusal, or the branch is at any other commit than those
([ADR 06](adr/06-activate-the-package-that-was-accepted-and-keep-what-a-stop-would-lose.md)),
nothing is pushed: the thread gets `activation_failed`, once for a failure
recorded before a stop, the item is (or stays) `awaiting_approval`, and a
new `plan` decision opens with the entry `activation failed` and `revise`
recommended. A command that timed out or exited with another code, a push
or a hub request that fails opens nothing: the step returns the error and
the next call carries the answer out again.

**`Reopen(ctx, item, reason, extra)`** returns an item whose approved plan
did not hold (a later package: a revert) to `awaiting_approval` with the
reason, from a state the transition table allows, and has a `plan` decision
opened that shows the first one's evidence, from the kept text, followed by
`extra`, with `revise` recommended, also for a plan that needed no
approval. `ErrNotFound` for an item with no kept package; the item
service's error for a state that does not allow the move, with the plan
unchanged. A `revise` of the re-opened plan is revised by its planner from
the draft that was approved, which the step of `revise` puts back on the
branch first; the approval of the revision activates it as a first
package is.

**The fork and the change** (`internal/change`). `EnsureFork` creates the
task fork `i<N>` of the workspace (slug `<workspace>--i<N>`) with
`auto_change` off and the hub's default lifetime, and stores it with the
branch name `item-<N>`; `OpenDraft` opens the item's one change from that
branch as a draft. A fork or a change the hub says exists already (`409
conflict`, `409 change_exists`) is taken as the item's: it is what a daemon
that died between the hub's answer and its own store finds. `Forget` drops
the stored fork and change and keeps the generation, so that the next
`EnsureFork` creates `i<N>-<g>`, `g` from 2. While the hub is not available
they return `change.ErrHubUnavailable` and send nothing. The thread entries
are `fork_created`, `change_opened` and `change_abandoned`; the last is not
written for a change the hub holds closed already (`409 change_closed`),
which may have landed. None of the
planning entries marks the thread unread, the decision's opening does.

## Implementation and review

`internal/impl` takes a `ready` item to a gated version of its change and
`internal/review` takes a gated version to `landing`. Both are built in
`wireImplementation` (`internal/daemon/run.go`) after planning; their
decision kinds and handlers are registered at every start, and their steps,
the start guard, the prepare function and the fork pass unless a test
starts the daemon with `Env.NoImplSteps`.

**What a step does is decided from the hub's change, the package at its
head and the store, never from where the last call stopped.** A restart, a
resume, a restored fork and a version a person pushed therefore need no
case of their own. The step of `ready` and `implementing`
(`(*impl.Service).Step`) does the first of these that applies, and then
the next, until a session ended otherwise than `completed`, a decision of
the item is open, an error occurred or the item left `implementing`:

1. restore the item's fork when the hub no longer has it (`RestoreFork`);
2. send a check report the hub has not taken, and do what follows its
   verdict (`SendReports`); then set a change that is still a draft open,
   and read the overlaps of a gated version the hub could not be read for
   after its gate;
3. start the implementer with `/af-impl <package directory> --unattended
   --no-merge --result {result}` when the item has no change, or the
   package at the change's head has an open task (a package that does not
   load there counts as unfinished);
4. start a rework, `/af-impl <package directory> --unattended --rework
   {input:findings} --result {result}`, when findings wait;
5. evaluate the change's current version when it is not evaluated;
6. run the gate when the version has no gate verdict;
7. move the item to `reviewing` when the gate passed on the current
   version.

Before any of it the step carries out the answers that were kept while
the item was paused and that its resume left (`CarryOutKept`, see
Answers).

A `ready` item first gets its fork (`change.Service.EnsureFork`) and its
draft change set open; it moves to `implementing` when the event
`session.started` of its implementer is read from the event log, or by the
step itself once that session completed.

**The start guard `dependency`** (`DependencyGuard`) refuses a `ready` item
with `package <NN> on <default branch>` while a package its `tasks.json`
names under `dependencies` is not finished at the head of the workspace's
default branch: no directory `<NN>_*` under `.specs`, one that does not
load, or one `afspec`'s `IsFinished` denies. The default branch is read
through the hub (`scm/tree`, `scm/file`) at most once in 30 seconds per
workspace. An item that is not `ready`, or whose package is not known,
is allowed.

**Acceptance.** A session is believed as far as the hub confirms it
(`session.Spec.Accept`): the change has a version greater than at the
session's start, and for a `--no-merge` session the package read from the
hub at that version's head (`LoadPackage`) has no open task. The refusals
are the failed session's reason: `no new version`, `tasks still open`,
`package does not load: <reason>`. The result file's `outcome` is never
read. An imported package's item has no change before the first push; the
accept function opens it (`OpenDraft`, then open) from the `## Intent` of
the package's `prd.md`. Each entry of an accepted result's `open_items`
becomes a linked `defect` item (`HandleResult`), once per title. The
accept function keeps the result document with the item
(`impl_items.accepted_result`; a rework's in the transaction that moves
its findings to the history), and the step forgets it once the items are
made: a daemon that stopped between the two makes them first of all at
the item's next step
([ADR 07](adr/07-decide-an-items-next-step-from-the-hub-and-the-store.md)).

**Findings and rework.** `Rework(ctx, item, findings)` stores findings
(`gate`, `review`, `person`, `health`, `conflict`; a person's is binding)
after those waiting, gives each without an id the next `f<n>` of the item,
skips an id the item already has, moves a `reviewing` or `landing` item to
`implementing` and wakes the scheduler. A call that stores nothing and
none of whose findings still waits moves nothing and wakes no one. The
findings wait until a rework
that was given them is accepted; then they are the item's history, each
with its reply. Replies are written to the thread (`reply`) from every
rework's result file, also from one that is not accepted; `replies` that
are no list are none.

**Evaluation.** For a version not yet evaluated the change is read with
`include=overlaps`. A requirement that blocks opens one `blocked` decision
per version and no gate runs; otherwise the files outside the plan are
stored (`OutsidePlan`) and noted (`outside_plan`; where the hub listed
only the first files of the version, the entry ends with `(the hub listed
the first <n> files)`). A file is inside the
plan when a `touches` entry equals its path or names a directory above it,
compared by whole path segments, or when it lies in the package's own
directory.

**The gate.** The clone `<sessions.dir>/items/<N>/gate` is brought to the
version's head with `gitclone.Sync` and a token minted for that fetch
(ADR 05, ADR 07). `gate.Run` runs `speca <package directory> --gate full
--timeout <gate.timeout>` there with `sh -c` through the daemon's
`command.Runner`, so as the session user, with `XDG_STATE_HOME` naming an
empty directory made for the run, so that no pass recorded by a session is
reused. The verdict is read from `speca`'s standard output through a pipe,
never from a file, which the gated linter and tests could replace
(ADR 08). Everything but the verdict `pass` is a failure: `fail`,
`not_run`, an exit code other than 0, output that is not one JSON object
with a verdict within 1 MiB, and a run past twice the
timeout plus one minute. The verdict is stored with the version before
anything is reported.

**Check reports.** `ReportCheck(ctx, item, name, status, summary)` stores
the report, sends it for the change's current version, writes the `check`
entry once the hub took it, and then calls the follower registered for the
check's name (`OnReported`); a report the hub did not take stays stored
and is sent first at the item's next step, so gate and reviewer each run
once per version. A report the hub refuses with a 4xx other than `401`,
`403`, `408` and `429`, as a draft change it refuses to set open, is not
tried at every step: the step opens a `session_failed` decision with the
hub's error and returns nil, and the call is made again on the answer
`retry` (ADR 07). `ReportCheckOn(ctx, item, change, version, …)` does the
same for a named version and refuses with `impl.ErrStale`, storing and
sending nothing, when that is not the change's current version any more.
After `nightshift-gate` `passed` the count of failed
gates in a row is zero and the item moves to `reviewing`; after `failed`
one finding of the source `gate` is stored (`gate-<change>-<version>`), the
first failure in a row is given to `Scheduler.RecordFailure` and the
second opens `session_failed` (`OpenSessionFailed`); a version is counted
once, before the scheduler is told, so a follower repeated after a restart
neither counts nor tells it again. After every gate each overlapping
change the hub reports is noted once (`overlap`); the overlaps of a gated
version are read once, at a later step when the hub did not answer then.

**Review.** The step of `reviewing` (`(*review.Service).Step`) restores the
fork, sends pending reports, and moves an item whose current version has
no passed gate back to `implementing` (`version <v> is not gated`).
Otherwise it asks for a reviewer session at the version's head (`Commit`,
no branch) whose prompt holds the package's directory, the version's
files, the version's diff as the hub answers it (the first 400,000
characters, then `diff cut: <n> characters left out`), the gate's summary
and every earlier review finding with its reply. An objection with a
finding without a text fails the session (`finding has no text`), and so
does one whose finding names neither a file with a line nor a criterion
(`finding names no file and line and no criterion`). A verdict is reported
for the version it was reached on (`ReportCheckOn`); when that is not the
current one any more nothing is reported, and the next step sends the
newer version to its gate. `agree` reports
`nightshift-review` `passed` (`reviewer agrees`) and moves the item to
`landing`; `object` reports `failed` and sends the findings back through
`Rework`, and from the third objection since the last `agree` on opens
`review_disagreement` instead. The answer `side_with_implementer` passes
the review of the version the decision was opened for; when the change's
current version is another one, or has no passed gate, it reports nothing
and moves the item to `implementing` (`version <v> is not gated`). The
hub's approvals route is never called.

**Answers.** Both kinds register their handlers through
`(*impl.Service).OnAnswer(kind, option, fn)`: for a paused item the answer
is kept (`impl_held_answers`) and carried out at the resume
(`Scheduler.OnResume`), in the order of the answers. An answer the resume
left, because its handler failed, because it was kept only after the
resume had read, or because the daemon stopped before the resume, is
carried out at the start of the item's next step (`CarryOutKept`, called
by the steps of `ready`, `implementing` and `reviewing`); each is removed
only once its handler returned nil.

**Forks.** `KeepForks` sets the lifetime `7d` of the fork of every item
that has one, is neither `done` nor `abandoned` and waits on no decision,
at the start and every 6 hours. A fork that expired while its item waited
is noticed by `GET /api/v1/workspaces/{fork}` answering `404`, when a
decision of the item is answered (`decision.answered`, any option but
`abandon`), before an answer to a `plan` decision is carried out (the
prepare function `fork`) and at the start of every step. `RestoreFork`
then makes a new fork (`change.Service.Forget`, `EnsureFork`), creates the
item's branch at the head of the earlier change's last version, which the
hub keeps under `refs/parley/changes/<number>/<version>`, opens a new
change with the earlier one's title and intent, writes `fork_restored`,
and moves a `reviewing` or `landing` item to `implementing`; the new
change has no verdict, so gate and review run again. For an item in
`awaiting_approval` the branch is one commit of the package text planning
kept (`plan.Service.Kept`, every file), and the plan is accepted at that
commit from then on (`plan.Service.TakeRestored`, ADR 06), so that an
approval activates the package on the new fork. Each finished step of a restore is
recorded (`impl_restores`), so one that failed part-way goes on from
there.

## Landing

`internal/land` takes a `landing` item to `verifying`. It is built in
`wireLanding` (`internal/daemon/run.go`) after the implementation, over the
hub client, the item service, the inbox, the workspaces, the scheduler, the
change service and `*impl.Service`, which it takes as interfaces so that
its tests stub them. Its markers and its decision kinds are registered at
every start; its step, its `OnPause` function and its pass (the shutdown
step `landing`) unless a test starts the daemon with `Env.NoLandSteps`.

**The step** (`(*land.Service).Step`) first carries out the answers kept
while the item was paused (`CarryOutKept`). An item for which a land
request was recorded as sent and not answered (the daemon stopped, or the
item was paused, while the hub answered) has its change read before
anything else: the hub, not the store, says whether it landed. A land that
failed is not asked again before the retry interval. Then the conditions
that need no hub (the pause, the conditions registered with
`AddCondition`, the workspace's state) are read from the store, so that an
item that waits in a `red` or `held` workspace costs no request. Then,
under a lock per workspace held from here to the hub's final answer, the
step calls `RestoreFork`, reads the change with `include=checks`, and
evaluates the policy (`policy.Read`, `policy.Missing`) and the sync
(`hub.Client.Sync`, the result of the answer's `default_branch`, handed to
the function registered with `OnSyncResult`, `publish.Service.HandleSync`). An error
of the hub while the change or the policy is read, and a sync that does
not pass, make the item, or the workspace, wait 1 minute. Once every
condition holds, it reports `nightshift-release` through
`(*impl.Service).ReportCheck`, records the land as sent, and calls
`LandChange`. The step lands nothing while an answer to the item's
`approval` or `conflict` decision is not carried out yet (ADR 09), which
the scheduler's hold of an item with an answer not carried out covers as
well.

**`LandChange`** sends `POST …/changes/{number}/land?wait=30` with the
worker token and the body `{"expected_version"}`, plus `session_id` when it
has one, and sends it once more without `session_id` when the hub answers
`400 unknown_session`. A `202` or a `409 land_in_progress` is followed by
reading the attempt (`GET …/lands/{id}`) every 2 seconds for at most 10
minutes. The answer becomes an `Outcome` whose `Kind` is `landed`,
`pending_approval`, `pending`, `blocked`, `conflict`, `version_mismatch` or
`failed`. It checks no condition and touches no item, so a later package
can land a change of its own with it.

**The answers.** `landed` stores the commit and moves the item to
`verifying`; `version_mismatch` moves it to `implementing`;
`pending_approval` opens the `approval` decision (`OpenApproval`); a
`blocked` answer with a blocking rule calls `(*impl.Service).OpenBlocked`;
a conflict calls `Rework` with the report as one finding of the source
`conflict` the first time in a row, and opens the `conflict` decision the
second (ADR 09). Every other answer is a failure: its reason is stored, the
land is asked again after the retry interval, and the sixth in a row opens
`session_failed` through `OpenSessionFailed(ctx, item, "land", failures)`.
The handlers of `approval` and `conflict` are registered through
`(*impl.Service).OnAnswer`, so a paused item's answers wait for its resume;
those of `policy`, which is no item's, through the inbox's `OnAnswer`, and
run at once. A verdict goes to the hub with the approver token alone
(`hub.Client.Verdict`).

**The release check.** `Pass`, every 5 seconds, and the `OnPause` function,
at once, report `nightshift-release` `failed` with the condition's name for
every `landing` item whose release is stored as `passed` and whose change
has not landed, or as `reporting`. The status is stored per version, so
it is reported once for as long as the condition does not hold, and
`passed` again before the next land. A lock per item covers reading the
stored status, the report and storing its result, for the step, `Pass`,
the pause function and `Withdraw` alike; the status is stored as
`reporting` before a report and its result after it, whatever the step's
context, so the store and the hub cannot hold two statuses for one
version.

**The policy hold.** A policy that lacks the three checks opens the
`policy` decision on the workspace's thread before it sets the workspace
`held` (a workspace held with no decision open would never be looked at
again), writes the entry `workspace_state` and notifies `workspace_held`.
A `red` workspace is not set `held`: `red` is the health check's. `adopt`
and `recheck` settle the state under one lock of the service, apart from
the landing lock, so a handler never waits for a landing.

## Verifying and publishing

`internal/health` takes a `verifying` item to `publishing`, and
`internal/publish` a `publishing` item to `done`. Both are built after the
landing, in `wireHealth` and `wirePublishing` (`internal/daemon/run.go`),
over interfaces of their own that the daemon fills with the workspaces, the
item service, the inbox, the change, plan, implementation, landing and
session services, the hub client, the notifier and the scheduler. Their
decision kinds, the start guard `repair`, the function the landing hands
the approvals of reverting changes to (owner `revert`) and the function it
hands every sync's result to (`OnSyncResult(publish.HandleSync)`) are
registered at every start; the steps of `verifying` and `publishing` unless
a test starts the daemon with `Env.NoPublishSteps` (ADR 10).

**The step of `verifying`** (`(*health.Service).VerifyStep`) runs under a
lock per workspace. For an item of a `green` workspace with no open
incident it reads the item's change (`change.Service.Get`, then
`hub.Client.Change` for `landed.sha`) and runs
`workspace.Service.RunHealth(slug, commit, 200)`. Exit code 0 within the
health timeout writes `health`, with the pass recorded in `health_passes` in
the same transaction, and moves the item to `publishing`; a step called
again after a move that failed finds the pass and only moves it. Any other
exit code, or the timeout, stores an **incident** in the phase `repairing`
with the commit and the last 200 lines, with the entry `health_failed`, in
one transaction, then sets the workspace `red` and runs the notification
command once with `workspace_red`. A change that cannot be read or has not
landed, and a health command that could not be run, decide nothing: the
step returns the error and is called again. A workspace has one open
incident at most (`health_incidents_open`). While one is open, every other
`verifying` item of the workspace waits, and is verified on the hub's
`head_sha` once the workspace is `green` again; an item of a `held`
workspace is left as it is.

**The repair.** An incident in `repairing` gets one repair item: a linked
`defect` of the failed item (`item.CreateLinked`), stored with the incident
before anything is asked of it, then `impl.UsePackageOf(repair, item)`,
`SetClass(repair, sched.ClassRepair)`, `land.SetRepair(repair, true)`, the
move `new -> ready`, `Rework` with one finding of the source `health` (id
`health-<incident>`, the output as `Output`) and the unread entry `repair`,
each recorded with the incident (`repair_done`) when it succeeded, so that a
step called again asks only for what is missing. `Rework` refuses an item in
`new`, so the start guard `repair` holds the repair item's sessions until its
finding is recorded (ADR 10). From there the implementation, the gate, the
review and the landing drive the repair item as any item; the repair mark
lets it land in the `red` workspace and its class exempts it from the daily
limit. The failed item's step ends the repair when the repair item waits on
a decision other than an `approval`, or is abandoned: it stores the reason
(`session failed twice`, `review disagreement`, `repair stopped: <kind>`,
`repair abandoned`), closes the decision with `repair ended; the landing is
reverted`, abandons the repair item and moves the incident to `reverting`.
The repair item's own step in `verifying` runs the health command on the
commit its change landed as: a pass writes `health` and `workspace_green`
to the failed item's thread with the pass and the record that the branch is
healthy again (`repair_done`: `green`) in one transaction, then sets the
workspace `green`, removes the repair mark, moves both items to
`publishing` and closes the incident. From that record on no step sets the
workspace `red` for the incident, either item's step finishes it, and any
other step of the workspace, or a tip's health run, closes it once both
items have left `verifying`; a failure
moves the incident to `reverting` with `health command exited <N>` or
`health command timed out`.

**The revert.** In `reverting`, either step plans the reverting changes
once, the repair's change first where it landed, then the item's, with the
unread entry `revert`. Per change, in order, it asks `hub.Client.Revert`
(`409 already_reverted` is taken as the change `reverted_by` names), reports
`nightshift-gate`, `nightshift-review` and `nightshift-release` `passed` on
version 1 with the summary `revert after failed health command on <commit>`
(the commit the incident failed on: the item's landed commit, or the head it
was verified on after it waited),
and asks `land.Service.LandChange`, each stage stored before the next. A
land `pending_approval` opens an `approval` decision for the owner `revert`
(`OpenApproval`), marked urgent (`inbox.SetUrgent`); `approve` asks the same
land again. Once every reverting change has landed the health command runs
on the last one's commit. A pass writes `health` and `workspace_green` with
the same record, then sets the workspace `green`, removes the repair mark,
moves a `verifying`
repair item to `awaiting_approval` and abandons it, and calls
`plan.Reopen(item, "reverted after failed health command", …)` with the
evidence `health command output` and `failed on`; for an imported package
(`plan.ErrNotFound`) the item is moved to `awaiting_approval` with an unread
`revert` entry instead. The incident is then closed.

**`main_red`.** A failed health command after the reverts, a revert the hub
refuses, a land answered with anything but `landed` and `pending_approval`,
or an approval answered `reject` or `abandon` moves the incident to
`main_red` and opens one `main_red` decision on the item's thread. Its
answer `resume` (`(*health.Service).Resume`) runs the health command on the
hub's `head_sha`: a pass sets the workspace `green`, closes the incident and
reopens the item's plan where its change's revert landed, or moves it to
`publishing` where it did not; a failure opens a new `main_red` decision.

**The tip.** A sync that fast-forwards the default branch marks the new tip
as pending (`health_tips`) and `VerifyTip` runs the health command on it
before the caller goes on. A failure stores an incident without an item in
`main_red`, sets the workspace `red`, notifies `workspace_red` without an
item and opens `main_red` on the workspace's thread; nothing is repaired or
reverted. A pending tip is run again by `Recover` at the start and by the
next sync that brings nothing in.

**The step of `publishing`** (`(*publish.Service).PublishStep`) sends
nothing while the workspace is `red` or `held`, an item of it is
`verifying`, a tip is pending, the hub is not available to the worker token,
the next try's time has not come, or the head of the default branch
(`head_sha` of `hub.Client.Workspace`, read last before the push) is not a
commit the health command passed on (`health.Service.Verified`, from
`health_passes`: an item's verified commit, a repair's or the last revert's
landed commit, a tip, the head of a `resume`); such an item stays
`publishing`, with nothing counted, until a health run passes on the head.
A head no item of the workspace is `landing` was moved by a land nightshift
did not ask for, which no step of `verifying` runs on: the step runs the
health command on it through `health.Service.VerifyTip`, which on a failure
makes the workspace `red` with a `main_red` decision.
Otherwise, under a lock per workspace, it reads the change's landed commit
and the tokens of the item and of the repair items of its incidents
(`session.Service.ItemTokens`, `health.Service.RepairsOf`) and asks
`hub.Client.Push` for the default branch. `pushed` or `up_to_date` writes
`push` and the unread `published`, recorded in `publish_items` in the same
transaction, and then moves the item to `done`; a step called again after a
stop before the move only moves it. `409 non_fast_forward` runs one sync
and, when its result lets work go on and the head is still verified, one
more push; an error of that sync that is not its result (the store, the hub
not asked) is the step's error. `origin_unreachable`,
`upstream_error` and `origin_timeout` are tried again after the retry
interval (1 minute), 5 further times, and the sixth in a row is a refusal.
Every other error answer is a refusal: the workspace is **held**, an
`origin` decision opened on the item's thread first, then the state set and
`workspace_held` notified, once while that decision is open. A push the hub
could not be asked for counts nothing.

**Syncs.** `HandleSync` is given every sync before a landing and the
service's own (`Sync`, through `land.Service.SyncOrigin`). `up_to_date`,
`ahead` and `created` let the caller go on; `fast_forward` calls
`VerifyTip`; `diverged` holds the workspace with an `origin` decision on its
thread and returns an error. A failed sync (an error answer, `reset`,
`name_conflict`, the default branch not reported) returns an error and,
when no try is pending, starts a timer that syncs again after the retry
interval; the sixth failure in a row holds the workspace. The counts and the
next try's time are in the store, the timers come from `Config.AfterFunc`
and stop at the shutdown step `syncs`. A try writes its error to the
daemon's standard error (`Config.Logger`), and one whose error is not the
sync's result, a count the store did not keep among them, starts the next
try after the interval.

**`origin`.** The answer `retry` (`(*publish.Service).Retry`) ends the
pending tries, syncs once and judges its result without the tries. After a
sync that passed it pushes once under the step's conditions: not while the
workspace is `red` or an item of it is `verifying`, and only for a head the
health command passed on, which it runs on a head no item is `landing` as the
step does. A push origin takes writes `push` to the
decision's thread; then a `held` workspace is set `green` with
`workspace_green`, the counts end and the scheduler is woken, so that every
`publishing` item of the workspace is pushed by its step. When the
conditions do not hold no push is sent and the same follows without `push`,
the push left to the step; a `red` workspace stays `red`, without
`workspace_green` and without a new `origin` decision, since its `main_red`
decision holds it. A failed sync, a diverged origin, a tip that fails the
health command or a push answered with an error opens a new `origin`
decision on the same thread, with no notification.

**Answers.** An answer to `main_red` or `origin` is recorded as carried out
(`health_answers`, `publish_answers`) in the transaction of its effect's
last write, so that a handler called again changes nothing. The answer for a
paused item is kept there and carried out by the function each package
registers with `Scheduler.OnResume`.

## Rules, the brief and the forge

**Rules.** The rule service (`internal/rule`) follows the event log for
`decision.answered` and, at its start, pages the answered decisions: an
answer with `record` of a kind other than `rule`, of a thread with a
workspace, stores one rule per decision in `rules`. A pass, once a second
and at each `decision.*` and `session.*` event, handles each rule that is
not `published`, `discarded` or `failed`, nor `landed` and handed over,
one call at a time per rule; a rule whose handling returned an error is
logged and left out of the passes for the retry interval (`Config.Retry`,
30 seconds, on the injected clock), so that an error the hub gives for
good is asked and logged at most that often. The service subscribes to the
log at its creation; `Run`'s follower closes the subscription when it
returns, and `Close`, which `open` calls when a later step fails, for a
service that never runs. It drops the rules of a removed workspace (`RemoveWorkspace`, registered with
`workspace.Service.OnRemoved`), removing their scopes' directories:

- `writing`: create the fork `<slug>--rule-<id>` (`CreateFork`, `409
  conflict` taken as there), choose the target once (`Tree` of `docs/adr`,
  else `File` of `.specs/steering.md`), and ask the scheduler for a planner
  session of the scope `rule-<id>`. When it completed, the hub's `Diff` of
  its branch against the fork's default branch is judged against the
  target; an allowed change opens the change (`OpenChange`) and a `rule`
  decision and makes the rule `proposed`, a refused one or a failed
  session counts a failure, and the second in a row makes it `failed`. A
  rule with a change whose session left the change's version as it was
  proposed counts `no rule written`. A branch given up removes the scope's
  directory (`RemoveScope`), so that the next branch's session clones
  afresh.
- `proposed`: the handlers of `approve` and `revise` (`inbox.OnAnswer`)
  only record the answer, asking nothing of the hub, and that of `discard`
  does nothing; the pass carries out what the decision holds: `discard`,
  or a close, abandons the change and writes `rule_discarded`.
- `approved`: while the workspace is `green`, not paused, the hub is
  available and the sync before a landing (`land.SyncOrigin` handed to
  `publish.Service.HandleSync`, which takes publishing's lock of the
  workspace; ADR 12) returned nil, report the three checks as passed on the
  change's version (stored, once per version) and land it through
  `land.Service.LandChange`.
- `landed`: once (a hand-over mark stored first), `health.Service.VerifyTip`
  on the landed commit and, when it returned nil,
  `publish.Service.PushTip`: one push of the default branch while the
  workspace is `green`, no item is `verifying`, no tip is pending, the hub
  is available and its head is a verified commit, refusing before any
  request to the hub while the workspace is red or held, a tip is pending
  or the hub is unavailable, opening no decision and trying once (ADR 12).
  `true` makes the rule `published`; otherwise the rule stays `landed`, its
  scope's directory is removed and the passes leave it out.

A `rule` decision's kind is **detached** (`inbox.Kind.Detached`):
`OpenDecisions` of an item leaves it out, so it is not the item's
`waiting_on`, holds none of its sessions and is not closed with the item's
decisions, and `NotCarriedOut` leaves out its answers, so that a handler
that fails holds none of the item's sessions either (ADR 12).

**The brief.** `internal/brief` builds a period's brief from the items
(their states, `state_since` and threads: the `published` and `state`
entries), the workspace's decisions (`inbox.WorkspaceDecisions`), the
items' `waiting_on`, markers and `waits_for`, the files outside the plan
(`impl.Service.OutsidePlan`), the session records ended in the period
(`session.Service.Records`), the workspaces' daily limits and the outcome
numbers (`stats.Service.Compute` over 30 days). Its runner checks once at
start, before the API serves, and then once a minute, in the clock's time
zone; `brief_days` holds the local days made, written or left out. The
`brief` entry is appended with the end of its period as its time
(`inbox.Entry.Time`, which `AppendTx` stores where it is set), so that the
next period, which starts at the time of the last `brief` entry, starts
exactly where it ended.

**The outcome numbers** (`internal/stats`) are counted at each request from
the same reads; nothing is stored for them.

**The forge.** `internal/forge` registers a hook with `item.OnChange` that,
for an item whose source is an issue, stores a write in `forge_writes` and
sends nothing, since the hook runs in the mover. Its loop (each pass, and
at once after a write was recorded) sends each item's writes in order with
`hub.Client.CommentIssue` and `CloseIssue`. The approval's body is built
by the hook from `change.Service.Get` (a store read), so that it names the
change approved; any other body, and an approval whose change the hook
did not find, is built at the write's first try, from that read or
`land.Service.Landing` (the landed commit). At start it records the missing write of every `done` or
`abandoned` issue item; a workspace's removal drops its writes.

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
`sched_paused_workspaces` and `sched_held_answers`. The implementation keeps
`impl_items` (the package's directory, its dependencies, the class, the
change and version at a session's start, the counts of failed gates and of
objections in a row, the version whose failed gate was counted last, the
files outside the plan), `impl_findings` (with
the session they were given to and the reply), `impl_versions` (evaluated,
the gate's and the review's verdict, the decisions opened for it, whether
its overlaps were read),
`impl_checks` (the reports, whether the hub took them and whether what
follows was done), `impl_overlaps`, `impl_held_answers` and
`impl_restores`; the review keeps its rows there, through `impl.Service`.
The landing keeps `land_items` (per item: the version the release check
was last reported on and its status, a land request sent and not yet
answered, the landed commit, the failed lands in a row with their reasons
and the time before the next, the conflicts in a row with the last report
and its version, the conflict decision whose `retry` was carried out, the
approved version, the repair mark and the time before which the hub is
not asked after an error), `land_workspaces` (per workspace: the time
before which it is not synced again, the `policy` decision opened last)
`land_approvals` (per `approval` decision: the item, the change, the
version, the owner and whether its rejection's rework was started) and
`land_approval_requests` (a request stored before its decision is opened,
so that a decision a stop left without its row is found from it).
Health keeps `health_incidents` (per incident: the workspace, the item, 0
for a tip, the commit, the phase, the reason, every run of the health
command with its result, the repair item and what was asked of it, the
reverting changes with their stage and landed commit, the `main_red`
decision; one open per workspace), `health_tips` (the tips awaiting the
health command), `health_waited` (the items that waited while their
workspace was red) and `health_answers`. Publishing keeps
`publish_workspaces` (per workspace: the failed pushes and syncs in a row
with the time of the next try, the open `origin` decision) and
`publish_answers`. The note service keeps `notes(id, item, text, time,
handed_to, carrier, delivered_session, delivered_time)`, the take-over
service `takeovers(id, item, version, via, started, ended, end_version)`
with at most one row per item whose `ended` is null. The rule service keeps
`rules` (per recorded decision: its kind, workspace, thread, question,
answer and comment, the target, the state, the fork, the branches given up,
the change and its version, the failures in a row, whether a completed
branch awaits its check, the file and text proposed, the open `rule`
decision, the comment of a revise, the version the checks were reported
on, the text of a refused land, the landed commit and the hand-over mark);
the brief `brief_days(day, made_at)`; the forge `forge_writes` (per write:
the item, workspace, thread and issue, what it is for, the move that made
it, the body, whether the comment and the close were taken, the first and
next try, and whether it was given up). The `sessions` rows carry the
thread and the key of a scope. The inbox's `decisions` carry `urgent`, and
`impl_items` the package directory taken from another item
(`used_package`). Streams are files beside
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
| run a command (the gate, a session's command) | `(*command.Runner).Run(ctx, command.Spec{Dir, Line, Timeout, TailLines, Env, StdoutBytes})`, on `Daemon.Runner()`; with `StdoutBytes` the result's `Stdout` is the start of standard output and its `Tail` standard error alone |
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
| the reason of an abandon, in an abandon hook | `item.AbandonReason(ctx)`; empty outside a hook |
| an item's fork and change on the hub | `Daemon.Changes()`: `EnsureFork(ctx, item)`, `Head`, `OpenDraft(ctx, item, title, intent, sessionID)`, `Get` (a `change.Record` with `Workspace`, `Fork`, `GitURL`, `Branch`, `Generation`, `Change`, `ChangeRef`, `ChangeURL`; `change.ErrNotFound` without a fork), `Abandon(ctx, item, reason)`, and `Forget`, after which `EnsureFork` creates a new fork |
| an item's plan | `Daemon.Plans()`: `Get` (the `plan.Plan`), `NeedsApproval`, `Number`, `Kept` (the `plan.Package` kept last: `Number`, `Dir`, `Head`, `Files`) |
| act before an approval or a revision is carried out | `(*plan.Service).RegisterPrepare(name, func(ctx, item) error)`; while it returns an error the answer waits |
| have a plan accepted at the head of a branch restored from the kept text | `(*plan.Service).TakeRestored(ctx, item)`: nothing for a branch at the accepted head or with another text |
| a finding of the person, or a plan sent back | `(*plan.Service).AddFinding(ctx, item, text)`, `Revise(ctx, item, comment)`, `ReviseWith(ctx, item, comment, reason)` (the reason of the decisions it closes); `PendingFindings(ctx, item)` counts the person's findings no revision was given |
| ask for the plan's approval again | `(*plan.Service).Reopen(ctx, item, reason, []plan.Evidence{…})` |
| a token for one git fetch or push | `(*hub.Client).WithFetchToken(ctx, slug, fn)`, `WithPushToken(ctx, slug, fn)`: minted for the call and revoked when it returns |
| act on an item's creation or move | `(*item.Service).OnCreated(func(ctx, item.Item) error)`, `OnChange(func(ctx, before, after item.Item) error)` |
| a marker of an item (`paused`) | `(*item.Service).RegisterMarker(name, func(ctx, item.Item) bool)`; `RegisterMarkerFunc(func(ctx, item.Item) string)` names one of a set of markers that share their work |
| an entry in a thread | `(*inbox.Inbox).Append(ctx, threadID, inbox.Entry{Kind, Text, Unread})`; `WorkspaceThread(ctx, slug)` and `BriefThread(ctx)` give the threads of no item; on `Daemon.Inbox()` |
| a decision kind and its answers | `(*inbox.Inbox).RegisterKind(inbox.Kind{Name, Options})`, `AddOption(kind, option)`, `OnAnswer(kind, option, handler)`, then `Open(ctx, inbox.OpenRequest{…})` and `Close(ctx, id, reason)` |
| the step of an item's state | `(*sched.Scheduler).RegisterStep(state, func(ctx, item.Item) error)`, on `Daemon.Scheduler()`; the context ends at a pause and at the stop |
| ask for a session and wait for its end | `(*sched.Scheduler).RunSession(ctx, sched.Request{Spec: session.Spec{Item, Role, Step, Fork, Branch, Commit, Prompt, Inputs, Accept}, Class})` gives a `session.RunResult` (`Outcome` `completed`, `failed` or `interrupted`); `sched.ErrNotStarted` at the limit per item and for an item that is done, abandoned or being abandoned; `sched.ErrStopped` for a request asked, or still waiting, once the scheduler was stopped; `sched.ClassRepair` for a repair |
| hold an item's sessions | `(*sched.Scheduler).RegisterGuard(name, guard)`; `Waiting(item)` gives what an item waits for |
| a failure that was not a session's, or the decision opened directly | `(*sched.Scheduler).RecordFailure(ctx, item, step, reason, streamPath)`, `OpenSessionFailed(ctx, item, step, failures)` |
| pausing | `(*sched.Scheduler).Paused(item)`, `OnPause(fn)`, `OnResume(fn)`; `HoldItem(ctx, item, with)` sets the item's own flag with every effect of a pause, nil for an item whose flag is set, and writes `with` in the flag's transaction under the pause lock |
| the notes of an item | `Daemon.Notes()`: `Add(ctx, item, text)`, `Pending(ctx, item)`, `MarkDelivered(ctx, item, through, session)`, `Source()` |
| send work back to an item's implementer | `(*impl.Service).Rework(ctx, item, []impl.Finding{{ID, Source, Text, File, Line, Criterion, Output, Binding}})`, on `Daemon.Impl()`; `impl.ErrInvalid`, `impl.ErrState`; `ReworkUnlessLanding` refuses an item that is landing with `impl.ErrLanding`, storing nothing; `Waiting` and `History` read the findings |
| the class of an item's later sessions | `(*impl.Service).SetClass(ctx, item, sched.ClassRepair)`; `Class` reads it |
| report a check on the current version of an item's change | `(*impl.Service).ReportCheck(ctx, item, name, status, summary)`, or `ReportCheckOn(ctx, item, change, version, name, status, summary)` for the version a verdict was reached on (`impl.ErrStale` when it is not the current one any more); `OnReported(name, follower)` for what follows once the hub took it, `SendReports(ctx, item)` at the start of a state's step |
| an item's change as the hub has it | `(*impl.Service).Version(ctx, item)`: an `impl.Version` with `Workspace`, `Change`, `Number`, `HeadSHA`, `BaseSHA`, `State`, `Paths`, `PathsTruncated`, `Requirements`, `Overlaps`; `GateOf(ctx, item, change, version)` gives the stored gate verdict |
| open the `blocked` decision | `(*impl.Service).OpenBlocked(ctx, item, []impl.Requirement{…})` |
| restore an expired fork before using it | `(*impl.Service).RestoreFork(ctx, item)`: nothing for a fork the hub still has |
| an answer that waits for a paused item's resume | `(*impl.Service).OnAnswer(kind, option, handler)`; a step of a further state calls `CarryOutKept(ctx, item)` first, for the answers a resume left |
| the files of an item's last evaluated version outside its plan | `(*impl.Service).OutsidePlan(ctx, item)` |
| run a package's gate | `gate.Run(ctx, gate.Options{Runner, Dir, Package, Timeout, StateDir})` gives a `gate.Verdict{Passed, Summary, Tail}`; the check names `gate.CheckName` (`nightshift-gate`) and `review.CheckName` (`nightshift-review`) |
| the hub's changes, files and forks | `(*hub.Client).Change(ctx, slug, number, include...)` (`hub.IncludeChecks` adds `Checks`; `Landed` once landed), `SetChangeState`, `ReportCheck`, `ChangeDiff`, `Land`, `LandAttempt`, `Verdict` (with the approver token), `File`, `Tree`, `CreateRef`, `Commit`, `SetForkTTL` |
| land one version of a change, with no condition | `(*land.Service).LandChange(ctx, land.Request{Workspace, Change, Version, SessionID})`, on `Daemon.Land()`: a `land.Outcome` (`Kind`, `LandedSHA`, `Requirements`, `Conflict`, `Reason`); an error only when the hub could not be asked |
| let an item land in a `red` workspace | `(*land.Service).SetRepair(ctx, item, on)` (`item.ErrNotFound` for an unknown item) |
| act on the sync before a landing | `(*land.Service).OnSyncResult(func(ctx, land.SyncResult) error)`: called with every sync's default branch (`Workspace`, `Branch`, `Result`, `LocalSHA`, `OriginSHA`, `Err`), the landing goes on only when it returns nil; `SyncOrigin(ctx, slug)` syncs without calling it |
| what an item in `landing` waits for | `(*land.Service).Conditions(ctx, item)` (it may hold the workspace and sync), `Waiting(item)` (the store alone), `Landing(ctx, item)` (the `land.Record`) |
| a further landing condition | `(*land.Service).AddCondition(name, func(ctx, item) bool)`, evaluated after the pause in the order registered |
| withdraw the release check | `(*land.Service).Withdraw(ctx, item, summary)`: reports `nightshift-release` `failed` once no land of the item is being answered; `land.ErrLanded` for a change that landed |
| ask the person to approve a change of another package | `(*land.Service).OpenApproval(ctx, land.ApprovalRequest{Item, Workspace, Change, Version, Requirements, Owner})` and `OnApprovalAnswered(owner, func(ctx, land.Approval) error)`, called after the verdict is recorded |
| run a command as the session user | `Daemon.Runner()`: from this package on it runs every command through the helper |
| tell the person | `(*notify.Notifier).Notify(notify.Event{…})`, on `Daemon.Notifier()`; it returns at once |
| list a decision before the others | `inbox.OpenRequest.Urgent`, or `(*inbox.Inbox).SetUrgent(ctx, id, urgent)` for an open one |
| implement an item with another item's package | `(*impl.Service).UsePackageOf(ctx, item, of)` |
| the tokens an item's sessions spent | `(*session.Service).ItemTokens(ctx, item)`: input, cache-creation and output tokens of every session |
| revert a landed change, push a branch to origin | `(*hub.Client).Revert(ctx, slug, number)` (the reverting change), `Push(ctx, slug, branch)` (a `hub.PushResult` with `Branch`, `SHA`, `Remote`, `RemoteURL`, `Result`) |
| whether a workspace's tip awaits its health command, and run it | `(*health.Service).TipPending(ctx, slug)`, `PendingTip`, `VerifyTip(ctx, slug, commit)` (an error wrapping `health.ErrUnhealthy` for a tip that failed) |
| the open incident of a workspace | `(*health.Service).Incident(ctx, slug)` |
