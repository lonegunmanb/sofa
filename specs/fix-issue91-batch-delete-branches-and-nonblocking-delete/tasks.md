# Tasks: Batch Remote Branch Deletion and Non-Blocking Run Delete

## TDD Order

- [x] T001 Add failing `internal/git` unit tests for batch refspec chunking (49/50/51), already-deleted refs, partial chunk failure result, and bounded per-batch timeout.
- [x] T002 Add failing RunActor tests for partial-failure incremental `st.Ledger` pruning and reminder retry deleting only remaining branches.
- [x] T003 Add failing REST tests proving omitted `no_wait` defaults to `true` while explicit `no_wait=false` remains synchronous.
- [x] T004 Add failing CLI tests proving default delete sends `no_wait=true` and polls to `DELETED`, while `--no-wait` returns immediately.
- [x] T005 Implement `CLIAdapter.DeleteRemoteBranches` with validation, ledger guard, one `ls-remote --heads`, 50-ref chunk pushes, already-deleted handling, and per-batch timeout.
- [x] T006 Implement `RunActor.deleteCleanupBranches` repo grouping, optional batch interface with bounded fallback, and incremental ledger pruning before partial-failure return.
- [x] T007 Default REST `handleDeleteRun` to `no_wait=true` while preserving explicit boolean override.
- [x] T008 Update `sofa delete` to request async deletion and poll to `DELETED` unless `--no-wait` is supplied.
- [x] T009 Run targeted tests, `gofmt`, `go vet`, and `go run ./scripts/check-go-quality.go`; fix all failures.
- [x] T010 Write `summary.md` in the artifact directory and `/.sofa/artifacts/summary.md`, verify all tasks are ticked, and checkpoint/complete work.
- [x] T011 Add failing regressions for a Git child inheriting stdio pipes past the batch deadline, mixed per-ref failed push status, stale NodeActor branch snapshots on retry, and a blocked cleanup adapter during a reminder retry.
- [x] T012 Configure Git process-group cancellation plus bounded pipe `WaitDelay` and verify the child-tree timeout regression.
- [x] T013 Confirm per-ref deletions after a failed multi-ref push with a targeted `ls-remote` check and push-status fallback.
- [x] T014 Persist confirmed-deletion tombstones so retry planning ignores stale node snapshots, and launch reminder cleanup detached while keeping the durable retry and in-flight fence.
- [x] T015 Re-run targeted package, race, integration, cross-platform compile, and `go run ./scripts/check-go-quality.go` verification; update summaries.
- [x] T016 Add failing regressions for caller cancellation during synchronous deletion losing partial ledger progress and for a misleading `[deleted]` hook diagnostic causing a still-present rejected ref to be confirmed.
- [x] T017 Persist confirmed-deletion ledger pruning and tombstones under a fresh bounded `context.WithoutCancel` transaction so cancellation cannot discard progress and a restart retries only unfinished refs.
- [x] T018 Make a successful exact-ref `ls-remote` probe authoritative on failed pushes and fall back only to strictly parsed `git push --porcelain` deletion records; verify with targeted, repeated, race, and integration tests, then update summaries.
