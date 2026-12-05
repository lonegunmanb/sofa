# Tasks: 108b — NodeActor local zero-RPC branch fencing + monotonic ledger sync + dead-zone-free DeleteRun

Legend: `[ ]` pending, `[x]` complete. Every story lists its **failing test tasks before** the
implementation tasks (Constitution V).

## Story A — NodeActor fences branch registration locally and delivers it asynchronously

- [ ] A1 (RED) Write `internal/actor/node/branch_local_fence_test.go::TestNodeActor_AsyncRegisterBranchEnforcesProtectedSourcesAndPrefixWithoutUpwardRPC`:
      relay mode + `Dispatch.ProtectedSources=[{URL: repo, Branch:"main"}]`, `RunNotifier` bomb,
      assert protected-source rejection, foreign-owner rejection, own work/checkpoint acceptance in
      `<5ms`, relay publication, RunActor ledger landing, `PendingBranchRegs` drain.
- [ ] A2 (RED) Run the focused test and record the observed failure.
- [ ] A3 Add `ProtectedSources` to `DispatchSpec`/`StartOrResumeReq`, `RegisteredBranches` to
      `NodeEventNotification`/`PauseNodeResp`/`GetNodeStateResp`, `PendingBranchRegs` to
      `persistedNodeState` (+ `clone()`), and `BranchOutboxMessageID`.
- [ ] A4 Add `asyncBranchOutbox`, `validateLocalManagedBranch`, `collectRegisteredBranchesLocked`
      and the snapshot stamping in `upsertPendingEventAck` / `PauseNode` / `GetState`.
- [ ] A5 Rewrite `registerManagedBranch` (local fence + durable queue in async mode, unchanged
      synchronous path otherwise).
- [ ] A6 Unify the head-of-line publisher (branch-first), `AckOutbox` two-queue settlement and
      `ReminderCall` routing.
- [ ] A7 (GREEN) Re-run the focused test.

## Story B — RunActor merges node branch snapshots monotonically

- [ ] B1 (RED) Write `internal/actor/run/branch_sync_test.go::TestRunActor_RecoveredEpochCheckpointWithDifferentBaseSHAMergesCleanly`.
- [ ] B2 (RED) Run the focused test and record the observed failure.
- [ ] B3 Add `mergeBranchEntriesIntoLedgerLocked`.
- [ ] B4 Call it from `OnNodeEvent` before status reduction and persist transactionally.
- [ ] B5 Make `RegisterManagedBranch` idempotent for older/identical replays.
- [ ] B6 Propagate `ProtectedSources` in `prepareWorkerDispatchLocked` (`node.StartOrResumeReq`).
- [ ] B7 (GREEN) Re-run the focused test.

## Story C — DeleteRun collects unsynced branches before planning cleanup

- [ ] C1 (RED) Write `internal/actor/run/branch_sync_test.go::TestRunActor_DeleteRunCollectsUnsyncedBranchesFromRunningAndFailedNodes`.
- [ ] C2 (RED) Run the focused test and record the observed failure.
- [ ] C3 Reorder `DeleteRun` into the three blueprint phases.
- [ ] C4 (GREEN) Re-run the focused test.

## Story D — Documentation

- [ ] D1 Author `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`.

## Verification gates

- [ ] G1 `gofmt -l .` prints nothing.
- [ ] G2 `go vet ./...` clean.
- [ ] G3 `go test ./internal/actor/node/... ./internal/actor/run/... ./internal/actor/relay/... ./internal/protocol/... ./internal/git/... -count=1` green.
- [ ] G4 `go test ./... -count=1` green.
- [ ] G5 Changed-file inventory recorded (no git commands executed).

## RED evidence

(filled in while running the focused tests before implementation)

## Verification gate output

(filled in after implementation)
