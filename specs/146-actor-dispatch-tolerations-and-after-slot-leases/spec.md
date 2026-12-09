# Feature Specification: Task-Level `tolerations` Reaches All Four Worker-Executing Dispatch Entry Points

Feature branch: `146-actor-dispatch-tolerations-and-after-slot-leases`
Blueprint: `docs/stage9/146-actor-dispatch-tolerations-and-after-slot-leases.md`
Upstream: `docs/stage9/README.md`, `docs/stage9/worker-taints-tolerations-and-lifecycle-events-design.md` §2.2/§2.3

## Summary

Track E established dynamic, task-level `tolerations` (`143`/`144`) and a `Tainted` placement
funnel with a `NoQueue` opt-out and an `ActiveDrain` ledger (`145`). Slice 146 closes the loop: the
`RunActor`, the generated `MergeActor` and the `NodeActor` now *send* those tolerations to
`ProcessRegistryActor.ClaimSlot` and hold a real lease for exactly as long as the task runs.

Four dispatch entry points are covered:

1. **`NodeActor`** — `worker`, `dynamic_worker` instances and `serialized_worker` instances;
2. **`MergeActor`** (generated `internal/actor/gen/merge`) — streamed merge candidates;
3. **`RunActor` `after` chain `action` steps** — both the `TaskDispatcher` path and the inline
   `go a.dispatchAfterStep` fallback;
4. **`RunActor` polling traps** (`probe`, `github_pr`) — `NoQueue` probes.

Nothing in `internal/third_party/wontonsched`, the `ConfigActor`, the `MCPEventJournalActor` or the
suspended Stage 7 Track A IM types is touched.

## User Stories

### US1 — Worker and merge claims carry the task's tolerations (P1)

As a cluster operator I can taint a worker, so that only tasks whose `tolerations` tolerate that
taint are placed on it — including worker nodes and streamed merges.

- `NodeActor` sends `Tolerations = spec.Worker.Tolerations` and `TaskKind = "worker"`.
- A `StartOrResume` request whose only non-zero worker field is `Tolerations` is not treated as an
  empty worker config (otherwise the tokens are silently dropped before the claim).
- The merge wire DTOs (`merge.EnqueueCandidateReq`, `merge.CandidateTicket`) carry `Tolerations`,
  the generated merge actor persists them on the queued ticket and forwards them with
  `TaskKind = "merge"`.
- The streamed merge enqueue waits for every node its `tolerations_expr` references, so a
  `tolerations` expression reading a runtime output can never be evaluated too early.
- A `diverge` overlay on a merge node becomes the effective toleration set, exactly like its other
  editable merge policy fields.

### US2 — `after` action steps claim, park and release a real slot (P1)

As an operator I can taint a worker while a long `after` step runs, so that the worker is **not**
reported drained until the step really finished.

- `buildAfterStepRequest` evaluates the step tolerations (`applyeval.EvalAfterActionTolerations`)
  and the same token set travels on `AfterStepTaskRequest` for both dispatch paths.
- `executeAfterStepTask` replaces bare process selection with `SlotManager.ClaimSlot`:
  - lease key `after-action/<run>/<host>/e<epoch>/s<step>`;
  - `OwnerActorType = "TaskDispatcher"`, `OwnerActorID = RunID`, `RunID`, `NodeAddr = host`;
  - `TaskKind = "action"`, `Tolerations = <evaluated set>`;
  - three-state sandbox mapping (empty runtime → scheduler floor only; `host` →
    `RequireHostSandbox`; container runtime → `SchedulerDemandFor(Sandbox)`).
- A refused claim parks the step in `node.StatusQueuedSlot` with `NextSlotRetryAt` derived from
  `ClaimSlotResp.RetryAfter` clamped by `registry.DefaultClaimRetryInterval`; the park branch never
  calls `wakeReconcileAsync` nor re-enters `Reconcile`, so a fully tainted pool cannot spin.
- `planAfterStepsForHostLocked` re-dispatches a parked step only after its retry deadline, and keeps
  `Status = QUEUED_SLOT` (a retry is never a fresh `RUNNING` start).
- A granted slot is released unconditionally once `ExecuteAction` returns (defer), and a *parked*
  key is surrendered when its step settles or when the step is cancelled by `PauseRun(immediate)` /
  `DeleteRun` / `RerunNode` / a rework reset, so no queued entry leaks on the pool.

### US3 — Polling traps probe with `NoQueue` and release immediately (P1)

As an operator with a saturated pool I keep the control plane quiet: probes never queue work and
never open a drain reservation.

- `buildTrapPollRequest` (`EvalPollTrapTolerations`) fills `trapPollAction.tolerations` and
  `TrapPollTaskRequest.Tolerations`.
- `pollTrapOnce` claims with `TaskKind = "trap_poll"`, `NoQueue: true` and lease key
  `after-trap/<run>/<host>/e<epoch>/s<step>/t<t0.UnixNano()>`.
- A refused probe returns a retryable not-ready result: `PollInFlight` clears and the existing
  `poll_interval` cadence retries; nothing enters the pending queue.
- A granted probe slot is released as soon as `PollTrap` returns.

## Non-Goals

- No change to `wontonsched`, `ConfigActor`, `MCPEventJournalActor` or Stage 7 Track A IM types.
- No REST/MCP/CLI/WebUI surface: the tolerations are already authored (`143`/`144`) and observable
  through the registry (`145`).
- The legacy hand-written `internal/actor/{registry,merge}` state machines keep their behaviour;
  `registry` only gains DTO fields, `merge` only gains DTO fields (the live actor is `gen/merge`).

## Functional Requirements

- **FR-1** Every `ClaimSlot` issued on behalf of a worker task carries the task's evaluated
  tolerations plus an unambiguous `TaskKind` (`worker`/`merge`/`action`/`trap_poll`).
- **FR-2** A worker start request whose only non-zero worker field is `Tolerations` must survive
  request merging into the node spec.
- **FR-3** A streamed merge enqueue must not evaluate `tolerations_expr` until every block it
  references succeeded.
- **FR-4** A merge `diverge` overlay must override the plan-time tolerations.
- **FR-5** A refused `after` action claim must park in `QUEUED_SLOT`, keep a future
  `NextSlotRetryAt`, publish at most one node state transition, and never spin or fail the run.
- **FR-6** A parked or granted after-step lease must be released on settle; a parked lease must be
  released when the run is paused immediately, deleted, or the step is reset.
- **FR-7** A trap poll must claim with `NoQueue: true` and release after the poll returns.
- **FR-8** With `SlotManager == nil` (all pre-existing `RunActor` unit tests) the legacy
  `ProcessLister` + `corespec.ToleratesAll` selection path must still work unchanged.

## Acceptance Scenarios

- **A** A long `after` action holds its slot: a taint applied mid-step does not emit `drained`
  until `ReleaseSlot`; the claim carried the action tolerations and `TaskKind = action`.
- **B** With every worker tainted the step parks in `QUEUED_SLOT` with a future retry deadline, no
  duplicate dispatch, no run failure; after clearing the taint and passing the deadline the step is
  granted and the run succeeds.
- **B′** `PauseRun(immediate)` releases the parked queued lease.
- **C** A merge whose `tolerations` reads a runtime output waits for that node and then enqueues the
  resolved token set; a `diverge` overlay replaces it.
- **D** A polling trap claims with `NoQueue` and its tolerations, and releases after the poll.