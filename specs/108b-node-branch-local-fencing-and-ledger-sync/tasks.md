# Tasks: 108b — NodeActor local zero-RPC branch fencing + monotonic ledger sync + dead-zone-free DeleteRun

Legend: `[ ]` pending, `[x]` complete. Every story lists its **failing test tasks before** the
implementation tasks (Constitution V).

## Story A — NodeActor fences branch registration locally and delivers it asynchronously

- [x] A1 (RED) Write `internal/actor/node/branch_local_fence_test.go::TestNodeActor_AsyncRegisterBranchEnforcesProtectedSourcesAndPrefixWithoutUpwardRPC`:
      relay mode + `Dispatch.ProtectedSources=[{URL: repo, Branch:"main"}]`, `RunNotifier` bomb,
      assert protected-source rejection, foreign-owner rejection, own work/checkpoint acceptance in
      `<5ms`, relay publication, RunActor ledger landing, `PendingBranchRegs` drain.
- [x] A2 (RED) Run the focused test and record the observed failure.
- [x] A3 Add `ProtectedSources` to `DispatchSpec`/`StartOrResumeReq`, `RegisteredBranches` to
      `NodeEventNotification`/`PauseNodeResp`/`GetNodeStateResp`, `PendingBranchRegs` to
      `persistedNodeState` (+ `clone()`), and `BranchOutboxMessageID`.
- [x] A4 Add `asyncBranchOutbox`, `validateLocalManagedBranch`, `collectRegisteredBranchesLocked`
      and the snapshot stamping in `upsertPendingEventAck` / `PauseNode` / `GetState`.
- [x] A5 Rewrite `registerManagedBranch` (local fence + durable queue in async mode, unchanged
      synchronous path otherwise).
- [x] A6 Unify the head-of-line publisher (branch-first), `AckOutbox` two-queue settlement and
      `ReminderCall` routing.
- [x] A7 (GREEN) Re-run the focused test.

## Story B — RunActor merges node branch snapshots monotonically

- [x] B1 (RED) Write `internal/actor/run/branch_sync_test.go::TestRunActor_RecoveredEpochCheckpointWithDifferentBaseSHAMergesCleanly`.
- [x] B2 (RED) Run the focused test and record the observed failure.
- [x] B3 Add `mergeBranchEntriesIntoLedgerLocked`.
- [x] B4 Call it from `OnNodeEvent` before status reduction and persist transactionally.
- [x] B5 Make `RegisterManagedBranch` idempotent for older/identical replays.
- [x] B6 Propagate `ProtectedSources` in `prepareWorkerDispatchLocked` (`node.StartOrResumeReq`).
- [x] B7 (GREEN) Re-run the focused test.

## Story C — DeleteRun collects unsynced branches before planning cleanup

- [x] C1 (RED) Write `internal/actor/run/branch_sync_test.go::TestRunActor_DeleteRunCollectsUnsyncedBranchesFromRunningAndFailedNodes`.
- [x] C2 (RED) Run the focused test and record the observed failure.
- [x] C3 Reorder `DeleteRun` into the three blueprint phases.
- [x] C4 (GREEN) Re-run the focused test.

## Story D — Documentation

- [x] D1 Author `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`.

## Verification gates

- [x] G1 `gofmt -l .` prints nothing.
- [x] G2 `go vet ./...` clean.
- [x] G3 `go test ./internal/actor/node/... ./internal/actor/run/... ./internal/actor/relay/... ./internal/protocol/... ./internal/git/... -count=1` green.
- [x] G4 `go test ./... -count=1` green.
- [x] G5 Changed-file inventory recorded (no git commands executed).

## RED evidence

**A2 — `go test ./internal/actor/node/ -run TestNodeActor_AsyncRegisterBranch -count=1` (before A4/A5)**

```
branch_local_fence_test.go:221: expected: []git.SourceRef{{URL:"https://example.com/fenced.git", Branch:"main"}}
                                 actual  : []git.SourceRef(nil)
          Messages: the protected sources must be persisted into the dispatch spec
FAIL	github.com/lonegunmanb/sofa/internal/actor/node
```

After the fencing/outbox/scaffolding landed the same test still failed on behaviour only, exactly as
expected (no `OnNodeEvent` had been emitted after the registrations):

```
branch_local_fence_test.go:297: Should NOT be empty, but was []
          Messages: the node event must still reach the RunActor
```

