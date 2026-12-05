# Contract: registry dead-notice outbox + probe write-back

**Feature**: `specs/109-registry-actor-durable-dead-outbox-and-prober/`

Boundary: `protocol.BoundaryRegistryToOwner` (`REGISTRY_TO_OWNER`).

## 1. Outbound `OnWorkerDead` envelope

Published by `ProcessRegistryActor.publishPendingDeadAcksAsync` via
`relay.Publisher.PublishOutbox`, only ever for `PendingDeadAcks[0]`.

```json
{
  "message_id": "dead|NodeActor|run-1__step1|w-1|lease-abc",
  "boundary": "REGISTRY_TO_OWNER",
  "sender_actor_type": "ProcessRegistryActor",
  "sender_actor_id": "global",
  "target_actor_type": "NodeActor",
  "target_actor_id": "run-1__step1",
  "target_method": "OnWorkerDead",
  "payload": {
    "lease_id": "lease-abc",
    "lease_key": "run-1/worker.step1/e1",
    "process_id": "w-1",
    "app_id": "sofa-worker-w-1",
    "reason": "probe threshold exceeded (3): connection refused"
  },
  "created_at": "2026-12-05T15:00:00Z"
}
```

- Publishing is non-blocking (bounded goroutine, `protocol.DefaultRelayPublishTimeout`).
- A publish error leaves the head in place; the next `ReminderCall` republishes it.
- Delivery is **at-least-once**; the receiver is expected to be idempotent by `LeaseID`.

## 2. `AckOutbox`

Method on the sender actor.

Request (`protocol.AckOutboxReq`):

```json
{ "message_id": "dead|NodeActor|run-1__step1|w-1|lease-abc", "verdict": "ACK_ACCEPTED" }
```

Response (`protocol.AckOutboxResp`):

```json
{ "cleared": true, "empty": false }
```

Rules:

1. `directive := LookupOutboxTransition(BoundaryRegistryToOwner, OutboxPendingAck, req.Verdict)`.
2. When `directive.ClearOutboxItem` is true, remove the unique `MessageID` from
   `state.PendingDeadAcks` and `saveState`.
3. `Cleared` is true only when an item was actually removed.
4. `Empty` is `len(state.PendingDeadAcks) == 0` after the operation.
5. `ACK_RETRYABLE_ERROR` (and any unknown verdict) clears nothing.

| Verdict | Cleared | Kept for retry |
| --- | --- | --- |
| `ACK_ACCEPTED` | yes | no |
| `ACK_DUPLICATE_NO_OP` | yes | no |
| `ACK_STALE_OR_DELETED` | yes | no |
| `ACK_RETRYABLE_ERROR` | no | yes |

## 3. `ReportProbeResults`

Method on the sender actor. The out-of-turn prober submits the exact snapshots it was given.

Request:

```json
{
  "results": [
    {
      "process_id": "w-1",
      "probe_nonce": 1,
      "snapshot_heartbeated": "2026-12-05T15:00:00Z",
      "healthy": false,
      "error_message": "connection refused"
    }
  ]
}
```

Response:

```json
{ "dead_processes": 1 }
```

Fence rules (first match wins, all skips are silent `continue`):

1. `!ok || proc.Status != StatusSuspect`.
2. `proc.LastHeartbeatAt.After(item.SnapshotHeartbeated)`.
3. `item.ProbeNonce == 0`.
4. `item.ProbeNonce != proc.ProbeNonce`.
5. `proc.ProbeDispatchedAt.IsZero()`.
6. Otherwise consume the in-flight marker (`ProbeDispatchedAt = time.Time{}`) and apply:
   - healthy → `HEALTHY`, `ConsecutiveFailures = 0`, `LastProbeError = ""`, `LastHeartbeatAt` bumped
     only when `probeTime` is newer.
   - unhealthy → `ConsecutiveFailures++`; at `deadThreshold` → `DEAD`, `ActiveSlots = 0`, `DeadAt`,
     clear drain, purge all leases, and enqueue one `PendingDeadNotice` per purged lease (relay mode)
     or invoke the legacy `DeadNotifier` (relay-less mode).

`DeadProcesses` counts processes that transitioned to `DEAD` in this call (not leases).

## 4. `ProbeDispatcher` contract

```go
type ProbeDispatcher func([]ProbeTargetSnapshot)
```

- Injected via `registry.Options.ProbeDispatcher`.
- Called once per sweep **after** the actor mutex is released, with a deterministic
  ProcessID-sorted snapshot slice; the callback MUST return promptly and run pings off-turn.
- Receives `ProbeNonce` and `SnapshotHeartbeated`; the callback MUST echo both verbatim in
  `ReportProbeResults`.

## 5. In-flight grace

```go
grace := a.pingTimeout + 2*time.Second
if a.pingTimeout <= 0 { grace = 5 * time.Second }
```

A `SUSPECT` whose `ProbeDispatchedAt` is within `grace` is not re-dispatched. `Heartbeat` clears
`ProbeDispatchedAt` immediately, so a recovered worker is not re-probed until it goes `SUSPECT` again.
