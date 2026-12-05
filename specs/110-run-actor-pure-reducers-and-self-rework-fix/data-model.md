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

### `nodeProjectionFingerprint(rec *nodeStateRecord) string`

A cheap, allocation-light rendering (`strings.Builder`) of exactly the fields `GetRunState` /
`ListDecisions` expose for a node. It exists so the reducers can decide "did the exposed projection
change?" instead of "did the status change?", which is what the publication contract actually
requires (see `research.md` R10).

Covered, in this order:

1. `LatestTargetSHA`, `TargetBranch`, `Result` (nil-ness plus text)
2. every artifact's `ID` and `SHA`
3. `TrapReworkCounts`, sorted by key (map iteration order is not stable)
4. `MergeCandidates`, sorted, rendering `SourceEpoch` / `State` / `ReworkBaseSHA`
5. `EnqueuedSources`, sorted
6. every `AfterStep` by index: status, outcome, error, `TrapCardID`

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
