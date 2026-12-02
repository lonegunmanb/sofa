# 050b — Tasks (TDD ordered)

Rule: for every story the failing test task comes **before** the implementation task.
A checkbox is ticked only when its test (or gate) is green.

## Phase 0 — Spec artifacts

- [x] T000 Create `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/after-chain.md`,
      `tasks.md`, `quickstart.md` for this slice.

## Phase 1 — Harness & fakes

- [x] T001 (test) Add `fakeWorkerActionDispatcher` (records `(appID, req)`, queued responses,
      optional blocking release channel) and `fakeNodeController.RecordAfterSteps` to
      `run_test.go`; extend `fakeProcessLister` with healthy/suspect/dead fixtures + slot counts;
      wire `ActionDispatcher`/`ProcessLister` through `runHarness`, `newRunHarness`,
      `rebuildColdRunActor`, `useDaprRelayMode`.
- [x] T002 (impl) `RunOptions.ActionDispatcher`, `WorkerActionDispatcher`,
      `daprWorkerActionDispatcher`, `NewDaprWorkerActionDispatcher`.

## Phase 2 — §3.1 `action` is declarative

- [x] T003 (test) `TestRunActor_ActionBlocksAreDeclarativeAndNeverGateSuccess`: plan with
      `action` + `worker` ⇒ no `st.Nodes["action…"]`, no `StartOrResume` for an action address,
      no `ExecuteAction` dispatch, run reaches `RunStatusSucceeded`.
- [x] T004 (impl) no-op `case "action"` in `seedPlanNodesRecursive` and
      `reconcilePlanScopeLocked`; comment in `allDAGNodesSucceeded`; `action` added to the
      always-satisfied dependency kinds in `isLocalDepSucceeded`; `NodeRunSummary.AfterSteps`
      plumbing.

## Phase 3 — persistent `AfterStepRecord` + mirror

- [x] T005 (test) `TestNodeActor_RecordAfterStepsMirrorIsIdempotentReadModel`: `RecordAfterSteps`
      replaces the slice, persists across `GetState`, keeps the output payload, and clears on an
      empty request.
- [x] T006 (impl) `run.AfterStepRecord` + `nodeStateRecord.AfterSteps`/`AfterChainResolved`/
      `AfterChainArmed`; `node` mirror types + `persistedNodeState.AfterSteps` + `GetState` +
      `RecordAfterSteps` + `ClientStub.RecordAfterSteps`; `NodeController.RecordAfterSteps` +
      `daprNodeController` implementation + `fakeNodeController` implementation.

## Phase 4 — after-chain state machine

- [x] T007 (test) `TestRunActor_WorkerAfterChainKeepsHostRunningUntilChainSucceeds`.
- [x] T008 (test) `TestRunActor_AfterChainFeedsPredecessorOutputsForward` (step 2 config carries
      the step 1 override; step 2 dispatched only after step 1 succeeds).
- [x] T009 (test) `TestRunActor_AfterChainIsolatesDynamicWorkerInstances` (distinct
      `HostNodeAddr`, isolated `caller`, isolated predecessor outputs).
- [x] T010 (test) `TestRunActor_AfterChainGatesDownstreamWorkerAndMerge`.
- [x] T011 (test) `TestRunActor_AfterChainFailureFailsHostAndRun`.
- [x] T012 (impl) `after_chain.go` helpers (`resolveAfterChainLocked` / `applyAfterChain` /
      `seedExpandedInstanceChainLocked` / `seedAfterChainsLocked`, `callerForHost`,
      `predecessorOutputs`, `buildAfterStepRequest`, `selectHealthyWorker`, address parser, wire
      encoders, `mirrorAfterSteps`).
- [x] T013 (impl) `RunActor.OnAfterStepResult` + `dispatchAfterStep` + `afterStepDispatch`
      collection in `planReconcileActionsLocked` + async dispatch loop and save condition in
      `Reconcile`; seed hooks in `OnNodeEvent` (worker + dynamic instance) and merge completion;
      merge finalize guard.

## Phase 5 — §3.3 pause / resume / rerun

- [x] T014 (test) `TestRunActor_PauseAndResumeResumeAtNextPendingAfterStep`.
- [x] T015 (test) `TestRunActor_AfterStepResultDropsStaleEpoch`.
- [x] T016 (test) `TestRunActor_RerunNodeClearsAfterChainOnTargetAndDownstream`.
- [x] T017 (impl) `hasInFlightExecution` counts in-flight after steps; `ResumeRun` resets
      `RUNNING`/`QUEUED_SLOT` → `PENDING`; reset helpers clear `AfterSteps`/`AfterChainResolved`/
      `AfterChainArmed`; no dispatch while `ManualPaused`.

