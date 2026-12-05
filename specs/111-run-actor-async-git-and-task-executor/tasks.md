# Tasks: 111-run-actor-async-git-and-task-executor

Legend: `R` = RED (failing test written and observed failing), `G` = GREEN (minimal implementation),
`F` = REFACTOR / verification. Every RED task precedes its GREEN counterpart.

## Phase 1 — Spec artifacts

- [x] T001 Author `spec.md`
- [x] T002 Author `plan.md`
- [x] T003 Author `research.md`
- [x] T004 Author `data-model.md`
- [x] T005 Author `contracts/actor-contract.md`

## Phase 2 — Types and dispatcher scaffolding

- [x] T006 G `types.go`: `RunOptions.TaskDispatcher`, `GitTaskResultReq/Resp`, `TrapPollResultReq/Resp`, `RunClientStub` bindings
- [x] T007 G `task_dispatcher.go`: `GitOpKind` + constants, `gitOpInFlightGrace`, `PendingGitOpRecord`, request structs
- [x] T008 G `task_dispatcher.go`: `TaskDispatcher` interface, `RunCallbackInvoker`, `LocalRunCallbackInvoker`
- [x] T009 G `task_dispatcher.go`: `DefaultTaskDispatcher` (resolve/publish/after-step/trap-poll executors, lock-free credential decrypt, `Wait()` join)

## Phase 3 — Tests (RED before GREEN)

- [x] T010 R `task_dispatcher_test.go`: `TestDefaultTaskDispatcher_ResolvesCredentialsOutsideActorState` (RED)
- [x] T011 G satisfy T010
- [x] T012 R `task_dispatcher_test.go`: `TestRunActor_OnAfterStepResultUnlocksBeforeMirroringToNodeActor` (RED)
- [x] T013 G move mirror out of `a.mu` in `after_chain.go` to satisfy T012
- [x] T014 R `task_dispatcher_test.go`: `TestRunActor_GitTaskResultStaleTokenIsIgnored` (RED)
- [x] T015 G `OnGitTaskResult` token/epoch fence
- [x] T016 R `task_dispatcher_test.go`: `TestRunActor_ResetHelpersClearPendingGitOp` (RED)
- [x] T017 G clear `PendingGitOp` in the three cascade reset helpers
- [x] T018 R `task_dispatcher_test.go`: `TestRunActor_PendingGitOpLeaseIsReusedWithinGrace` (RED)
- [x] T019 G `tryResolveBranchBaseSHALocked` lease reuse + expiry
- [x] T020 R `task_dispatcher_async_test.go`: `TestRunActor_AsyncPendingGitOpKeepsNodePendingAndNeverPersistsPlaintextSecrets` (RED)
- [x] T021 G async resolve/anchor path + `prepareWorkerDispatchLocked (ready, err)`
- [x] T022 R `task_dispatcher_async_test.go`: `TestRunActor_ZeroCandidateMergeWaitsForAsyncAnchorBeforeSucceeding` (RED)
- [x] T023 G merge `BaseAnchorPublished` gate
- [x] T024 R `task_dispatcher_async_test.go`: `TestRunActor_SerializedWorkerResolvesInitialBaseSHAAsync` (RED)
- [x] T025 G serialized coordinator async initial ref
- [x] T026 R `task_dispatcher_async_test.go`: `TestRunActor_ConcurrentDispatchesIsolateErrorsAndNeverRegressFastCompletedNode` (RED)
- [x] T027 G errgroup(8) dispatch + monotonic write-back
- [x] T028 R `task_dispatcher_test.go`: `TestRunActor_OnTrapPollResultTransportFailureClearsInFlight` + `task_dispatcher_async_test.go`: `TestRunActor_AsyncTrapPollPersistsReplyAndWakes` (RED)
- [x] T029 G exported `OnTrapPollResult` + dispatcher trap-poll path
- [x] T029a R `task_dispatcher_async_test.go`: `TestRunActor_AsyncTrapAnswerPersistsFallbackAdvancingWithTaskDispatcher` (RED)
- [x] T029b G trap-answer tail persists `FallbackAdvancing` + rework budget and defers the reset/advance to the woken pass

## Phase 4 — Verification

- [x] T030 F `gofmt -l .` → empty output
- [x] T031 F `go vet ./...` → clean
- [x] T032 F `go test ./... -count=1` → all packages pass
- [x] T033 F `quickstart.md` / this file updated with the exact commands and results

## RED evidence (mutation checks)

Each guard was verified by temporarily reverting production code and confirming the intended test
fails for the expected reason, then restoring it.

| Guard reverted | Command | Observed failure |
|---|---|---|
| `recordAfterStepsMirror` moved back under `a.mu` | `go test ./internal/actor/run/ -run TestRunActor_OnAfterStepResultUnlocksBeforeMirroringToNodeActor` | `task_dispatcher_test.go:316: Should be true … the mirror RPC must run with a.mu released` |
| `OnGitTaskResult` token/kind/epoch fence removed | `go test ./internal/actor/run/ -run TestRunActor_GitTaskResultStaleTokenIsIgnored` | `a stale reply must never latch the anchor as published` / `must never clear the live pending record` |
| `applyDispatchStatusLocked` monotonic guard removed | `go test ./internal/actor/run/ -run TestRunActor_ConcurrentDispatchesIsolateErrorsAndNeverRegressFastCompletedNode` | `expected: "SUCCEEDED" actual: "RUNNING" … must never regress to QUEUED_SLOT` |
| 0-candidate merge `BaseAnchorPublished` gate removed | `go test ./internal/actor/run/ -run TestRunActor_ZeroCandidateMergeWaitsForAsyncAnchorBeforeSucceeding` | persisted record shows `"status":"SUCCEEDED"` while `pending_git_op` is still present |

## Verification Notes

```
$ gofmt -l .
(no output)

$ go vet ./...
(no output, exit 0)

$ go test ./... -count=1
all packages: PASS (no FAIL lines)

$ go test ./internal/actor/run/ -count=1
ok  github.com/lonegunmanb/sofa/internal/actor/run  5.316s
```

`internal/actor/run/basepair_internal_test.go` carries a test-only adaptation: the two
`prepareWorkerDispatchLocked` call sites now read `_, err :=` because the helper returns
`(ready bool, err error)`.
