# Feature Specification: durable `ProcessRegistryActor` dead-notice outbox + `ProbeNonce`-fenced out-of-turn probing

**Feature Directory**: `specs/109-registry-actor-durable-dead-outbox-and-prober/`

**Created**: 2026-12-05

**Status**: Implemented by this slice

**Blueprint**: `docs/stage7/109-registry-actor-durable-dead-outbox-and-prober.md` (verbatim authority),
`docs/stage7/actor-async-messaging-and-lock-free-reads-design.md` §1.2 (H1, H4, P1-4), §2.2, §2.5, §3 row `109`

## Problem

`ProcessRegistryActor` is the cluster-wide singleton slot manager. Two defects make it both lossy
and latency-bound:

1. **H1 — fire-and-forget death notice.** When a worker crosses `DeadThreshold`, the registry purges
   its leases and calls `daprDeadNotifier.NotifyWorkerDead`, which launches a bare `go func`
   retrying `OnWorkerDead` 5 × 200 ms (1 s total). If the registry restarts, or the target
   `NodeActor`/`MergeActor` is busy for longer than one second, the notice is **permanently lost**.
   The lease owner never learns its slot died, and the run hangs.
2. **H4 / P1-4 — probing inside the singleton turn lock.** `ReminderCall` performs a serial network
   `Ping` for every `SUSPECT` worker while the actor mutex is held. On a Dapr actor the outer turn
   lock is held until the Go method returns, so one partitioned machine can freeze cluster-wide
   `AllocateSlot`/`ClaimSlot` and `Heartbeat`.

Additionally, the naive fix (async probing) is unsafe unless the results are fenced: overlapping slow
pings and retried `ReportProbeResults` calls would double-increment `ConsecutiveFailures` and declare
a healthy or merely jittery worker `DEAD`.

## Scope

In scope — exactly three Go files plus this spec directory:

- `internal/actor/registry/types.go`: `ProcessRecord.ProbeNonce/ProbeDispatchedAt`,
  `PendingDeadNotice`, `ProbeTargetSnapshot`, `ProbeResultItem`, `ReportProbeResultsReq/Resp`,
  `PendingDeadMessageID`, `Options.RelayPublisher`, `Options.ProbeDispatcher`.
- `internal/actor/registry/actor.go`: persisted `PendingDeadAcks` outbox, `AckOutbox`,
  `ReportProbeResults`, out-of-turn probing dispatch, durability across restart.
- `internal/actor/registry/registry_test.go`: new tests appended; **no existing test is modified**.

Out of scope: `internal/actor/node/**`, `internal/actor/run/**` (slice `108b`, parallel),
`internal/server` wiring (slice `112`), `internal/actor/relay/**`, `go.mod`/`go.sum`.

## User Scenarios & Testing

### User Story 1 — A worker death notice is never lost (Priority: P0)

As a run owner whose worker died, I need the registry to keep retrying `OnWorkerDead` across a
registry restart and across a busy target, because a lost notice strands my slot forever.

**Acceptance**

1. Given a worker holding two leases crosses `DeadThreshold` with `RelayPublisher` injected, the
   registry persists exactly two `PendingDeadAcks` and publishes only the head envelope
   (`BoundaryRegistryToOwner`, method `OnWorkerDead`, deterministic `MessageID`).
2. Given the publish target was unavailable, destroying and rebuilding the actor on the same
   `StateManager` and running `ReminderCall` re-publishes the persisted notices.
3. `AckOutbox` with an `ACK_ACCEPTED`/`ACK_DUPLICATE_NO_OP`/`ACK_STALE_OR_DELETED` verdict removes
   the matching `MessageID`; once every notice is acknowledged the outbox is empty.
4. An `ACK_RETRYABLE_ERROR` verdict (or a publish error) keeps the item for the next `ReminderCall`.

### User Story 2 — Probing is out of turn and cannot double-count (Priority: P0)

As a cluster operator, I need `Ping` to run outside the singleton turn lock, and I need slow or
retried probe reports to be idempotent, because a false `DEAD` kills a healthy worker's slots.

**Acceptance**

1. With `ProbeDispatcher` injected, `ReminderCall` persists `ProbeNonce++` for each due `SUSPECT`,
   releases the lock, invokes the dispatcher, and returns immediately (< 5 ms while a probe is
   still in flight).
2. A second `ReminderCall` inside `probeInFlightGrace` does not re-dispatch the same worker.
3. Submitting the same `{ProbeNonce, Healthy:false}` result twice increments
   `ConsecutiveFailures` exactly once and never reaches `DEAD` twice.
4. A fresh `Heartbeat` accepted while a probe is in flight invalidates the probe (`ProbeNonce++`,
   `ProbeDispatchedAt` cleared); a late failing report for the stale snapshot is ignored and the
   worker stays `HEALTHY`.

### User Story 3 — Legacy behavior is preserved (Priority: P1)

As an embedder with no relay bus, I need the existing synchronous `Prober` + `DeadNotifier`
behavior to remain byte-identical, because my deployment has no `sofa.actor.bus`.

**Acceptance**

1. With `RelayPublisher == nil` and `ProbeDispatcher == nil`, existing registry tests pass unmodified.
2. With `RelayPublisher == nil`, `ReportProbeResults` falls back to `DeadNotifier.NotifyWorkerDead`.

## Invariants

- **INV-1 (at-least-once dead notice).** A `DEAD` transition that purges `N` leases durably appends
  `N` `PendingDeadAcks` (deduplicated by deterministic `MessageID`) in the same `saveState` as the
  `DEAD` transition, and the head is republished by the periodic `ReminderCall` until acknowledged.
- **INV-2 (no false DEAD).** A probe result only applies when the process is still `SUSPECT`,
  `LastHeartbeatAt` is not newer than the probe snapshot, and the `ProbeNonce` matches the one
  currently in flight exactly once. Nonce `0`, a stale nonce, or an already-consumed
  `ProbeDispatchedAt` is ignored silently.
- **INV-3 (out-of-turn probing).** `ProbeDispatcher` is invoked after `a.mu.Unlock()`; the registry
  holds no mutex and no turn lock while a network `Ping` runs.
- **INV-4 (deterministic idempotency key).**
  `MessageID = "dead|" + ownerType + "|" + ownerID + "|" + processID + "|" + leaseID`.
- **INV-5 (dual mode).** `relayPublisher != nil` and `probeDispatcher != nil` are independently
  toggleable; a nil hook preserves the exact historical synchronous semantics.

## Key Entities

- `PendingDeadNotice` — one unacknowledged `OnWorkerDead` delivery (payload + owner + MessageID).
- `ProbeTargetSnapshot` — one due `SUSPECT` worker handed to the out-of-turn prober.
- `ProbeResultItem` / `ReportProbeResultsReq` / `ReportProbeResultsResp` — fenced probe write-back.
- `ProcessRecord.ProbeNonce` / `ProbeDispatchedAt` — monotonic one-shot probe fence.
- `persistedRegistryState.PendingDeadAcks` — durable FIFO outbox across restarts.

## Success Criteria

- `TestProcessRegistryActor_DeadWorkerOutboxSurvivesRestartAndSettlesViaAckOutbox` green.
- `TestProcessRegistryActor_ProbeNoncePreventsDoubleFailureOnOverlappingOrRetriedReport` green.
- `TestProcessRegistryActor_AsyncProbeDispatcherDoesNotBlockAllocateSlotAndHonorsFreshHeartbeat` green.
- `gofmt -l .` empty, `go vet ./...` clean, `go test ./... -count=1` green.
- `internal/actor/node` and `internal/actor/run` untouched.
