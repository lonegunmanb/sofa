# Quickstart: 108b verification

## 1. Focused tests (RED before implementation, GREEN after)

```bash
go test ./internal/actor/node/... -run 'TestNodeActor_AsyncRegisterBranchEnforcesProtectedSourcesAndPrefixWithoutUpwardRPC' -count=1
go test ./internal/actor/run/...  -run 'TestRunActor_RecoveredEpochCheckpointWithDifferentBaseSHAMergesCleanly' -count=1
go test ./internal/actor/run/...  -run 'TestRunActor_DeleteRunCollectsUnsyncedBranchesFromRunningAndFailedNodes' -count=1
```

Expected evidence per scenario:

| Scenario | RED (before implementation) | GREEN (after implementation) |
| --- | --- | --- |
| A — local fencing | `registering the protected source branch must be rejected locally: got ok=true error_code=""` | all four assertions pass, `RunNotifier` bomb never fires, `PendingBranchRegs` drained |
| B — monotonic recovery | `expected a clean merge, got conflict: branch "sofa/ckpt/..." already registered at epoch 1 with base_sha ...` | ledger holds `e1` (base `shaBase`) + `e2` (base `shaCkpt1`), no `e3` |
| C — DeleteRun collection | `expected the running node's registered checkpoint branch to be deleted, deleted=[...]` | both nodes' `sofa/ckpt` branches appear in `DeletedBranches` |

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
