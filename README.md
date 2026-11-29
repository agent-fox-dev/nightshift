# Nightshift

nightshift owns a project's work on a [Parley](https://github.com/agent-fox-dev/parley)
hub, and a person steers it through an API. It is two programs:

- **`nightshiftd`**, the daemon. It starts only when its configuration, the
  hub and its two hub credentials are in order. It serves an authenticated
  HTTP API with a status and a resumable event stream, keeps running through
  a hub outage, and stops cleanly on a signal.
- **`nightshift`**, the command-line client of that API.

It runs on Linux and macOS.

## Quick start

Build both programs into `bin/` (Go 1.27):

```sh
make build
```

Mint two personal access tokens on the hub: a worker token and an approver
token, with the scopes [docs/configuration.md](docs/configuration.md) lists.
Then write `~/.nightshift/config.toml`:

```toml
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

Agent sessions run as the operating-system user `[sessions] user`, which
the daemon's user must be allowed to become with `sudo -n`, and `claude`
must run as that user ([docs/configuration.md](docs/configuration.md#sessions-and-their-user)).
`unisolated = true` in place of `user` runs them as the daemon's user, with
a warning at start.

Start the daemon and ask it for its status:

```sh
bin/nightshiftd
bin/nightshift status
```

```
nightshiftd <version>
hub: https://hub.example reachable
```

The version is the one `make build` takes from `git describe`, or `dev` for
a plain `go build`.

At its first start the daemon writes the client token to
`~/.nightshift/token`, which the client reads. Stop the daemon with
`SIGTERM` or `Ctrl-C`.

## Registering a workspace

nightshift works only in Parley workspaces you hand to it. Register one you
own with the command that must pass on its default branch; `--adopt-policy`
makes the hub's landing policy require nightshift's three checks:

```sh
bin/nightshift workspace add demo --health "make check" --adopt-policy
```

```
registered demo
policy adopted at revision 3
no path of demo is marked sensitive; every change lands without you
```

Every change nightshift lands needs only its own checks, except on the
paths you mark as sensitive. Mark them as a rule of the hub's policy, so
that a change touching them waits for your approval (or, with `--block`,
never lands):

```sh
bin/nightshift workspace protect demo "deploy/**"
bin/nightshift workspace show demo
```

`git` and `sh` must be installed on the daemon's machine.

## Work items and the inbox

Every piece of work is a work item with a number, a state and a thread you
can read: typed as text, imported from an issue of the forge, or imported
as an active spec package of the default branch.

```sh
bin/nightshift item new demo --text "Add a greeting endpoint"
bin/nightshift item import demo --issue 7
bin/nightshift item list
```

A defect or a change request is planned before any code is written: a
planner session writes a spec package for it in a task fork of the
workspace, under a package number nightshift gives, a reviewer with a fresh
context reads the package against your text, for up to three rounds, and
you get one decision of the kind `plan` that shows the package, its draft
change on the hub, the files it expects to touch and the policy rules those
files would select. `approve` activates the package and the item is
`ready`; `revise` sends it back with your comment; `abandon` ends the item.

```sh
bin/nightshift inbox --action
bin/nightshift decide 5 --option approve
bin/nightshift item new demo --kind defect --text "Greeting drops the name" --no-plan-approval
bin/nightshift item plan 13
```

With `--no-plan-approval` the item is planned and reviewed in the same way
and goes on without a decision when the reviewer agrees; when the reviewer
objected to the end you are asked all the same. Work too large for one
package is split: the remaining parts become new items, which wait until
you run `nightshift item plan <N>`. An imported spec package is planned
already and goes straight to `ready`.

A `ready` item is implemented without you: once the packages its package
depends on are finished on the default branch, an implementer session
implements the package with `af-impl` in the item's task fork and pushes.
nightshift believes the hub, not the session: the change must have a new
version and the package no open task. It runs the package's gate
(`speca`'s) on every version and reports it as the check `nightshift-gate`,
has a reviewer with a fresh context review every gated version and reports
`nightshift-review`, and sends work back to the implementer as findings
until both agree; then the item is `landing`. You are asked in two cases: a
version that touches a path a rule blocks (`blocked`: `revise` or
`abandon`), and a reviewer who objected three times in a row
(`review_disagreement`: `side_with_reviewer`, `side_with_implementer` or
`abandon`). A reviewer's verdict is a check, never an approval.

A `landing` item lands without you, while neither it nor its workspace is
paused, the workspace is `green`, the hub's policy still requires the three
checks and a sync from origin leaves the default branch `up_to_date`,
`ahead`, or `fast_forward` to a tip the health command passed on: nightshift reports `nightshift-release`
on the version and asks the hub to land exactly that version, and the item
is `verifying`. `nightshift item show` names what a waiting item waits for
(`workspace red`, `workspace held`, `origin sync`). You are asked when the
policy needs a person: an `approval` decision for a change on a protected
path (`approve`, recorded with the approver token, `reject` with a comment
for the implementer, or `abandon`); a `conflict` decision after two
conflicts in a row (`retry` or `abandon`); and a `policy` decision when the
policy no longer requires the checks (`adopt` or `recheck`), which holds the
workspace until you answer. nightshift never lands over the policy.

A `verifying` item is done only once origin has it. nightshift runs the
workspace's health command on the landed commit: when it passes the item
is `publishing`, the hub pushes the default branch to origin, and the item
is `done` with an unread entry naming the change, the commit and the
tokens spent. When it fails the workspace is `red`, nothing else lands or
is pushed, and nightshift starts one repair, a linked `defect` item
implemented ahead of everything else; when that does not make the branch
healthy it reverts the landing and the item is back before you with its
`plan` decision and the health command's output. You are asked only where
nightshift cannot go on by itself: a `main_red` decision for a branch the
revert did not heal (`resume` once you repaired it by hand), and an
`origin` decision for a refused push, a diverged origin or a sync that
keeps failing (`retry` once origin is in order). The notification command
hears `workspace_red` and `workspace_held`.

Where nightshift cannot go on by itself it asks you through a decision with
fixed options, which waits in the inbox until you answer it; nothing is
decided for you. `nightshift inbox` shows the decisions waiting for you
(`Action`) and the threads with something new (`Unread`); `nightshift
decide <id> --option <key>` answers one, and `nightshift watch` follows
what happens. Set `[notify] command` to be told when you are needed
([docs/configuration.md](docs/configuration.md)).

An answer given with `--record` is written back into the workspace's
repository as a rule (an ADR, a steering line or a file under
`docs/decisions/`), which lands only after you approved its text. Once a
day, at `[brief] at`, the brief thread gets one entry saying what finished,
what waits for you and what was spent; `nightshift brief` prints the same
for the time since, and `nightshift stats [<slug>] [--days <N>]` the
outcome numbers. An item imported from an issue comments on that issue
when its plan is approved, when it is done (and closes it) and when it was
reverted or abandoned.

## Documentation

- [docs/cli.md](docs/cli.md): both programs, their flags, exit codes and signals
- [docs/configuration.md](docs/configuration.md): the configuration file and the start checks
- [docs/api.md](docs/api.md): the HTTP API
- [docs/architecture.md](docs/architecture.md): packages, the start sequence, work items and the inbox, planning, implementation and review, workspaces and extension points
- [docs/adr/](docs/adr/): the decisions the code follows

## Development

```sh
make help    # list the targets
make check   # gofmt check, go vet, then every test
```
