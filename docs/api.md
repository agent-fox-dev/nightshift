# API

`nightshiftd` serves an HTTP API under `/api/v1` on its `listen` address
(default `127.0.0.1:7878`; see [configuration.md](configuration.md)). It
answers JSON, except for the event stream.

## Authentication

Every request carries the client token as a bearer token:

```
Authorization: Bearer <client token>
```

The client token is 64 lowercase hexadecimal characters from 32 random
bytes, written by the daemon at its first start to `token_file` (default
`~/.nightshift/token`) with mode `0600`, followed by a newline. A later
start keeps the token it finds. The token is compared in constant time, and
before the route is looked at, so the answer to a request without it is the
same for every path:

```
401 {"error_type": "unauthorized", "message": "the client token is missing or wrong"}
```

A token in a query parameter or a `Basic` header is not accepted.

## Errors

Every answer with a 4xx or 5xx status has `Content-Type: application/json`
and the body:

```json
{"error_type": "<type>", "message": "<text for a person>"}
```

| Status | `error_type` | When |
|---|---|---|
| 400 | `invalid_request` | a request the route cannot take |
| 400 | `invalid_glob` | a glob of `workspace protect` that is refused |
| 401 | `unauthorized` | the client token is missing or wrong |
| 404 | `not_found` | the path names no route, or a slug that is not registered |
| 405 | `method_not_allowed` | the route does not have the method |
| 409 | `conflict` | a registration, protection, unprotection or removal that is refused; the reason is the `message` |
| 410 | `cursor_expired` | the event stream's cursor is older than what is kept |
| 500 | `internal` | the request failed inside the daemon |
| 503 | `hub_unavailable` | a route that asks the hub while the hub is unavailable: unreachable, or its refusal of the worker token recorded, or a request that got no answer within 30 seconds |

## `GET /api/v1/status`

```json
{"version": "dev",
 "hub": {"endpoint": "https://hub.example", "reachable": true,
         "unreachable_since": null, "credential_error": null},
 "sessions": [], "isolation": "user",
 "workspaces": []}
```

- `version`: the daemon's version (`dev` unless set at build time).
- `hub.reachable`: false from the first failed request to the hub (no
  connection, or a timeout) until a `/readyz` probe answers `200`. The
  daemon probes every 30 seconds while the hub is unreachable.
- `hub.unreachable_since`: the time of the first failure, in RFC 3339 UTC,
  or `null` while the hub is reachable.
- `hub.credential_error`: `"worker token: 401 unauthenticated"` or
  `"approver token: 401 unauthenticated"` once the hub stops accepting that
  token while the daemon runs, until a reload takes new tokens; else `null`.
  When both tokens are refused, the worker token's error is shown.
- `sessions`: the running sessions, oldest first:
  `{"id": "<uuid>", "item": 7, "workspace": "demo", "role": "implementer",
  "model": "sonnet", "started_at": "<RFC 3339>", "tokens": 170}`, where
  `tokens` is the input, cache-creation and output tokens so far.
- `isolation`: `"user"` when sessions run as `[sessions] user`,
  `"unisolated"` when they run as the daemon's user.
- `workspaces`: one entry per registered workspace, ordered by slug:
  `{"slug": "demo", "state": "green", "tokens_used_today": 0}`. It is read
  from the store; the hub is not asked.

No token value appears in the body.

## `GET /api/v1/events`

A server-sent event stream of the daemon's event log. It answers `200` with
`Content-Type: text/event-stream` and stays open. Each event is sent as:

```
id: <seq>
event: <type>
data: {"seq": <seq>, "time": "<RFC 3339>", "type": "<type>", "data": {…}}

```

An event's `seq` is one greater than the one before it, starting at 1, and
never goes back, not after a restart and not after old events were removed.
The packages that produce events define their types; this version produces
none itself.

- **Without `Last-Event-ID`** the stream carries the events appended from
  then on.
- **With `Last-Event-ID: <seq>`** (the cursor) the stream first carries
  every kept event after that seq, in order, then the new ones, none missing
  and none twice.

Events are kept for **7 days**. The daemon removes older ones at start and
once an hour.

The stream is refused:

- with `400 invalid_request` when `Last-Event-ID` is empty, not a
  non-negative decimal integer, or greater than the newest seq ever given;
- with `410 cursor_expired` when an event after the cursor is no longer
  kept. The body carries `oldest_seq`, the seq of the oldest kept event, or
  the next seq to be given when none is kept:

  ```json
  {"error_type": "cursor_expired",
   "message": "events after 9 are no longer kept; the oldest kept is 11",
   "oldest_seq": 11}
  ```

A client that does not read falls behind. When 256 events wait for it, the
daemon closes its stream, and the client reconnects with the seq of the last
event it received. Appending an event never waits for a client. Every
stream ends when the daemon stops.

## Workspaces

A workspace is a Parley workspace registered with nightshift. Its routes
answer the workspace object:

```json
{"slug": "demo", "state": "green", "health_command": "make check",
 "health_timeout": "30m0s", "daily_tokens": 50000000,
 "tokens_used_today": 0, "created_at": "2026-11-28T10:00:00Z"}
```

- `state`: `green`, `red` (its last health command failed) or `held` (a
  decision about origin or the policy is open). A registered workspace is
  `green`; later packages set the other states.
- `health_timeout`: a Go duration as Go prints it.
- `tokens_used_today`: `0` until a package registers the source of the
  count.
- `created_at`: RFC 3339, UTC.

- `items`: the counts of the workspace's open work items by state (see
  *The workspace's items*).

Other packages may add members to the object.

A route under `/api/v1/workspaces/{slug}` for a slug that is not
registered answers, before asking the hub:

```
404 {"error_type": "not_found", "message": "workspace <slug> is not registered"}
```

