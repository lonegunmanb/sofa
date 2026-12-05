# Quickstart: 108b verification

## 1. Focused tests (RED before implementation, GREEN after)

```bash
go test ./internal/actor/node/... -run 'TestNodeActor_AsyncRegisterBranchEnforcesProtectedSourcesAndPrefixWithoutUpwardRPC' -count=1
go test ./internal/actor/run/...  -run 'TestRunActor_RecoveredEpochCheckpointWithDifferentBaseSHAMergesCleanly' -count=1
go test ./internal/actor/run/...  -run 'TestRunActor_DeleteRunCollectsUnsyncedBranchesFromRunningAndFailedNodes' -count=1
```

Expected evidence per scenario:

| Scenario | RED (observed, before implementation) | GREEN (observed, after implementation) |
| --- | --- | --- |
| A — local fencing | `branch_local_fence_test.go:221: expected: []git.SourceRef{{URL:"https://example.com/fenced.git", Branch:"main"}} actual: []git.SourceRef(nil) — the protected sources must be persisted into the dispatch spec` | `ok github.com/lonegunmanb/sofa/internal/actor/node 0.012s` — protected source rejected with `PROTECTED_SOURCE_BRANCH`, foreign `work_branch` with `BRANCH_OWNERSHIP_CONFLICT`, both own registrations accepted under the 5 ms turn budget, `RunNotifier` bomb never fired, `PendingBranchRegs` drained, both entries landed in the Run stub ledger |
| B — monotonic recovery | `branch_sync_test.go:173: map[...] does not contain "sofa/ckpt/run-branch-merge-recover/worker_w1_76242a18/e1" — the interrupted epoch checkpoint must stay in the ledger` | `ok github.com/lonegunmanb/sofa/internal/actor/run 0.021s` — ledger holds `e1` (base `shaBase`) + `e2` (base `shaCkpt1`), no `e3`, replay is a no-op success |
| C — DeleteRun collection | `branch_sync_test.go:239/240: []string{"sofa/base/run-branch-delete-unsynced/worker_w1_76242a18"} does not contain "sofa/ckpt/run-branch-delete-unsynced/worker_w{1,2}_*/e1"` | `ok github.com/lonegunmanb/sofa/internal/actor/run 0.021s` — both nodes' `sofa/ckpt` branches appear in `DeletedBranches`, `main` is preserved, run blobs are gone |

## 2. Regression suites

```bash
go test ./internal/actor/node/... ./internal/actor/run/... ./internal/actor/relay/... ./internal/protocol/... ./internal/git/... -count=1
```

## 3. Full gates

```bash
gofmt -l .            # must print nothing
go vet ./...          # must be silent
go test ./... -count=1
```

## 4. Manual sanity checks

- `grep -rn "RegisterManagedBranch" internal/actor/node/actor.go` — the only call site of
  `notifier.RegisterManagedBranch` inside the async path must be absent; the legacy branch keeps it
  behind `!a.asyncBranchOutbox()`.
- `grep -rn "BRANCH|" internal/actor/node/types.go` — the message-ID template exists exactly once.
- `grep -rn "PlanCleanup" internal/actor/run/run_actor.go` — `DeleteRun` calls it only in phase 3.
- `grep -rn "KindCheckpointBranch" internal/actor/run/run_actor.go` — no `ckpt_branch` is
  pre-registered from the initial `rec.BaseSHA` (only the pre-existing diverge seed validator
  matches, blueprint §3.2.8).
