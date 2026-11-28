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

Where nightshift cannot go on by itself it asks you through a decision with
fixed options, which waits in the inbox until you answer it; nothing is
decided for you. `nightshift inbox` shows the decisions waiting for you
(`Action`) and the threads with something new (`Unread`); `nightshift
decide <id> --option <key>` answers one, and `nightshift watch` follows
what happens. Set `[notify] command` to be told when you are needed
([docs/configuration.md](docs/configuration.md)).

## Documentation

- [docs/cli.md](docs/cli.md): both programs, their flags, exit codes and signals
- [docs/configuration.md](docs/configuration.md): the configuration file and the start checks
- [docs/api.md](docs/api.md): the HTTP API
- [docs/architecture.md](docs/architecture.md): packages, the start sequence, work items and the inbox, workspaces and extension points
- [docs/adr/](docs/adr/): the decisions the code follows

## Development

```sh
make help    # list the targets
make check   # gofmt check, go vet, then every test
```
