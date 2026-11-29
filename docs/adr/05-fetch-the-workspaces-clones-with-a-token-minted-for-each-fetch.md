# 05. Fetch the workspaces' clones with a token minted for each fetch

## Status

Accepted, 2026-11-28, as the repair of issue #18.

## Context

git of the workspaces' clones (the health command's clone and the import
clone) runs as the session user (ADR 04), and git needs a credential for
the hub. That credential was the worker token, in git's environment. Every
process of the session user, a running agent session among them, can read
the environment of another process of that user, so a session could read
the token that mints tokens, writes workspaces and reports checks. A session
must not be able to read a credential of the daemon.

Three ways were open: fetch as the daemon's user, and then the session user
cannot own the clones its commands run in; hand git the worker token
another way, such as a credential helper on a pipe, which still puts it in
the memory of a process of the session user; or give git a token that is
not the daemon's.

## Decision

- No process started through the daemon's `command.Runner` is given the
  worker or the approver token, in a variable, an argument or a file.
- A fetch of a workspace's clone authenticates with a token minted for that
  one fetch: bound to the workspace, holding `git:read` alone, with the
  hub's shortest lifetime (30 days), and revoked as soon as git has
  returned, before any other command runs in the clone
  (`hub.Client.WithFetchToken`, used by `workspace.Service.RunHealth` and
  `item.HubCheckout`).
- A push authenticates in the same way, with a token minted for that one
  push: bound to the task fork it goes to, holding `git:write` alone, with
  the same lifetime, and revoked as soon as git has returned
  (`hub.Client.WithPushToken`). The one push the daemon makes itself is the
  commit that activates an approved plan's package, to the item's branch on
  its task fork (`plan.Service`); the fetches of that fork's clone
  (`<clones>/<fork>.plan`) use `WithFetchToken` as every other fetch does.
  The package that specified the activation had it pushed with the worker
  token in git's environment; this rule is followed instead.
- A token that cannot be revoked fails the operation with the token's id in
  the error, after three tries while the hub gives no answer.

## Consequences

Each health run and each import of a package costs two more requests to the
hub, and a registration's request log holds a mint and a revocation around
its fetch. The worker token must own the workspace to mint its tokens,
which the registration's first check already requires, and must hold
`git:read` and `tokens:manage`, which the start check already requires.

A session can still read the fetch's token while git runs. It reads one
repository, the one the sessions of that workspace work on, and is dead
when the fetch ends. A daemon that dies between the mint and the
revocation leaves the token valid until it expires; nothing revokes it
later.

An activation costs four more requests to the hub, a mint and a revocation
around its fetch and around its push. The worker token must own the task
fork to mint its tokens, which it does, since the daemon creates the fork
with it, and must hold `git:write`, which the start check already requires.
A session can read the push's token while git runs, as it can the
fetch's. It writes one task fork, the one the item's own sessions push to
with their own tokens, never the workspace, and is dead when the push ends.
A push that fails leaves nothing on the hub and is made again, from what
the hub holds, with a new token.
