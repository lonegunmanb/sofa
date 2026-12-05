# Feature Specification: RunActor Async Git and Task Executor

**Feature Branch**: `111-run-actor-async-git-and-task-executor`
**Created**: 2026-02-14
**Status**: Implemented
**Input**: Stage 7 blueprint `docs/stage7/111-run-actor-async-git-and-task-executor.md`

## Problem Statement

Slice 110 removed the blocking reducer work from the RunActor, but four still-blocking boundaries
remain inside the reconcile turn (design H5 / P0-4 / P0-5 / P1-3):

- **H5 / P0-4 — Git I/O inside the actor turn.** `ensureBaseAnchorLocked` decrypts source
  credentials (`resolvePubAuth` → `ConfigManager.ResolveForNode`) and `publishBaseAnchors` pushes the
  anchor while the RunActor is locked. `resolveBranchBaseSHA` also resolves external refs inline.
  A slow remote stalls the whole actor, and the credential resolver is a Dapr RPC.
- **P0-4 — no suspension state.** There is nowhere to persist "this node is waiting for a Git
  result", so a crash mid-resolution has to re-derive a moving ref, and the planner cannot tell an
  in-flight Git op from "nothing to do".
- **P0-5 — merge succeeds before the anchor exists.** `reconcileMergeNodeLocked` marks a
  0-candidate merge `SUCCEEDED` before `BaseAnchorPublished`, so downstream nodes can clone a ref
  that was never pushed.
- **P1-3 — synchronous fan-out.** Node dispatches are sequential and a single transient RPC error
  aborts the remaining batch; the write-back unconditionally overwrites `rec.Status`, so a fast
  `NodeEvent(SUCCEEDED)` that lands during the RPC is regressed to `QUEUED_SLOT`.
- **H5 — mirror under the lock.** `OnAfterStepResult` calls `mirrorAfterSteps` (a NodeActor RPC)
  while holding `a.mu`, so a slow NodeActor blocks every other actor operation.

## User Scenarios & Testing

### US1 — Async Git operations never occupy the actor turn (P0-4)

A worker whose upstream is an external branch is planned while a slow remote is unavailable. The
RunActor persists a `PendingGitOpRecord` (ref names only, never plaintext) and leaves the node
`PENDING`. Sibling nodes dispatch immediately. When the out-of-lock `TaskDispatcher` reports the
resolved SHA (or the published anchor), the node resumes dispatch on the next wake.

**Acceptance**
1. A node with an in-flight Git op stays `PENDING`; it is never persisted as `QUEUED_SLOT` and is
   never appended to `res.dispatches` while pending.
2. The raw persisted state JSON contains no plaintext credential value — only `token_ref` /
   `ssh_key_ref` keys.
3. `OnGitTaskResult` writes the result, clears `PendingGitOp`, publishes the run projection, and
   wakes `Reconcile` so the node dispatches on the next turn.

### US2 — 0-candidate merge waits for the anchor (P0-5)

A merge with `sources_known = true` and zero expected sources may only converge at `BaseSHA` after
that base is published as `sofa/base/<run>/<node>`. In async mode the merge stays `PENDING` until
the `PUBLISH_ANCHOR` result confirms publication, then reaches `SUCCEEDED`.

### US3 — Serialized initial upstream resolution is async (P0-4)

A `serialized_worker` coordinator whose initial upstream is an external branch resolves that ref
out-of-turn. `DynamicExpanded` stays `false` (no slice is materialized) until the result writes
`InitialBaseSHA`; slice 0 then expands and dispatch proceeds normally.

### US4 — Concurrent dispatches are isolated and monotonic (P1-3)

A batch of independent ready nodes dispatches concurrently (bounded to 8). A transient RPC error on
one node never cancels the others and never fails the run; a node that reported `SUCCEEDED` before
the write-back is never regressed to `QUEUED_SLOT`/`RUNNING`. Every dispatch goroutine uses its own
`DefaultFastActorRPCTimeout` context.

### US5 — After-step mirroring happens outside the lock (H5)

`OnAfterStepResult` snapshots the state, saves it, releases `a.mu`, and only then calls
`NodeController.RecordAfterSteps`. A NodeActor RPC that re-enters the RunActor (or blocks) can
therefore never deadlock the actor turn.

## Functional Requirements

- **FR-001** `TaskDispatcher` (new file `task_dispatcher.go`) MUST expose `DispatchGitOp`,
  `DispatchAfterStep`, and `DispatchTrapPoll`; `DefaultTaskDispatcher` MUST execute Git operations
  with `GitAdapter` and decrypt credentials via `ConfigManager.ResolveForNode` **outside** the actor
  turn, then deliver results through `RunCallbackInvoker` to the exported `OnGitTaskResult`,
  `OnAfterStepResult`, and `OnTrapPollResult` methods.