A route that asks the hub (registration, show, protect, unprotect) answers
`503 hub_unavailable`, and stores and writes nothing, while the hub is
unavailable: unreachable, or once it has refused the worker token (the
status's `credential_error`), or when a request to it gets no answer within
30 seconds. A refusal the hub answers itself, a first `401` included, is
`409 conflict` with `hub answered <status> <error_type>: <message>`. `list`, `set`, `remove` and the
status never ask the hub.

### `POST /api/v1/workspaces`

Registers a workspace. The body:

```json
{"slug": "demo", "health_command": "make check",
 "health_timeout": "30m", "daily_tokens": 50000000, "adopt_policy": false}
```

`slug` and `health_command` are required and not empty; `slug` is one path
element (not `.` or `..`, and without `/` or `\`). `health_timeout` is a Go
duration greater than zero, default `30m`. `daily_tokens` is an integer of 1
or more, default 50,000,000. `adopt_policy` defaults to false. Another body
is `400 invalid_request`, naming the member, before the hub is asked.

The daemon runs five checks with the worker token, in this order, and the
first that fails refuses the registration with `409 conflict` and stores
nothing:

1. **Owner.** `GET /api/v1/workspaces/{slug}` of the hub must answer the
   workspace with `access` `owner`: `workspace not found` for a `404`,
   `not the owner of <slug>` otherwise.
2. **Sync enabled.** Its setting `sync_enabled` must be on: `sync is
   disabled for <slug>`.
3. **Sync.** `POST /api/v1/workspaces/{slug}/sync` must report the default
   branch as `up_to_date`, `fast_forward` or `created`: `default branch is
   ahead of origin`, `default branch has diverged from origin`, `default
   branch: sync reported <result>`, `default branch <name> is not on
   origin`, or the hub's error.
4. **Policy.** The landing policy must require `nightshift-gate`,
   `nightshift-review` and `nightshift-release` with `fresh_checks` in
   `default` and in every rule that does not block: `policy of <slug> does
   not require nightshift's checks in: <names>; run again with
   --adopt-policy`.
5. **Health.** The health command (`sh -c`) must exit 0 within the timeout
   in a clone of the workspace at the commit the sync reported for the
   default branch: `health command exited <N>` or `health command timed
   out`, each with the member `output`, the last 50 lines the command wrote
   to standard output and standard error; `health command could not be
   started: <error>`, `cannot clone <slug>: <error>`, or `cannot clone
   <slug>: the hub reports no git URL`. The clone is fetched with a token
   the daemon mints for that fetch on the workspace (`git:read`) and
   revokes after it, not with the worker token; a mint the hub refuses, or
   a token it could not revoke, is a `cannot clone <slug>: <error>` too.

With `adopt_policy: true` a policy that lacks the checks does not refuse
the registration: once the health command passed, the daemon appends the
missing checks to `default` and every rule that does not block, sets their
`fresh_checks`, and writes the policy against the revision it read. When
the policy was replaced meanwhile the registration is refused with `policy
changed meanwhile; run the command again`.

A registration of a slug that is registered already is refused with `<slug>
is registered already`, and one sent while another of the same slug runs
with `registration of <slug> is in progress`; neither asks the hub. The
request stays open until the registration is decided; a client that goes
away before the health command passed ends it, and nothing is stored. Once
the health command passed, the policy's adoption and the storing of the
workspace finish whether or not the client still waits.

`201` answers the workspace object with two more members:

```json
{"slug": "demo", "state": "green", …,
 "policy_revision": 3,
 "warning": "no path of demo is marked sensitive; every change lands without you"}
```

`policy_revision` is the policy's revision after an adoption, `null` when
nothing was written. `warning` is that line when no rule of the policy, nor
`default`, requires an approval or blocks, else `null`.

### `GET /api/v1/workspaces`

`200 {"workspaces": [<workspace object>, …]}`, ordered by slug; an empty
list when none is registered.

### `GET /api/v1/workspaces/{slug}`

`200` with the workspace object and `sensitive_rules`, the rules of the
hub's policy as it is now that require an approval or block: the rules in
the policy's order, then `default` when it is one.

```json
{"slug": "demo", …,
 "sensitive_rules": [{"name": "nightshift-1", "paths": ["deploy/**"], "approvals": 1, "block": false},
                     {"name": "secrets", "paths": ["deploy/secrets/**"], "approvals": 0, "block": true}]}
```

### `PATCH /api/v1/workspaces/{slug}`

Changes one or more of `health_command`, `health_timeout` and
`daily_tokens`, validated as at registration, from the next use on. No
check runs and the hub is not asked. `200` answers the workspace object. A
body with none of the three, an unknown member or a value that does not
validate is `400 invalid_request`, and nothing changes.

### `DELETE /api/v1/workspaces/{slug}`

Removes the workspace from nightshift: its record, the names of the rules
`protect` wrote for it and its clone. Nothing on the hub changes. `204`.
The removal waits for a protection or unprotection of the workspace being
written, and for a health command running in its clone. A clone that cannot
be removed does not fail it; the next start of the daemon removes it. A
removal another package refuses is `409 conflict` with that package's
reason; one refused for open work items names them (see *The workspace's
items*), and a removal takes the workspace's items and threads with it.

### `POST /api/v1/workspaces/{slug}/policy/rules`

Marks paths as sensitive with a rule at the top of the hub's policy, so
that it is the first a matching file selects.

```json
{"globs": ["deploy/**", "ops/*.yaml"], "block": false, "name": "deploy"}
```

Without `block` the rule requires one approval of the owner and the three
checks with `fresh_checks`; with `"block": true` it blocks. Without `name`
the rule is named `nightshift-<n>`, one above the highest number among the
policy's rules of that form, 1 when there is none. The daemon reads the
policy, writes it with the new rule against the revision it read, and
records the rule's name. `201`:

```json
{"rule": {"name": "nightshift-1", "paths": ["deploy/**", "ops/*.yaml"],
          "require": {"approvals": 1, "approvers": ["owner"],
                      "checks": ["nightshift-gate", "nightshift-review", "nightshift-release"],
                      "fresh_checks": true, "block": false}},
 "revision": 4}
```

Refused:

- `400 invalid_glob` with `glob "<glob>" is refused: <reason>` for a glob
  that is empty, longer than 255 characters or starts with `/` (before the
  hub is asked), or that the hub's policy format refuses (the hub's message
  as the reason); with `no glob given; give one or more` for an empty list;
- `400 invalid_request` for a name that is `default`, longer than 63
  characters, or holds a character other than a lower-case letter, a digit,
  `_` or `-`;
- `409 conflict` with `rule <name> exists already`, or `policy changed
  meanwhile; run the command again` when the policy was replaced between the
  read and the write. The write is not sent twice.

### `DELETE /api/v1/workspaces/{slug}/policy/rules/{name}`

Removes a rule that `protect` wrote for this workspace: the daemon reads the
policy, writes it without the rule against the revision it read, and forgets
the rule's name. A recorded rule the policy no longer holds is forgotten and
nothing is written. `200 {"revision": <the policy's revision>}`.

Refused with `409 conflict`: `not a rule nightshift wrote` for a name not
recorded for this workspace, before the hub is asked (also for a rule of
that name the person wrote); `policy changed meanwhile; run the command
again`.

## Work items

A work item is one piece of work in one workspace: a change request or a
defect typed as text, an issue imported from the forge, or a spec package.
Its number is unique in nightshift: numbers start at 1, rise by one over
all workspaces and are never given twice, not even after a workspace's
removal. Every item has one thread (see *Threads*).

The item object:

```json
{"number": 12, "workspace": "demo", "kind": "defect",
 "title": "Greeting drops the name", "state": "new",
 "state_since": "2026-11-28T10:00:00Z", "created_at": "2026-11-28T10:00:00Z",
 "plan_approval": true,
 "source": {"type": "issue", "issue": 7, "url": "https://…"},
 "parent": null, "children": [],
 "thread": "/api/v1/threads/31",
 "waiting_on": null, "waits_for": null, "markers": []}
```

- `kind`: `spec`, `defect` or `change_request`.
- `title`: for a text, its first line that is not blank, cut to 80 Unicode
  code points (`untitled` when every line is blank); for an issue or a
  package, its title.
- `plan_approval`: `false` when the item was created with
  `no_plan_approval`; a later package acts on it.
- `source.type`: `text`, `issue`, `spec` or `item` (an item created from
  another). A list names the source only: `issue` and `url`, `spec_id` and
  `spec_name`, or `item`. `GET /api/v1/items/{number}` adds its content:
  the `text`; the issue's `title`, `body`, `labels`, `comments` (`[{author,
  body, created_at}]`, oldest first) and `comments_truncated`; or the
  package's `dir`, relative to the repository (`.specs/04_greeting`).
- `parent` and `children`: the item an item was created from, and the items
  created from it, by number.
- `waiting_on`: `{id, kind, question}` of the item's oldest open decision,
  or `null`.
- `waits_for`: what the item's next session waits for before it starts, as
  the scheduler holds it back, or `null` when none waits: `package 03 on
  main` (a dependency of the item's package is not finished on the default
  branch), `the daily limit`, `the resume` (a pause holds it), `the hub`, `a free
  session`, `the answer to decision <id>`, `the carrying out of decision
  <id>`, or the first line of the error of a start guard that failed.
- `markers`: names other packages report for the item (`paused`, `taken
  over`). An item in `landing` that is not paused carries at most one of
  `workspace red`, `workspace held` and `origin sync`: the first landing
  condition that does not hold for it, read from the store alone (see
  *The landing* below).

An item is in one of eleven states, and moves only along these transitions:

| From | To |
|---|---|
| `new` | `planning`, `ready`, `abandoned` |
| `planning` | `awaiting_approval`, `ready`, `abandoned` |
| `awaiting_approval` | `planning`, `ready`, `abandoned` |
| `ready` | `implementing`, `abandoned` |
| `implementing` | `reviewing`, `abandoned` |
| `reviewing` | `implementing`, `landing`, `abandoned` |
| `landing` | `implementing`, `verifying`, `abandoned` |
| `verifying` | `publishing`, `awaiting_approval` |
| `publishing` | `done` |
| `done`, `abandoned` | none |

Every transition writes the entry `state` (`<from> -> <to>`, followed by
`: <reason>` when there is one) to the item's thread, which marks it unread
for `done` and `abandoned`, and appends the event `item.updated`.

A route under `/api/v1/items/{number}` for a number that is not a positive
decimal integer is `400 invalid_request`; for a number no item has, `404
not_found`.

### `POST /api/v1/items`

Creates an item from a text:

```json
{"workspace": "demo", "text": "Add a greeting endpoint", "kind": "defect", "no_plan_approval": true}
```

`kind` is `defect` or `change_request` (the default); `no_plan_approval`
is `false` by default. `201` answers the item, in the state `new`, with the
entry `created` (`item <N> created: <title>`) in its new thread and the
event `item.created` (`{item, workspace, state, thread}`). A body that is
not a JSON object, has an unknown member, names no workspace, carries a
text of no or more than 20,000 code points, or a `kind` other than the two
is `400 invalid_request`; a workspace that is not registered is `404
not_found`. Nothing is stored then.

### `POST /api/v1/items/import`

Creates an item from an issue of the forge, `{"workspace", "issue": N,
"no_plan_approval"?}`, or from a spec package on the default branch,
`{"workspace", "spec": "NN"}`, and answers `201` with the item in the
state `new`.

An issue is read from the hub with the worker token, with its comments, up
to 1,000; `comments_truncated` is `true` when it has more. Its kind is
`defect` when its labels hold `af:defect` or `bug`, compared ignoring case,
and `change_request` otherwise.

A package is looked up in `.specs/` of the tip of the default branch: the
hub's `head_sha` of the workspace is brought into the clone
`<clones_dir>/<slug>.import`, fetched with a token minted for that fetch
and revoked after it, and the package with that number is loaded and
validated. Its kind is `spec` and `plan_approval` is `true`.

The refusals, none of which stores anything:

| Status | `error_type` | When |
|---|---|---|
| `400` | `invalid_request` | a body that is not a JSON object; both `issue` and `spec`, or neither; an `issue` that is not a positive integer; a `spec` that is not a string of two or more digits; `no_plan_approval` beside `spec` |
| `404` | `not_found` | a workspace that is not registered; `package <NN> not found on the default branch` |
| `409` | `conflict` | `issue #<N> is already item <M>` or `package <NN> is already item <M>`, also when item M is abandoned, checked before the hub is asked; `#<N> is a pull request`; `package <NN> does not load: <reason>`, the reason being the load error or the validator's first error as `<check>: <message>`; `package <NN> is <status>, not active`; `package <NN> has no open task` |
| `502` | `hub_error` | the hub answered the issue or a page of its comments with an error, or the issue's comments could not be read (`<error_type>: <message>`); the default branch could not be fetched |
| `503` | `hub_unavailable` | the hub is unreachable, has refused the worker token, or gave no answer |

### `GET /api/v1/items`

`200 {"items": [<item>, …]}` in ascending order of number; `workspace=<slug>`
and `state=<state>` filter it. An unknown state is `400 invalid_request`; a
workspace that is not registered, `404 not_found`.

### `GET /api/v1/items/{number}`

`200` with the item and the whole of its source.

### `POST /api/v1/items/{number}/plan`

Asks for the plan of a `defect` or a `change_request` that is `new`, with no
body or `{"no_plan_approval"?: bool}`. `200` answers the item, still `new`:
the scheduler's next pass moves it to `planning`. It is needed only for an
item made from another, which is not planned by itself; for any other it
changes nothing but the option. `no_plan_approval: true` stores that the
item's plan needs no approval; once stored it stays, whatever a later
request says. A second request for an item that is still `new` is `200`
too.

| Status | `error_type` | When |
|---|---|---|
| `400` | `invalid_request` | a number that is not a positive integer; a body that is not a JSON object (`the body must be empty or a JSON object`), holds another member (`a plan request has no member x; it has [no_plan_approval]`) or a `no_plan_approval` that is not `true` or `false` |
| `404` | `not_found` | `item <N> not found` |
| `409` | `conflict` | `item <N> is <state>, not new`, or for an imported spec package `item <N> is a spec package and needs no plan` |

A refused request stores nothing.

### `POST /api/v1/items/{number}/abandon`

Ends an item that has not landed, with no body or `{"reason"}`. The hooks
other packages register (ending the item's sessions, abandoning its change)
run in the order they were registered; one that fails is written to the
thread as the entry `abandon_hook_failed` (`<name>: <error>`) and the
abandon goes on. The item's open decisions are closed with the reason `item
abandoned`, and the item moves to `abandoned`, its thread unread. `200`
answers the item. An item that is `verifying`, `publishing` or `done` is
`409 conflict` with `item <N> is <state> and cannot be abandoned`; one
already abandoned, `409 conflict` with `item <N> is already abandoned`.

### `POST /api/v1/items/{number}/pause`, `POST /api/v1/items/{number}/resume`

No body. A pause sets the item's pause flag, ends its running step and its
running session (recorded as interrupted), keeps its state and appends
`item.updated`; it answers once the item's step has returned and its
sessions' ends are recorded. A resume clears the flag, appends
`item.updated` and, unless the workspace is paused, carries out the
answers held while the item was paused and lets the item's step run
again. `200`
answers the item, whose `markers` hold `paused` while it is held. A
refusal is `409 conflict`: `item <N> is done`, `item <N> is abandoned`,
`item <N> is already paused` (also when its workspace is paused), `item
<N> is not paused`, `item <N> is paused with its workspace <slug>`. An
unknown item is `404 not_found`, a number that is not a positive integer
`400 invalid_request`.

A resume of a taken-over item also gives it back (see *Giving back*
below).

### `POST /api/v1/items/{number}/notes`

Tells a running item something its next session must follow, with
`{"text"}`: 1 to 20,000 Unicode code points, kept as given. A note never
interrupts a session: it is stored, handed as a finding of the person to
the package whose session comes next, and written to the item's thread as
the entry `note` (its text), which does not mark the thread unread. `201`
answers the note:

```json
{"id": 4, "item": 21, "text": "Keep the old log line",
 "time": "2026-11-28T10:00:00Z", "delivered": null}
```

`id` comes from a counter and is never given twice. `delivered` is
`{"session", "time"}` once a completed session was given the note, and the
entry `note_delivered` (`note <id>[, <id>…] given to session <session>`,
not marking the thread unread) says so. Several notes given before the
next session reach it together, in the order given. What a note starts
depends on the item's state:

| State | What the note does |
|---|---|
| `new`, `planning` | it is a finding for the planner's next revision; when the reviewer agrees while one waits, one more revision runs for it, and planning does not end while one waits. An item of kind `spec` takes no finding of the planner: its note waits and is handed to the implementer when the item becomes `ready`. A note the planner took as the planning ended, which no revision was given, is handed to the implementer once the item is `ready`, as a finding of the first implementation |
| `awaiting_approval` | the plan is sent back to the planner with the note, the open `plan` decision is closed as `superseded by a note`, and a new one opens when planning ends |
| `ready` | the first implementer session is given it beside the package |
| `implementing`, `reviewing` | it is the finding `note-<id>` of the next rework, which starts once the running session has ended, also when the gate and the reviewer had nothing to send back; a `reviewing` item is `implementing` at once. A `reviewing` item that the reviewer let move to `landing` meanwhile is treated as `landing` (below) |
| `landing` | the landing is withdrawn first: `nightshift-release` is reported `failed` with the summary `note from the owner`; then the item is reworked with the note (`landing -> implementing`) and every open decision of it is closed as `superseded by a note` |

A note to a paused or taken-over item is accepted and waits for its next
session. A note whose hand-over to the implementer did not complete, or
that no planner revision will carry, is handed to the implementer at the
item's next change while it is `ready`, `implementing` or `reviewing`, and
at the daemon's start.

| Status | `error_type` | When |
|---|---|---|
| `400` | `invalid_request` | a number that is not a positive integer; a body that is not a JSON object (`the body must be a JSON object`), holds another member (`a note has no member x; it has [text]`), has no `text` (`a note needs a text`) or one that is not a string (`text must be a string`); a text of 0 or more than 20,000 code points (`text must be 1 to 20,000 characters`) |
| `404` | `not_found` | no item has the number |
| `409` | `conflict` | `item <N> has landed; create a new item` for an item that is `verifying`, `publishing`, `done` or `abandoned`, or `landing` with a change that landed; for an item in `awaiting_approval` whose plan decision is answered and the answer not carried out yet, `item <N>: its plan decision is answered, and the answer is not carried out yet` |
| `503` | `hub_unavailable` | the hand-over failed while the hub is unavailable |
| `502` | `hub_error` | the hub did not withdraw the landing: the first line of its error |
| `500` | `internal` | the hand-over failed otherwise |

A refused note is not kept and writes no `note` entry; the same request
sent again once the cause is gone is accepted. What the hub did before
the hand-over failed stays: for a `landing` item whose rework fails, the
landing stays withdrawn (`nightshift-release` reported `failed`) and its
decisions stay open. For an item in `awaiting_approval` the close of its
`plan` decision, the plan's change and the move to `planning` are kept
together or not at all, so a send-back that fails leaves the decision
open and gives the planner nothing. Any other refusal changes nothing.

### `POST /api/v1/items/{number}/take-over`

Hands the item's branch to the person. No body. The take-over is stored
with the current version of the item's change, read from the hub; the
item is held by its pause flag, as by a pause: its running session is
ended, recorded as interrupted, no step runs and no session starts for it,
and a resume of its workspace leaves it held. It does not land either: the
landing condition `taken over` does not hold for it. The open decisions of
the kinds `session_failed`, `session_limit`, `review_disagreement`,
`blocked` and `conflict` are closed as `taken over`, the others stay open;
the entry `taken_over` (`taken over at version <n>; push to branch
<branch> of <git URL>, then run nightshift item resume <N>`, not marking the
thread unread) is written and `item.updated` appended. `200`:

```json
{"item": {"number": 21, "state": "implementing",
          "markers": ["paused", "taken over"], …},
 "git_url": "https://hub.example/git/acme/demo--i21.git",
 "branch": "item-21", "version": 3}
```

`item` is the whole item object, its state unchanged; its `markers` hold
`paused` and `taken over` until the item is given back, and `taken over`
is gone once it is abandoned. The person pushes to the branch with a
credential of their own: every push is a version of the item's change,
and nightshift starts nothing for it. A take-over a stopped daemon left
before its hold holds the item at the next start.

| Status | `error_type` | When |
|---|---|---|
| `400` | `invalid_request` | a number that is not a positive integer |
| `404` | `not_found` | no item has the number |
| `409` | `conflict` | `item <N> is <state>` (`verifying`, `publishing`, `done`, `abandoned`), `item <N> has no change yet`, `item <N> is already taken over` |
| `503` | `hub_unavailable` | `hub unavailable`: the version cannot be read |
| `502` | `hub_error` | the first line of the hub's error to the read of the version |

A refused take-over changes nothing.

**Giving back.** `POST /api/v1/items/{number}/resume` clears the flag of a
taken-over item as of any paused one, and ends the take-over; while the
item's workspace is paused, the take-over ends instead at the
workspace's resume, which lets the item go: the current
version is read from the hub, the take-over is kept with its end, the
entry `given_back` (not marking the thread unread) is written and
`item.updated` appended. Nothing is started for it; the item's step
continues:

| Case | Entry `given_back` |
|---|---|
| a version newer than at the take-over, the item `implementing`, `reviewing` or `landing`: every open decision of the item is closed as `superseded by version <n>`, and the steps gate and review the person's version as any other, with no implementer session before the gate | `given back with version <n> (taken over at version <m>); it is gated and reviewed` |
| a newer version, the item `planning`, `awaiting_approval` or `ready`: nothing is closed | `given back with version <n>; continuing with <state>` |
| no newer version | `given back; continuing with <state>` |
| the version cannot be read: nothing is closed | `given back; the hub could not be asked for the version; continuing with <state>` |

### The workspace's items

The workspace object carries `items`, the counts of the workspace's items
in each state other than `done` and `abandoned` (`{"ready": 2, "landing":
1}`, or `{}`). `DELETE /api/v1/workspaces/{slug}` is `409 conflict` while
the workspace has an item that is neither `done` nor `abandoned`, with
`workspace <slug> has open work items: <N> (<state>), …` in ascending order
of number; otherwise the workspace's items, its threads, their entries and
their decisions go with it, and `thread.removed` (`{thread}`) is appended
for each thread.

### `POST /api/v1/workspaces/{slug}/pause`, `POST /api/v1/workspaces/{slug}/resume`

No body. Pauses or resumes every item of the workspace, as the item routes
do, and appends `workspace.updated` (`{"workspace": "demo", "paused":
true}`). A pause answers once the steps of the workspace's items have
returned and their sessions' ends are recorded. An item paused by itself
stays paused at the workspace's resume.
`200` answers the workspace, whose `paused` is `true` after a pause and
`false` after a resume; every workspace object carries `paused`. `409
conflict`: `workspace <slug> is already paused`, `workspace <slug> is not
paused`; an unregistered slug is `404 not_found`.

## Sessions

Every agent session is recorded on the hub (a session of the item's
workspace, its role as `archetype`, its model, `{"item": <N>}` as
`metadata`), and in the item's thread as the entries `session_started`
(`<role> session <id> started on <model>`) and `session_ended` (`<role>
session <id> <outcome>[: <reason>], <tokens> tokens`), neither marking the
thread unread. The events are `session.started`, whose data is `session`
(the session's id), `item`, `workspace`, `role`, `model` and `step`, and
`session.ended`, whose data has these and `outcome` (`completed`, `failed`
or `interrupted`), `reason` (left out when empty) and `tokens`.

A session that belongs to no item, a rule's (see *The kind `rule`*), is
asked with a scope: a workspace, a thread and a key (`rule-<decision id>`).
It is recorded on the hub on the scope's workspace with `{"scope": <key>}`
as `metadata`, its entries go to the scope's thread, its events carry
`item` 0, and its tokens count toward the workspace's daily limit.

When a workspace's count of the day reaches its daily limit, the
workspace's thread gets one entry of the kind `daily_limit` per day,
unread: `daily limit reached: <count> of <limit> tokens`.

### `GET /api/v1/sessions/{id}/log`

`200`, `Content-Type: application/x-ndjson`: the lines the session wrote to
its standard output, in the order written, with `<redacted>` in place of
the session's token; for a running session, the lines so far. A session nightshift does not know, or an id that is not a UUID, is
`404 not_found` with `no session <id>`; a stream removed 30 days after the
session ended is `404 not_found` with `the stream of session <id> is no
longer kept`.

## Outcome numbers

### `GET /api/v1/stats`

The outcome numbers of each registered workspace in order of slug, or of
the one `workspace=<slug>` names, over the `days=<N>` times 24 hours before
the request (`N` from 1 to 365, 30 when absent). `200`:

```json
{"days": 30, "workspaces": [{"workspace": "demo", "done": 2, "abandoned": 1,
  "first_pass": 50, "sessions_per_item": 4, "reverted": 1, "taken_over": 1,
  "decisions_per_done_item": 1.5, "decision_wait_seconds": 7200,
  "creation_to_done_seconds": 50400, "tokens_per_done_item": 1175}]}
```

The done items are the workspace's items in `done` whose state began in
that time; for one workspace:

| Member | Counted as |
|---|---|
| `done`, `abandoned` | the items in that state whose state began in that time |
| `first_pass` | the share of the done items, in whole percent rounded to the nearest, for which no implementer session started after the end of the item's first implementer session that `completed` (an item without one counts) |
| `sessions_per_item` | the median, over the done items, of the sessions recorded for the item, of every role and outcome |
| `reverted` | the items whose thread holds, in that time, an entry `state` whose text begins `verifying -> awaiting_approval`, each once |
| `taken_over` | the items whose thread holds, in that time, an entry `taken_over`, each once |
| `decisions_per_done_item` | the answered decisions of the done items' threads divided by the number of done items, to one decimal |
| `decision_wait_seconds` | the median, over the decisions of the workspace's threads (its items' and its own) answered in that time, of the seconds from opening to answer |
| `creation_to_done_seconds` | the median, over the done items, of the seconds from creation to `done` |
| `tokens_per_done_item` | the median, over the done items, of the input, cache-creation and output tokens of the item's sessions |

A median of an even number of values is the mean of the two in the middle.
The four counts are `0` when nothing is counted; the six other members are
`null` when there is no done item, and `decision_wait_seconds` when no
decision was answered. A `days` that is not a decimal integer from 1 to
365 is `400 invalid_request`; a workspace that is not registered, `404
not_found`.

## The daily brief

Once a day, when the time in the daemon's time zone reaches `[brief].at`
(`08:00` unless configured) and no brief was made for that day, nightshift
looks back from that moment to the time of the brief thread's last `brief`
entry, or 24 hours when there is none. A `brief` entry carries the end of
its period as its time, so that the next period starts exactly where the
last one ended. When an item of any workspace was
created or changed its state in that period, or a decision is open, it
appends the brief as one entry of the kind `brief` to the brief thread,
marking it unread, and runs the notification command with the event
`brief` and the brief thread's path; otherwise it writes nothing. Either
way the day is recorded as made, and no later check that day makes one. A
brief whose time passed while the daemon was stopped is made at the next
start on that day; a day that passed entirely is not made up.

The text has one block per registered workspace, in order of slug; a list
with nothing in it is left out with its heading, while `tokens` and the
closing numbers are always there:

```text
brief 2026-11-27T07:00:00Z to 2026-11-28T07:00:00Z

demo
  done:
    #12 Add a greeting endpoint: change 41 is on origin as 7c1e9a2; 54200 tokens spent
      outside the plan: docs/api.md, internal/api/server.go
  reverted:
    #13 Cache the greeting
  abandoned:
    #14 Rename the endpoint
  decisions open:
    5 plan 1d 3h: Approve the plan for item 15?
  waiting:
    #15 awaiting_approval: decision 5 (plan)
    #16 ready: the daily limit
  tokens: planner 1200, implementer 50000, reviewer 3000, total 54200 of 50000000 a day
  last 30 days:
    done 4, abandoned 1
    first pass 75%, sessions per item 3
    reverted 0, taken over 1
    decisions per done item 1.5, decision wait 2h 10m
    creation to done 5h 3m
    tokens per done item 1200000
```

- `done:` the items that reached `done` in the period, each with the text
  of its last `published` entry and, on a line of its own, the files of its
  last evaluated version outside its plan, where there are any; `reverted:`
  the items whose thread holds, in the period, a `state` entry beginning
  `verifying -> awaiting_approval`; `abandoned:` the items that became
  `abandoned` in it; each list by item number.
- `decisions open:` every open decision of the workspace's threads, oldest
  first, with its age at the end of the period.
- `waiting:` every item neither `done` nor `abandoned` that waits: for its
  oldest open decision, else `taken over`, else `paused`, else what the
  scheduler reports (`a free session`, `the hub`, `the daily limit`, a
  start guard's reason).
- `tokens:` the tokens of the workspace's sessions that ended in the
  period, per role and in total, beside its daily limit; `last 30 days:`
  the outcome numbers as `nightshift stats` prints them.
- A duration is `<d>d <h>h` from 24 hours on, `<h>h <m>m` from one hour on,
  else `<m>m`, rounded down; the times of the first line are RFC 3339 UTC.

### `GET /api/v1/brief`

The brief of the time from the brief thread's last `brief` entry (24 hours
back without one) to the request, also when the daily brief would be left
out; it stores no entry, records no day and sends no notification. `200`:

```json
{"since": "…", "until": "…", "text": "brief … to …\n\ndemo\n…",
 "workspaces": [{"workspace": "demo",
   "done": [{"item": 12, "title": "…", "published": "change 41 is on origin as 7c1e9a2; 54200 tokens spent",
             "outside_plan": ["docs/api.md"]}],
   "reverted": [{"item": 13, "title": "…"}], "abandoned": [{"item": 14, "title": "…"}],
   "decisions": [{"id": 5, "kind": "plan", "question": "…", "opened_at": "…", "age_seconds": 97200}],
   "waiting": [{"item": 15, "state": "awaiting_approval", "waits_for": "decision 5 (plan)"}],
   "tokens": {"planner": 1200, "implementer": 50000, "reviewer": 3000, "total": 54200, "daily_limit": 50000000},
   "outcomes": {"workspace": "demo", "done": 4, "…": "as GET /api/v1/stats"}}]}
```

## Threads

A thread is the record of one item, of one workspace (for what concerns no
single item, such as the hub's outage) or of the installation (the daily
brief). It is a list of entries, each with a `seq` from 1, a time, a kind
and a text, which nightshift writes from what it did and what the hub
reported. A thread is **unread** from the first entry that marks it (an
item `done` or `abandoned`, a decision opened, a reminder, the hub's
outage, …) until it is read through `GET /api/v1/threads/{id}` or marked
read. Every entry appends the event `thread.updated` (`{thread, unread}`).

The thread object:

```json
{"id": 31, "path": "/api/v1/threads/31", "kind": "item",
 "workspace": "demo", "item": 12, "title": "Greeting drops the name",
 "unread": true, "last_activity": "2026-11-28T10:05:00Z",
 "open_decisions": [{"id": 5, "kind": "plan", "question": "…"}]}
```

`kind` is `item`, `workspace` (titled `workspace <slug>`) or `brief`
(titled `daily brief`, with `workspace` and `item` `null`). A list answers
`{"items": […], "next_cursor": <string or null>}` and is read on with
`cursor=<next_cursor>`.

A thread id that is not a positive decimal integer is `400
invalid_request`; one no thread has, `404 not_found`.

### `GET /api/v1/threads`

The threads, newest activity first, 50 to a page: `view=all` (the
default), `unread` or `action` (those with an open decision), and
`workspace=<slug>`, which leaves the brief thread out. An unknown view or a
cursor this API did not give is `400 invalid_request`; a workspace that is
not registered, `404 not_found`.

### `GET /api/v1/threads/{id}`

`200` with the thread, its `entries` (`[{seq, time, kind, text, unread}]`,
in order, `unread` true from the first unread entry on) and its
`decisions` in the order they were opened. The thread is then marked read;
the answer's `unread` is the mark as it was before the request.

### `POST /api/v1/threads/{id}/read`

Marks the thread read and answers `200` with it, as a list gives it. The
event `thread.updated` is appended only when it was unread.

## Decisions

A decision is a question to the person with fixed options. Other packages
declare its kind and options, open it on a thread and register the handler
that carries out each answer. It never takes an option by itself; it waits
until it is answered, or closed by the package that opened it.

```json
{"id": 5, "kind": "plan", "state": "open", "thread": "/api/v1/threads/31",
 "workspace": "demo", "item": 12,
 "question": "Approve the plan for item 12?",
 "evidence": [{"label": "draft change", "url": "https://…"},
              {"label": "reviewer's verdict", "text": "agree"}],
 "options": [{"key": "approve", "does": "activates the package",
              "comment_required": false, "recommended": true}],
 "blocks": "item 12", "opened_at": "2026-11-28T10:00:00Z",
 "answer": null, "closed_reason": null, "urgent": false}
```

`state` is `open`, `answered` or `closed`; `urgent` is true for a decision
listed before the others (the approval of a reverting change); `answer` is `{option, comment,
record, time}`. A decision keeps the options it was opened with. Opening one
writes the entry `decision_opened` (`<kind>: <question>`, marking the thread
unread) and appends `decision.opened`; an answer writes `decision_answered`
(`<kind>: <option>[: <comment>]`) and appends `decision.answered`; closing
writes `decision_closed` (`<kind>: closed: <reason>`) and appends
`decision.closed`. A decision open for 24 hours puts the entry
`decision_reminder` (`<kind>: open since <opened_at>: <question>`, marking
the thread unread) in its thread, and again every 24 hours; a daemon that
was stopped for days writes one.

An answer is stored first and carried out by its handler afterwards, within
5 seconds, without the request waiting for it, and at the next start when
the daemon stopped in between. A handler that returns an error is called
again every 30 seconds until it succeeds; the first failure is written to
the thread as `decision_effect_failed` (`<kind>: <option> could not be
carried out: <error>`).

### The kind `plan`

Planning ends in a decision of the kind `plan` on the item's thread, with
the question `Approve the plan for item <N>?` and `item <N>` as what it
blocks, while the item is `awaiting_approval`. Its options, in this order:

| Option | `does` | Comment |
|---|---|---|
| `approve` | `activates the package and makes the item ready` | |
| `revise` | `sends the plan back to the planner with your comment` | required |
| `abandon` | `ends the item without landing` | |

`approve` is recommended when the reviewer agreed; `revise` when it objected
to the end, when an activation failed, and for a decision that was opened
again. Its evidence, in this order:

| `label` | What |
|---|---|
| `plan` | `text`: the whole package rendered as Markdown |
| `draft change` | `url`: `<hub.endpoint>/api/v1/workspaces/<slug>/changes/<number>`; `text`: the change's ref (`demo#3`) |
| `files the tasks expect to touch` | `text`: the distinct `touches` of the package's tasks, one to a line, or `none` |
| `policy` | one entry for each rule the hub says those paths would select: `blocked by rule <name>`, or `likely to need your approval under rule <name>` for a rule that requires an approval; none for any other |
| `reviewer's verdict` | `text`: `agree` or `object` |
| `open finding` | for a plan the reviewer objected to the end, one entry for each finding of its last review: the finding, a line break and `planner's reply: <the reply>` (`no reply` without one) |
| `split off` | one entry for each part the planner left out of the package: `item <M>: <its title>` |
| `activation failed` | after an activation the spec tool refused: the last 50 lines of its output; after one refused because the item's branch moved since the plan was accepted: one line that names the branch's commit and the accepted one |

An answer is stored and carried out when the item's step is next called, so
an answer to the decision of a paused item takes effect at the resume.
`approve` activates the package on the item's branch of its fork, when the
branch is still at the commit the plan was accepted at, and moves the item
to `ready`; `revise` moves it back to `planning` with the comment
as a finding the planner must follow; `abandon` abandons the item, which
abandons its change on the hub.
A note to the item sends the plan back the same way and closes the
decision as `superseded by a note` (see `POST
/api/v1/items/{number}/notes`).

### The kind `blocked`

A version of an item's change that touches a path a policy rule blocks can
never land. nightshift opens a decision of the kind `blocked` on the item's
thread as soon as it reads the hub's evaluation of that version, before any
gate runs, with the question `Version <v> of item <N> touches paths that
rule <rule> blocks. Revise it or abandon the item?` (several rules are
joined with `, `) and `item <N>` as what it blocks. One decision is opened
per version, and the hub gets no check report for that version. Its options,
in this order:

| Option | `does` | Comment |
|---|---|---|
| `revise` | `starts the implementer with your comment` | required |
| `abandon` | `ends the item without landing` | |

`revise` is recommended. Its evidence: one entry `change <ref>` with the
change's `url`, then one entry `rule <name>` for each blocking rule, its
`text` the files that selected it, one to a line.

`revise` gives the implementer the comment as a finding it must fix, and an
item that was `reviewing` or `landing` is `implementing` again; `abandon`
abandons the item with the reason `blocked: abandoned by the person`.

### The kind `review_disagreement`

Every version that passed its gate is reviewed. From the third review in a
row that ends in `object` on, nightshift starts no further rework and opens
a decision of the kind `review_disagreement`, with the question `The
reviewer objected to item <N> <count> times. Whose side do you take?` and
`item <N>` as what it blocks; the item stays `reviewing`. Its options, in
this order, none requiring a comment:

| Option | `does` |
|---|---|
| `side_with_reviewer` | `gives the implementer one more session with the findings as binding` |
| `side_with_implementer` | `passes the review on your word` |
| `abandon` | `ends the item without landing` |

`side_with_reviewer` is recommended. Its evidence: one entry `change <ref>`
with the change's `url`; one entry `finding of the review of version <v>`
for each finding of the last review, with its file and line or its
criterion; and one entry `earlier finding <id>` for each finding of an
earlier review, with the implementer's reply to it (`<action>: <text>`).

`side_with_reviewer` sends the last review's findings back as findings the
implementer must fix; a further objection after it opens the decision again
at once, since an answer does not set the count back. `side_with_implementer`
reports the check `nightshift-review` as `passed` on the change's current
version with the summary `passed by the owner's decision:
side_with_implementer`, and the item is `landing`. `abandon` abandons the
item with the reason `review disagreement: abandoned by the person`.

The answer to a decision of either kind is carried out at once, and for a
paused item when it is resumed, in the order of the answers, except
`take_over`, which takes effect at once (see *The option `take_over`*). nightshift
never records an approval on the hub for a reviewer's verdict or for one of
these answers: a review is a check, and an approval a policy rule requires
stays a person's.

### Entries of the implementation and the review

While an item is implemented and reviewed, nightshift writes these entries
to its thread; none of them marks the thread unread:

| Kind | Text | When |
|---|---|---|
| `check` | `<name> <status> on version <v>: <summary>` | the hub took the report of `nightshift-gate` or `nightshift-review` (`passed` or `failed`) for a version |
| `reply` | `<finding id> <action>: <text>`, cut to 2,000 characters | an implementer's rework answered a finding (`fixed`, `declined`, `not_reproduced` or `failed`), whether or not the session was accepted |
| `outside_plan` | `outside the plan: <files>`: the first 50 in path order, joined with `, `, then ` and <n> more` | a version touches files no task of the package names in `touches`, and the list differs from the one last written |
| `overlap` | `overlaps change <workspace>#<number>` | the hub reports, after a gate, that the item's change overlaps another open change; once per other change |
| `fork_restored` | `fork expired: change <workspace>#<old> continues as <workspace>#<new>` | the item's fork had expired on the hub and was replaced by a new fork and a new change |

The moves are `state` entries as for every item: `ready -> implementing:
implementer session started`, `implementing -> reviewing: gate passed on
version <v>`, `reviewing -> landing: review passed on version <v>`,
`reviewing -> implementing: version <v> is not gated`, `<state> ->
implementing: rework: <n> findings (<sources>)` and `<state> ->
implementing: fork restored`. An open item an implementer's result lists
becomes a new item of kind `defect` in `new`, linked to the item
(`linked_item`), which stays `new` until `POST /api/v1/items/{number}/plan`.

### The landing

An item is `landing` once `nightshift-gate` and `nightshift-review` passed
on the current version of its change. nightshift lands it while these
conditions hold, evaluated in this order at each step of the item, the
evaluation stopping at the first that does not:

| Condition | Holds when | Marker |
|---|---|---|
| `paused` | neither the item nor its workspace is paused | `paused` (the scheduler's) |
| a condition another package registers | its function says so | its name |
| `workspace red`, `workspace held` | the workspace is `green`; `red` too for an item marked as a repair | `workspace red`, `workspace held` |
| `the hub` | the hub can be used with the worker token, and no read of the item's change or of the policy failed in the last minute | none |
| `workspace held` | the workspace's policy requires nightshift's three checks with `fresh_checks` in `default` and in every rule that does not block | `workspace held` |
| `origin sync` | a sync of the workspace from origin leaves its default branch `up_to_date`, `ahead` or `created`, or `fast_forward` to a tip on which the health command passed (see *Verifying and publishing*), and no sync of the workspace failed to pass in the last minute | `origin sync` |

The first three are read from the store and cost no request to the hub.
One item of a workspace at a time is between its sync and the hub's
answer to its land. A version on which `nightshift-gate` or
`nightshift-review` has no `passed` result reported on that version itself
is not landed: the item moves to `implementing` (`version <v> is not gated
and reviewed`), where it is gated and reviewed again. A change the hub
reports as `landed` moves the item to `verifying` with no land request.

When every condition holds, nightshift reports the check
`nightshift-release` as `passed` on the version with the summary
`conditions hold`, unless it reported that already for the version, and
asks the hub to land exactly that version (`expected_version`, and the
change's `session_id` when it has one; never `override` or `stack`). The
hub's answer decides what follows:

| Answer | What follows |
|---|---|
| landed | the item is `verifying` (`landing -> verifying: landed as <sha>`) |
| pending on an approval | a decision of the kind `approval`; the item stays `landing` |
| blocked by a rule | the decision of the kind `blocked` of the implementation |
| conflict | the first in a row goes back to the implementer; the second opens a decision of the kind `conflict` |
| the version is no longer current | the item is `implementing`, and the new version is gated and reviewed |
| anything else | the land is asked again 1 minute later, after the conditions; after the sixth failure in a row a `session_failed` decision of the step `land` carries each failure's reason |

While the release check is `passed` on a version that has not landed, a
condition that stops holding (`paused`, `workspace red`, `workspace held`,
or a registered condition's name) reports it `failed` with that name as the
summary, within 5 seconds, and at once for a pause; so a land asked by
other means than nightshift is refused by the policy. It is reported
`passed` again before the next land request.

A workspace whose policy lacks the three checks gets a decision of the
kind `policy` in its thread, and the notification command is run with the
event `workspace_held`, the workspace and the thread's path. A `green`
workspace is set `held` and its thread gets the entry `workspace_state`; a
`red` one stays `red`, with no entry. While that decision is open no second
one is opened and nobody is notified again.

### The kind `approval`

A land the hub answers as pending on an approval, for a version the person
has not approved already, opens a decision of the kind `approval` on the
item's thread, with the question `Approve version <v> of change
<slug>#<number>, which touches paths of rule <rules>?` (several rules are
joined with `, `) and `the landing of item <N>` as what it blocks. Its
options, in this order:

| Option | `does` | Comment |
|---|---|---|
| `approve` | `record your approval on the hub and land the change` | |
| `reject` | `record your rejection and send the change back with your comment` | required |
| `abandon` | `end the item without landing` | |

`approve` is recommended. Its evidence: one entry `change <slug>#<number>`
with the change's `url`, then one entry `rule <name>` for each requirement
that lacks an approval, its `text` the files that selected it, one to a
line.

`approve` records the verdict `approve` on the hub, on the version the
decision was opened for, with the approver token, and the item's next step
lands the change. `reject` records the verdict `reject` with the comment,
with the approver token, and starts the implementer with the comment as a
finding it must fix. `abandon` abandons the item with the reason
`abandoned at the approval decision`. An answer while the approver token
cannot be used, or that the hub refuses, is carried out again 30 seconds
later. When the item's fork expired while the decision waited, nothing is
recorded on the hub, since the change the person was shown is gone;
`reject` still sends the comment to the implementer. The answer to the
decision of a paused item is carried out when it is resumed, in the order
of the answers.

Another package can open an `approval` decision for a change of its own
(`OpenApproval` with an owner, such as a reverting change). For such a
decision `approve` and `reject` record the verdict on that change and
version with the approver token, and every answer, `abandon` included, is
then handed to that package; nightshift lands nothing, starts no rework and
abandons no item for it.

### The kind `conflict`

A land the hub answers with a conflict sends the hub's conflict report
back to the implementer as one finding it must fix: the target head, the
first commit that did not apply, one line `<path> (<kind>)` per conflicted
file and one line `#<number> <title>` per landed change that touched them.
The second conflict in a row of an item (counted since the item was created
or its last `retry`; answers that replayed nothing do not break the row)
starts no rework and opens a decision of the kind `conflict` on the item's
thread, with the question `Change <slug>#<number> conflicted with the main
branch twice in a row. Try once more?` and `the landing of item <N>` as
what it blocks. Its options, in this order, none requiring a comment:

| Option | `does` |
|---|---|
| `retry` | `start the implementer on the conflict once more` |
| `abandon` | `end the item without landing` |

`retry` is recommended. Its evidence: one entry `conflict of version <v>`
with the report as its `text`. `retry` counts the conflicts from zero and
sends the report to the implementer; `abandon` abandons the item with the
reason `abandoned at the conflict decision`. As for `approval`, the answer
to the decision of a paused item is carried out at its resume, except
`take_over`, which takes effect at once.

### The kind `policy`

The decision of a workspace held by its policy is on the workspace's
thread and belongs to no item. Its question is `The policy of <slug> does
not require nightshift's checks in: <names>. Adopt them?` (`default` first,
then each rule that does not block, joined with `, `), and it blocks `every
landing in <slug>`. Its options, in this order, none requiring a comment:

| Option | `does` |
|---|---|
| `adopt` | `add nightshift's three checks and fresh_checks to the rules that lack them` |
| `recheck` | `read the policy again; choose it after you changed the policy yourself` |

`adopt` is recommended. Its evidence: one entry per requirement that lacks
the checks, labelled with its name, its `text` `checks: <names, or none>;
fresh_checks: <true or false>`.

`adopt` reads the policy and writes it with the checks added, with
`If-Match` set to the revision it read; `recheck` reads it again and writes
nothing. Either way, a policy that then requires the checks makes a `held`
workspace `green` (a `red` one stays `red`), and one that still lacks them
keeps it `held` and opens a new `policy` decision with the requirements it
lacks now, without a notification. A write the hub refuses with `412`
(the policy changed since it was read), or a hub that cannot be used, is
carried out again 30 seconds later. The answer is carried out at once,
also in a paused workspace.

### Entries of the landing

None of these marks the thread unread:

| Kind | Thread | Text | When |
|---|---|---|---|
| `check` | the item's | `nightshift-release <status> on version <v>: <summary>` | the hub took a report of the release check, as for the other checks |
| `land` | the item's | `land of version <v>: landed as <sha>` | the hub landed the version |
| `land` | the item's | `land of version <v>: the version is no longer current` | the version read is not gated and reviewed, or the hub answered `version_mismatch` |
| `land` | the item's | `land of version <v>: waits for an approval under rule <rules>` | a land pending on an approval |
| `land` | the item's | `land of version <v>: blocked by rule <rules>` | a land blocked by a rule |
| `land` | the item's | `land of version <v>: conflict in <n> files` | a land answered with a conflict |
| `land` | the item's | `land of version <v> failed: <reason>` | any other answer: `<error_type>: <the attempt's error or the hub's message>`, `policy_blocked: check <name> is <status> under rule <rule>`, `policy_blocked: <counted> of <required> approvals count under rule <rule>`, `policy_blocked: blocked: <the landing's reason>`, or `land attempt <id> is still running` after 10 minutes |
| `workspace_state` | the workspace's | `green -> held: policy does not require nightshift's checks in: <names>` | the policy hold |
| `workspace_state` | the workspace's | `held -> green: policy adopted at revision <N>`, or `held -> green: policy requires nightshift's checks` | the answer to a `policy` decision released the workspace |

### Verifying and publishing

An item is `verifying` once its change landed on the hub. nightshift runs
the workspace's health command on a clone of the workspace at the landed
commit (`landed.sha`), keeping the last 200 lines of its output:

| Result | What follows |
|---|---|
| exit code 0 within the health timeout | the item is `publishing` |
| another exit code, or the timeout | the workspace is `red`, the notification command runs with `workspace_red`, the item and its thread's path, and one repair starts; the item stays `verifying` |
| the command could not be run (the clone failed, the hub is unavailable) | nothing is decided; the step runs again |

While a workspace is `red` nothing else lands in it and nothing is pushed.
Another `verifying` item of the workspace waits, and is verified on the
head of the default branch once it is `green` again.

**The repair** is a work item of the kind `defect`, linked to the item
(`parent: item <N>`), created with the text `Repair main after change
<ref>: the health command failed on <commit>` followed by the output. It
is implemented with the item's package, as a rework with one finding of
the source `health` (`health command failed on <commit> after change
<ref> landed`, the output with it), its sessions go before every other and
start although the daily limit is reached, and it lands although the
workspace is `red`. When it lands, the health command runs on its landed
commit: a pass makes the workspace `green` and both items `publishing`.

**The revert.** A repair item that waits on any decision but an `approval`
(its session failed twice, its review ended in disagreement, it is
blocked, it conflicted) has that decision closed with `repair ended; the
landing is reverted` and is abandoned; so is the end of a repair item the
person abandoned. Then, or when the health command fails on the repair's
landed commit, nightshift asks the hub to revert the repair's change,
where it landed, and then the item's. On each reverting change it reports
`nightshift-gate`, `nightshift-review` and `nightshift-release` as `passed`
on version 1, with the summary `revert after failed health command on
<the item's landed commit>`, and lands it. A land the hub answers as
pending on an approval opens an `approval` decision for the reverting
change, `urgent`, on the item's thread; `approve` lands it, `reject` and
`abandon` are a refused land. Once both have landed the health command runs
on the last one's commit: a pass makes the workspace `green`, abandons a
repair item that is `verifying`, and moves the item to `awaiting_approval`
with a `plan` decision that shows, after what the first one showed, the
evidence `health command output` and `failed on` (the entry `state`
`verifying -> awaiting_approval: reverted after failed health command`). An item imported from a spec
package has no plan to approve again: it is moved to `awaiting_approval`
with the unread entry `revert` `item <N> was reverted; its package was
imported and has no plan to approve again: abandon it and import a
corrected package`.

A failed health command after the reverts, a revert the hub refuses, a land
of a reverting change answered with anything but landed or pending on an
approval, and an approval answered `reject` or `abandon` leave the
workspace `red` and open a decision of the kind `main_red`.

**Publishing.** A `publishing` item of a `green` workspace, while no item
of it is `verifying`, no tip awaits its health command and the head of the
default branch (the hub's `head_sha`) is a commit the health command passed
on, has the workspace's default branch pushed to origin (`POST
…/branches/{name}/push`, never forced); a head no health command passed on,
moved by a landing since the item was verified, leaves the item
`publishing` while an item of the workspace is `landing`. A head no item is
landing, moved by a land nightshift did not ask for, has the health command
run on it first, as a tip a sync brought in has: a pass pushes it, a
failure makes the workspace `red` with a `main_red` decision on the
workspace's thread, and the item stays `publishing`:

| The hub's answer | What follows |
|---|---|
| `pushed`, `up_to_date` | the item is `done`; its fork is left to expire |
| `409 non_fast_forward` | one sync from origin and, when it lets work go on, one more push; the item stays `publishing` otherwise |
| `502 origin_unreachable`, `502 upstream_error`, `504 origin_timeout` | asked again 1 minute later, 5 further times; the sixth in a row is a refusal |
| any other error answer (`422 origin_rejected`, `502 origin_unauthenticated`, `502 origin_forbidden`, `502 origin_not_found`, …) | the workspace is `held`, the notification command runs with `workspace_held`, and a decision of the kind `origin` opens on the item's thread |

**A sync from origin**, before every landing and after a
`non_fast_forward`, leads to: nothing for `up_to_date`, `ahead` and
`created`; for `fast_forward`, the health command on the new tip before
anything lands, whose failure makes the workspace `red` with a `main_red`
decision on the workspace's thread, no item to blame and nothing repaired
or reverted; for `diverged`, the workspace `held` with an `origin` decision
on the workspace's thread naming both heads. A sync that fails (an error
answer, `reset`, `name_conflict`, or the default branch not reported) is
run again 1 minute later, 5 further times; the sixth failure in a row
holds the workspace with an `origin` decision on the workspace's thread.

A workspace has at most one open `main_red` and one open `origin`
decision. An answer to either for an item that is paused is carried out at
its resume; one in the workspace's thread at once.

### The kind `main_red`

The question is `Main branch of <slug> is unhealthy; resume when it is
repaired?` and it blocks `workspace <slug>`. Its one option, recommended:

| Option | `does` |
|---|---|
| `resume` | `runs the health command once more on the main branch` |

Its evidence: `health command output` (the last failed run's output) and
`commits tried`, one line per run of the health command (`<commit>:
<result>`, the result `passed`, `exited <N>` or `timed out`) and then one
per refusal (`revert of change <n> refused: <status> <error_type>:
<message>`, `land of change <n> answered <kind>[: <reason>]`, `land of change <n>:
approval answered <option>`). `resume` runs the health command on the
hub's `head_sha` of the default branch: a pass makes the workspace
`green`, and the item goes to `awaiting_approval` with its `plan` decision
where its change's revert landed, else to `publishing`; a failure leaves
the workspace `red` and opens a new `main_red` decision on the same thread.

### The kind `origin`

Its one option, recommended:

| Option | `does` |
|---|---|
| `retry` | `syncs from origin and pushes again` |

It blocks `workspace <slug>`. Its question and evidence `reason` name the
cause:

| Cause | Question | Evidence |
|---|---|---|
| a refused push | `Origin refused the push of <branch> of <slug>: <message>; retry?` | `reason`: `<error_type>: <message>` |
| a diverged origin | `Origin and the hub have diverged on <branch> of <slug>; retry when they are reconciled?` | `hub head`, `origin head` |
| the sixth failed sync | `The sync of <slug> from origin failed <N> times in a row: <reason>; retry?` | `reason` |

`retry` syncs once and pushes once, without the tries a minute apart: when
both succeed a `held` workspace is `green` and every `publishing` item of
it is pushed at its next step. The push follows a sync that passed only as
a step's does: while the workspace is `red`, an item of it is `verifying`
or the head is not a commit the health command passed on (run on a head no
item of it is `landing`, as the step runs it), no push is sent,
a `held` workspace is `green` all the same and the push is left to the
step of `publishing`; a `red` workspace stays `red` and gets no new
`origin` decision, its `main_red` decision holds it. Otherwise a new
`origin` decision opens on the same thread with the new reason (`The sync
of <slug> from origin failed: <reason>; retry?` for a failed sync), and
nobody is notified again.

### Entries of verifying and publishing

| Kind | Thread | Text | Unread |
|---|---|---|---|
| `health` | the item's, or the workspace's for a tip | `health command passed on <commit>` | no |
| `health_failed` | the item's | `health command exited <N> on <commit>`, `health command timed out on <commit>` | no |
| `repair` | the item's | `workspace <slug> is red; repair started for change <n>` | yes |
| `revert` | the item's | `repair did not help (<reason>); reverting change <n>`, with ` and change <m>` for a landed repair | yes |
| `workspace_green` | the item's, or the decision's | `workspace <slug> is green again` | no |
| `push` | the item's, or the decision's | `push of <branch> to origin: <result>` | no |
| `published` | the item's | `change <n> is on origin as <landed commit>; <N> tokens spent` | yes |

`<reason>` of `revert` is `session failed twice`, `review disagreement`,
`repair stopped: <kind>`, `repair abandoned`, `health command exited <N>`
or `health command timed out`; the tokens are the input, cache-creation and
output tokens of every session of the item and of the repair items of its
incidents. `push` and `published` are written before the item moves to
`done`.

### The kind `rule`

An answer given with `"record": true` to a decision of any kind but `rule`,
of a workspace's or an item's thread, is kept as a **rule** of that
workspace: one per decision, found when `decision.answered` is appended and
again at every start. nightshift creates the fork `<slug>--rule-<decision
id>` (`auto_change: false`; one there already is taken), chooses the
rule's target once from the fork's default branch (`adr` where
`docs/adr/` holds an entry, else `steering` where `.specs/steering.md`
exists, else `decisions`) and starts a planner session of the scope
`rule-<decision id>` on the branch `rule-<decision id>-<n>`, given the
input `rule` (`{decision, kind, question, answer, comment, target}`). The
session is started after the sessions of `ready` items, and not while the
hub is unavailable, the workspace is paused or its daily limit is reached.

When the session completed, the hub's diff of the branch against the
fork's default branch must hold exactly one file: for `adr` one added
directly in `docs/adr/`, for `steering` `.specs/steering.md` modified with
no line removed and no unchanged line after the first added one, for
`decisions` one added under `docs/decisions/`. Then nightshift opens the
change (`Rule: <question>`, intent `Recorded from decision <id>:
<question>`) and the decision of the kind `rule` in the thread of the
decision it came from:

- question `Add this rule to <slug>?`; evidence `rule` (the added lines),
  `file` (the path) and `change` (`<slug>#<number>`); recommended
  `approve`; it blocks `nothing`, and an open `rule` decision holds no
  item: it is not the item's `waiting_on`, and abandoning the item, a note
  or a give back does not close it (ADR 12).

| Option | `does` | Comment |
|---|---|---|
| `approve` | `lands the rule's change` | |
| `revise` | `has the rule written again with the comment` | required |
| `discard` | `abandons the rule's change` | |

A session that failed, or a branch whose diff holds no file (`no rule
written`), another file (`rule change touches <path>`) or the allowed file
in another form (`rule change alters <path>`), opens no change, and the
session is started once more, on a new branch, cloned afresh, while the
rule has no change; for a rule with a change, a session that leaves the
change at the version proposed is `no rule written` too. The second
failure in a row ends the rule, abandons its change where it has one and
writes `rule_failed`, and an allowed change sets the failures in a row
back to none. An interrupted session is
started again and counts as no failure. A `rule` decision answered with
`--record` starts no further rule.

`approve` lands the rule when its workspace is `green` and not paused, the
hub is available and the sync from origin before the landing passed; until
then it waits and reports nothing. nightshift then reports
`nightshift-gate`, `nightshift-review` and `nightshift-release` as
`passed` on the change's current version with the summary `rule approved
by the owner` and asks the hub to land that version. Once landed, the
health command runs on the landed commit and, when it passed, the default
branch is pushed to origin once, sent only while no item of the workspace
is `verifying` and the head of the branch is a commit the health command
passed on (ADR 12); a failure of either, or a push not sent, leaves the
rule landed, and its commit reaches origin with the next push of the
branch.
Any other answer of the land fails the rule and abandons its change.
`revise` has the session write the rule again on the change's branch with
the comment, and a new `rule` decision opens for the new version.
`discard`, or a `rule` decision closed unanswered, abandons the change.
A step of a rule the hub refuses, such as the fork's creation or the
abandon of its change, is asked again 30 seconds later, not before. The
rules of a workspace that is removed go with it.

The entries of a rule, in the thread of the decision it came from:

| Kind | Text | Unread |
|---|---|---|
| `rule_landed` | `rule for decision <id> landed as <commit>` | no |
| `rule_published` | `rule for decision <id> is on origin` | no |
| `rule_discarded` | `rule for decision <id> discarded` | no |
| `rule_failed` | `rule for decision <id> not written: <reason>; <reason>`, or `rule for decision <id> not landed: <kind>[: <reason>]` (the land's outcome: `conflict`, `pending_approval`, `pending`, `blocked`, `version_mismatch`, `failed`, or `change abandoned`) | yes |

### Writing back to the issue

For an item imported from an issue, and no other, nightshift writes to that
issue through the hub's forge routes, with the worker token:

| When | Comment |
|---|---|
| the item becomes `ready` from `planning` or `awaiting_approval` | `nightshift: the plan is approved. The work is change <number> of <slug> on <hub endpoint>.` |
| the item becomes `done` | `nightshift: done. Commit <landed commit> is on origin.`, then the issue is closed |
| the item moves from `verifying` to `awaiting_approval` | `nightshift: the change was reverted after a failed health command.` |
| the item becomes `abandoned` | `nightshift: the item was abandoned.` |

Each write is stored when the item moves and sent afterwards, its comment
with the `Idempotency-Key` `nightshift-forge-<write id>`, the close without
a body once the comment was taken; the writes of one item go in the order
they arose. A call that fails, or cannot be sent while the hub is
unavailable, is tried again every 10 minutes and never holds the item
back; one that still fails 24 hours after its first try is given up with
the entry `forge_failed` (`could not write to issue #<N>: <error_type>:
<message>`, not marking the thread unread). At a start, a `done` or
`abandoned` item of an issue with no write for that state gets one. No
labels are written.

### The option `take_over`

The kinds `session_failed`, `session_limit`, `review_disagreement`,
`blocked` and `conflict` carry one more option after their own:

| Option | `does` | Comment |
|---|---|---|
| `take_over` | `hands the item's branch to you; nothing runs for it until you resume it` | |

It is recommended only where the opener names it. Its answer takes the item
over as `POST /api/v1/items/{number}/take-over` does, at once, also for a
paused item, and closes no other decision. For an item that is taken over
already it does nothing. For an item with no change yet it writes the entry
`take_over_refused` (`take-over refused: item <N> has no change yet`,
marking the thread unread) and, unless a decision of that kind is open for
the item, opens the decision again with its question, evidence,
recommended option and what it blocks; a decision of that kind opened
after the answered one is the one it opened again, and the answer carried
out a second time writes nothing then; for an item that is `verifying`,
`publishing`, `done` or `abandoned` it writes `take-over refused: item <N>
is <state>`. While the version cannot be read the answer fails (`hub
unavailable`, or the first line of the hub's error) and is tried again
every 30 seconds.

### `GET /api/v1/decisions`

The open decisions, or every decision with `state=all`, 50 to a page, as a
list with `next_cursor`: the open decisions that are `urgent` first, then
every other one, each group oldest first. Any other `state` is `400
invalid_request`.

### `GET /api/v1/decisions/{id}`

`200` with the decision; an id no decision has is `404 not_found`.

### `POST /api/v1/decisions/{id}/answer`

`{"option", "comment"?, "record"?}` answers an open decision; `200` answers
the decision, `answered`. `record: true` keeps the answer as a rule of the
workspace (see *The kind `rule`*). The refusals, which change nothing:

| Status | `error_type` | When |
|---|---|---|
| `409` | `already_answered` | the decision is answered, whatever the body names; the body carries the first answer as `answer` |
| `409` | `conflict` | `decision <id> was closed: <reason>` |
| `400` | `unknown_option` | an option the decision does not have, or none |
| `400` | `comment_required` | the option requires a comment and there is none, or only white space |
| `400` | `invalid_request` | a body that is not a JSON object |
| `404` | `not_found` | an id no decision has |