**B2 — `go test ./internal/actor/run/ -run TestRunActor_RecoveredEpochCheckpointWithDifferentBaseSHAMergesCleanly -count=1`**

```
branch_sync_test.go:173: map[string]git.BranchEntry{ "sofa/base/run-branch-merge-recover/worker_w1_76242a18": ...,
  "sofa/ckpt/run-branch-merge-recover/worker_w1_76242a18/e2": ...}
  does not contain "sofa/ckpt/run-branch-merge-recover/worker_w1_76242a18/e1"
  Messages: the interrupted epoch checkpoint must stay in the ledger
```

**C2 — `go test ./internal/actor/run/ -run TestRunActor_DeleteRunCollectsUnsyncedBranchesFromRunningAndFailedNodes -count=1`**

```
branch_sync_test.go:239: []string{"sofa/base/run-branch-delete-unsynced/worker_w1_76242a18"}
  does not contain "sofa/ckpt/run-branch-delete-unsynced/worker_w1_76242a18/e1"
  Messages: the RUNNING node's unsynced checkpoint must be collected through PauseNode
branch_sync_test.go:240: does not contain "sofa/ckpt/run-branch-delete-unsynced/worker_w2_40effaf5/e1"
  Messages: the FAILED node's unsynced checkpoint must be collected through GetNodeState
```

## Verification gate output

```
$ gofmt -l .
(no output)

$ go vet ./...
(no output)

$ go test ./internal/actor/node/... ./internal/actor/run/... ./internal/actor/relay/... ./internal/protocol/... ./internal/git/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/run	1.012s
ok  	github.com/lonegunmanb/sofa/internal/actor/node	1.241s
ok  	github.com/lonegunmanb/sofa/internal/actor/relay	0.108s
ok  	github.com/lonegunmanb/sofa/internal/protocol	0.084s
ok  	github.com/lonegunmanb/sofa/internal/git	0.018s

$ go test ./... -count=1
(all packages ok, no FAIL lines)

$ go test ./internal/actor/node/ -run TestNodeActor_AsyncRegisterBranch -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/node	0.012s

$ go test ./internal/actor/run/ -run 'TestRunActor_RecoveredEpochCheckpointWithDifferentBaseSHAMergesCleanly|TestRunActor_DeleteRunCollectsUnsyncedBranchesFromRunningAndFailedNodes' -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.021s
```

## G5 changed-file inventory

Production (2 files, both inside the slice-108b scope):

- `internal/actor/node/types.go` — `ProtectedSources`, `RegisteredBranches`, `BranchOutboxMessageID`.
- `internal/actor/node/actor.go` — `PendingBranchRegs` + clone, `asyncBranchOutbox`,
  `validateLocalManagedBranch`, `collectRegisteredBranchesLocked`, `stampRegisteredBranchSnapshot`,
  `appendPendingBranchReg`/`removePendingBranchRegByID`/`isNodeOutboxEmpty`,
  `registerManagedBranchLocally`, unified `publishPendingNodeEventsAsync`/
  `branchOutboxEnvelope`/`nodeEventOutboxEnvelope`/`flushPendingNodeEventAcks`/`AckOutbox`,
  `PauseNodeResp`/`GetNodeStateResp` snapshots, `cloneDispatchSpec`/`mergeDispatchSpec`
  `ProtectedSources` propagation.
- `internal/actor/run/run_actor.go` — `ProtectedSources` on `node.StartOrResumeReq`,
  `mergeBranchEntriesIntoLedgerLocked`, `sameBranchRegistration`, `OnNodeEvent` merge + persist,
  three-phase `DeleteRun`.

Tests (2 new files; **no existing test file was modified**):

- `internal/actor/node/branch_local_fence_test.go` (new, `package node_test`).
- `internal/actor/run/branch_sync_test.go` (new, `package run_test`).

Specs: `specs/108b-node-branch-local-fencing-and-ledger-sync/**`.

Untouched: `internal/actor/registry/**` (slice 109), `.git/`, `.sofa/` control files, `go.mod`,
`go.sum`. No `git` command was executed.

Blueprint §3.2.8 verified by inspection: `internal/actor/run/run_actor.go` contains no
`ckpt_branch` pre-registration from the initial `rec.BaseSHA` (the only `git.KindCheckpointBranch`
use outside tests is `validateSeededLedgerEntryRun`, the pre-existing diverge seed validator), so
no code change was required.
