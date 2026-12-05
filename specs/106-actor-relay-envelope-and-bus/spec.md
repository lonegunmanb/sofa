# Feature Specification: Actor Relay Envelope and Lock-Free Relay Bus Foundation

**Feature Directory**: `specs/106-actor-relay-envelope-and-bus/`

**Created**: 2026-12-05

**Status**: Implemented by this slice

**Blueprint**: `docs/stage7/106-actor-relay-envelope-and-bus.md` (verbatim authority),
`docs/stage7/actor-async-messaging-and-lock-free-reads-design.md` §2.1–§2.5

## Scope

This slice builds the zero-intrusion transport foundation for Stage 7 Track B actor
decoupling. It touches exactly five Go files and adds no behavior to any existing Actor:

1. `internal/protocol` gains the fourth handoff boundary `BoundaryRegistryToOwner` (with its
   full 12-row deterministic outbox table), the fast-intake / relay-publish latency bounds,
   the two internal pubsub topics, the `OutboxEnvelope` / `WakeEnvelope` / `AckOutboxReq` /
   `AckOutboxResp` wire types, and a `DefaultClassifyVerdict` poison-pill classifier.
2. New package `internal/actor/relay` gains the `Publisher` interface, the
   `DaprRelayBus` (Dapr PubSub publish + `common.TopicEventHandler` consumption), the
   `InMemoryBus` (16-worker pool, deterministic `WaitIdle`), and the
   `NewTurnLockedInvoker` non-reentrant Dapr turn-lock simulator.

### In scope

- `BoundaryRegistryToOwner HandoffBoundary = "REGISTRY_TO_OWNER"` and its 12 verdict rows in
  `buildOutboxTable()`, with `ReleaseWorkerLease == false` on every row.
- `DefaultFastActorRPCTimeout = 5s`, `DefaultRelayPublishTimeout = 2s`,
  `TopicActorBus = "sofa.actor.bus"`, `TopicActorWake = "sofa.actor.wake"`.
- `OutboxEnvelope`, `AckOutboxReq`, `AckOutboxResp`, `WakeEnvelope` with stable JSON tags.
- Outbox delivery under a 5s step-scoped (caller-detached) context, terminal settlement via
  the sender's `AckOutbox` method, poison-pill acknowledgement without retry.
- Wake delivery under a 30s bus-owned root context with per-target single-flight coalescing
  and exactly one mid-flight rerun.
- In-memory relay bus with a 16-worker pool so one slow target cannot head-of-line block.
- Non-reentrant per-target turn lock decorator for deterministic Tier-1 actor tests.

### Explicitly out of scope

- NO changes to `internal/actor/{merge,node,registry,run,config}/**`. `MergeActor`,
  `NodeActor`, `RunActor`, `ProcessRegistryActor`, and `ConfigActor` keep their current
  synchronous behavior.
- NO `internal/server/**`, `cmd/**`, `internal/cli/**`, `internal/webui/**`, or `web/**`
  wiring; no Dapr subscription registration is added in this slice (slice `112`).
- NO removal of `RunActor`'s `GetMergeState` calls and no `TaskDispatcher` work
  (slices `107`–`111`).
- NO new third-party module: `internal/protocol` stays stdlib-only; `dapr/go-sdk` imports
  are confined to `internal/actor/relay`.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Publish an outbox envelope without holding the sender turn (Priority: P1)

As a sender Actor, after persisting an outbox item I publish it to `sofa.actor.bus` and
immediately return, so my Dapr turn lock is released before the target Actor runs.

**Why this priority**: Every remaining Track B slice depends on this asynchronous boundary.

**Independent Test**: Publish through `InMemoryBus`, observe the target invocation payload,
and observe the sender `AckOutbox` settlement.

**Acceptance Scenarios**:

1. **Given** a valid envelope, **When** published, **Then** the target actor receives the
   same target type/id/method and byte-identical payload.
2. **Given** an accepted target response, **When** the verdict table authorizes clearing,
   **Then** the bus calls `AckOutbox` on the sender with the same message ID and verdict.
3. **Given** the caller context is already cancelled, **When** publishing, **Then** publish
   still runs under a 2s publisher-owned deadline and never blocks the caller.

### User Story 2 - Poison pills are retired, transient failures are retried (Priority: P1)

As the relay bus, I must never re-deliver a deterministically invalid message forever, while
still surfacing retryable failures.

