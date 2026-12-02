# 050b — Actor after-chain state machine (spec)

Parent blueprint: `docs/stage5/050-after-action-chain-in-worker-and-merge.md` §3.1–§3.3.
Upstream dependency: `specs/050a-applyeval-after-chain` (already merged; `internal/applyeval/after.go`
is consumed verbatim and MUST NOT be edited by this slice).

## 1. Scope

This slice turns `action` blocks into pure declarative resources and makes the RunActor the sole
owner of a persistent, serial `after` chain for host nodes (`worker`, every `dynamic_worker`
instance, and `merge`).

In scope:

- §3.1 `action` is declarative: no NodeActor, no node record, never blocks run completion.
- §3.2 persistent `AfterStepRecord` chain on the host record (RunActor authoritative) plus a
  best-effort read-model mirror on the `worker`/`dynamic_worker` NodeActor.
- §3.2 the serial after-chain state machine (`PENDING → RUNNING → SUCCEEDED|FAILED`), healthy
  worker selection, `Epoch`/`StepIndex` fencing, host gating, failure semantics.
- §3.3 pause/resume/rerun interaction with a partially completed chain.

Out of scope (owned elsewhere):

- `internal/applyeval` (`050a`), `internal/server` HTTP/REST/WS DTO exposure of `after_steps`
  (`050c`), `trap` steps (`051`), re-implementing `golden` HCL/meta-attribute behaviour.

## 2. User stories

### US-1 — an author's `action` block never becomes a DAG node

As a workflow author I declare `action` blocks only so hosts can reference them from `after`.
Acceptance criteria:

1. `seedPlanNodesRecursive` never creates a `nodeStateRecord` for `Kind == "action"`.
2. `reconcilePlanScopeLocked` never dispatches an `action` node (explicit no-op case).
3. `allDAGNodesSucceeded` treats `action` as non-blocking, so a plan of `action` + `worker` +
   `merge` reaches `RunStatusSucceeded`.
4. `NodeController.StartOrResume` is never called for an action address.

### US-2 — a worker's `after` chain runs after the worker succeeds

As a workflow author I attach `after = [action.git_push.push]` to a `worker`. Acceptance criteria:

1. When the worker reports `SUCCEEDED`, the RunActor resolves the chain through
   `applyeval.EvalAfterChain` and persists one `AfterStepRecord` per step with
   `Status = PENDING`, preserving `Index`, `Kind`, `Address`.
2. The host record stays `RUNNING` (never `SUCCEEDED`) while the chain is incomplete, so
   `allDAGNodesSucceeded` is false and `buildScopeEvalContext` does not publish the host to
   downstream workers/merges.
3. Steps dispatch strictly serially: exactly one step is `RUNNING` at a time and step *i+1* is not
   dispatched before step *i* is `SUCCEEDED`.
4. When the last step succeeds the RunActor applies the **last non-empty**
   `(UpdatedBranch, UpdatedSHA)` to the host's `WorkBranch`/`CommitSHA`, marks the host
   `SUCCEEDED`, mirrors the chain, and reconciles.

### US-3 — a step's config can read `caller` and same-chain predecessors

1. Step 0's config reads only `caller` (host `kind/name/url/work_branch/commit_sha/result/artifact`).
2. Step *i* config may read the outputs of steps `0..i-1` through the `action` tree (050a
   `patchActionTree`); the dispatched `Config` carries the predecessor override.
3. Predecessor outputs only contribute when `SUCCEEDED`; the dispatched request contains the
   evaluated, wholly-known object produced by `applyeval.EvalAfterStepConfig`.

### US-4 — dynamic_worker instances own independent chains

1. Each expanded instance seeds its own chain from its `workers` element `after` list.
2. `HostNodeAddr` is the instance canonical address (`dynamic_worker.x[key]`), so fencing and
   callbacks are isolated per instance.
3. The `caller` uses `applyeval.DynamicWorkerCaller` with the element `source_url`; predecessor
   outputs never cross instances.

### US-5 — merge hosts can own a chain

1. When `finalizeMergedTracksLocked`/the merge reconcile path makes a `merge` record `SUCCEEDED`,
   the RunActor seeds its chain and keeps it `RUNNING` while steps remain.
2. Merge hosts have no NodeActor; the RunActor record is the single source of truth (no mirror).

### US-6 — pause / resume never re-runs completed work

1. `PauseRun(planned)` reports `PAUSING` while an after step is `RUNNING`/`QUEUED_SLOT`, and the
   RunActor flips to `PAUSED` only when the callback settles.
2. While `ManualPaused` (or `PAUSING`) `Reconcile` never dispatches a new after step; pending steps
   stay `PENDING`.
3. `ResumeRun` resets `RUNNING`/`QUEUED_SLOT` steps to `PENDING`, keeps `SUCCEEDED` steps, and
   resumes from the first `PENDING` step without re-running completed steps.

### US-7 — rerun and epoch fencing

1. `RerunNode` (or any rework epoch increment) clears `AfterSteps` on the target and on every
   cascaded downstream host, so the chain is recomputed from the new host outcome.
2. A callback whose `Epoch` is older than the record's `CurrentEpoch` is dropped
   (`IgnoredStale: true`) with **no** state mutation.
3. A duplicate/late callback for a step that is no longer `RUNNING` is an idempotent no-op
   (`Duplicate: true`).

### US-8 — failure semantics

1. A failed action step marks that step `FAILED` with `ErrorMessage`, marks the host record
   `FAILED`, and marks the run `FAILED` with `run <id> … host <addr> after step <index>` context.
   Rationale: the blueprint treats an after step exactly like a node failure — a partially
   published host (e.g. pushed branch without the PR) must not let the run report `SUCCEEDED`.
2. A transport error while dispatching a step is treated as a step failure with a message that
   names the transport error; the run fails, preserving operator visibility. (Alternative
   "retry on the next reconcile" was rejected for this slice: without a persisted attempt
   counter a broken transport would spin the reconcile wake loop.)
3. Steps after a failed step are never dispatched.

## 3. Non-functional requirements

- No new Dapr transport in the pure helpers: `after_chain.go` builders must be testable without
  Dapr (the dispatcher interface is injected through `RunOptions.ActionDispatcher`).
- The mirror write is best effort: a `RecordAfterSteps` error never fails the run.
- Serial dispatch is asynchronous (`go a.dispatchAfterStep(...)`); the callback re-enters
  `Reconcile`, so a slow action cannot block the actor turn.
- Starting an after step must not set `planResult.mutated`, otherwise `Reconcile` would wake
  itself forever; the state is persisted through `len(planResult.afterDispatches) > 0`.

## 4. Acceptance test matrix (see `tasks.md`)

| # | Requirement | Tier |
|---|-------------|------|
| 1 | action-is-declarative | 1 |
| 2 | worker chain keeps host RUNNING, applies last updated branch/SHA | 1 |
| 3 | chained steps + predecessor output override | 1 |
| 4 | dynamic instance isolation (2 keys) | 1 |
| 5 | downstream/merge gating while chain incomplete | 1 |
| 6 | pause (RUNNING step) → resume from first PENDING | 1 |
| 7 | stale-epoch callback dropped | 1 |
| 8 | RerunNode clears target + cascade chains | 1 |
| 9 | action failure ⇒ step/host/run FAILED | 1 |
| 10 | real Dapr harness end-to-end chain | 2 |
| 11 | real pause/resume across an after step | 2 |
