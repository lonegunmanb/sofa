# Implementation Plan: `ProcessRegistryActor` durable dead outbox + out-of-turn fenced probing

**Feature**: `specs/109-registry-actor-durable-dead-outbox-and-prober/`

**Blueprint**: `docs/stage7/109-registry-actor-durable-dead-outbox-and-prober.md` §1–§4

## Constitution Check

| Principle | Check | Result |
| --- | --- | --- |
| I. Spec-First Delivery | `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`, `tasks.md` authored before any production edit | PASS |
| II. Strict TDD | Each new test is written and observed RED before the minimal production change; RED evidence in `tasks.md` | PASS |
| III. Pure Core & Real Boundaries | `internal/actor/registry` imports only the consumer-boundary `relay.Publisher` interface (no Dapr transport construction); probing is an injected callback | PASS |
| IV. Runtime Enforcement | `ProbeNonce` + `SnapshotHeartbeated` + durable `MessageID` fences enforce idempotency in code; no prompt or caller assertion is trusted | PASS |
| V. Single-Node/Distributed Parity | Nil hooks preserve the historical synchronous semantics; the async path only activates on explicit injection | PASS |
| VI. Research-First & Surgical Sizing | Exactly 3 Go files; `108b` (`node`/`run`) and `112` server wiring are explicitly out of scope | PASS |

No `Complexity Tracking` exceptions: this slice adds two optional injected dependencies and two
pure list/snapshot helpers.

## Technical Context

- Go 1.27, `github.com/dapr/go-sdk/actor`, existing `internal/actor/relay` and `internal/protocol`.
- Import direction: `registry -> relay -> protocol` is acyclic (`relay` imports only `internal/protocol`).
- `relay.Publisher` (`PublishOutbox`/`PublishWake`) is latency-bounded and never blocks on target
  execution; `protocol.OutboxEnvelope`, `protocol.AckOutboxReq/Resp`,
  `protocol.LookupOutboxTransition`, `protocol.BoundaryRegistryToOwner` and `OutboxPendingAck` exist
  from slice `106`.
- Persistence uses the existing `memoryStateManager` in Tier 1 tests (real `Set`/`Save` staging),
  proving the outbox survives actor reconstruction on the same `StateManager`.
- Probing stays synchronous when `Options.Prober` is used without `Options.ProbeDispatcher`, so all
  existing registry tests are untouched.

## Dual-mode matrix

The two hooks are independent. `relayPublisher != nil` selects durable-outbox delivery;
`probeDispatcher != nil` selects out-of-turn probing.

| Concern | `relayPublisher != nil` | `relayPublisher == nil` |
| --- | --- | --- |
| DEAD transition notice | append `PendingDeadAcks`, publish head via `PublishOutbox` | call `daprDeadNotifier.NotifyWorkerDead` (legacy `go func` retry) |
| `ReminderCall` fallback | re-publish `PendingDeadAcks[0]` | nothing |
| `AckOutbox` | settle by table directive | also settles (harmless) |

| Concern | `probeDispatcher != nil` | `probeDispatcher == nil` |
| --- | --- | --- |
| `ReminderCall` SUSPECT handling | persist nonce, dispatch snapshots after unlock, return | synchronous `prober.Ping` loop (unchanged) |
| result application | `ReportProbeResults` with nonce + freshness fences | inline apply after each `Ping` (nonce not required) |
| in-flight overlap | skipped inside `probeInFlightGrace = pingTimeout + 2s` | not applicable (serial loop) |

## Design notes

- `ReminderCall` computes `probeInFlightGrace` (`pingTimeout + 2s`, default `5s` when
  `pingTimeout <= 0`), bumps `ProbeNonce`, stamps `ProbeDispatchedAt`, persists, unlocks, then calls
  the dispatcher. The dispatcher is injected as a non-blocking callback by the caller's pool.
- `Heartbeat` acceptance clears `ProbeDispatchedAt` and bumps `ProbeNonce`, invalidating any probe in
  flight; the existing status/lease/fence rules are unchanged.
- `ReportProbeResults` applies, in order: status check → heartbeat freshness fence → nonce
  one-shot fence → consume `ProbeDispatchedAt` → healthy restore / failure increment → `DEAD` at
  `deadThreshold`.
- One helper `applyProbeOutcomeLocked` builds the `DEAD` transition/purge/notice payload for both the
  synchronous legacy loop and `ReportProbeResults`.
- `publishPendingDeadAcksAsync` reads the head under the actor mutex, releases it, then publishes in
  a bounded goroutine; publish errors simply leave the item for the next reminder (at-least-once).

## Risks & mitigations

| Risk | Mitigation |
| --- | --- |
| Duplicate delivery of the head after an ack race | receiver is idempotent by `LeaseID`; `MessageID` dedupes the outbox |
| Slow callback blocks reminder | dispatcher is called after unlock; contract requires non-blocking; the callback is the caller's pool |
| Existing legacy tests drift | legacy branch preserved exactly; new behavior only behind non-nil hooks |
| Restart loses a notice | `PendingDeadAcks` is persisted in the same `saveState` as `DEAD`/lease purge |
