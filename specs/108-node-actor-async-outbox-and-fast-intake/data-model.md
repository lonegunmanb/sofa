# Data Model: `NodeActor` async outbox, `TrapAnswer` preservation, fast intake

All types below live in `internal/actor/node` unless stated otherwise. Nothing is persisted that was
not already persisted: the outbox remains `persistedNodeState.PendingEventAcks`.

## `Options.RelayPublisher`

> Implementation note: `Options` is declared in `internal/actor/node/actor.go` (not `types.go` as
> the stage-7 blueprint states), so `RelayPublisher` is added there. `types.go` only receives the
> new exported helpers below.

```go
// Options (extended)
type Options struct {
    // ... existing fields unchanged ...
    // RelayPublisher optionally switches NodeActor to the asynchronous relay path. It is the only
    // switch: nil keeps today's synchronous behaviour even when ClientProvider is set.
    RelayPublisher relay.Publisher
}
```

`relay.Publisher` is the existing consumer-boundary interface:

```go
type Publisher interface {
    PublishOutbox(ctx context.Context, env protocol.OutboxEnvelope) error
    PublishWake(ctx context.Context, wake protocol.WakeEnvelope) error
}
```

`NodeActor` stores it in the unexported field `relayPublisher relay.Publisher`.

## `NodeOutboxMessageID`

```go
func NodeOutboxMessageID(ev NodeEventNotification) string
```

| Event shape | Message ID | Notes |
| --- | --- | --- |
| `TrapAnswer != nil` | `<run>|<node>|<epoch>|TRAP|<trimmed card id>` | One ID per resolved card per epoch |
| `TrapAnswer == nil` | `<run>|<node>|<epoch>|STATE|<status>` | One ID per status per epoch |

Properties: deterministic, stable across restarts (pure function of persisted fields), unique per
outbox identity, and never empty when `RunID`/`NodeAddr` are set. An empty `CardID` still yields a
stable `...|TRAP|` key; `SubmitDecision` rejects blank card IDs before that point.

## `TryDispatchReq` / `TryDispatchResp`

```go
// TryDispatchReq carries no payload: the actor state is the only input.
type TryDispatchReq struct{}

type TryDispatchResp struct {
    Dispatched bool `json:"dispatched"`
}
```

`Dispatched == true` means `dispatchCurrentEpoch` ran and reported an accepted dispatch; the node may
already be `RUNNING`, or may have fallen back to `QUEUED_SLOT` (saturated registry) / `FAILED`
(dispatch failure) exactly as the synchronous path does.

## Outbox entry identity (in-memory invariants)

| Invariant | Rule |
| --- | --- |
| Trap identity | `(Epoch, TrapAnswer.CardID)` |
| Plain identity | `(Epoch, Status)` |
| Ordering | Append-only for new identities; FIFO delivery from index 0 |
| Trap durability | Never pruned by epoch pruning, never absorbed by a status event |

## `StateQueuedSlot` transitions (async mode)

```text
PENDING / RUNNING / WAITING_HUMAN / FAILED   --(StartOrResume)-->  QUEUED_SLOT  -> Wake(TryDispatch)
RUNNING(lease)                               --(OnWorkerDead)-->   QUEUED_SLOT  -> Wake(TryDispatch)
WAITING_HUMAN                                --(SubmitDecision)--> QUEUED_SLOT  -> Wake(TryDispatch)
FAILED / WAITING_HUMAN                       --(EnqueueInterjection)--> QUEUED_SLOT -> Wake(TryDispatch)
QUEUED_SLOT                                  --(TryDispatch)-->    RUNNING | QUEUED_SLOT | FAILED
```

Guards, evaluated under `a.mu`:

- `TryDispatch` dispatches only when `Status == QUEUED_SLOT && !ManualPaused && Dispatch != nil`.
- `dispatchCurrentEpoch` re-fences on the epoch captured by `TryDispatch`, so a pause/reset that wins
  the race turns the dispatch into `Accepted: false` without touching the worker.

## `persistedNodeState` additions

None. The outbox is already persisted as `PendingEventAcks []NodeEventNotification`; the fix changes
only its merge/prune/remove rules.
