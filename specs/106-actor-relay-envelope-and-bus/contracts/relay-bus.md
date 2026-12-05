# Contract: Relay Bus (`internal/actor/relay`)

## Topics

| Topic | Constant | Publisher | Handler |
| :--- | :--- | :--- | :--- |
| `sofa.actor.bus` | `protocol.TopicActorBus` | `PublishOutbox` | `DaprRelayBus.HandleOutboxEvent` |
| `sofa.actor.wake` | `protocol.TopicActorWake` | `PublishWake` | `DaprRelayBus.HandleWakeEvent` |

Pubsub component: `sofa-pubsub` (`relay.DefaultPubSubName`).

## Interfaces

```go
type Publisher interface {
    PublishOutbox(ctx context.Context, env protocol.OutboxEnvelope) error
    PublishWake(ctx context.Context, wake protocol.WakeEnvelope) error
}

type ActorInvoker interface {
    InvokeActor(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error)
}

type VerdictClassifier func(boundary protocol.HandoffBoundary, rawResp []byte, invokeErr error) protocol.AckVerdict

type OutboxDispatcher interface {
    DispatchOutbox(ctx context.Context, env protocol.OutboxEnvelope) (retry bool, err error)
}

type WakeHandler interface {
    HandleWake(ctx context.Context, wake protocol.WakeEnvelope) (retry bool, err error)
}
```

## Publish semantics

1. Publishing is best-effort and must never block the sender turn.
2. The publish context is `context.WithoutCancel(ctx)` with a
   `protocol.DefaultRelayPublishTimeout` (2s) deadline; an already-cancelled caller therefore
   cannot abort the handoff.
3. A nil Dapr client is tolerated (returns `nil`) so direct mode keeps working.
4. Payloads are passed as structs; Dapr serializes them with the stable JSON tags above.

## `HandleOutboxEvent` (`common.TopicEventHandler`)

Contract: `func(context.Context, *common.TopicEvent) (retry bool, error)`.

1. Nil event or malformed payload ⇒ `(false, nil)` (drop).
2. Invoke the target under `protocol.NewStepContext(context.WithoutCancel(ctx),
   protocol.DefaultFastActorRPCTimeout /* 5s */)` — never the subscription context.
3. Classify with `DefaultClassifyVerdict` (overridable via `WithClassifier`).
4. Look up `protocol.LookupOutboxTransition(boundary, OutboxPendingAck, verdict)`.
5. If `ClearOutboxItem` and sender identity is present, invoke the sender's `AckOutbox` with
   `protocol.AckOutboxReq{MessageID, Verdict}` under an independent 5s step context.
6. Always return `(false, nil)` to Dapr: redelivery is owned by the sender's 5s reminder, so a
   transient failure is not busy-looped by `pubsub.in-memory`.

## `HandleWakeEvent` (`common.TopicEventHandler`)

1. Nil event, malformed payload, or missing target fields ⇒ `(false, nil)`.
2. Key = `type \x00 id \x00 method`; the first caller runs inline, concurrent callers set
   `rerun` and return immediately.
3. Every attempt uses `context.WithTimeout(busBaseCtx, protocol.DefaultStepRPCTimeout /* 30s */)`.
   The subscription context is never the parent.
4. A busy period runs at most `wakeMaxRunsPerSlot = 2` attempts (initial run + one rerun).
   Settlement (`settleWake`) consumes a pending `rerun` while `state.runs` is below the
   budget and re-reads `state.rerun` under the same mutex that deletes the map entry, so a
   wake coalescing at the completion boundary always produces a rerun rather than being
   dropped. When the budget is exhausted and a wake is still pending, settlement performs an
   atomic handoff: it releases the current slot and installs a fresh `wakeState` for the key
   in the same critical section, so the pending wake continues as attempt 1 of a new
   single-flight cycle instead of extending the current busy period unboundedly. Once the
   entry is deleted without a handoff, the next wake starts a fresh run.
5. Always returns `(false, nil)`.

## Poison-pill verdict set

`NOT_FOUND`, `STALE_EPOCH`, `INVALID_INPUT`, `INVALID_DECISION`, `PROTECTED_SOURCE_BRANCH`,
`BRANCH_OWNERSHIP_CONFLICT`, `INVALID_BASE_SHA` — plus `stale_epoch`, `ignored_stale`, and
`run_status == "DELETED"`. All map to `AckStaleOrDeleted`, which clears the outbox item
without a retry timer. Retrying any of these would re-deliver the same invalid message every
5 seconds forever.

## Retry vs ack rules

| Surface | Transient failure result | Rationale |
| :--- | :--- | :--- |
| `RelayBus.DispatchOutbox` / `InMemoryBus` | `retry=true` after `DefaultOutboxRetryPeriod` | In-process worker owns retry; tests observe it via a fake timer |
| `DaprRelayBus.HandleOutboxEvent` | `(false, nil)` | Dapr immediate redelivery would busy-loop; sender reminder owns cadence |
| Poison pill (all surfaces) | no retry, `AckOutbox` called | Deterministic terminal rejection |

## `InMemoryBus`

- Worker pool of `DefaultInMemoryWorkers = 16`; `WithWorkers(n)` overrides for tests.
- `PublishOutbox` / `PublishWake` are safe for concurrent use.
- Queue admission is **detached and bounded**, mirroring `DaprRelayBus`: the admission context
  is `context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)` with
  `publishTimeout` defaulting to `protocol.DefaultRelayPublishTimeout` (2s) and overridable
  via `WithPublishTimeout` for tests. A pre-cancelled caller still attempts the handoff, and a
  saturated queue never blocks longer than the bound.
- Saturated queue ⇒ `ErrPublishTimeout`; admission after `Close` (or racing with it) ⇒
  `ErrBusClosed`. The queue channel is never closed, so a concurrent publish can never panic.
- `Close()` is idempotent (`sync.Once`): under `pendingMu` it sets `closed` and closes `stop`,
  which unblocks every admission blocked on a full queue; it then waits for outstanding
  admissions to drain, closes `quit` (no more job dispatch), runs `Shutdown()`, and joins the
  workers. A publisher blocked on a full queue therefore cannot deadlock `Close()`.
- `WaitIdle(ctx)` blocks until all queued jobs and inline wakes finish; no sleep-polling.
- `Close()` stops workers; further publishes return `ErrBusClosed`. Nil invoker ⇒ constructor
  error, never a panic.

## `NewTurnLockedInvoker`

- Serializes per `actorType \x00 actorID` with a capacity-1 channel.
- Waiting honors `ctx.Done()` and returns `ctx.Err()`.
- Refcounted entries are deleted when the last holder/waiter leaves (bounded memory).
- Re-entrancy from the same goroutine is unsupported and would deadlock — exactly like Dapr;
  handlers must never synchronously re-enter the same actor.

## Timeouts

| Constant | Value | Use |
| :--- | :--- | :--- |
| `protocol.DefaultFastActorRPCTimeout` | 5s | target intake + `AckOutbox` |
| `protocol.DefaultRelayPublishTimeout` | 2s | publish to Dapr |
| `protocol.DefaultStepRPCTimeout` | 30s | wake turns |
| `protocol.DefaultOutboxRetryPeriod` | 5s | retry pacing for in-process dispatchers |
