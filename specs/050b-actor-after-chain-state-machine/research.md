# 050b — Research & decisions

## R1. Why the RunActor owns the state machine

Alternatives considered:

1. **NodeActor owns the chain.** Rejected. The NodeActor is the *worker* executor; a `merge`
   host has no NodeActor at all, so a per-node owner would need a second implementation for
   merges. It also cannot gate downstream nodes: gating is computed by the RunActor
   (`buildScopeEvalContext` publishes only `SUCCEEDED` hosts, `allDAGNodesSucceeded` blocks on
   `RUNNING`), so the chain must be visible in the RunActor record.
2. **A new `AfterChainActor`.** Rejected as an oversized new actor surface for a per-host serial
   loop that already has natural state in `nodeStateRecord`; it would also duplicate
   pause/rerun/epoch handling that the RunActor already implements once.
3. **RunActor owns it (chosen).** `nodeStateRecord` already persists `CurrentEpoch`,
   `WorkBranch`, `CommitSHA`, `Result`, `Artifacts` — exactly the `caller` inputs — and the
   RunActor already has the plan archive, healthy-worker listing, pause/resume and rerun cascade.

## R2. Why the NodeActor gets a read-model mirror

Slice scope requires `NodeActor.GetState` to expose `after_steps` so the (050c) UI can render the
chain next to the worker node without joining another actor. The mirror is strictly a read model:

- written by the RunActor with `RecordAfterSteps` after every chain transition;
- replaces the whole slice (idempotent, no epoch state machine, no fencing) — the RunActor's
  record stays authoritative and is the value used by `GetRunState`;
- `node` cannot import `run` (the dependency direction is `run → node`), so the mirror type uses
  `json.RawMessage` for the step output instead of `run.WireValue`;
- merge hosts have no NodeActor, so their chain lives only in the authoritative record;
- failures are ignored (best effort): the actor layer has no logger (no `slog`/`log` usage
  anywhere under `internal/actor`), so the error is deliberately dropped after the mirror call.
  A mirror hiccup must never fail an otherwise healthy run.

## R3. Worker selection

`ProcessLister.ListProcesses` → keep `Status == registry.StatusHealthy` with a non-empty `AppID`,
pick the least `ActiveSlots`, tie-break on `AppID` for deterministic tests. No healthy worker ⇒
the dispatch step fails with "no healthy worker available", which fails the run (documented in
`spec.md` US-8): silently re-queueing would leave the host `RUNNING` forever when the fleet is
gone, and the run would appear hung rather than failed.

`ActiveSlots` is *not* incremented locally: the worker daemon reports its own slot usage through
the registry, exactly like the existing merge/worker dispatch paths.

## R4. Fencing token `(RunID, HostNodeAddr, Epoch, StepIndex)`

- `RunID` scopes the callback to one run. The actor id already carries the run id, but the payload
  is **re-validated**: `OnAfterStepResult` loads the state and rejects a non-empty
  `notice.RunID` that differs from `st.RunID` *before* the host lookup, returning
  `{Accepted:false, IgnoredStale:true}` with zero state mutation (no save, no mirror, no
  `Reconcile`). Without that leg a foreign delivery naming a matching host address, epoch and
  `RUNNING` step index would be applied to the wrong run, which is exactly what this fence forbids.
  Covered by `TestRunActor_AfterStepResultDropsForeignRunID`.
- `HostNodeAddr` is the host canonical address; for dynamic instances the *instance* address
  (`dynamic_worker.x[key]`) so siblings never share a chain record.
- `Epoch` is `rec.CurrentEpoch` at dispatch time. `RerunNode`/rework increments the epoch and
  clears `AfterSteps`, so any in-flight callback for the previous epoch is dropped with
  `IgnoredStale: true` and **zero** state mutation.
- `StepIndex` identifies the step inside `HostNodeAddr`; a callback for a step that is no longer
  `RUNNING` (already succeeded, reset by resume, or cleared by rerun) is an idempotent no-op
  (`Duplicate: true`).

`Epoch == 0` callbacks are accepted (no fence requested) because a fresh record may not have an
epoch yet; production dispatchers always send the host epoch.

## R5. Async dispatch + `OnAfterStepResult`

- `Reconcile` only *plans* dispatches under the lock, then fires
  `go a.dispatchAfterStep(hostCanon, stepIndex)` after persisting. A slow HTTP action therefore
  never blocks the actor turn (same pattern as the existing node/merge dispatch loops, which
  perform the RPC outside the lock).
