# Configuration

`nightshiftd` reads one TOML file: `~/.nightshift/config.toml`, unless
`--config <file>` names another. The `nightshift` client reads no
configuration file; see [cli.md](cli.md) for its flags and environment.

## Keys

| Key | Meaning | Default |
|---|---|---|
| `listen` | the address the API listens on | `127.0.0.1:7878` |
| `token_file` | where the client token is kept | `~/.nightshift/token` |
| `clones_dir` | where the clones of the workspaces are kept, one directory per slug | `~/.nightshift/clones` |
| `[store] path` | the daemon's store, one SQLite file | `~/.nightshift/store.db` |
| `[hub] endpoint` | the Parley hub's base URL | none, required |
| `[hub] worker_token` | the worker token | none, required |
| `[hub] approver_token` | the approver token | none, required |
| `[notify] command` | the command that tells the person they are needed (see *Telling the person*) | none: nothing is run |
| `[roles.planner] model` | the model the planner's `claude -p` runs | none, required |
| `[roles.implementer] model` | the model the implementer's `claude -p` runs | none, required |
| `[roles.reviewer] provider` | the reviewer's `agentkit-go` provider: `anthropic`, `openrouter` or `ollama` | none, required |
| `[roles.reviewer] model` | the reviewer's model, a model id or a tier name | none, required |
| `[sessions] user` | the operating-system user sessions, the gate and the health command run as (see *Sessions and their user*) | none |
| `[sessions] unisolated` | `true`: run sessions as the daemon's user | `false` |
| `[sessions] dir` | where the items' clones and the sessions' files are kept | `nightshift` in the session user's home directory; `~/.nightshift/work` without a user |
| `[sessions] stall` | how long a session may write nothing before it is ended, a Go duration | `"30m"` |
| `[sessions] max_tokens` | the tokens one session may use | `10000000` |
| `[sessions] max_parallel` | the sessions that run at once, over all workspaces, 1 to 16 | `3` |
| `[items] max_sessions` | the implementer and reviewer sessions of one item between two answers of the person, 2 to 100 | `12` |
| `[limits] daily_tokens` | the daily token limit a workspace gets at its registration | `50000000` |
| `[gate] timeout` | how long one command of a package's gate (its linter, its tests) may run, a Go duration | `"30m"` |
| `[brief] at` | the time of day, `HH:MM` on the 24-hour clock in the daemon's time zone, the daily brief is made at (see *Telling the person*); anything else fails the start check `config` with `config: brief.at must be HH:MM` | `"08:00"` |

A leading `~/` in `token_file`, `clones_dir`, `[store] path` and
`[sessions] dir` is the home directory of the daemon's user. With a session
user and no `clones_dir` in the file, the workspaces' clones are kept in
`<sessions.dir>/workspaces`, where that user can write. The parent directories of the store and the token file
are created with mode `0700` where they do not exist.

```toml
listen = "127.0.0.1:7878"

[store]
path = "~/.nightshift/store.db"

[hub]
endpoint = "https://hub.example"
worker_token = "parley_pat_<token_id>_<secret>"
approver_token = "parley_pat_<token_id>_<secret>"

[roles.planner]
model = "opus"

[roles.implementer]
model = "sonnet"

[roles.reviewer]
provider = "anthropic"
model = "opus"

[sessions]
user = "nightshift-agent"
```

## Sessions and their user

Every agent session (a planner's, an implementer's, a reviewer's), and the
gate and the health command, which run code a session wrote, run as the
operating-system user `[sessions] user`, not as the daemon's user, so that
they cannot read the daemon's configuration, its client token or its store.
The daemon starts each of them as
`sudo -n -H -u <user> -- <path of nightshiftd> session-helper`, so the
daemon's user must be allowed to run exactly that without a password, for
example with this `sudoers` line:

```
nightshift ALL=(nightshift-agent) NOPASSWD: /usr/local/bin/nightshiftd session-helper
```

The helper gets the command, its directory and its variables on its
standard input, never on a command line. The command's environment holds
`HOME`, `USER`, `LOGNAME` and `PATH` as the helper has them, `PWD`, and the
variables nightshift gives it, and nothing of the daemon's own environment.
The items' clones (`<sessions.dir>/items/<N>/clone`) and the sessions'
files belong to the session user.

With `unisolated = true` and no `user`, sessions run as the daemon's user,
through the same helper without `sudo`. The daemon then prints `warning:
sessions run as the daemon's user and can read its credentials` at start,
and the status reports `"isolation": "unisolated"`. A `user` wins over
`unisolated = true`.

`claude` must run as the session user: the planner and the implementer are
`claude -p` sessions. The reviewer runs inside the helper through
`agentkit-go`; its process is given the daemon's environment variables whose
names begin with `ANTHROPIC_`, `OPENROUTER_` or `OLLAMA_`, and no others, so
the provider's credential is one of those. A missing credential fails the
review session with the provider's error; it is not checked at start.

A session's git authenticates with a token nightshift mints for it on the
item's fork (`git:write`, a reviewer's `git:read`), and revokes when the
session ends. The hub lets a token grant only the scopes it holds by exact
name, so the worker token must hold `git:read` beside `git:write` for
reviews, and `tokens:manage` and `sessions:write` for every session.