**Independent Test**: Table-driven classification over the seven terminal error codes plus
`stale_epoch` / `ignored_stale` / `DELETED`, and one transient network error.

**Acceptance Scenarios**:

1. **Given** `{"accepted":false,"error_code":"INVALID_DECISION"}`, **When** delivered,
   **Then** the verdict is `AckStaleOrDeleted`, the item is cleared, and no retry occurs.
2. **Given** an invoke error, **When** delivered, **Then** the verdict is
   `AckRetryableError`, `AckOutbox` is not called, and the dispatcher reports a retry after
   honoring `DefaultOutboxRetryPeriod`.

### User Story 3 - Wakes survive caller cancellation and coalesce (Priority: P1)

As a wake publisher, a burst of wakes for one target must collapse into one execution plus at
most one rerun, and a cancelled HTTP/request context must never abort the wake.

**Independent Test**: Concurrent `HandleWakeEvent` calls with a cancelled caller context and
an instrumented invoker.

**Acceptance Scenarios**:

1. **Given** the subscription context is cancelled immediately, **When** a wake is handled,
   **Then** the target invocation completes under a 30s bus-owned deadline.
2. **Given** 50 concurrent wakes for one target, **Then** the handler runs at most twice.
3. **Given** two distinct targets, **Then** both run concurrently.

### User Story 4 - Local tests reproduce Dapr turn-lock semantics (Priority: P2)

As a slice author, I can wrap a fake invoker in `NewTurnLockedInvoker` and observe exactly
Dapr's per-actor serialization, so any residual `A → B → A` loop deadlocks in Tier-1 tests.

**Independent Test**: Concurrency counters per actor and a context-cancelled waiter.

**Acceptance Scenarios**:

1. **Given** two concurrent calls for one actor, **Then** observed concurrency is 1.
2. **Given** two concurrent calls for two actors, **Then** observed concurrency is 2.
3. **Given** a blocked turn, **When** the waiting context is cancelled, **Then** the call
   returns `context.Canceled` instead of blocking.

### User Story 5 - No head-of-line blocking in the local bus (Priority: P2)

As a test author, one slow handler must not delay messages for other actors.

**Independent Test**: A 200ms handler for actor A and a fast actor B assertion.

**Acceptance Scenarios**:

1. **Given** actor A is blocked, **When** actor B is published, **Then** B settles well
   before A completes.

## Functional Requirements

- **FR-001**: `internal/protocol` MUST remain stdlib-only (`encoding/json`, `time` and
  existing stdlib imports only).
- **FR-002**: Existing boundary constant values MUST NOT be renumbered or reordered;
  `BoundaryRegistryToOwner` is additive.
- **FR-003**: `ValidateAllTables()` MUST pass with the new boundary and MUST still reject
  `ReleaseWorkerLease` on non-worker boundaries.
- **FR-004**: `DefaultClassifyVerdict` MUST evaluate terminal/stale conditions before
  duplicate/accepted conditions.
- **FR-005**: `PublishOutbox`/`PublishWake` MUST use `context.WithoutCancel` plus
  `DefaultRelayPublishTimeout`, so an already-cancelled caller cannot abort the handoff.
- **FR-006**: Outbox delivery MUST use `protocol.NewStepContext` with
  `DefaultFastActorRPCTimeout` (5s) and MUST NOT use the subscription context.
- **FR-007**: Wake delivery MUST use a 30s timeout derived from the bus lifecycle context.
- **FR-008**: `AckOutbox` MUST be invoked only when the directive clears the item and the
  sender identity is present.
- **FR-009**: `InMemoryBus` MUST use a worker pool (`DefaultInMemoryWorkers = 16`) and MUST
  expose `WaitIdle(ctx)` and `Close()`; nil invokers MUST return errors, never panic.
- **FR-010**: `NewTurnLockedInvoker` MUST be context-aware and MUST bound its lock map.

## Success Criteria

- `go test ./internal/protocol/... ./internal/actor/relay/... -count=1 -race` passes.
- `go test ./... -count=1` passes with no changes to existing actor/server tests.
- `gofmt -l` reports no touched-file offenders and `go vet ./...` is clean.
- Exactly five Go files plus this spec directory change.

## Assumptions

- The relay bus is wired into a Dapr subscription only in slice `112`; this slice exposes the
  handler surface and proves it with in-memory tests.
- `sofa-pubsub` remains the single in-memory pubsub component name.
