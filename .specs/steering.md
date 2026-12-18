---
version: 1.0.0
gate_budget_seconds: 180
amendments:
  - version: 1.0.0
    date: 2026-11-28
    change: The full gate's budget is 180 seconds.
---

# Steering Directives

Project-level directives for every agent and skill working on this repository.
The shared directives come first; anything that is specific to this repository
lives in the **Repository Specifics** section at the end.

## Library Reuse

1. Before implementing any functionality, check whether it already exists in the codebase.
2. **Declared dependencies** — check the project's dependency manifest and existing imports before adding a new dependency.
3. **Standard library** — prefer the language's standard library over third-party alternatives.

## Target Platforms

The software MUST run on Linux or macOS systems.
Support for Windows or other operating systems is "best effort", but not a requirement.

## Documentation Freshness

After implementing any spec, you **must** update all affected documentation
before the session is considered complete. Outdated docs are treated as
regressions.

Before updating the documentation, run `make doc` first, to refresh the
generated API docs (see below).

**When to update:** Every time a spec implementation adds, changes, or removes
any of the items listed below, update the corresponding document in the same
session — not as a follow-up task.

| What changed | Update |
|---|---|
| REST endpoints or the public API added/changed/removed | `docs/api.md` |
| CLI commands, subcommands, or flags added/changed/removed | `docs/cli.md` |
| Config keys or env vars added/changed | `docs/configuration.md` |
| Architecture, package layout, or data flow changed | `docs/architecture.md` and/or relevant ADR |
| Setup, quickstart, or project overview changed | `README.md` |

Do not write tests that check whether a doc or PRD exists or what it says.

Write the actual content, never "TODO" or "TBD". A doc listed above that does
not exist yet is created, not skipped; a repository without a REST API or CLI
keeps the file anyway and says in one line that it has none. Run `make check`
after the doc updates.

## Tests and Spec Traceability

Specs are the input to an implementation, not the shape of its tests or its
comments. Once a spec is implemented, the code, its tests and the ADRs are
the record; the spec is archived.

- **Tests are organised by behaviour, not by spec.** A test file is named for
  the area of the production code it tests (e.g. `create`, `sync`, `access`),
  and a test for the behaviour it checks (e.g.
  `Create rejects a duplicate slug`). Do not create per-spec test files,
  smoke, property, phase or group files, or test names and comments that
  carry spec or test-case ids (`TS_01_17`, `01-REQ-4.1`). The variants of one
  behaviour are one table-driven (parameterised) test.
- **Every behaviour is tested once**, at the level where it lives: a handler
  through the router, a store function directly, a pure function directly.
  Keep end-to-end tests (a real server, a built binary, real credentials) for
  what only that layer proves. The test code of a module stays near the size
  of its production code.
- **Use the shared helpers** (named under Repository Specifics) for fixtures,
  credentials, requests, responses and seeds; a module keeps one helpers file
  for what is specific to it. Create another module's tables with that
  module's schema function, never by copying its DDL.
- **Do not test artefacts**: no tests of an import graph, a build tag, the
  presence of a helper, a struct's fields, a documentation file's content, or
  that a module boundary holds.
- **Production comments give the reason, not a citation.** No spec or
  requirement ids in code comments; where a decision is the reason, cite the
  ADR.
- **Traceability lives with the work.** The map from a spec's test ids to the
  tests that cover them is written in the commit that implements the task,
  not in the code.

## Test Suite Cost

The full test suite runs before anything lands, so its cost is paid on every
package. Keep it proportional to the code, not to the history of the
repository.

- **Tests are independent and parallel-safe** unless they say why not: in Go
  `t.Parallel()`, in Python safe under `pytest-xdist`, in JavaScript no shared
  mutable state between files.
- **An expensive fixture is built once** per process (a migrated database, a
  repository, a key pair) and copied or cloned per test, not rebuilt.
- **The full suite stays within the gate budget**, 120 seconds unless this
  file's frontmatter sets `gate_budget_seconds`; a frontmatter holds a
  `version` and its `amendments` with it, or it is malformed (see
  `docs/configuration.md` of the spec tool). A full gate over
  the budget, or one that grew by more than half on a branch, is a test-cost
  finding: a minor defect that reaches someone.