The worker token itself is never given to git or to any command run as the
session user. A fetch of a workspace's clone, for a health command or an
import, uses a token minted for that one fetch on the workspace
(`git:read`, named `nightshift fetch of <slug>`) and revoked when the fetch
ends; one the hub could not revoke is named in the error and expires after
30 days.

## Limits

- **A session** writes nothing to its output for `[sessions] stall` and it
  is ended, failed with the reason `stalled`. It reaches `[sessions]
  max_tokens` and it is ended, failed with `token limit`. Its tokens are its
  input, cache-creation and output tokens; cache reads are not counted.
- **Parallel sessions**: at most `[sessions] max_parallel` run at once. When
  more wait, repairs start first, then items in `implementing` or
  `reviewing`, then `ready` items by the time they became ready, then the
  others by their creation.
- **Per item**: once an item has started `[items] max_sessions`
  implementer and reviewer sessions (interrupted ones and ones that failed
  at their start included, planners not) since the later of its move to
  `ready` and the last answer to any of its decisions, no further one starts
  and a `session_limit` decision asks the person (`continue` or `abandon`).
- **Per workspace and day**: each workspace's input, cache-creation and
  output tokens are counted per day of the daemon's time zone, as the
  sessions report them, so a running session counts and one that crosses
  midnight is split between the two days. At the workspace's daily limit
  (`--daily-tokens` of `workspace add` and `workspace set`, by default
  `[limits] daily_tokens`) no further session of it starts, except a
  repair's, until the next midnight or until the limit is raised above the
  count; running sessions finish. The workspace's thread gets one unread
  entry `daily limit reached: <count> of <limit> tokens` per day.
- A failed session is started once more; after the second failure in a row
  of an item's step a `session_failed` decision asks the person (`retry` or
  `abandon`).

## Telling the person

When `[notify] command` is set, the daemon runs it with `sh -c`, as the
daemon's user, each time a decision opens (`decision_opened`), a decision's
24-hour reminder is written (`decision_reminder`), and the hub has been
unreachable for 15 minutes (`hub_unreachable`, once per outage), and a
workspace is held because its landing policy no longer requires
nightshift's checks (`workspace_held`, with the workspace and its thread,
once while its `policy` decision is open, and when origin refused a push,
diverged from the hub or failed its sixth sync in a row, once while its
`origin` decision is open), and a
workspace turns `red` because its health command failed on a landed commit
or on a tip a sync brought in (`workspace_red`, with the workspace, the
item where there is one, and its thread, once per failure), and the daily
brief is written (`brief`, with the brief thread's path and neither a
workspace nor an item, once a day at `[brief] at` when there is something
to say).

```toml
[notify]
command = "~/bin/tell-me"

[brief]
at = "07:30"
```

