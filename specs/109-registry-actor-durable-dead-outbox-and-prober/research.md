# Research: `ProcessRegistryActor` durable dead outbox + out-of-turn probing

**Feature**: `specs/109-registry-actor-durable-dead-outbox-and-prober/`

## R1. Dapr turn-lock semantics (verbatim from design §1.1)

Each `(ActorType, ActorID)` is strictly single-threaded and non-reentrant. `daprd` acquires the turn
lock before invoking the Go callback and releases it only after the callback's HTTP response is
returned. Consequently:

- `a.mu.Unlock()` inside `ReminderCall` does **not** release the Dapr turn lock.
- Any network `Ping` performed before `ReminderCall` returns blocks every cluster-wide
  `ClaimSlot`/`Heartbeat` on the singleton `ProcessRegistryActor("global")`.
- The correct escape hatch is: persist the intent (nonce/`ProbeDispatchedAt`), return from the
  callback, and run `Ping` in the caller-injected out-of-turn pool, then re-enter the actor through
  `ReportProbeResults`.

## R2. Existing `daprDeadNotifier` (actor.go)

```go
go func(...) {
    for attempt := 0; attempt < 5; attempt++ { /* InvokeActor OnWorkerDead */; time.Sleep(200ms) }
}
```

Facts:

- The retry budget is 1 s total and is not persisted anywhere.
- A registry restart drops the goroutine outright.
- A busy target (Dapr turn held by a long reducer) exceeds the budget and the notice is lost.
- `NotifyWorkerDead` dispatches asynchronously specifically because `OnWorkerDead` calls back into
  `ClaimSlot`, and Dapr reentrancy is off.

This slice replaces it, only when `Options.RelayPublisher != nil`, with a persisted
`PendingDeadAcks` FIFO and head-of-line `PublishOutbox`.

## R3. `ReminderCall` flow (actor.go)

Current order of operations:

1. `a.mu.Lock()`, `loadState`, `ensureMaps`.
2. `pruneDeadRecords` (bounded DEAD retention).
3. Mark HEALTHY → SUSPECT when `now - LastHeartbeatAt >= suspectTimeout`, clearing any drain.
4. Collect every `SUSPECT` into `targets`.
5. Prune pending claims / drain reservation (the sweep is the expiry tick).
6. `saveState` if changed, snapshot `prober`/`notifier`, `a.mu.Unlock()`.
7. Serial `prober.Ping` per target with `pingTimeout`.
8. Re-lock, reload, apply outcomes (fresh-heartbeat fence only), `saveState`.
9. `notifier.NotifyWorkerDead` per purged lease.

Step 7 is the latency defect (H4). Step 9 is the loss defect (H1). Both are addressed without
changing steps 2–6, which stay byte-identical for the legacy mode.

## R4. `persistedRegistryState` atomic `saveState`

`saveState` stages via `StateManager.Set(key, clone())` then `StateManager.Save()` (go-sdk Dapr
actor reminders do **not** auto-save). `clone()` deep-copies every collection. Therefore appending
`PendingDeadAcks` before the single `saveState` in the DEAD transition guarantees the notice and the
lease purge commit atomically: either both survive a restart or neither does. `PendingDeadAcks` must
be cloned with `slices.Clone` so a staged copy cannot alias the in-memory slice.

## R5. `protocol.OutboxDirective` verdict table

`LookupOutboxTransition(BoundaryRegistryToOwner, OutboxPendingAck, verdict)`:

| Verdict | NextState | ClearOutboxItem | EnsureRetryTimer |
| --- | --- | --- | --- |
| `ACK_ACCEPTED` | `SETTLED` | true | false |
| `ACK_DUPLICATE_NO_OP` | `SETTLED` | true | false |
| `ACK_STALE_OR_DELETED` | `SETTLED` | true | false |
| `ACK_RETRYABLE_ERROR` | `PENDING_ACK` | false | true |

`AckOutbox` therefore removes the item exactly when `directive.ClearOutboxItem` is true, and reports
`{Cleared, Empty}`. A retryable verdict keeps the item and the periodic `ReminderCall` republishes the
head.

## R6. Why two fences are required

- **Freshness fence (`LastHeartbeatAt.After(SnapshotHeartbeated)`)** protects against a heartbeat
  that arrived after the probe snapshot. `Heartbeat` already rewrites `LastHeartbeatAt`, so a stale
  failure cannot demote a now-healthy worker.
- **Nonce fence (`item.ProbeNonce == proc.ProbeNonce && !probedAt.IsZero()`)** protects against
  retransmission and overlapping probes. Consuming `ProbeDispatchedAt` zeroes it, so a duplicate
  report (same nonce) misses the in-flight marker and is ignored. A heartbeat or a new sweep bumps
  `ProbeNonce`, so an older in-flight probe is ignored even if it is the first report to arrive.

Neither fence alone is sufficient: the freshness fence compares timestamps that can tie under a
coarse clock, and the nonce fence cannot distinguish a fresh heartbeat that did not yet produce a new
sweep.

## R7. Investigated call sites not modified

- `daprProber` / `daprDeadNotifier` / `daprReminderScheduler` remain untouched for backward
  compatibility.
- `scheduler.go` stays untouched: it consumes `ProcessRecord` fields it already used.
- `internal/server` deliberately does not wire `RelayPublisher`/`ProbeDispatcher` (slice `112`).
