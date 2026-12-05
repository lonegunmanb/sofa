# Actor Contract: Async Git and Task Executor

All callbacks below are Dapr actor method invocations on `RunActor`. They follow the relay
at-least-once delivery model, therefore **every handler must be idempotent**.

## 1. `OnGitTaskResult(ctx, *GitTaskResultReq) (*GitTaskResultResp, error)`

### Fencing (evaluated under `a.mu`, in this order)

1. Resolve the run (`loadStateLocked`). Unknown run → `Accepted=false`, `ErrorCode="RUN_NOT_FOUND"`.
2. Resolve `rec := st.Nodes[req.NodeAddr]`. Unknown node → `IgnoredStale=true`.
3. `rec.PendingGitOp == nil` → `IgnoredStale=true` (already answered, or reset by a cascade).
4. `rec.PendingGitOp.Token != req.Token` → `IgnoredStale=true`.
5. `rec.PendingGitOp.NodeEpoch != rec.CurrentEpoch` → `IgnoredStale=true`.
6. `req.Ref != "" && req.Ref != rec.PendingGitOp.Ref` → `IgnoredStale=true`.
7. For `GitOpPublishAnchor`, `req.BaseSHA != rec.PendingGitOp.BaseSHA` → `IgnoredStale=true`.

A stale result MUST NOT mutate any field, MUST NOT save state, and MUST NOT wake the run.

### Success path (`req.ErrorMessage == ""`)

| Kind | Mutation |
|------|----------|
| `RESOLVE_REF` | `rec.BaseSHA = req.ResolvedSHA` (or `req.BaseSHA` when the dispatcher echoes it) |
| `RESOLVE_INITIAL_REF` | `rec.InitialBaseSHA = req.ResolvedSHA` |
| `PUBLISH_ANCHOR` | `rec.BaseAnchorPublished = true`; `rec.BaseAnchorExpectedOldSHA = ""`; if `rec.BaseAnchorSHA == ""` set it to `req.BaseSHA` |

Common: `rec.PendingGitOp = nil`, `res.mutated = true`, `saveStateLocked`.

### Failure path (`req.ErrorMessage != ""`)

- `rec.PendingGitOp = nil`
- `rec.Status = node.StatusFailed`, `rec.LastError = req.ErrorMessage`
- run status `RunFailed`, `st.Error = req.ErrorMessage`
- save, unlock, publish, wake.

### Wake (after unlock, always for a non-stale result)

`publishRunProjectionEvent(ctx, st)` then `wakeReconcileAsync(ctx, "git_task_done")`. The next
`Reconcile` is the only place that advances the node; the callback never dispatches a worker itself.

## 2. `OnAfterStepResult(ctx, *AfterStepResultNotification) (*OnAfterStepResultResp, error)`

1. Existing step/host/run mutation stays under `a.mu` (unchanged).
2. **Snapshot** the node record, run status and `rec.AfterSteps` before saving.
3. `saveStateLocked`.
4. **Unlock.**
5. `mirrorAfterSteps(ctx+DefaultFastActorRPCTimeout, hosts, records)` — outside the lock, so a
   `NodeController.RecordAfterSteps` implementation that calls back into `GetRunState` (or blocks on
   `a.mu`) can no longer deadlock the actor.
6. Clear the mirrors on success exactly as the legacy path did (using the snapshot).
7. Async mode: `publishRunProjectionEvent` + wake with `"after_step"`. Legacy mode: inline
   `Reconcile` exactly as today.

## 3. `OnTrapPollResult(ctx, *TrapPollResultReq) (*TrapPollResultResp, error)`

1. Rebuild `trapPollAction` from the request (`hostCanon = req.HostNodeAddr` derived canonical node,
   `stepIndex`, `epoch`, `token`, `reason`, `req.ProcessID/HostNodeAddr`).
2. Match with the existing `trapPollReplyMatches` fence; mismatch → `IgnoredStale=true`, no mutation.
3. `req.ErrorMessage != ""` → `clearTrapPollInFlight`; else decode `req.Response` and
   `applyTrapPollReply` (which persists `TrapAnswer` / `PRClosedAnswer` and runs `FallbackAdvancing`).
4. Save under `a.mu`; unlock.
5. Async mode: `publishRunProjectionEvent` + `wakeReconcileAsync("trap_poll")`. Legacy mode: inline
   `Reconcile`.

## 4. Zero-plaintext guarantee

- `PendingGitOpRecord` persists `TokenRef`/`SSHKeyRef` only.
- `ensureBaseAnchorLocked` MUST NOT call `resolvePubAuth` when `a.opts.TaskDispatcher != nil`.
- `DefaultTaskDispatcher` calls `ConfigManager.ResolveForNode` inside a
  `protocol.DefaultStepRPCTimeout` context and holds the plaintext only in its goroutine stack.
- The persisted `StateManager` JSON for the run MUST NOT contain any value returned by
  `ResolveForNode`.

## 5. Monotonic dispatch

- Node dispatches run concurrently with `errgroup.Group.SetLimit(8)` and **no** `WithContext`;
  the per-index grouping func always returns `nil`.
- Each goroutine uses its own `protocol.NewStepContext(ctx, protocol.DefaultFastActorRPCTimeout)`.
- Write-back per index: newer epoch wins; at the same epoch only `PENDING`/`QUEUED_SLOT` may accept
  a status; a failed call restores `QUEUED_SLOT → PENDING` without touching other nodes or failing
  the run.
- A node that already reported `SUCCEEDED` through `OnNodeEvent` MUST NOT be moved back to
  `QUEUED_SLOT` by a late write-back.

## 6. Wake contract

| Trigger | Reason string |
|---------|---------------|
| Git op finished | `git_task_done` |
| After-step finished | `after_step` |
| Trap poll finished | `trap_poll` |
| Reconcile tail | `reconcile_wake` |

Legacy mode (`TaskDispatcher == nil`) keeps every inline `Reconcile` call so the existing test
suite observes identical behaviour.
