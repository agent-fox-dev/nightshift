# 03. Give the reviewer read_file beside the navigation tools

## Status

Accepted, 2026-11-28, with the sessions and the scheduler.

## Context

A review session reads a change; it must not run code or write to the
clone, or it would be a second implementer. The specification gives the
reviewer "the six file navigation tools and no other tool", the names
`tools.FileNavigationTools()` of `agentkit-go` v0.11.0 returns, and expects
the reviewer to read a file of its clone with `read_file`. Those six are
`list_files`, `find_files`, `search_files`, `file_outline`, `find_symbol`
and `find_references`. `read_file` is not one of them, so a reviewer given
exactly the six can find a file but cannot read it.

## Decision

The reviewer is offered `read_file` and the six names of
`tools.FileNavigationTools()`, taken from `tools.For` over its own clone,
and nothing else: no `write_file`, `edit_file`, `execute` or `run_command`
(`internal/session/review.go:reviewTools`,
`TestRun_ReviewsTheCommitInAFreshContext`).

## Consequences

A review can read every file of the commit it reviews, and still cannot
change the clone or run anything. When `agentkit-go` changes what
`FileNavigationTools` names, the reviewer's tools change with it; `read_file`
stays.