## Generated Docs

`make doc` writes the API reference of every publicly accessible module of the
repository (no internal modules, no examples) to `docs/generated/`, one text
file per module, using the language's own doc tool. The files are committed to
git.

Their purpose is orientation: **when you start working on this repository, use
`docs/generated/` to find your way around.** It is the cheapest way to see which
modules exist, what each one is for and which types, functions and constants
it exports, before reading any source. Prefer it to scanning directories or
grepping for declarations.

- Never edit these files by hand; they are overwritten by `make doc`.
- Treat them as possibly stale: the code is authoritative. If a file disagrees
  with the source, regenerate it.
- Run `make doc` and commit the result whenever a change adds, removes or
  alters an exported identifier or a module's doc comment.

## Repository Specifics

- **Language and layout.** Go (the module `github.com/agent-fox-dev/nightshift`),
  the programs in `cmd/`, everything else under `internal/`. `make check` runs
  the gofmt check, `go vet` and every test; `make help` lists the targets.
- **Shared test helpers.**
  - `internal/hubtest`: the fake Parley hub (readyz, personal access tokens,
    the token route, a request log, `Stop`/`Start` on one address). Extend it
    with the hub routes a package needs, rather than faking the hub again.
    It also holds:
    - **workspaces**: `AddWorkspace(t, hubtest.Workspace{…})` answers
      `GET /api/v1/workspaces/{slug}` (with `access` per caller and `hub_url`
      pointing at its own git endpoint) and `POST …/sync` (a scripted result
      or error); `UpdateWorkspace` changes one.
    - **a git endpoint**: every workspace carries a real repository, served
      by `git http-backend` at `/git/<org>/<slug>.git` behind HTTP Basic with
      a token holding `git:read` or `git:write`; the repository fixture is
      built once per test process and copied. `AddRepository`, `Repository`,
      and on a `*Repository` `AddCommit`, `Head`, `Commits` and `SetAnswer`
      (an error status or `Hang`); `Fetches()` counts a run of git requests
      as one fetch.
    - **the landing policy**: `GET`/`PUT /api/v1/workspaces/{slug}/policy`
      with revisions from 0, `ETag`, `If-Match` (`412 revision_mismatch`) and
      the format's validation (`400 invalid_policy` with `details`);
      `Policy`, `SetPolicy`, `ReplacePolicy`, `OnPolicyGet`, `OnPolicyPut`,
      `FailNextPolicyPut` and `PolicyPuts`.
    - **agent sessions**: `POST /api/v1/sessions` (an id replayed answers
      `200`), `…/usage` (`409 session_not_active` after the end),
      `…/complete`, `POST /api/v1/workspaces/{slug}/tokens` (bound to the
      slug, the exact-name subset rule, `expires` in days) and `DELETE
      /api/v1/user/tokens/{token_id}`; `Session`, `Sessions`, `Usage`,
      `MintedTokens`, `SetError(route, …)`. Forks are workspaces with
      `Kind: "fork"`; `Pushes()` records each push's credential, refs and
      push options; `AddCommitTo` and `BranchHead` on a `*Repository`.
    - **forks, refs and changes**: `POST /api/v1/workspaces/{slug}/forks`
      (the name's format, `409 conflict`, the caller as the fork's owner,
      who, like the parent's owner and as in Parley, reads it only while
      they can read the parent, the fork's repository a copy of its
      parent's with a git endpoint of its own), `GET …/scm/refs/{name}` (`404 ref_not_found`), `POST
      …/changes` (drafts, `400 source_not_found`, `409 change_exists` with
      `details`) and `POST …/changes/{number}/abandon` (`409
      change_closed`), each scriptable with `SetError(RouteCreateFork |
      RouteRef | RouteOpenChange | RouteAbandonChange, …)`; `Fork`, `Ref`,
      `Change` and `Changes`. `OnChangeGet(slug, fn)` runs `fn` on every
      `GET` of a change before the hub looks at it, to push a version or
      script an error between two reads of a client.
    - **the request log**: `Requests()`, and for a test's assertions
      `Sent(method, suffix)` (the requests of a method whose path ends in
      the suffix), `LastSent(t, method, suffix)` and `Request.JSON(t)` (the
      body of an API request as a JSON object; `Request.Body` holds it as
      sent; `Request.IdempotencyKey` its `Idempotency-Key` header).
      `FailNext(route, ErrorAnswer)` queues a one-shot error of any route
      `SetError` scripts, answered before its sticky one.
      `Lose(t, client.Ready)` stops the hub for one request of the
      client, which marks it unreachable there, and starts it again.
    - **the policy's evaluation**: `POST …/policy/evaluate` answers the
      requirements the workspace's stored policy selects for the paths
      (`SetPolicy`): one for each rule with a glob in `paths` and none in
      `exclude` that matches (`**` is any number of path segments), with
      the paths it holds for, and `default` for the paths no rule selects.
      `SetEvaluation(slug, …)` scripts the requirements in place of that,
      whatever the paths; `SetError(RouteEvaluatePolicy, …)` scripts an
      error; `Evaluations(slug)` gives the paths of each request.
    - **a change's versions, checks and diff**: `GET` and `PATCH
      …/changes/{number}` (a version for every head of the source branch,
      recorded by the push, the commit or the test's `AddCommitTo` that
      moves it, and by a read for a branch moved in the repository itself; `base_sha`, `paths` and `landing`
      with the requirements the stored policy selects, `block` among
      them; `include=versions,overlaps`), `PUT …/checks/{name}` (one
      result per version and name) and `GET …/diff?format=patch`, each
      scriptable with `SetError(RouteChange | RouteSetChange |
      RouteReportCheck | RouteChangeDiff, …)`; `Versions`, `SetOverlaps`,
      `Check`, `Checks` and `SetDiff`. A version's head stays in the
      target repository under `refs/parley/changes/<number>/<version>`.
    - **files, refs and commits**: `GET …/scm/file` and `…/scm/tree` (100
      entries a page) at any revision, `GET …/scm/diff` (`base`, `head`,
      `mode` `merge_base` or `direct`: the files with their status,
      counts and patch, no renames; `404 ref_not_found` for a revision
      the repository lacks), `POST …/scm/refs` (`409
      ref_exists`) and `POST …/scm/commits` (`expected_head_sha` for a
      branch that exists, `409 ref_moved`; `400 empty_commit` unless
      `allow_empty`), with `RouteFile`, `RouteTree`, `RouteDiff`,
      `RouteCreateRef` and `RouteCommit`.
    - **a fork's lifetime**: `PATCH /api/v1/workspaces/{fork}` with `ttl`
      (`RouteSetWorkspace`, `Workspace.TTL`), and `ExpireFork(t, slug)`,
      which removes a fork as the hub's expiry does: the fork answers
      `404`, its draft and open changes are abandoned and their versions
      stay readable in the parent.
    - **landing**: `POST …/changes/{number}/land` and `GET
      …/lands/{id}` (`RouteLand`, `RouteLandAttempt`). `ScriptLand(slug,
      number, LandAnswer{…}…)` queues scripted answers (`200` landed,
      `202` running with the later reads of the attempt, `409
      land_conflict` with a `ConflictReport`, `policy_blocked` with a
      status and requirements, `version_mismatch`, `land_in_progress`,
      `503 land_failed`, `400 unknown_session`, any other refusal, each
      with the attempt in `error.details`; `Hold` keeps one until it is
      closed). With no queue the hub works the answer out: `version_mismatch`
      for an `expected_version` that is not current, `policy_blocked` while
      a requirement the stored policy selects is not satisfied by the
      recorded checks and approvals (an approval counts when its credential
      created no version; `SetVersionCreator`), else landed, the change
      then `landed` with `landed.sha`. `LandRequests(slug, number)` gives
      each land request with its bearer, `Query` and body; `SetLanded`
      lands a change by other means. A change read with `include=checks`
      answers the results that apply to its current version, each with the
      version it was reported on.
    - **approvals**: `POST …/changes/{number}/approvals` (scope
      `changes:approve`, `201` for a credential's first verdict on a
      version, `200` for its replacement; `RouteApprovals`) and
      `Approvals(slug, number)`, each verdict with its credential, version
      and comment. `RoutePolicy` scripts an error of the policy's read.
    - **reverts, pushes and the origin head**: `POST
      …/changes/{number}/revert` (`RouteRevert`: a reverting change from
      `revert/<number>` at version 1, built on the default branch's head,
      with `reverts` and the original's `reverted_by`; `409
      already_reverted` with `reverted_by` in `details`, `409
      change_not_landed`, `400 nothing_to_land`, `409 revert_conflict`),
      whose land moves the default branch to it; `POST
      …/branches/{name}/push` (`RoutePush`) against an origin head per
      workspace (`OriginHead`, `SetOriginHead`; `up_to_date`, `pushed`,
      which moves it, `409 non_fast_forward`), with `ScriptPush(slug,
      PushAnswer{…}…)` queueing answers; `LandOnDefault(t, slug, number)`
      lands a change on the default branch (its head when the branch is
      an ancestor of it, else a commit on top of the branch with the
      head's tree), and with `Workspace.LandsOnDefault` every land of a
      workspace moves the default branch to the change's head only when
      the branch is an ancestor of it, and otherwise leaves the branch
      where it is while the change is landed at its head.
    - **the forge's issues**: `AddIssue(slug, Issue{…})` answers `GET
      …/issues/{number}` and its `…/comments` pages (`404
      forge_not_found` for an issue it was not given); `POST
      …/issues/{number}/comments` (`RouteIssueComment`, scope
      `forge:write`, `201 {url}`, a request whose `Idempotency-Key` was
      answered before answers `200` with that answer and posts nothing)
      and `POST …/issues/{number}/close` (`RouteIssueClose`, a body's
      `comment` posted first, closing a closed issue succeeds);
      `Issue(slug, n)` with its `State` and `PostedComments(slug, n)`.
  - `internal/gate/gatetest`: `WriteSpeca(t, dir)` writes a fake `speca`
    into a directory to put first on `PATH` (`Dir`, `Path`, `Runner(t)`
    for a `command.Runner` that finds it); `Print(t, outputs...)` (one per
    run, the last repeated), `Exit`, `Sleep` and `Do` (shell commands run
    as a gate's own are) script it, `Pass(summary)`,
    `Fail(summary, tail)` and `Envelope` build what it prints, and
    `Runs(t)` gives each run's arguments, directory, `HEAD` and state
    directory.
  - `internal/session/sessiontest`: `Main(m)` (a test binary started as the
    session helper runs it; call it from `TestMain`), `HelperOptions`,
    `NewClaude` (a fake `claude` that records each call's arguments and
    directory and runs the test's `Script`, with `$rec`, `$prompt` and
    `arg <flag>`), `Bin`, `Env` and `PathWith` for the helper's environment,
    and `NewFaux` (a scripted reviewer's provider, `Script`, `Requests`,
    `Env`).
  - `internal/store/storetest`: `storetest.Path(t)` and `storetest.Open(t)`
    give a copy of a store migrated once per test process with every
    registered migration; `OpenAt(t, path)` opens one at a path and closes
    it when the test ends, and `StopAt(t, st, on, when)` refuses a
    statement as a stop of the daemon there would, until it is resumed.
  - `internal/stats/statstest`: what the tests of `internal/stats` and
    `internal/brief` seed, at a time each call gives: `New(t, st, ws,
    start)` (the real item service, inbox and session records on a
    settable `Clock`, the kind `test` declared), `Create`, `Walk`, `Move`,
    `Entry`, `Open`, `Answer` and `Session`. `NewClock(t)` is the
    settable clock (`Now`, `Set`, `Add`) every package's tests use.
  - `startDaemon` in `internal/daemon/e2e_test.go`: the daemon run in-process
    on port 0 against a fake hub in a temporary directory, with `status`,
    `nightshift` (any client command against it), `signal`, `stop`,
    `openStream` and `appendEvents` on its handle; `withWorkspace(t, slug)`
    gives the files of a fake hub holding a workspace with a repository.
    The daemons of these tests run sessions unisolated with a fake `claude`
    (`writeConfig` writes the roles and `[sessions] unisolated = true`;
    `daemon.Env` takes `HelperEnv`, `RunAs`, `SessionGrace` and
    `HelperOptions`), and `Daemon.Scheduler()` and `Daemon.Sessions()` give a
    test the scheduler, to register steps in `Env.Wire`, and the session
    service; `newSessionFlow` gives a hub with the workspace `demo`, its
    forks, a fake `claude` and a `Faux`; `newPlanFlow` gives the same
    without seeded forks, with the daemon's planning steps registered, a
    fake `claude` that writes, revises and pushes a fixture package and
    writes its result file, and a scripted reviewer. `daemon.Env.NoPlanSteps`
    starts a daemon without the planning steps, for a flow that creates
    items and moves them by hand, and `daemon.Env.NoImplSteps` one without
    the steps of `ready`, `implementing` and `reviewing`, the start guard
    `dependency`, the fork pass and the fork's restore, for a flow that
    registers steps of its own for those states. `newImplFlow` gives a hub
    whose `main` holds a finished package and one that depends on it, a
    fake `claude` that implements the package, pushes and writes its
    result file, a fake `speca` and a scripted reviewer; `ready` seeds its
    item with a fork and a draft change. `daemon.Env.NoLandSteps` starts a
    daemon without the step of `landing`, its pause function and its pass,
    for a flow whose items must stay `landing`; `landsItems` starts one that
    lands and neither plans nor implements, and `landingItem` seeds an item
    in `landing` with an open change whose gate and review passed.
    `daemon.Env.NoPublishSteps` starts a daemon without the steps of
    `verifying` and `publishing`, for a flow whose items must stay
    `verifying` (`landsItems` sets it); `verifyingItem` and `landedItem`
    land an item's change on `main` and walk it to `verifying`, and `spent`
    records a session's tokens for an item.
  - `internal/impl/impltest`: what the tests of `internal/impl`,
    `internal/review` and `internal/daemon` share. `Package{ID, Name}` is a
    fixture package built through afspec once per test process (`Needing`,
    `Touching`, `Finished`, `Begun`, `Sealed`, `Intent`; `Files(t)`,
    `Build()` and `Tree(t, pkgs...)` give its files by path); `Scheduler`
    is the stub scheduler (`Then` scripts the next session, `Asked`,
    `AskedAs(role)`, `Accepted`, `Recorded`, `Pause`, `Let`, `Resume`,
    `Step`, `Guard`, `Woken`, `Suspend` (a pause that calls the functions
    registered with `OnPause`), `PauseWorkspace(slug, workspaceOf)` (a
    workspace's pause, for the items the lookup places in it), and `OnRequest`, `OnPaused` and `OpenWith`
    for a test's hooks); `Registered` is a workspace source of slugs;
    `WriteFiles(dir, files)` and `WriteTree(t, files)` write files by
    path. Use them rather than building a package or stubbing the
    scheduler again.
  - `internal/impl/helpers_test.go` and `internal/review/helpers_test.go`:
    the impl or review service over a store copy with the real item
    service, inbox, change service and the fake hub, with the stub
    scheduler and the fixture packages of `internal/impl/impltest`.
  - `internal/land/helpers_test.go`: the land service over a store copy
    with the real item service, inbox and workspace service, the fake hub
    holding `demo` and `other`, `impltest.Scheduler` and recording stubs of
    the notifier, the item's change and package 06's functions;
    `landingItem` gives an item in `landing` with an open change at version
    2 on which gate and review passed, a policy requiring the three checks
    and a sync that passes.
  - `internal/plan/helpers_test.go` and `internal/change/helpers_test.go`:
    a plan or change service over a store copy with a real item service and
    inbox and the fake hub; in `internal/plan` also a fake session runner
    (`fakeSessions`), fixture packages built through afspec once per
    process (`plannerPackage`) and the test binary re-executed as
    `activate-package`.
- **Sandboxed runs.** Where the default Go build cache is not writable, set
  `GOCACHE` to a writable directory (for example `$TMPDIR/go-build`).