The command gets one JSON document on its standard input, which is then
closed: `event`, `time` (RFC 3339, UTC) and, where there are any,
`workspace`, `item`, `thread` (the thread's URL path) and, for the two
decision events, `decision`:

```json
{"event": "decision_opened", "time": "2026-11-28T10:00:00Z",
 "workspace": "demo", "item": 12, "thread": "/api/v1/threads/31",
 "decision": {"id": 5, "kind": "plan",
              "question": "Approve the plan for item 12?",
              "options": ["approve", "revise", "abandon"]}}
```

Nothing waits for the command, and it runs once per event. It runs in a
process group of its own, which is ended when the command exits, when it
has run for 30 seconds, and when the daemon stops. A command that fails is
noted on the daemon's stderr in one line, and not run again for that event:

```
notify: decision_opened: exit 3: <first line of its error output>
notify: decision_opened: timed out after 30s: <first line of its error output>
notify: decision_opened: <the error starting it>
```

A key under `[notify]` other than `command` fails the start check `config`.

The health command after a landing and the push to origin have no keys of
their own: they run the workspace's health command with its timeout
(`nightshift workspace set`), and a push or a sync that failed is tried
again 1 minute later, 5 further times, which is not configured.

## Clones of the workspaces

The daemon runs a workspace's health command in a clone of it under
`clones_dir/<slug>`, fetched from the hub's git endpoint with the worker
token and brought to the commit in question, detached, with untracked and
ignored files removed. The clone is kept between runs, and removed with the
workspace. At start the daemon removes the clones under `clones_dir` (the
directories holding a `.git` directory) that belong to no registered
workspace; anything else there is left as it is. Before git works in a kept
clone, its `.git/config` is written anew and its hooks are removed, so that
nothing a health command wrote into `.git` runs with the token. `git` and `sh` must be installed on
the daemon's machine. git and the health command run as the session user,
and the clone's directory is made and removed through the same helper, so
it belongs to that user.

`nightshift item import --spec` reads the spec package from a second clone,
`clones_dir/<slug>.import`, brought to the hub's tip of the default branch.
It belongs to no registered slug, so a start of the daemon removes it, and
the next import clones it again.

Planning reads each item's fork through a clone of the daemon's own,
`clones_dir/<fork slug>.plan` (`clones_dir/demo--i12.plan`), never through
the session's clone. It too is removed by a start of the daemon and cloned
again when it is next needed, and removed for good when its item is done or
abandoned. Planning adds no configuration key.

## The two hub tokens

Both are personal access tokens of the person's Parley account
(`parley_pat_<token_id>_<secret>`), and they must be two different tokens.

- The **worker token** is what nightshift uses for everything it does
  itself. It holds `workspaces:write`, `git:write`, `git:read`,
  `changes:write`, `checks:write`, `tokens:manage`, `forge:write`,
  `sessions:write` and `audit:read`, by these exact names. It is not bound
  to a workspace and does not hold `changes:approve`. Its `forge:write` is
  what the write-back to an imported issue uses (its comments and its
  close); the workspace needs a forge credential on the hub for those to
  reach the forge, and a write the hub refuses is tried again for a day,
  then noted in the item's thread.
- The **approver token** is used only to record the person's approval. It
  holds `changes:read` and `changes:approve`.

The worker token reads both tokens' scopes from the hub
(`GET /api/v1/user/tokens/{token_id}`). The approver token sends one request
on that route, and any answer but `401` is taken as the hub accepting it.

`SIGHUP` makes the daemon read the two tokens from the file again (see
[cli.md](cli.md#signals)).

## The start checks

At start the daemon runs these checks in order, and stops at the first one
that fails. A failure ends the process with exit code 1 and one line on
stderr, `<check>: <reason>`. Nothing has been started at that point: no
listener, no store, no token file.

**`config`** fails when:

| Cause | Line |
|---|---|
| the file is missing or unreadable | `config: open <path>: no such file or directory` (the error names the file) |
| the file is not valid TOML | `config: <path>: <the decoder's error>` |
| a key the daemon does not know | `config: unknown key "hub.endpont"` |
| a required key is missing | `config: hub.endpoint is not set` (then `hub.worker_token`, `hub.approver_token`) |
| a limit out of its range | `config: sessions.max_parallel must be between 1 and 16`, `config: items.max_sessions must be between 2 and 100` |
| `[brief] at` that is not `HH:MM` from `00:00` to `23:59` | `config: brief.at must be HH:MM` |
| a limit not above zero | `config: sessions.stall must be greater than 0` (also `sessions.max_tokens`, `limits.daily_tokens`, `gate.timeout`) |

**`hub`** asks `GET <endpoint>/readyz` and fails unless it answers `200`
within 10 seconds: `hub: connection refused`, `hub: readyz answered <status>`
or `hub: timeout`.

**`credentials`** fails with the first of these reasons that applies:

1. `credentials: worker token is not a personal access token` (also `approver token …`)
2. `credentials: worker and approver are the same token`
3. `credentials: worker token: 401 unauthenticated`
4. `credentials: approver token: 401 unauthenticated`
5. `credentials: worker token is bound to a workspace`
6. `credentials: worker token lacks tokens:manage` (the hub refused its read of its own token as `insufficient_scope`)
7. `credentials: worker token must not hold changes:approve`
8. `credentials: worker token lacks <scope>`: the first missing scope, in the order listed above
9. `credentials: approver token lacks <scope>`: `changes:read`, then `changes:approve`

Any other answer to these reads fails as `credentials: <worker|approver>
token: <status> <error_type>`.

**`roles`** fails with the first of:

1. `roles: planner names no model` (then `implementer`, `reviewer`)
2. `roles: reviewer names no provider`
3. `roles: unknown provider "<name>"`: the provider, trimmed and in any
   case, is none of `anthropic`, `openrouter` and `ollama`

**`sessions`** asks these questions in order and fails at the first:

1. `sessions: no user configured; set [sessions].user or [sessions].unisolated`
2. `sessions: user "<name>" does not exist` (another failure of the lookup:
   `sessions: cannot look up user "<name>": <error>`)
3. `sessions: user "<name>" is the daemon's user`
4. `sessions: cannot run as "<name>": <first line of the error>`: a probe
   (`true`) run through `sudo` did not exit 0, or did not answer within 30
   seconds (`…: timeout`), which also bounds each `test -r` below
5. `sessions: user "<name>" can read <path>`: the configuration file, the
   client token file and the store, in that order, tried with `test -r` as
   that user; a file that does not exist yet counts as not readable
6. `sessions: claude is not available to "<name>": <first line of the error>`:
   `claude --version` as that user did not exit 0, or did not answer within
   30 seconds (`…: timeout`)

With `unisolated = true` and no user, only the last question is asked, as
the daemon's user, and the warning line follows the checks.

After the checks the daemon opens the store, writes the client token where
none exists and listens. A failure there ends it the same way, with
`store: <error>`, `token: <error>` or `listen: <error>`.
