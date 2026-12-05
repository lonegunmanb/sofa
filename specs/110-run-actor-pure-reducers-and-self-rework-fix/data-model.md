# Data Model: Slice 110

## Changed Structures

### `RunOptions` (`run_actor.go`)

| Field | Type | Notes |
|-------|------|-------|
| `RelayPublisher` | `relay.Publisher` | new; async wake transport (`PublishWake`) |

`isAsyncMode()` is true when `RelayPublisher != nil` **or** `ClientProvider != nil`.

### `OperatorOptions` (`operator_actor.go`)

| Field | Type | Notes |
|-------|------|-------|
| `RelayPublisher` | `relay.Publisher` | new; `RecoverActiveRuns` wake transport |
| `ReminderScheduler` | `ReminderScheduler` | new; best-effort reminder fallback per recovered run |

### `OnNodeEventResp` (`types.go`)

| Field | Type | Notes |
|-------|------|-------|
| `Duplicate` | `bool` (`json:"duplicate,omitempty"`) | new; same-epoch superseded or same-card replay |

### `nodeStateRecord` (`run_actor.go`)

| Field | Type | Notes |
|-------|------|-------|
| `LastAckedTrapCardID` | `string` (`json:"last_acked_trap_card_id,omitempty"`) | new; per-card `TrapAnswer` idempotency |

### `trapAnswerActions` (`run_actor.go`)

| Field | Type | Notes |
|-------|------|-------|
| `sourceEpoch` | `uint64` | new; passed to `completeFallbackAdvance` so the guard is released |

## State Invariants

1. A persisted `fallbackAdvanceGuard` always has a `TargetNodeAddr` present in `st.Nodes`.
2. `guard.SourceEpoch` equals the epoch recorded on the trigger record when the guard was installed.
3. `ExpectedEpoch == target.CurrentEpoch + 1` at install time; `completeFallbackAdvance` clears the
   guard once the NodeActor reports `reportedEpoch >= ExpectedEpoch`.
4. `LastAckedTrapCardID` is only set after a successful reduction of that card's answer.
5. `ResetNodeAddrs` contains exactly the rolling suffix of the triggering slice (never the earlier
   slices, never the trigger itself).

## State Transitions Guarded by This Slice

| Current node status | Incoming same-epoch event | Result |
|---|---|---|
| `SUCCEEDED` / `FAILED` / `FALLBACK_TRIGGERED` / `WAITING_HUMAN` / `PAUSED` | `QUEUED_SLOT` / `RUNNING` (no `TrapAnswer`) | ignored, `Duplicate: true` |
| `RUNNING` + `AfterChainArmed == true` (host work done, chain draining) | `QUEUED_SLOT` / `RUNNING` (no `TrapAnswer`) | ignored, `Duplicate: true` |
| `QUEUED_SLOT` + `AfterChainArmed == false` (never dispatched) | `RUNNING` | applied (first dispatch) |
| `WAITING_HUMAN` | `PAUSED` | applied |
| `WAITING_HUMAN` | `RUNNING` + `TrapAnswer != nil` | applied |
| any | `TrapAnswer.CardID == LastAckedTrapCardID` | ignored, `Duplicate: true` |
| any | invalid `TrapAnswer` (async) | `Accepted:false`, `ErrorCode=ErrCodeInvalidInput`, nil error |

## Derived Signals (not persisted)

### `nodeProjectionFingerprint(st *persistedRunState, rec *nodeStateRecord) string`

A cheap, allocation-light rendering (`strings.Builder`) of exactly the fields `GetRunState` /
`ListDecisions` expose for a node. It exists so the reducers can decide "did the exposed projection
change?" instead of "did the status change?", which is what the publication contract actually
requires (see `research.md` R10).

Covered, in this order:

0. the caller's own work tip — `CommitSHA`, `WorkBranch`, sorted `DynamicKeys`
1. for every `DynamicKeys` instance, its derived child row `Status:WorkBranch:CommitSHA:BaseSHA`
   (the rolling-chain `Slices` / `WorkBranches` the API renders are derived from these records, so
   hashing the children is what makes a `serialized_worker` slice-state move visible)
2. `LatestTargetSHA`, `TargetBranch`, `Result` (nil-ness plus text)
3. every artifact's `ID` and `SHA`
4. `TrapReworkCounts`, sorted by key (map iteration order is not stable)
5. `MergeCandidates`, sorted, rendering `SourceEpoch` / `State` / `ReworkBaseSHA`
6. `EnqueuedSources`, sorted
7. every `AfterStep` by index: status, outcome, error, `TrapCardID`

Groups 0–1 exist because round-2 QC (QC-002) showed that a merge-track/after-step-only fingerprint is
not the exposed projection: an events/products update that only advances the commit tip, and a rolling
`serialized_worker` chain whose slice state moves while the host stays `RUNNING`, both persist a change
the API exposes. `TestRunActor_CommitTipOnlyProgressPublishesRunProjection` pins the commit-tip half.

Deliberately excluded: `AfterChainResolved` / `AfterChainArmed` and other internal bookkeeping that
the API does not expose, so an internal latch flip alone cannot force a spurious frame.

### Guard pruning

`confirmFallbackReset(ctx, triggerAddr, sourceEpoch, targetAddr, nodeAddr)` removes **one** confirmed
address from the persisted `reset_node_addrs` list and saves. It is the fence that makes the repair in
QC-004 safe: `NodeActor.ResetForRerun` bumps that node's epoch, so a reset must never be repeated, and
a reset that failed must stay in the list so the retry still performs it.

## Invariants Added by the QC Round-1 Repairs

6. A `fallbackAdvanceGuard` is released (`clearFallbackCascadeActions`) and its caller advanced
   (`AdvanceForRework`) **only** when every listed suffix reset has been confirmed; while any reset is
   unconfirmed the guard survives the turn and the retry is scheduled via `wakeReconcileAsync` (never
   via `a.reconcileWake`, which would re-run the same turn).
7. Terminal reminder teardown never runs on an async delivery turn: `OnNodeEvent` /
   `OnMergeCandidateResult` unregister only when `!isAsyncMode()`, and the woken `Reconcile` performs
   it through `teardownTerminalReminders` with `context.WithoutCancel`.
8. The recovery dual wake uses two **independent** step contexts, so neither path can consume the
   other's budget.

## Invariants Added by the QC Round-2 Repairs

9. No async delivery turn performs a reminder RPC, including the `abort_run` branch of
   `applyTrapPRClosedAnswerLocked`: `SubmitTrapDecision` calls `publishTerminalRun(ctx, false)` from the
   saved state and always wakes the follow-up turn, which owns `teardownTerminalReminders`. A skipped
   inline `UnregisterStepReminder` leaks no cleanup, because `prepareTrapPollReminder` unregisters a
   reminder whose step no longer exists on its next fire.
10. The legacy inline loops (`OnNodeEvent` and `applyTrapAnswerActions`) checkpoint each confirmed suffix
    reset **before** invoking `AdvanceForRework`, so a failed advance can be replayed by the follow-up
    `Reconcile` without repeating a reset.