- `dispatchAfterStep` re-loads state (the world may have changed: pause, rerun) and re-validates
  epoch + step status before doing any work.
- The callback is delivered by calling `OnAfterStepResult` directly (same process) with the RPC
  request/response shape. `RunClientStub.OnAfterStepResult` is added so `050c` can wire a
  distributed callback without changing this slice.
- Starting a step deliberately does **not** set `res.mutated`. `Reconcile`'s wake condition is
  `planResult.mutated && no dispatches/enqueues`, so setting it here would spin the loop.

## R6. Where the `after` list comes from

`applyeval.EvalAfterChain` already handles it (050a): `worker`/`merge` read
`config.after`, `dynamic_worker` reads the named `workers` element's `after`. This slice builds the
scope eval context with `buildScopeEvalContext` and passes `applyeval.AfterHost{Node, Instance}`.

**One refinement was required.** For a `dynamic_worker` whose `workers` list is *deferred* to apply
time (e.g. it is a `for` expression over a module variable, so the planned `config.workers` value is
unknown and the planner stores `workers_expr` instead), `EvalAfterChain` cannot index the planned
value and fails with `dynamic_worker "x" has no workers element "k"`. The frozen 050a API already
anticipates this with `AfterHost.AfterExpr`, so `after_chain.go` retries **only on that error** with

```hcl
try([for w in (<workers_expr>) : try(w.after, []) if w.name == "<key>"][0], [])
```

evaluated in the same (still bound) scope context. Nothing in `internal/applyeval` is modified or
re-implemented: the chain is still normalized by `EvalAfterChain`. A wholly known `workers` value
never takes this path.

## R7. Building the `execute_action` request

- `Action` is parsed from the step address `action.<type>.<name>[<key>]`.
  `applyeval.parseNodeAddress` is unexported, so `after_chain.go` carries a small parser with the
  same address grammar (no HCL/golden capability is re-implemented: this is plain string
  splitting of a canonical block address).
- `Config` is the object returned by `applyeval.EvalAfterStepConfig`, encoded to the daemon wire
  shape (`unmark deep` → `ctyjson.MarshalType` + `ctyjson.Marshal`) mirroring the unexported
  `daemon.encodeActionWireValue` (the run package cannot reach it, and the daemon cannot export it
  without widening its surface for one caller).
