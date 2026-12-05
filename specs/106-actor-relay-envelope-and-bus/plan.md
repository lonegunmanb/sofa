# Implementation Plan: Actor Relay Envelope and Lock-Free Relay Bus Foundation

**Feature**: `specs/106-actor-relay-envelope-and-bus/`
**Blueprint**: `docs/stage7/106-actor-relay-envelope-and-bus.md`

## Constitution check

- **Spec-first**: this spec/plan/tasks precede any code.
- **TDD**: every implementation task has a preceding failing test task.
- **Pure core**: `internal/protocol` remains a stdlib-only state-table package;
  all Dapr transport code lives in `internal/actor/relay`.
- **Surgical sizing**: five files, additive constants, no Actor changes.

## Technical context

| Item | Value |
| :--- | :--- |
| Language | Go 1.27 (`github.com/lonegunmanb/sofa`) |
| New module deps | None (`dapr/go-sdk` already required) |
| Transport | Dapr PubSub component `sofa-pubsub`; topics `sofa.actor.bus`, `sofa.actor.wake` |
| Tests | `go test ./internal/protocol/... ./internal/actor/relay/... -race` |

## Architecture

```
sender actor turn ──publish(2s bounded, caller-detached)──▶ DaprRelayBus ──▶ sofa.actor.bus
                                                                       │
                    DaprRelayBus.HandleOutboxEvent (5s step ctx) ──────┘
                          │  invoker.InvokeActor(target)
                          │  DefaultClassifyVerdict → AckVerdict
                          ├─ ClearOutboxItem && sender identity ⇒ InvokeActor(sender, "AckOutbox")
                          └─ Dapr ack (false, nil); sender reminder owns cadence

                    DaprRelayBus.HandleWakeEvent (30s from bus root ctx)
                          └─ per-target single-flight: run inline; concurrent ⇒ rerun=1
```

```mermaid
flowchart LR
    P[Publisher] -->|PublishOutbox 2s| TCP[DaprRelayBus]
    TCP -->|InvokeActor 5s| T[Target Actor]
    T -->|response| CL[DefaultClassifyVerdict]
    CL -->|terminal verdict| ACK[InvokeActor AckOutbox 5s]
    P -->|PublishWake 2s| WB[DaprRelayBus wake]
    WB -->|30s root ctx, single-flight| T
```

### File plan (exactly five Go files)

| File | Change |
| :--- | :--- |
| `internal/protocol/handoff.go` | Add `BoundaryRegistryToOwner`, latency bounds, topic constants, envelope structs |
| `internal/protocol/table.go` | Add boundary to `allHandoffBoundaries`, add 12 verdict rows |
| `internal/protocol/handoff_test.go` | New tests for metadata, 12-row coverage, lease flag, JSON round-trip |
| `internal/actor/relay/bus.go` | New: `Publisher`, `ActorInvoker`, `VerdictClassifier`, `DefaultClassifyVerdict`, `RelayBus` core, `DaprRelayBus`, `InMemoryBus`, `NewTurnLockedInvoker` |
| `internal/actor/relay/bus_test.go` | New: envelope round-trip, poison pills, stale/deleted, transient retry, wake base ctx, coalescing, head-of-line, turn lock |

## Design decisions

1. **Shared core, two transports.** `RelayBus` owns the classifier, the outbox dispatcher,
   the wake coalescer, and the lifecycle `baseCtx`. `DaprRelayBus` adds publish + subscription
   handlers; `InMemoryBus` adds a worker pool. Both share identical delivery semantics.
2. **Retry surface split.** `RelayBus.DispatchOutbox` returns `retry=true` for transient
   failures after honoring `DefaultOutboxRetryPeriod` (used by the in-process worker), while
   `DaprRelayBus.HandleOutboxEvent` always acknowledges `(false, nil)` so `pubsub.in-memory`
   cannot busy-loop and the sender's 5s reminder owns the deterministic cadence.
3. **Turn lock as a decorator.** `NewTurnLockedInvoker` wraps any `ActorInvoker` with a
   per-`actorType\x00actorID` cap-1 channel and refcounted cleanup.
4. **No sleeping in tests.** Every concurrency assertion uses channels, atomic counters, and
   a bounded `waitFor` helper; the retry period is injected as a fake timer.

## Risks & mitigations

| Risk | Mitigation |
| :--- | :--- |
| Removing boundary constants renumbers persisted logs | Additive only; no reordering |
| Poison-pill infinite redelivery | Terminal error-code set classified as `AckStaleOrDeleted` before retry |
| Wake cancelled by request ctx | 30s deadline derived from bus `baseCtx`, never the caller |
| Turn lock map leak | Refcounted entries deleted when the last holder/waiter leaves |
| Flaky concurrency tests | Deterministic channels; assertions bounded by generous timeouts |

## Verification commands

```bash
go test ./internal/protocol/... ./internal/actor/relay/... -count=1 -race
gofmt -l internal/protocol internal/actor/relay
go vet ./...
go test ./... -count=1
```
