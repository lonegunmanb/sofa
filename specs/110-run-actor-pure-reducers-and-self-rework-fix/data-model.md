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
| `AfterChainResolved == true` | `QUEUED_SLOT` / `RUNNING` (no `TrapAnswer`) | ignored, `Duplicate: true` |
| `WAITING_HUMAN` | `PAUSED` | applied |
| `WAITING_HUMAN` | `RUNNING` + `TrapAnswer != nil` | applied |
| any | `TrapAnswer.CardID == LastAckedTrapCardID` | ignored, `Duplicate: true` |
| any | invalid `TrapAnswer` (async) | `Accepted:false`, `ErrorCode=ErrCodeInvalidInput`, nil error |