- `Caller` is `applyeval.CallerValue(caller)` with the same encoding.
- `EnvRefs`, `TimeoutNanos`, `HasRetry`, `Retry` are copied from the action plan node's `config`.
- `tool` actions: `ToolID` from `config.tool_id`, `Tool` from `plan.Tools()[id]`,
  `SandboxAddress`/`Sandbox` from the action node's `sandbox` value
  (`decodeSandboxFromPlanConfig`, address from the sandbox object's `address` attribute),
  `BundleDir` from `bundleDirForPlan`.
- `github_pr` actions: `SourceCredentials` built from `st.Sources` through
  `findSourceCredentialRefs`, keyed by source address (`source.repo`), matching the daemon's
  `ResolveSourceCred` contract.

### Known follow-up (explicitly not faked)

`ImportsDir`, `WorkspaceDir` and `SkillDirs` are left empty. The worker daemon resolves them from
its own run workspace today (they are only consumed by the `tool` handler), and inventing paths
from the RunActor would silently point the handler at a non-existent directory. Populating them is
a follow-up slice that must define the run-workspace contract for action-only hosts.

## R8. Failure and pause semantics

- Step failure ⇒ step `FAILED`, host `FAILED`, run `FAILED` (rationale in `spec.md` US-8).
- Transport error during dispatch ⇒ step `FAILED` with `transport error: <err>` (see US-8; durable
  retry needs a persisted attempt counter, which is intentionally out of scope).
- `hasInFlightExecution` returns true for `RUNNING`/`QUEUED_SLOT` after steps, so
  `PauseRun("planned")` yields `PAUSING` and only settles to `PAUSED` after the callback.
- While `ManualPaused`/`PAUSING`, `planReconcileActionsLocked` early-returns before the curve
  collection, so pending steps stay `PENDING`.
- `ResumeRun` resets `RUNNING`/`QUEUED_SLOT` → `PENDING`, keeps `SUCCEEDED`, then reconciles from
  the first `PENDING`.

## R9. Testing strategy

- Tier 1 (`run_actor_test.go`, fakes): a fake `WorkerActionDispatcher` records `(appID, req)` and
  returns queued `daemon.ExecuteActionResponse` values, optionally blocking on a channel so a test
  can observe `RUNNING` (pause) deterministically. Dispatch is asynchronous, so assertions that
  depend on a callback use `require.Eventually`.
- Tier 2 (`run_integration_test.go`, `//go:build integration`): real Dapr HTTP harness + bare git
  repos; skipped with a recorded reason when no local Dapr/git environment exists.

## R10. `AfterChainArmed` — why a resolved chain is not immediately dispatchable

Two different moments resolve a chain:

- **Expansion time** (`seedExpandedInstanceChainLocked`, called from
  `reconcilePlanScopeLocked`'s dynamic expansion loop). A module-scoped `workers` value can only be
  evaluated while the module input bindings are in scope, so `dynamic_worker` instance chains must
  be captured here. At that moment the worker has not run yet.
- **Completion time** (`seedAfterChainsLocked` / `resolveAfterChainLocked` from `OnNodeEvent` and
  `finalizeMergedTracksLocked`). Static `worker` and `merge` hosts resolve their chain when their
  own work finishes.

If dispatch were gated only on `len(AfterSteps) > 0`, an expansion-seeded instance would start its
`after` chain *before* the worker ran, and `caller` would carry an empty `WorkBranch`/`CommitSHA`.
`AfterChainArmed` (json `after_chain_armed`) is the latch that separates the two: the planner only
schedules a step when the host is armed, and arming happens exclusively on the completion path
(`resolveAfterChainLocked` after a successful resolve, `seedAfterChainsLocked`, and the dynamic
instance completion hook). Reset helpers clear it together with `AfterSteps`.

## R11. Gating and the `hasInFlightExecution` interaction

Keeping the host `RUNNING` while its chain is incomplete reuses the existing gating machinery
(`buildScopeEvalContext` only publishes `SUCCEEDED` hosts; `allDAGNodesSucceeded` blocks on
`RUNNING`). It also means `hasInFlightExecution` would report the *host* as in flight forever, so it
skips a `RUNNING` record whose only outstanding work is its after chain
(`!hasIncompleteAfterChain(rec)`); the chain's own `RUNNING`/`QUEUED_SLOT` steps are counted
explicitly. Without that split, `PauseRun("planned")` never settled from `PAUSING` to `PAUSED`.

`isLocalDepSucceeded` treats `action` as always satisfied — action blocks own no node record (they
are declarative, §3.1), so a `depends_on = [action.x]` would otherwise never become satisfied and
every downstream node would stall.

## R12. Record clearing on rerun / resume

- `RerunNode` (and the fallback/rework cascade) calls `resetWorkerRecordForCascade` /
  `resetMergeRecordForCascade` / `resetDynamicParentForCascade`, which now also clear `AfterSteps`,
  `AfterChainResolved` and `AfterChainArmed`; instance records are deleted on re-expansion. This is
  the epoch-increment path that makes stale callbacks droppable.
- `ResumeRun` resets `RUNNING`/`QUEUED_SLOT` steps to `PENDING` and keeps `SUCCEEDED` steps, so
  completed actions are never re-executed and the chain resumes at the first `PENDING` step.
- `clearAfterStepsMirror` drops the NodeActor mirror on rerun so `GetState` cannot show a chain that
  no longer exists.

## Follow-ups (explicitly out of this slice)

1. **Tier 2 after-chain integration tests** (T018/T019) — **done, no longer a follow-up**. Both
   cases are authored in `run_integration_test.go` under `//go:build integration` and were executed
   here against real `daprd`/`scheduler` v1.19.0, a real worker daemon serving `execute_action` and
   real bare git remotes (`PASS` 21.0s / 21.7s). They self-skip via `requireAfterChainITRuntime` on
   runners without Dapr. The pre-existing restart-recovery case in the same file fails here
   identically on the pre-050b tree, i.e. unrelated to this slice (see `tasks.md`).
2. **`ImportsDir` / `WorkspaceDir` / `SkillDirs` for `tool` actions** (see R7): needs the
   run-workspace contract for action-only hosts.
3. **Durable dispatch retries** for transport failures (needs a persisted attempt counter); today a
   transport error fails the step and the run.
4. **`050c`**: expose `after_steps` through the REST/WS API and DTOs (out of scope here).
