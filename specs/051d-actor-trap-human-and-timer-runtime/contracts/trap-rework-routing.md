# Contract — rework counter and routing

## Counter

- Location: `nodeStateRecord.TrapReworkCounts map[string]int`.
- Key: `canonicalHost + "|" + trapAddress + "|" + reworkName`.
- Incremented once per accepted rework answer.
- **Never cleared** by `RerunNode`, `ResetForRerun`, `resetWorkerRecordForCascade`, `resetMergeRecordForCascade`, `resetDynamicParentForCascade` or `resetModuleRecordForCascade`. It is part of the host's durable budget.

## Budget

`max_reworks` comes from the trap plan node `reworks[]` entry. The runtime defaults to `5` when `max_reworks_set == false`.

- new count `<= max_reworks` → route the rework.
- new count `> max_reworks` → mark the host record `FAILED` with `trap rework "<name>" exceeded max_reworks (<n>)`, mark the Run `FAILED` with `node <addr> <message>`, do not advance, and do not dispatch.

## Routing

### `target = "caller"` (or empty)

1. Clear the host `AfterSteps`, `AfterChainResolved`, `AfterChainArmed`.
2. Clear the NodeActor chain mirror (`RecordAfterSteps` with an empty list).
3. Set the host record `PENDING`, keeping `TrapReworkCounts`.
4. Call `NodeController.AdvanceForRework` with:
   - `Reason` = formatted feedback (`trap "<trapAddr>" rework "<name>": <answer>`),
   - `ExpectedEpoch = rec.CurrentEpoch + 1` (at least 2),
   - `BaseSHA` / `BasedSource` from the latest managed checkpoint pin on the host record.
5. On success, adopt the returned epoch. The worker re-runs and the **full** `after` chain re-resolves and re-executes.

### `target = "worker.<upstream>"`

Reuse the exact `StatusFallbackTriggered` cascade:

1. Resolve the target with `resolveModuleScopedTarget(rec.ModulePath, target)`.
2. Reject when `anyMergedIntoSharedBranch` / `MergedIntoSharedBranch` is set.
3. `collectDownstreamNodes(plan, state, targetCanon)`.
4. For each downstream node: cancel active merge tickets (`CancelByRun`), `resetMergeRecordForCascade`, `resetDynamicParentForCascade`, `resetModuleRecordForCascade`, `resetWorkerRecordForCascade` (clearing `AfterSteps` trap fields but **not** `TrapReworkCounts`).
5. Reset the target record and persist a `fallbackAdvanceGuard{FallbackName: "trap:<reworkName>", TriggerNodeAddr, SourceEpoch, TargetNodeAddr, ExpectedEpoch, Reason, ResetNodeAddrs, CancelMerges}`.
6. Call `ResetForRerun` for reset nodes, `clearFallbackCascadeActions`, then `AdvanceForRework`.
7. On RPC failure the guard remains, so `collectFallbackAdvanceActions` retries on the next reconcile.

## Epoch fencing

Every mutation checks `rec.CurrentEpoch` against the event epoch before applying; stale answers are rejected and never mutate state. State is saved before the actor lock is released.
