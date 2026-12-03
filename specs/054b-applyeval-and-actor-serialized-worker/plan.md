# Implementation Plan — Slice 054b: `serialized_worker` apply/eval + RunActor rolling runtime

**Input**: `specs/054b-applyeval-and-actor-serialized-worker/spec.md`
**Blueprint**: `docs/stage5/054-serialized-worker-schema-and-rolling-runtime.md` §3.2 / §3.3 / §4
**Contract consumed (frozen)**: `specs/054a-serialized-worker-spec-and-upstream-ref/`

## 1. Technical approach

`serialized_worker` is modelled as a **pure coordinator parent** plus **N ordinary `worker`
instances**, reusing every existing `dynamic_worker` mechanism instead of inventing a parallel stack.

| Concern | Reused mechanism |
|---|---|
| Ordered slice list decoding | `workerspec.EvalSerializedWorkerList` (merged in `054a`) |
| Per-slice config materialization | `applyeval.materializeDynamicWorkerItem` (same deferred-element / `AllowOmitUpstream` path) |
| Instance identity | `dynamicInstanceCanon(parentCanon, key)` → `serialized_worker.<name>[<slice>]` |
| Instance records | `nodeStateRecord{Kind: "worker", ParentDynamicAddr, DynamicKey}` |
| Dispatch | `prepareWorkerDispatchLocked` + `resolveWorkerBasePair` (locked-`BaseSHA` short-circuit) |
| `after` chains | `seedExpandedInstanceChainLocked` / `applyAfterChain` / `applyFinalAfterStepOutcome` |
| Runtime value plumbing | `insertBlockValue` / `mergeKindValues` (already generic) |

### 1.1 `internal/applyeval`

1. **`context.go`**
   - `SerializedWorkerRuntimeResult{Address, Name, URL, InitialURL, WorkBranch, CommitSHA string,
     WorkBranches []string, Workers map[string]WorkerRuntimeResult, Completed bool}`.
   - `RuntimeState.SerializedWorkers map[string]SerializedWorkerRuntimeResult` (additive; nil-safe).
   - `BuildEvalContext`: `case "serialized_worker"` in the per-node switch, `"serialized_worker"` in the
     kind-aggregation list, `serialized_worker` in the `hasUncompletedNodeDependency` root switch.
   - `SerializedWorkerRuntimeValue(node, res)` exported constructor mirroring
     `DynamicWorkerRuntimeValue`.
   - `buildSerializedWorkerValue(node, res, completed)` producing exactly the 8 contract keys. Before
     completion `work_branch`, `commit_sha`, `workers`, `work_branches` are unknown; after completion
     they carry the last slice's pair, the per-slice `workers` map, and the ordered `work_branches`.
   - `serializedWorkerItemType()` describes the minimal instance object
     `{address, kind, name, url, work_branch, commit_sha}` used for the unknown `workers` map type.

2. **`eval.go`**
   - `SerializedWorkerEval{Address, Name, URL, Ref, CommitSHA, Workers []NamedWorkerEval}` and
     `NamedWorkerEval{Name, Config}`.
   - `serializedWorkerListExpr(node)` mirrors `dynamicWorkerListExpr` (`workers_expr` parsed with
     `hclsyntax.ParseExpression`, else the static `workers` value, else
     `<addr> serialized_worker missing workers`).
   - `EvalSerializedWorker` → `evalApplyUpstream` for the initial triple, `EvalSerializedWorkerList`
     for the ordered items, `materializeDynamicWorkerItem` per item (order preserved).
   - `EvalSerializedWorkerItem` → re-materializes one named slice (dispatch-time refresh).
   - `resolveSourceURLFromExprs`: add `serialized_worker` to the producing-root case so it is not
     reported as an unknown producer.
   - Merge-source flattening: unchanged; the parent's single `work_branch` remains the only candidate
     (no `work_branches` expansion, blueprint §6).

3. **`after.go`**
   - `afterChainScope` accepts `serialized_worker` + instance.
   - `resolveAfterValue` resolves `workers[<instance>].after` from the parent's planned `workers` value
     exactly like the `dynamic_worker` branch.

