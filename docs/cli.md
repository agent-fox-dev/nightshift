# Command line

nightshift is two programs: `nightshiftd`, the daemon, and `nightshift`,
its client, which speaks only the daemon's HTTP API ([api.md](api.md)).

## `nightshiftd`

```
nightshiftd [--config <file>]
```

| Flag | Meaning |
|---|---|
| `--config <file>` | the configuration file (default `~/.nightshift/config.toml`; see [configuration.md](configuration.md)) |

The daemon runs its start checks (`config`, `hub`, `credentials`, `roles`,
`sessions`), opens its store, writes the client token where none exists,
and serves the API until it is stopped. `nightshiftd session-helper` is the
mode in which the daemon starts the commands of its sessions, as the session
user ([configuration.md](configuration.md#sessions-and-their-user)); it reads
one command from its standard input and is not run by hand.

`nightshiftd activate-package <directory>` is the mode in which the daemon
activates an approved spec package in its clone of an item's fork, as the
session user ([architecture.md](architecture.md#planning)). It reads no
configuration, opens no store and does not listen: it loads the package in
the directory, moves it from `draft` to `active`, which writes its files,
and exits `0` with nothing on stderr. A package that cannot be activated (a
directory that holds none that loads, a package that is not a draft, a
`prd.md` without a `## Intent` section) changes no file and exits `1` with
one line, `activate-package: <error>`; no directory, or a further argument,
exits `2` with `usage: nightshiftd activate-package <directory>`.

Exit codes:

| Code | When |
|---|---|
| 0 | stopped by `SIGTERM` or `SIGINT`, or `--help` |
| 1 | a start check failed, or the store, the token file or the listen address could not be used; one line on stderr names the step and the reason |
| 2 | a usage error: an unknown flag or an extra argument |

### Signals

- **`SIGTERM`, `SIGINT`**: the daemon stops accepting requests, ends the
  event streams, runs its shutdown steps, closes the store and exits with
  code 0 within 30 seconds. The shutdown starts no further session, ends
  the running ones (`SIGTERM` to their process group, `SIGKILL` 10 seconds
  later) and records each as interrupted; at the next start each such item
  gets a new session for the same step, and the interruption does not count
  as a failure. A session that was running when the daemon died is
  recorded as interrupted at the next start in the same way. A shutdown step still running 25 seconds after
  the signal is abandoned, and stderr names it (`shutdown step "<name>"
  abandoned`).
- **`SIGHUP`**: the daemon reads `hub.worker_token` and `hub.approver_token`
  from its configuration file again and runs the `credentials` check on
  them. Tokens that pass replace the ones in use and clear the reported
  credential error. Otherwise the tokens in use stay, and one line goes to
  stderr: `config: <reason>` or `credentials: <reason>`. The daemon keeps
  running either way.

### The hub's outages

When a request to the hub gets no answer (no connection, or a timeout), the
daemon keeps running, reports the hub unreachable with the time of the first
failure, asks the hub's `/readyz` every 30 seconds, and continues by itself
at the first `200`. A token the hub answers `401` while the daemon runs is
reported as the status's credential error. Work that needs the hub, or that
token, is not started meanwhile.

## `nightshift`

```
nightshift [flags] <command> [arguments]
```

The global flags are accepted before or after the command:

| Flag | Meaning |
|---|---|
| `--addr <host:port>` | the daemon's address; else `$NIGHTSHIFT_ADDR`, else `127.0.0.1:7878` |
| `--token-file <file>` | the client token; else `~/.nightshift/token` |
| `--json` | print the daemon's JSON answer |

The client does not read the daemon's configuration file.

Exit codes, for every command:

| Code | When | stderr |
|---|---|---|
| 0 | success | |
| 1 | the daemon refused the request | the error's `message`; for a `workspace` command also each line of the error's `output` (with `--json`, stdout holds the error body) |
| 1 | the daemon cannot be reached | `cannot reach nightshiftd at <address>` |
| 1 | the token file cannot be read | `cannot read the client token at <path>` |
| 2 | a usage error: no command, an unknown command or flag, a missing or extra argument, a flag value that does not parse | the usage, starting `usage: nightshift`; no request is sent |
| 2 | `workspace protect`: the daemon refused a glob (`invalid_glob`) | the error's `message` |

A command that takes subcommands (`workspace`, `item`, `thread`,
`decision`) with no subcommand or an unknown one is a usage error too.

### `nightshift status`

Prints the daemon's version, whether it reaches the hub and the running
sessions:

```
nightshiftd dev
hub: https://hub.example reachable
```

While the hub is unreachable, the second line is `hub: unreachable since
<time>` (RFC 3339). A third line holds the credential error when there is
one, such as `worker token: 401 unauthenticated`. Then `sessions:
unisolated` when sessions run as the daemon's user, one line per running
session, oldest first, and one line per registered workspace, in the order
of its slug:

```
sessions: unisolated
session 0b5f…-4c1e item 7 implementer sonnet 170 tokens
workspace demo: green, 0 tokens today
```

With `--json` it prints the answer of `GET /api/v1/status`.

### `nightshift workspace`

```
nightshift workspace <command> [arguments] [flags]
```

The commands that register and manage the workspaces nightshift works in.
Their flags, the global ones included, are accepted before and after their
arguments. Each sends one request ([api.md](api.md#workspaces)); with
`--json` it prints the daemon's answer instead of the lines below
(`remove` prints nothing).

`workspace` with no command or an unknown one, a missing slug or other
argument, an argument too many, an unknown flag or a flag value that does
not parse is a usage error: exit code 2, the usage on stderr, no request.

#### `workspace add`

```
nightshift workspace add <slug> --health <command> [--health-timeout <duration>] [--daily-tokens <N>] [--adopt-policy]
```

Registers a Parley workspace the person owns, once its five checks pass
(the workspace is on the hub and theirs, sync from origin is on, the sync
reports the default branch in step with origin, the landing policy requires
nightshift's three checks, and the health command exits 0 on the default
branch). `--health-timeout` is a Go duration (default `30m`),
`--daily-tokens` an integer (default 50,000,000). `--adopt-policy` writes
the three checks into the policy where they are missing, once the health
command passed. The request has no deadline: the command waits for the
health command.

```
$ nightshift workspace add demo --health "make check" --adopt-policy
registered demo
policy adopted at revision 3
no path of demo is marked sensitive; every change lands without you
```

The second line appears only when the policy was written; the warning goes
to stderr and appears when no rule of the policy requires an approval or
blocks. A refused registration exits 1 with the reason, and for a failed
health command the last 50 lines of its output:

```
$ nightshift workspace add demo --health "echo broken; exit 3"
health command exited 3
broken
```

#### `workspace show`

```
$ nightshift workspace show demo
demo: green
health: make check (timeout 30m0s)
daily limit: 50000000 tokens, 0 used today
sensitive paths:
  nightshift-1 approval: deploy/**
  secrets block: deploy/secrets/**
  default approval: every other path
```

The sensitive paths are the rules of the hub's policy that require an
approval or block; `sensitive paths: none` when there is none.

#### `workspace list`

```
$ nightshift workspace list
demo  green  0/50000000 tokens  health: make check (30m0s)  0 open  paused
```

One line per workspace, ordered by slug, the columns separated by two
spaces; `no workspaces` when none is registered. Other packages may add
columns at the end of a line; the line of a paused workspace ends with
`paused`. The column of the work items gives the
workspace's open items, those neither `done` nor `abandoned`, by state in
the order of the state table: `3 open (2 ready, 1 landing)`, or `0 open`.

#### `workspace set`

```
nightshift workspace set <slug> [--health <command>] [--health-timeout <duration>] [--daily-tokens <N>]
```

Changes the given settings from their next use on, and prints `updated
<slug>`. At least one flag is required.

#### `workspace pause`, `workspace resume`

```
nightshift workspace pause <slug>
nightshift workspace resume <slug>
```

`pause` holds every item of the workspace, repairs and items created while
it is paused included: their running sessions end, recorded as
interrupted, and no step and no session starts for them. It prints `paused
<slug>` once their steps have returned and their sessions' ends are
recorded. `resume` lets them go on, each with the step of its state, and
prints `resumed <slug>`; an item paused by itself stays paused. Pausing a
paused workspace or resuming one that is not paused is exit code 1:
`workspace demo is already paused`, `workspace demo is not paused`.

#### `workspace remove`

```
nightshift workspace remove <slug>
```

Removes the workspace from nightshift, with its clone, its record of the
rules `protect` wrote, its work items and their threads, and prints
`removed <slug>`. The workspace and its policy stay on the hub. While the
workspace has a work item that is neither `done` nor `abandoned` the
removal is refused, exit code 1: `workspace demo has open work items: 12
(ready), 14 (landing)`.

#### `workspace protect`

```
nightshift workspace protect <slug> <glob>... [--block] [--name <rule>]
```

Adds a rule at the top of the workspace's landing policy for the paths the
globs match. Without `--block` a change touching them waits for one
approval of the owner; with `--block` it never lands. The rule is named
`--name`, or `nightshift-<n>` with the next free number.

```
$ nightshift workspace protect demo "deploy/**"
rule nightshift-1 (approval): deploy/**
policy revision 4
```

A refused glob exits 2. A taken name, or a policy replaced between the
daemon's read and its write (`policy changed meanwhile; run the command
again`), exits 1.

#### `workspace unprotect`

```
$ nightshift workspace unprotect demo nightshift-1
removed rule nightshift-1
policy revision 5
```

Removes a rule that `protect` wrote; any other rule exits 1 with `not a
rule nightshift wrote`.

### `nightshift item`

```
nightshift item <command> [arguments] [flags]
```

The commands of the work items. Their flags are accepted before and after
their arguments. Each sends one request ([api.md](api.md#work-items)); with
`--json` it prints the daemon's answer instead of the lines below.

A usage error (exit code 2, the command's usage on stderr, no request):
`new` without a slug or without `--text`, a text that is empty or longer
than 20,000 Unicode code points, a `--kind` other than `defect` and
`change_request`; `import` with both `--issue` and `--spec` or neither, an
`--issue` that is not a positive integer, a `--spec` that is not two or more
digits, or `--no-plan-approval` beside `--spec`; `list` with a `--state`
that is not one of the eleven states, or with two slugs; `plan`, `show`,
`take-over`, `abandon`, `pause` and `resume` without a number, with one
that is not a positive integer, or with a further argument; `note` without
a number or a text, with a number that is not a positive integer, with a
further argument, or with a text that is empty or longer than 20,000
Unicode code points.

#### `item new`

```
nightshift item new <slug> --text <text> [--kind defect|change_request] [--no-plan-approval]
```

Creates a work item from the text, of the kind `change_request` unless
`--kind` says `defect`, and prints its number and its thread:

```
item 12
thread /api/v1/threads/31
```

#### `item import`

```
nightshift item import <slug> (--issue <N> [--no-plan-approval] | --spec <NN>)
```

Creates a work item from the forge's issue `N`, with its comments, or from
the active spec package `NN` on the default branch, and prints the same two
lines. A second import of the same issue or package is refused, exit code
1, naming the item: `issue #7 is already item 12`.

#### `item plan`

```
nightshift item plan <N> [--no-plan-approval]
```

Asks for the plan of an item that waits in `new`, and prints `planning item
<N>`. A defect or a change request you created is planned without this
command; an item made from another (a part a planner split off because the
work did not fit one package) stays `new` until you run it. With
`--no-plan-approval` the item's plan needs no approval, as if the item had
been created with the flag: it is planned and reviewed in the same way, and
goes on to `ready` without a decision when the reviewer agrees. The daemon
refuses, exit code 1, an item that is not `new` (`item 12 is ready, not
new`) and an imported spec package (`item 12 is a spec package and needs no
plan`).

#### `item list`

```
nightshift item list [<slug>] [--state <state>]
```

One line per item, by number: number, workspace, state, the markers, what
it waits on, and the title. Nothing for an empty list.

```
#1 demo new Add x
#2 demo ready [paused] waiting on plan decision 5 Fix y
```

#### `item show`

```
nightshift item show <N>
```

```
item 2 (defect) Fix y
workspace: demo
state: ready since 2026-11-28T10:00:00Z [paused]
waiting on: plan decision 5: Approve?
source: issue #7 https://…
thread: /api/v1/threads/31
```

An item in `landing` that waits for a landing condition carries its name
as a marker on the `state:` line, in `item show` as in `item list`:
`workspace red` (the workspace's main branch is broken), `workspace held`
(its policy lost nightshift's checks, or another package holds it) or
`origin sync` (a sync from origin did not pass in the last minute; the
next is tried after it); a paused one
carries `paused`.

```
state: landing since 2026-11-28T10:00:00Z [workspace red]
```

`waiting on: nothing` when the item waits on no decision. A line `waits for:
<reason>` follows it while the item's next session is held back, with the
item's `waits_for` (`waits for: package 03 on main`, `waits for: the daily
limit`). The source line is
`source: text`, `source: issue #<n> <url>`, `source: package
<spec_id>_<spec_name>` or `source: item <n>`; `parent: item <n>` and
`children: item <n>, …` follow it where there are any.

#### `item note`

```
nightshift item note <N> <text>
```

Tells a running item something its next session must follow, interrupting
no session, and prints `note <id> added to item <N>`. The note reaches the
planner's next revision, the first implementer session or the next rework,
depending on the item's state; one given to an item in `awaiting_approval`
sends its plan back, and one given to an item in `landing` withdraws the
landing and starts a rework ([api.md](api.md#work-items)). The thread shows
the note and the session it reached. Refusals, exit code 1: `item <N> has
landed; create a new item`, and the daemon's message when the hub could not
be asked.

#### `item take-over`

```
nightshift item take-over <N>
```

Ends the item's running session, recorded as interrupted, and holds the
item so that you push to its branch yourself, with a credential of your
own; no session starts for it and it is not landed, and `item show` and
`item list` mark it `taken over`. It prints where to push:

```text
item 21 taken over
git https://hub.example/git/acme/demo--i21.git
branch item-21
```

`item resume <N>` gives the item back: a version you pushed is gated and
reviewed as any other. A decision of the kind `session_failed`,
`session_limit`, `review_disagreement`, `blocked` or `conflict` offers the
same as its option `take_over`. Refusals, exit code 1: `item <N> has no
change yet`, `item <N> is <state>` (`verifying`, `publishing`, `done`,
`abandoned`), `item <N> is already taken over`, and `hub unavailable` or
the hub's error while the change's version cannot be read.

#### `item abandon`

```
nightshift item abandon <N>
```

Ends an item that has not landed and prints `item <N> abandoned`. An item
that is `verifying`, `publishing`, `done` or already `abandoned` is
refused, exit code 1.

#### `item pause`, `item resume`

```
nightshift item pause <N>
nightshift item resume <N>
```

`pause` ends the item's running session, recorded as interrupted, and
holds the item: its state is kept, no session starts for it and it is not
landed or published; `item show` and `item list` mark it `paused`. It
prints `paused item <N>` once the item's step has returned and its
session's end is recorded. `resume` continues it with the step it was at and
prints `resumed item <N>`; for a taken-over item it also gives the item
back, and the thread's entry `given_back` says how it continues, or, while
the item's workspace is paused, the workspace's resume gives it back. A
decision of a paused item can still be answered; the answer takes effect
at the resume, except `take_over`, which takes effect at once. Refusals, exit code 1:
`item <N> is done`, `item <N> is abandoned`, `item <N> is already paused`
(also for an item whose workspace is paused), `item <N> is not paused`,
`item <N> is paused with its workspace <slug>`.

### `nightshift session log`

```
nightshift session log <session-id>
```

Prints the session's stream, the JSON lines it wrote to its standard
output, unchanged, with or without `--json`; for a session still running,
the lines so far. Streams are kept for 30 days after the session ended. An
unknown session is exit code 1 with `no session <id>`, a stream no longer
kept with `the stream of session <id> is no longer kept`. No id is a usage
error.

### `nightshift inbox`

```
nightshift inbox [--action | --unread]
```

Prints the section `Action`, one line per open decision in the order the
daemon lists them (the urgent ones, such as the approval of a reverting
change, first, then the others, each group oldest first), then
the section `Unread`, one line per unread thread, newest activity first;
`--action` and `--unread` print one of them. Each list is read to its last
page.

```
Action
5 plan demo item 12 Approve the plan?
9 origin demo item 14 Origin refused the push of main of demo: protected branch hook declined; retry?
Unread
31 demo item 12 Greeting 2026-11-28T10:05:00Z
40 brief daily brief 2026-11-28T08:00:00Z
```

A decision's line is its id, kind, workspace, ` item <n>` where it has one,
and the question; a thread's line is its id, workspace (`brief` for the
brief), ` item <n>`, its title and the time of its last activity. An empty
section is `Action: nothing waits for you` or `Unread: nothing new`. With
`--json` it prints `{"action": […], "unread": […]}`, only the requested
members. Both flags together, or an argument, is a usage error.

### `nightshift thread show`

```
nightshift thread show <id>
```

Prints the thread and marks it read: its title, one line per entry, `*`
before an unread one, and a line for each open decision.

```
thread 31: Greeting
  2026-11-28T10:00:00Z created item 12 created: Greeting
  2026-11-28T10:01:00Z state new -> planning
* 2026-11-28T10:02:00Z decision_opened plan: Approve?
decision 5 (plan) waits: nightshift decision show 5
```

### `nightshift decision show`

```
nightshift decision show <id>
```

```
decision 5 (plan) open
Approve the plan for item 12?
thread: /api/v1/threads/31 item 12
blocks: item 12
evidence: draft change: https://…
option approve: activates the package (recommended)
option revise: plans once more (comment required)
```

An answered decision ends with `answered <time>: <option>`, then `:
<comment>` and ` (recorded)` where they apply; a closed one with `closed:
<reason>`.

### `nightshift decide`

```
nightshift decide <id> --option <key> [--comment <text>] [--record]
```

Answers the decision and prints `decision <id> answered: <option>`. A
refusal is exit code 1 with its message: an option the decision does not
have, a missing required comment, a decision already answered (with
`--json`, the error body on stdout holds the first answer) or closed. No id
or no `--option` is a usage error.

`--record` asks nightshift to keep the answer as a rule of the workspace:
for a decision of any kind but `rule`, of a workspace's or an item's
thread, a planner session writes it into the repository on a fork of its
own and the person is asked to approve its text with a decision of the
kind `rule` (see the API's *The kind `rule`*).

### `nightshift stats`

```
nightshift stats [<slug>] [--days <N>]
```

Prints the outcome numbers of each registered workspace, or of `<slug>`,
over the last `N` times 24 hours (`N` from 1 to 365, 30 when absent), from
`GET /api/v1/stats`:

```
demo, last 30 days
  done 2, abandoned 1
  first pass 50%, sessions per item 4
  reverted 1, taken over 1
  decisions per done item 1.5, decision wait 2h 0m
  creation to done 14h 0m
  tokens per done item 1175
```

A number with nothing to count is `-` (and `first pass -` without the
`%`); a duration is `<d>d <h>h` from 24 hours on, `<h>h <m>m` from one
hour on and `<m>m` below, rounded down; a number without a fraction has no
decimal point. With `--json` it prints the API's answer. A `--days` that is
not a decimal integer from 1 to 365, a second slug or an unknown flag is a
usage error; a workspace that is not registered is exit code 1 with the
daemon's message.

### `nightshift brief`

```
nightshift brief
```

Prints the text of the brief of the time since the last daily brief (24
hours back without one) to now, from `GET /api/v1/brief`, also when the
daily brief would be left out; it stores nothing and marks nothing. With
`--json` it prints the API's answer. An argument is a usage error.

### `nightshift watch`

```
nightshift watch
```

Prints one line per event of the daemon's event stream as it happens, until
interrupted (`Ctrl-C`, exit code 0): `<seq> <time> <type> <data as compact
JSON>`, or with `--json` the event as JSON. When the stream ends, it
connects again from the last event printed, so that none is printed twice
or left out. It exits 1 with `cannot reach nightshiftd at <address>` when
it cannot connect, and with the daemon's message when the events after its
cursor are no longer kept. An argument is a usage error.