- **FR-002** `PendingGitOpRecord` MUST carry `Token`, `NodeEpoch`, `RepoURL`, `Ref`, `BaseSHA`,
  `ExpectedOldSHA`, `TokenRef`, `SSHKeyRef`, `StartedAt` and MUST NOT carry any credential value.
  `gitOpInFlightGrace` MUST be 35s; a second dispatch inside that grace for the same op MUST reuse
  the in-flight token instead of queuing a duplicate.
- **FR-003** `GitOpKind` MUST define `GitOpResolveRef`, `GitOpResolveInitialRef`,
  `GitOpPublishAnchor`.
- **FR-004** `tryResolveBranchBaseSHALocked` MUST return `(sha, pending, error)`: local sources and
  completed nodes resolve immediately; external refs resolve synchronously when
  `TaskDispatcher == nil` and asynchronously (queued Git task + `PendingGitOpRecord`) otherwise.
- **FR-005** `prepareWorkerDispatchLocked` MUST return `(ready bool, err error)`. When not ready the
  caller MUST keep the node `PENDING` and MUST NOT increment `activeInModule`/`activeInDyn` or append
  a dispatch.
- **FR-006** `ensureBaseAnchorLocked` MUST only persist `TokenRef`/`SSHKeyRef` and queue a
  `PUBLISH_ANCHOR` task when `TaskDispatcher != nil`; it MUST NEVER call `resolvePubAuth` in that
  mode.
- **FR-007** The `serialized_worker` coordinator MUST use `GitOpResolveInitialRef`; while pending it
  MUST leave `DynamicExpanded == false` and skip expansion for that pass.
- **FR-008** `reconcileMergeNodeLocked` MUST return before the 0-candidate `SUCCEEDED` branch while
  an async anchor is unpublished.
- **FR-009** `Reconcile` MUST dispatch ready nodes concurrently with `errgroup.SetLimit(8)` (no
  `WithContext`), per-goroutine `DefaultFastActorRPCTimeout`, and per-node error isolation.
- **FR-010** The dispatch write-back MUST be monotonic: a newer response epoch wins; at the same
  epoch only `PENDING`/`QUEUED_SLOT` may accept a new status; a completed node is never regressed.
- **FR-011** In async mode the `Reconcile` defer tail MUST use `wakeReconcileAsync` instead of a
  bare `go a.Reconcile(...)`.
- **FR-012** `OnAfterStepResult` MUST mirror outside `a.mu`, using `DefaultFastActorRPCTimeout`; in
  async mode the tail MUST use `publishRunProjectionEvent` + `wakeReconcileAsync`, not inline
  `Reconcile`.
- **FR-013** `OnTrapPollResult` MUST persist the reply (including `FallbackAdvancing` transitions),
  clear a failed in-flight token, and wake asynchronously in async mode.
- **FR-014** `resetWorkerRecordForCascade`, `resetMergeRecordForCascade`, and
  `resetSerializedParentForCascade` MUST clear `PendingGitOp`.
- **FR-015** `OnGitTaskResult` MUST fence on node, kind, token and node epoch and return
  `IgnoredStale` for a superseded delivery without mutating state.
- **FR-016** With `TaskDispatcher == nil` every legacy synchronous behaviour (base resolution,
  anchor publication, after-step/trap-poll dispatch, sequential node dispatch) MUST be unchanged.

## In Scope

- `internal/actor/run/task_dispatcher.go` (new)
- `internal/actor/run/types.go`
- `internal/actor/run/run_actor.go`
- `internal/actor/run/after_chain.go`
- `internal/actor/run/after_chain_poll.go`
- `internal/actor/run/task_dispatcher_test.go` (new, internal unit/fencing tests)
- `internal/actor/run/task_dispatcher_async_test.go` (new, harness-driven async tests)
- `specs/111-run-actor-async-git-and-task-executor/`

## Out of Scope (hard boundary)

- `internal/actor/node/`, `internal/server/`, `internal/applyeval/`, `internal/sysinfo/`,
  `internal/webui/`, `web/`, `cmd/`, `docs/`, `plugins/` — no changes.
- Wiring the dispatcher into `server` (slice 112).
- Any change to `golden`-provided planning, variables, meta-arguments or DAG traversal.

## Success Criteria

- `gofmt -l .` prints nothing, `go vet ./...` passes, `go test ./... -count=1` passes.
- All new async tests fail before the implementation (RED) and pass after (GREEN).
- The full legacy run-actor suite stays green with `TaskDispatcher == nil`.