### 1.2 `internal/actor/run`

1. **`run_actor.go`**
   - `nodeStateRecord` += `InitialRepoURL`, `InitialRef`, `InitialBaseSHA` (+
     `InitialRepoURL`/`InitialRef`/`InitialBaseSHA` untouched by cascade resets).
   - `seedPlanNodesRecursive`: `case "serialized_worker"` creates a `PENDING`/`CurrentEpoch == 0`
     coordinator record. It is never dispatched.
   - `reconcilePlanScopeLocked`: new `case "serialized_worker"` implementing blueprint §3.2:
     * first readiness → `EvalSerializedWorker`, freeze the initial triple, `DynamicKeys` in
       declaration order, `DynamicExpanded = true`, per-key `DynamicElements` wire values, one
       instance record per key with its `after` chain seeded via `seedExpandedInstanceChainLocked`;
     * `len(DynamicKeys) == 0` → copy the initial triple, `SUCCEEDED`, zero instances;
     * strict serial dispatch: walk `idx = 0..N-1`, `continue` while `inst[idx]` is `SUCCEEDED`,
       dispatch **at most one** `PENDING` instance then `break`. `idx == 0` uses the initial triple,
       `idx > 0` uses `inst[idx-1]`'s published `(RepoURL, WorkBranch, CommitSHA)` written into
       `inst.RepoURL`/`inst.BasedSource`/`inst.BaseSHA` **before**
       `prepareWorkerDispatchLocked`, so `resolveWorkerBasePair`'s locked-`BaseSHA` short-circuit wins
       and no branch resolution happens. Any other non-`SUCCEEDED` status → `break`;
     * parent aggregation: any slice `WAITING_HUMAN` → parent `WAITING_HUMAN`; any slice non-terminal
       (or an armed/incomplete `after` chain) → parent `RUNNING`; all `SUCCEEDED` → copy the last
       slice's pair and mark the parent `SUCCEEDED`.
   - Kind-parity: `allDAGNodesSucceeded`, `areModuleChildrenSucceeded`, `hasInFlightExecution`,
     module-parallelism accounting, `collectMergeCandidateSources` (`isCandidateKind` + a parent that
     is `SUCCEEDED` with a known pair), `collectDownstreamNodes`, `ResumeRun` aggregation, and the
     fallback / trap-rework cascades.
   - `RerunNode`: `case "serialized_worker"` → `resetSerializedParentForCascade` (delete all instance
     records, clear expansion/after/pair/status/error, keep the initial triple); an instance target
     whose `ParentDynamicAddr` is a `serialized_worker` → `resetSerializedSliceForCascade` (preserve
     `0..k-1` untouched, clear the target's base when `k == 0`, reset `k+1..N-1` to `PENDING`).
   - `updateSerializedAggregateStatus` mirrors `updateDynamicAggregateStatus` for resume/cascades.

2. **`after_chain.go`**
   - `afterStepHostKind` += `serialized_worker` (the parent only aggregates; steps live on slices).
   - `locateNodeScope`: also match `serialized_worker` instance canonicals.
   - `dynamicInstanceAfterExpr` → `expandedInstanceAfterExpr` accepting both `dynamic_worker` and
     `serialized_worker` (same `try([for w in (<expr>) : try(w.after, []) if w.name == %q][0], [])`).
   - `callerForHost`: `case "serialized_worker"` renders the parent coordinator state so slice-level
     `after` steps see the chain's current `(work_branch, commit_sha)`.
   - `applyFinalAfterStepOutcome` unchanged — it already adopts the trap's merge pair onto the slice,
     which is exactly what chains `merge_commit_sha` into the next slice.

3. **`types.go`**
   - `NodeRunSummary` += `InitialRepoURL`, `InitialRef`, `InitialBaseSHA`, `WorkBranches`,
     `SerializedWorkers map[string]WorkerNodeSummary` (additive, `lower_snake_case`).

## 2. Constitution Check

Gate-by-gate against `.specify/memory/constitution.md` v1.5.1.

| Principle | Verdict | Evidence |
|---|---|---|
| **I. Spec-First Delivery** | PASS | This slice ships `spec.md`, `plan.md`, `data-model.md`, `contracts/`, `tasks.md` under `specs/054b-*` **before** any Go/Vue edit. Scope is one subsystem (`serialized_worker` runtime) consuming an already-frozen schema. |
| **II. Strict TDD** | PASS | `tasks.md` lists the failing test tasks before each implementation task. Tier 1 tests are written first and observed failing for the expected reason, then the minimal implementation lands. |
| **III. Pure Core & Real-Dependency Boundaries** | PASS | `internal/applyeval` stays pure cty/`golden` logic with no `os/exec`, container CLI, or Dapr transport. `internal/actor/run` keeps every external call behind the existing injected interfaces (`NodeController`, `GitAdapter`, …). The real-Git proof lives in a `//go:build integration` test. |
| **IV. Runtime Enforcement Over Prompt Trust** | PASS | The sequential invariant is enforced by the reconcile loop's `break`, not by prompt text. Every slice mutation stays behind `CurrentEpoch`; the parent never writes a result on behalf of an instance and never allocates a NodeActor epoch (`CurrentEpoch == 0`). No LLM prompt grants or gates any permission. |
| **V. Single-Node & Distributed Parity with Traceability** | PASS | `serialized_worker` uses the same `nodeStateRecord` + Dapr Actor state and the same NodeActor dispatch payload as `worker`/`dynamic_worker`, so a restart re-derives the chain from persisted records (initial triple persisted, `DynamicExpanded`/`DynamicKeys` persisted). `GetRunState`/`NodeRunSummary` expose the chain for traceability. |
| **VI. Research-First & Surgical Task Sizing** | PASS | Blueprint §3.2/§3.3 read verbatim, `054a` contracts consumed, and the existing `dynamic_worker` machinery inspected before scoping. The slice is split into one story per behaviour (US1–US4) with no schema, planner, or `dynamic_worker` change. |

**Quality gates**: `gofmt -l .` empty, `go vet ./...` clean, `go test ./... -count=1` green,
`go test -tags integration -run 'TestIntegration_SerializedWorker' -count=1` passes or SKIPs when
git/daprd is unavailable.

## 3. Complexity Tracking

| Complexity | Why it is justified | Alternative rejected |
|---|---|---|
| Parent coordinator record with `CurrentEpoch == 0` and no NodeActor | The chain has no work of its own; only its slices publish commits. Modelling it as an ordinary worker would require a fake branch and a fake agent session. | Reusing a `worker` record (rejected: would own a `work_branch` and could be dispatched). |
| Strict `break` after one dispatch | The blueprint's core invariant is that `idx+1` may never start before `idx` succeeded, including while `idx` runs its `after` chain. Dispatching all `PENDING` slices in one pass would silently parallelise the chain. | Loop over all pending slices (rejected: violates §3.2 and the "at most one active" acceptance criterion). |
| Three new `nodeStateRecord` fields | The initial triple must survive a cascade reset and a cold start, otherwise slice 0 cannot re-derive its baseline. | Re-deriving from the plan on every pass (rejected: the upstream expression may be unresolvable after a module scope is gone). |
| Instance-level `after` chaining reuse | The trap merge pair is already adopted onto the slice record by `applyFinalAfterStepOutcome`, so the next slice's baseline needs zero special-casing. | A dedicated "post-merge baseline" field (rejected: duplicates existing state). |
| Kind-parity additions only | `serialized_worker` must behave like an existing producing kind in every DAG/merge/resume switch, otherwise a run could report success with a half-finished chain. | A new independent status machine (rejected: divergence risk, untraceable). |

## 4. Rollout / verification order

1. `specs/054b-*` artifacts (this slice).
2. Tier 1 applyeval tests → implement `context.go`, `eval.go`, `after.go`.
3. Tier 1 RunActor tests → implement `types.go`, `run_actor.go`, `after_chain.go`.
4. Tier 2 real-Git integration test (SKIPs when git/daprd is unavailable).
5. `gofmt`, `go vet`, `go test ./... -count=1`, targeted suites, integration suite.
