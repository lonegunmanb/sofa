# 050b — Plan (after-chain state machine)

## 1. Design summary

`action` blocks stop being DAG nodes (§3.1) and become a resource referenced only by a host's
`after` list. The RunActor, which already owns per-host lifecycle state in `nodeStateRecord`,
becomes the single owner of the chain:

```
worker/dynamic_worker/merge SUCCEEDED
        │
        ├─ seedAfterChainLocked()  (applyeval.EvalAfterChain)
        │        empty  → host stays SUCCEEDED
        │        non-empty → host = RUNNING, AfterSteps[i] = PENDING
        ▼
   Reconcile → collectAfterDispatchesLocked()
        first PENDING step with no RUNNING sibling → mark RUNNING, append afterStepDispatch
        ▼
   go dispatchAfterStep(host, index)
        selectHealthyWorker → WorkerActionDispatcher.ExecuteAction
        ▼
   OnAfterStepResult(RunID, HostNodeAddr, Epoch, StepIndex, …)
        stale epoch → IgnoredStale (no mutation)
        not RUNNING → Duplicate    (idempotent)
        success     → SUCCEEDED + Output/Updated*
        failure     → FAILED, host FAILED, run FAILED
        all SUCCEEDED → apply last (UpdatedBranch, UpdatedSHA), host SUCCEEDED
        ▼
   mirrorAfterSteps (worker/dynamic only, best effort) + Reconcile
```

## 2. State diagram

Host record status (`nodeStateRecord.Status`):

```
PENDING ──(dispatch)──► QUEUED_SLOT ──(node event)──► RUNNING ──(node SUCCEEDED,
                                                            chain empty)──► SUCCEEDED
                                                        │
                                      (node SUCCEEDED, chain non-empty)
                                                        ▼
                                                     RUNNING ──(all steps SUCCEEDED)──► SUCCEEDED
                                                        └────(any step FAILED)───────► FAILED
```

`AfterStepRecord.Status`:

```
PENDING ──(collectAfterDispatchesLocked)──► RUNNING ──(callback ok)────► SUCCEEDED
                                              │
                                              ├──(callback error)─────► FAILED
                                              └──(resume/pause reset)─► PENDING
```

`QUEUED_SLOT` is accepted as an in-flight after-step state (mirror of node semantics) for
`ResumeRun`/`hasInFlightExecution`; this slice never assigns it.

## 3. File touch list

| File | Change |
|------|--------|
| `internal/actor/run/types.go` | `AfterStepRecord`; `AfterStepResultNotification`/`OnAfterStepResultResp`; `NodeController.RecordAfterSteps`; `WorkerActionDispatcher` + `daprWorkerActionDispatcher` + `NewDaprWorkerActionDispatcher`; `RunClientStub.OnAfterStepResult`; `NodeRunSummary.AfterSteps` |
| `internal/actor/run/run_actor.go` | `RunOptions.ActionDispatcher`; `nodeStateRecord.AfterSteps`/`AfterChainResolved`; §3.1 no-op `action` cases; seed hooks in `OnNodeEvent` and merge completion; after-dispatch collection in `planReconcileActionsLocked`; async dispatch loop + save condition in `Reconcile`; `ResumeRun`/`hasInFlightExecution`/reset helpers; merge finalize guard |
| `internal/actor/run/after_chain.go` | new: `seedAfterChainLocked`, `callerForHost`, `predecessorOutputs`, `buildAfterStepRequest`, `selectHealthyWorker`, plan-scope walker, action-address parser, wire encoders, `mirrorAfterSteps`, `OnAfterStepResult`, `dispatchAfterStep` |
| `internal/actor/node/types.go` | mirror `AfterStepRecord` (`Output json.RawMessage`), `RecordAfterStepsReq/Resp`, `GetNodeStateResp.AfterSteps` |
| `internal/actor/node/actor.go` | `persistedNodeState.AfterSteps`, `GetState` population, `RecordAfterSteps`, `ClientStub.RecordAfterSteps` |
| `internal/actor/run/run_test.go` | `fakeWorkerActionDispatcher`, `fakeNodeController.RecordAfterSteps`, process fixtures, dispatcher wiring |
| `internal/actor/run/run_actor_test.go` | Tier-1 tests 1–9 |
| `internal/actor/run/run_integration_test.go` | Tier-2 tests 10–11 |
| `specs/050b-actor-after-chain-state-machine/**` | this slice's spec artifacts |

## 4. Dispatch / callback sequence

1. `OnNodeEvent(SUCCEEDED)` copies `WorkBranch`/`CommitSHA`/`Result`/`Artifacts`, then
   `seedAfterChainLocked`. Seeding runs **before** `updateDynamicAggregateStatus` so a dynamic
   parent never observes a half-published instance as `SUCCEEDED`.
2. `seedAfterChainLocked` resolves the host node + scope, builds the scope eval context, calls
   `applyeval.EvalAfterChain`, and writes `AfterSteps`. Errors fail the run (author bug).
3. `Reconcile` → `planReconcileActionsLocked` → `collectAfterDispatchesLocked` marks the first
   `PENDING` step `RUNNING` and appends `afterStepDispatch{hostCanon, stepIndex}`.
4. The state is saved when `len(afterDispatches) > 0`; each dispatch is fired as
   `go a.dispatchAfterStep(hostCanon, stepIndex)` after the lock is released.
5. `dispatchAfterStep` re-loads state, re-checks epoch/step status (a resume may have reset it),
   selects a healthy worker via `ProcessLister`, builds the request with
   `applyeval.EvalAfterStepConfig`, and calls `WorkerActionDispatcher.ExecuteAction`.
6. The response is fed to `OnAfterStepResult` in-process (the actor is the same process); the RPC
   shape keeps the door open for `050c`/distributed callers without touching `internal/server`.
7. `OnAfterStepResult` mutates the step/host, mirrors the read model, and calls `Reconcile`, which
   either dispatches the next step or completes the host.

## 5. Concurrency

- Steps are serial per host: `collectAfterDispatchesLocked` refuses to start a step while any step
  of that host is `RUNNING`/`QUEUED_SLOT`.
- Different hosts (including dynamic instances) dispatch concurrently, each with its own
  `(RunID, HostNodeAddr, Epoch, StepIndex)` fence.
- The RunActor mutex serialises state mutation; the HTTP/RPC call happens outside the lock.
- `PauseRun(planned)` relies on `hasInFlightExecution` seeing after steps; the callback that
  settles the step calls `Reconcile`, which flips `PAUSING → PAUSED`.

## 6. Risks / mitigations

| Risk | Mitigation |
|------|------------|
| Reconcile wake loop when a step starts | starting a step does not set `mutated`; only `afterDispatches` triggers a save |
| Lost callback (process restart while `RUNNING`) | `ResumeRun` resets `RUNNING` → `PENDING`; the durable reconcile reminder retries |
| Double dispatch of the same step | step status is `RUNNING` under the actor lock; duplicate callback is idempotent |
| Merge record flipped back to `SUCCEEDED` by merge reconcile | `hasIncompleteAfterChain` guard in `reconcilePlanScopeLocked`/`finalizeMergedTracksLocked` |
| Re-evaluating a resolved empty chain every reconcile | `AfterChainResolved` latch |
