# Issue #91 — Batch Remote Branch Deletion and Non-Blocking Run Delete

## Summary
- Added `git.CLIAdapter.DeleteRemoteBranches` (`internal/git/branch_delete.go`) with URL/branch validation, ledger deletability guard, one `git ls-remote --heads` prefilter per repository, idempotent already-absent refs, 50-ref batched `git push --porcelain` deletions, configurable per-batch timeout (default 60s), and confirmed-deleted progress returned on partial failure.
- Hardened batch timeouts (`internal/git/cli.go`, `internal/git/process_unix.go`, `internal/git/process_windows.go`): Git runs in its own Unix process group so cancellation kills the Git/SSH tree, and `WaitDelay` bounds any surviving child holding inherited stdout/stderr pipes.
- Failed multi-ref pushes parse only structured `git push --porcelain` deletion records (`-\t:refs/heads/<branch>\t[deleted]`) from stdout, ignoring hook diagnostics and rejection records. A targeted `ls-remote --heads` for the chunk's exact refs is authoritative when it succeeds, so a rejected ref that still exists is never pruned; strictly parsed Git deletion records (porcelain stdout or exact default `- [deleted] <ref>` status lines) are used only when the probe is unavailable.
- Updated `RunActor` cleanup (`internal/actor/run/branch_delete.go`, `internal/actor/run/run_actor.go`) to group targets by normalized repository, use an optional batch-delete seam with bounded per-branch fallback, persist confirmed-deletion tombstones, and prune `st.Ledger` incrementally. Confirmed-progress load/prune/save runs under a fresh bounded `context.WithoutCancel` context, so caller cancellation during synchronous deletion still persists completed refs for a restart to skip. Retry planning ignores stale NodeActor snapshots that still report tombstoned branches.
- Delete reminder callbacks now launch retry cleanup on a detached goroutine without holding the reminder actor turn across Git/S3 I/O, while preserving the durable reminder and `deleteInFlight` fence; `finishDelete` short-circuits an already-`DELETED` state.
- Changed REST `DELETE /api/v1/runs/{run_id}` (`internal/server/handlers.go`) to default `no_wait=true` (async `DELETING` + durable delete reminder), while an explicit `no_wait=false` retains synchronous compatibility.
- Changed `sofa delete` (`internal/cli/ops_cmd.go`) to always request `no_wait=true` and poll `GET /api/v1/runs/{run_id}` until `DELETED`; `--no-wait` returns immediately after the `DELETING` acknowledgement.
- Updated `docs/architecture-contract.md` and added Spec-First artifacts under `specs/fix-issue91-batch-delete-branches-and-nonblocking-delete/`.
- Preserved sibling isolation: no changes to `fix_issue_90`-owned paths.

## Verification
- `go test ./internal/git ./internal/actor/run -count=1` — PASS
- `go test ./internal/git -run 'TestCLIAdapterDeleteRemoteBranches' -count=10` — PASS
- `go test ./internal/actor/run -run 'TestRunActorDeleteRunCallerCancelPersistsConfirmedProgress|TestRunActorDeleteRunPartialBatchFailurePrunesLedgerAndRetriesRemaining|TestRunActorDeleteRunRetryIgnoresStaleNodeSnapshotForPrunedBranch|TestRunActor_DeleteReminder' -count=10` — PASS
- `go test -race ./internal/git -run 'TestCLIAdapterDeleteRemoteBranches' -count=1` — PASS
- `go test -race ./internal/actor/run -run 'TestRunActorDeleteRun|TestRunActor_DeleteReminder' -count=1` — PASS
- `go test -tags=integration ./internal/git -run TestCLIAdapterWorkspaceRevertPushContainsAndDeleteIntegration -count=1` — PASS
- `gofmt -l` on changed Go files — clean; `go vet ./internal/git ./internal/actor/run` — PASS
- `go run ./scripts/check-go-quality.go` — PASS (0 staticcheck issues; incremental 23 affected packages green)
- Changed functions remain within the `.golangci.yml` hard gates (`funlen <= 80`, `gocognit <= 30`).