## Phase 6 — Tier 2 integration

- [x] T018 (test) `TestIntegration_AfterChain_WorkerGitPushCompletes` (`//go:build integration`) —
      real `daprd` control plane + real worker daemon `execute_action` + real bare remote: a
      `worker` with `after = [action.git_push.release]` keeps the host `RUNNING`, the pushed ref
      lands in the remote, the host adopts the step's `(ref, commit_sha)`, the run reaches
      `SUCCEEDED`, `after_steps` persists on `GetRunState` **and** mirrors into `NodeActor.GetState`,
      and no `action.*` record ever appears in the run state. **Executed and passing** against a
      real `daprd` 1.19.0 (`PASS` in 21.0s) — see the execution log below.
- [x] T019 (test) `TestIntegration_AfterChain_PauseResume` (`//go:build integration`) — two-step
      real `git_push` chain; the first step is parked inside the worker app by a test-only
      middleware (the daprd hop, the daemon, the handler and git all stay real), `PauseRun` parks
      the run in `PAUSING`, the settled callback promotes it to `PAUSED` with step 1 still
      `PENDING`, and `ResumeRun` dispatches only the pending step with per-`StepIndex` invocation
      accounting proving no step runs twice. **Executed and passing** against a real `daprd` 1.19.0
      (`PASS` in 21.7s) — see the execution log below.

## Phase 7 — Gates

- [x] T020 `gofmt -l .` prints nothing.
- [x] T021 `go vet ./...`.
- [x] T022 `go build ./...`.
- [x] T023 `go test ./... -count=1`.
- [x] T024 `go test -tags integration ./internal/actor/run/... -count=1` — both after-chain cases
      executed and passed on this runner with real `daprd` 1.19.0; the pre-existing
      restart-recovery case fails identically on the pre-050b baseline (see the execution log below).
- [x] T025 Write `/.sofa/artifacts/summary.md`.

## Additional coverage added during implementation

- [x] T026 (test) `TestRunActor_AfterStepDispatchesToLeastLoadedHealthyWorker`: dead/suspect/empty
      `AppID` processes are skipped and the least loaded healthy worker runs the step.
- [x] T027 (test) `TestRunActor_AfterStepWithoutHealthyWorkerFailsTheStep`: no healthy worker ⇒
      step `FAILED`, host `FAILED`, run `FAILED`, no `execute_action` invocation.

## Integration execution log (T018/T019/T024)

Both Tier-2 cases are **authored and were executed** on this runner against real dependencies:
`daprd` and `scheduler` **v1.19.0** (matching `go.mod`'s `github.com/dapr/dapr v1.19.0`) installed
at `/usr/local/bin`, real control-plane actor factories, a real worker daemon registering
`execute_action`, and real bare git remotes.

```text
$ go test -tags integration ./internal/actor/run/ -run 'TestIntegration_AfterChain' -count=1 -v
--- PASS: TestIntegration_AfterChain_WorkerGitPushCompletes (21.0s)
--- PASS: TestIntegration_AfterChain_PauseResume (21.7s)
PASS
```

`requireAfterChainITRuntime(t)` makes both cases self-skip (not silently pass) when `daprd` is
absent, so a runner without Dapr records the skip reason instead of omitting coverage:

```text
--- SKIP: TestIntegration_AfterChain_WorkerGitPushCompletes (0.00s)
--- SKIP: TestIntegration_AfterChain_PauseResume (0.00s)
```

Cheap compile gate for the integration build tag: `go vet -tags integration ./internal/actor/run/`.

### Pre-existing integration failure (not caused by this slice)

`go test -tags integration ./internal/actor/run/... -count=1` on this runner also runs the
pre-existing `TestOperatorAndRunActor_RealDaprRestartRecoveryAcrossEpochTakeover`, which fails here
with `merge.final` stuck `RUNNING`. Verified **pre-existing and environmental**, not a 050b
regression: the identical failure reproduces on the untouched pre-050b tree
(`git archive 84b4a344 | tar -x -C /tmp/base`):

```text
/workspace (with 050b):  --- FAIL: ...RestartRecoveryAcrossEpochTakeover (73.27s)  Condition never satisfied
/tmp/base  (pre-050b) :  --- FAIL: ...RestartRecoveryAcrossEpochTakeover (72.66s)  Condition never satisfied
```
