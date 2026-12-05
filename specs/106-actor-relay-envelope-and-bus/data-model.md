# Data Model: Relay Envelopes, Verdicts, and Coalescing State

All protocol types live in `internal/protocol` (stdlib only); the relay transport types live in
`internal/actor/relay` and are not persisted.

## `protocol.OutboxEnvelope`

| Field | JSON | Type | Notes |
| :--- | :--- | :--- | :--- |
| MessageID | `message_id` | string | Sender-generated idempotency key; empty ⇒ invalid message |
| Boundary | `boundary` | `HandoffBoundary` | `REGISTRY_TO_OWNER`, `NODE_TO_RUN`, … |
| SenderActorType | `sender_actor_type` | string | Empty ⇒ no `AckOutbox` settlement |
| SenderActorID | `sender_actor_id` | string | Empty ⇒ no `AckOutbox` settlement |
| TargetActorType | `target_actor_type` | string | Required |
| TargetActorID | `target_actor_id` | string | Required |
| TargetMethod | `target_method` | string | Required |
| Payload | `payload` | `json.RawMessage` | Verbatim target request body |
| CreatedAt | `created_at` | `time.Time` | Audit only; not used for fencing |

Validation rules in the dispatcher: non-empty `MessageID`, `TargetActorType`, `TargetActorID`,
`TargetMethod`. Invalid messages are dropped (`false, nil`) without invocation.

## `protocol.WakeEnvelope`

| Field | JSON | Type | Notes |
| :--- | :--- | :--- | :--- |
| TargetActorType | `target_actor_type` | string | Required |
| TargetActorID | `target_actor_id` | string | Required |
| TargetMethod | `target_method` | string | Required |
| Reason | `reason` | string | Optional, `omitempty` |

Wake key = `target_actor_type \x00 target_actor_id \x00 target_method`.

## `protocol.AckOutboxReq` / `AckOutboxResp`

```go
type AckOutboxReq struct {
    MessageID string     `json:"message_id"`
    Verdict   AckVerdict `json:"verdict"`
}

type AckOutboxResp struct {
    Cleared bool `json:"cleared"`
    Empty   bool `json:"empty"`
}
```

`AckOutboxResp` is the sender's answer; the relay treats the invocation as fire-and-forget and
does not retry it independently (the sender's reminder re-delivers the head item).

## Verdict implication rules (`DefaultClassifyVerdict`)

| Priority | Condition on probe | Verdict |
| :--- | :--- | :--- |
| 1 | `invokeErr != nil` | `AckRetryableError` |
| 2 | `stale_epoch`, `ignored_stale`, or `run_status == "DELETED"` | `AckStaleOrDeleted` |
| 3 | `error_code ∈ {NOT_FOUND, STALE_EPOCH, INVALID_INPUT, INVALID_DECISION, PROTECTED_SOURCE_BRANCH, BRANCH_OWNERSHIP_CONFLICT, INVALID_BASE_SHA}` | `AckStaleOrDeleted` |
| 4 | `duplicate == true` | `AckDuplicateNoOp` |
| 5 | `accepted == true` or `ok == true` | `AckAccepted` |
| 6 | boundary `REGISTRY_TO_OWNER` and `handled != nil` | `AckAccepted` |
| 7 | anything else | `AckRetryableError` |

Table implication (`protocol.LookupOutboxTransition(boundary, OutboxPendingAck, verdict)`):

| Verdict | Next state | Clear item | Release worker lease | Retry timer |
| :--- | :--- | :--- | :--- | :--- |
| `ACK_ACCEPTED` | `SETTLED` | yes | no | unregister |
| `ACK_DUPLICATE_NO_OP` | `SETTLED` | yes | no | unregister |
| `ACK_STALE_OR_DELETED` | `SETTLED` | yes | no | unregister |
| `ACK_RETRYABLE_ERROR` | unchanged | no | no | ensure |

`AckOutbox` is invoked only when `ClearOutboxItem == true` and both sender fields are set.

## Coalescing state machine (per wake key)

```go
type wakeState struct {
    running bool
    rerun   bool
    runs    int    // attempts already executed on this slot (busy period)
    reason  string
}

const wakeMaxRunsPerSlot = 2 // initial run + at most one rerun
```

```mermaid
stateDiagram-v2
    [*] --> Idle
    Idle --> Running: first wake (inline execution, runs = 1)
    Running --> Running: duplicate wake ⇒ rerun = true (return immediately)
    Running --> RerunPending: settle re-reads rerun under the delete mutex
    RerunPending --> Running: runs < wakeMaxRunsPerSlot, clear rerun, same slot
    Running --> Idle: settle finds no rerun (map entry deleted atomically)
    RerunPending --> Idle: baseCtx cancelled (rerun dropped)
    RerunPending --> FreshCycle: runs == wakeMaxRunsPerSlot ⇒ release slot + install new wakeState
    FreshCycle --> Running: pending wake continues as attempt 1 of a new busy period
```

Guarantees:

- A burst of N concurrent wakes for one key executes the target 1–2 times per busy period.
- A busy period is bounded: the slot never runs more than `wakeMaxRunsPerSlot` (2) attempts.
  Once that budget is spent, settlement performs an atomic *handoff* — the current slot is
  released (identity-guarded delete) and a fresh `wakeState{running: true}` is installed for
  the same key inside the same `b.mu` critical section. Because delete + install is atomic, a
  wake that coalesced into the old slot is already recorded in the `rerun` flag observed by
  the settle that triggered the handoff, and a wake arriving after the install targets the new
  slot; no wake can be lost at the handoff.
- No queue grows: only a single boolean rerun flag plus a small attempt counter.
- Distinct keys never block each other.
- `baseCtx` cancellation stops the loop; the map entry is always deleted.
- **No lost wake at the completion boundary.** Settlement is a single helper,
  `settleWake(key, state)`: it first tries to consume a pending `rerun`, then
  re-reads `state.rerun` under the *same* mutex that performs `delete(b.wakes, key)`.
  A wake that coalesces into the slot at any point before that delete therefore
  forces a rerun instead of being erased. Splitting the check and the delete into
  two separate lock acquisitions would let `acquireWake` set `rerun` on a slot that
  is about to be deleted, silently dropping the request; the re-read closes that
  window. Only after the entry is gone does a new wake mint a fresh slot and run
  again.
- `RelayBus.afterWakeSettleCheck` is an unexported, test-only seam invoked between
  the first `rerun` check and the release. Production code never sets it; the
  completion-window regression tests use it to inject a wake deterministically.

## `BoundaryRegistryToOwner` table rows (12)

| Current state | `ACK_ACCEPTED` | `ACK_DUPLICATE_NO_OP` | `ACK_STALE_OR_DELETED` | `ACK_RETRYABLE_ERROR` |
| :--- | :--- | :--- | :--- | :--- |
| `IDLE` | settle(false) | settle(false) | settle(false) | retry(`IDLE`) |
| `PENDING_ACK` | settle(false) | settle(false) | settle(false) | retry(`PENDING_ACK`) |
| `SETTLED` | settle(false) | settle(false) | settle(false) | retry(`SETTLED`) |

`ReleaseWorkerLease` is `false` on every row because this boundary is not
`WORKER_TO_ACTOR`; `validateOutboxTables` enforces it.
