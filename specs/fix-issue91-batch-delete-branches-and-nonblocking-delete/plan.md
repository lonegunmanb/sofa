# Implementation Plan: Batch Remote Branch Deletion and Non-Blocking Run Delete

## Constitution Check

- **Spec-First Delivery**: `spec.md`, `plan.md`, and `tasks.md` are authored before production edits.
- **Strict TDD**: Failing unit tests are added for Git batching, timeout, partial-failure pruning, REST defaults, and CLI behavior before implementation.
- **Pure Core & Real Boundaries**: Ledger pruning and cleanup grouping live in deterministic RunActor helpers; Git CLI invocation remains behind `CLIAdapter` and `GitAdapter` seams.
- **Single-Node & Distributed Parity**: RunActor behavior is shared by local and Dapr paths; REST/CLI only select async vs sync semantics.
- **Surgical Scope**: No changes to `fix_issue_90` sibling-owned packages (`internal/session/arbitration.go`, `internal/worker/spec/**`, `internal/worker/runner/arbitration*`, `internal/applyeval/**`, `internal/diverge/**`).

## Technical Context

- Go module: `github.com/lonegunmanb/sofa`
- Primary files:
  - `internal/git/cli.go` and a focused helper file for batch deletion
  - `internal/actor/run/run_actor.go` (`deleteCleanupBranches` and ledger pruning helper)
  - `internal/server/handlers.go` (`handleDeleteRun` default)
  - `internal/cli/ops_cmd.go` (`newDeleteCommand` async request + polling)
- Existing async-delete foundation in RunActor (`DeleteRun` `NoWait`, `finishDelete`, delete reminder) is reused unchanged except for branch cleanup batching/pruning.

## Architecture Decisions

1. **Optional batch interface instead of widening `GitAdapter`**: `RunActor` checks for a narrow `remoteBranchBatchDeleter` interface implemented by `git.CLIAdapter`. Existing test doubles and host adapters remain source-compatible; fallback per-branch deletion uses the same bounded-timeout and pruning helpers.
2. **Batch result carries confirmed deletions**: `DeleteRemoteBranches(ctx, repoURL, branches, auth) ([]string, error)` returns every branch confirmed absent/deleted before any error. This gives exact incremental progress for ledger pruning.
3. **Per-batch timeout**: `CLIAdapter` bounds `ls-remote` and each 50-ref push with a configurable timeout (default 60s, bounded by caller context). `RunActor` also bounds each batch/fallback call via an optional `RunOptions.DeleteBatchTimeout` (same default) so custom adapters cannot wedge `deleteInFlight`.
4. **Process-tree timeout**: Git commands run in their own Unix process group and cancellation kills the whole group; a bounded `WaitDelay` drains any remaining inherited pipes on all platforms so a Git/SSH child cannot extend the batch deadline.
5. **Partial multi-ref confirmation**: failed chunk pushes run `git push --porcelain` and parse only structured `-\t:refs/heads/<branch>\t[deleted]` records from stdout. A targeted `ls-remote --heads` for the chunk's exact refs (sharing the chunk deadline) is authoritative when it succeeds, so any still-listed ref is never confirmed; when the probe is unavailable, strictly parsed porcelain records (with exact `- [deleted] <ref>` default-status lines as a defensive fallback) are used, and hook diagnostics/rejections are never considered.
6. **Ledger pruning and tombstones**: `RunActor` filters `st.Ledger.Entries` for confirmed deletions and persists matching deleted-branch tombstones under `a.mu`. The load/prune/save transaction runs under a fresh bounded context derived from `context.WithoutCancel(ctx)`, so a caller canceled mid-cleanup still persists confirmed progress. Retry planning skips tombstones from stale NodeActor snapshots.
7. **Non-blocking retry**: delete reminder callbacks launch the detached cleanup goroutine instead of calling `DeleteRun` synchronously, preserving the durable reminder and `deleteInFlight` fence.
8. **REST default**: `handleDeleteRun` starts with `noWait := true`; `no_wait` query parsing overrides only when supplied.
9. **CLI polling**: `newDeleteCommand` always sends `no_wait=true`. Without `--no-wait`, it polls `GET /api/v1/runs/{run_id}` until status is `DELETED`; `--no-wait` exits after the `DELETING` response. Existing `--timeout` continues to bound individual HTTP calls.

## Project Structure

```text
specs/fix-issue91-batch-delete-branches-and-nonblocking-delete/
├── spec.md
├── plan.md
└── tasks.md
internal/git/
├── cli.go
├── branch_delete.go
├── process_unix.go
├── process_windows.go
└── branch_delete_test.go
internal/actor/run/
├── run_actor.go
├── branch_delete.go
├── async_delete_test.go
├── batch_delete_test.go
└── delete_cancel_progress_test.go
internal/server/
├── handlers.go
└── async_delete_api_test.go
internal/cli/
├── ops_cmd.go
└── cli_delete_test.go
```

## Complexity Tracking

No constitution violations. Batching is an internal optimization; fallback preserves compatibility with existing `GitAdapter` implementations.
