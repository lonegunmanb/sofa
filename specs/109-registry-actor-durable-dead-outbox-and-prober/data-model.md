# Data Model: durable dead outbox + probe fencing

**Feature**: `specs/109-registry-actor-durable-dead-outbox-and-prober/`

## New persisted fields

### `ProcessRecord` (additive, backward compatible JSON)

| Field | Type | JSON | Meaning |
| --- | --- | --- | --- |
| `ProbeNonce` | `uint64` | `probe_nonce,omitempty` | Monotonic one-shot probe generation. Bumped on dispatch and on accepted heartbeat. |
| `ProbeDispatchedAt` | `time.Time` | `probe_dispatched_at,omitempty` | Zero when no probe is in flight; otherwise the dispatch timestamp used for the in-flight grace. |

Legacy records deserialize with nonce `0` and zero `ProbeDispatchedAt`, which the nonce fence treats
as "no probe in flight".

### `persistedRegistryState` (additive)

| Field | Type | JSON |
| --- | --- | --- |
| `PendingDeadAcks` | `[]PendingDeadNotice` | `pending_dead_acks,omitempty` |

`clone()` deep-copies it with `slices.Clone`. The slice is a FIFO: index `0` is the only item that is
published; items are removed only by `AckOutbox`.

## Messages

```go
type PendingDeadNotice struct {
    MessageID      string                 `json:"message_id"`
    OwnerActorType string                 `json:"owner_actor_type"`
    OwnerActorID   string                 `json:"owner_actor_id"`
    Notice         WorkerDeadNotification `json:"notice"`
    CreatedAt      time.Time              `json:"created_at"`
}

type ProbeTargetSnapshot struct {
    ProcessID           string    `json:"process_id"`
    AppID               string    `json:"app_id"`
    ProbeNonce          uint64    `json:"probe_nonce"`
    SnapshotHeartbeated time.Time `json:"snapshot_heartbeated"`
}

type ProbeResultItem struct {
    ProcessID           string    `json:"process_id"`
    ProbeNonce          uint64    `json:"probe_nonce"`
    SnapshotHeartbeated time.Time `json:"snapshot_heartbeated"`
    Healthy             bool      `json:"healthy"`
    ErrorMessage        string    `json:"error_message,omitempty"`
}

type ReportProbeResultsReq struct {
    Results []ProbeResultItem `json:"results"`
}

type ReportProbeResultsResp struct {
    DeadProcesses int `json:"dead_processes"`
}
```

## Deterministic identity

```go
func PendingDeadMessageID(ownerType, ownerID string, notice WorkerDeadNotification) string {
    return fmt.Sprintf("dead|%s|%s|%s|%s", ownerType, ownerID, notice.ProcessID, notice.LeaseID)
}
```

`(ownerType, ownerID, processID, leaseID)` is unique because a lease is purged once and belongs to one
owner. Deduplication while appending uses this exact string, preserving FIFO order.

## Outbox envelope derivation

```go
protocol.OutboxEnvelope{
    MessageID:       notice.MessageID,
    Boundary:        protocol.BoundaryRegistryToOwner,
    SenderActorType: registry.ActorType,
    SenderActorID:   a.effectiveActorID(),
    TargetActorType: notice.OwnerActorType,
    TargetActorID:   notice.OwnerActorID,
    TargetMethod:    "OnWorkerDead",
    Payload:         json.Marshal(notice.Notice),
    CreatedAt:       notice.CreatedAt,
}
```

## State transitions

### Process liveness

```
HEALTHY --(silence >= suspectTimeout)--> SUSPECT
SUSPECT --(enqueue probe)--> SUSPECT {ProbeNonce++, ProbeDispatchedAt=now}
SUSPECT --(healthy report, nonce matched)--> HEALTHY {failures=0, error=""}
SUSPECT --(unhealthy report, nonce matched, failures+1 < deadThreshold)--> SUSPECT
SUSPECT --(unhealthy report, nonce matched, failures+1 >= deadThreshold)--> DEAD
SUSPECT --(fresh Heartbeat)--> HEALTHY {ProbeNonce++, ProbeDispatchedAt=0, failures=0}
DEAD    --(Heartbeat)--> DEAD + FenceRequired (never resurrects)
```

### Outbox

```
[] --(DEAD with N purged leases, relay mode)--> [notice_1 .. notice_N]
[head, ...] --(publish failure)--> [head, ...]        (retry next ReminderCall)
[head, ...] --(ACK_ACCEPTED/DUP/STALE)--> [...]       (head removed)
[head, ...] --(ACK_RETRYABLE_ERROR)--> [head, ...]    (kept)
[] <--(last ack)--> Empty=true
```

## Fence table (`ReportProbeResults`, first matching row wins)

| # | Condition | Outcome |
| --- | --- | --- |
| 1 | process missing or `Status != SUSPECT` | skip silently |
| 2 | `LastHeartbeatAt.After(item.SnapshotHeartbeated)` | skip (fresh heartbeat wins) |
| 3 | `item.ProbeNonce == 0` | skip silently |
| 4 | `item.ProbeNonce != proc.ProbeNonce` | skip (stale generation) |
| 5 | `proc.ProbeDispatchedAt.IsZero()` | skip (nonce already consumed / retransmit) |
| 6 | otherwise | consume (`ProbeDispatchedAt = zero`) and apply |

## In-flight grace

```
probeInFlightGrace = pingTimeout + 2s
probeInFlightGrace = 5s   when pingTimeout <= 0
```

A `SUSPECT` with `!ProbeDispatchedAt.IsZero() && now.Sub(ProbeDispatchedAt) < grace` is skipped by
the sweep; once the grace elapses the next sweep bumps the nonce and dispatches a fresh probe.
