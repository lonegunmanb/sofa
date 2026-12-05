# Implementation Plan: `NodeActor` async outbox, `TrapAnswer` preservation, fast intake

**Feature**: `specs/108-node-actor-async-outbox-and-fast-intake/`

**Blueprint**: `docs/stage7/108-node-actor-async-outbox-and-fast-intake.md`

## Constitution Check

| Principle | Check | Result |
| --- | --- | --- |
| I. Spec-First Delivery | `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`, `tasks.md` authored before any production edit | PASS |
| II. Strict TDD | Every new test is written and observed RED before the minimal production change | PASS |
| III. Pure Core & Real Boundaries | `internal/actor/node` keeps no `os/exec`, container CLI, or transport construction; the relay bus is injected through the consumer-boundary interface `relay.Publisher` | PASS |
| IV. Runtime Enforcement | Head-of-line delivery is fenced by the deterministic `NodeOutboxMessageID`; no prompt or caller assertion is trusted | PASS |
| V. Single-Node/Distributed Parity | The relay-less (direct) and Dapr modes keep byte-identical semantics; only an explicitly injected publisher switches to the async path | PASS |
| VI. Research-First & Surgical Sizing | Three files only; `108b` branch-registration decoupling is explicitly out of scope | PASS |

No `Complexity Tracking` exceptions are required: this slice adds one optional injected dependency
and rewrites two pure in-memory list helpers.

## Technical Context

- Go 1.27, `github.com/dapr/go-sdk/actor`, existing `internal/actor/relay` and `internal/protocol`.
- `relay.Publisher` (alias of `RelayPublisher`) is the only new dependency of `NodeActor`; it is a
  2-method interface (`PublishOutbox`, `PublishWake`) whose implementations bound latency and never
  block on target execution.
- `protocol.OutboxEnvelope`, `protocol.WakeEnvelope`, `protocol.AckOutboxReq/Resp`,
  `protocol.LookupOutboxTransition`, `protocol.DefaultOutboxRetryPeriod` already exist (slice `106`).
- Tests run in Tier 1 (in-memory `memoryStateManager`, fake boundaries, `relay.InMemoryBus` +
  `relay.NewTurnLockedInvoker` to reproduce the Dapr non-reentrant turn lock).

## Dual-mode switch matrix

The only switch is `a.relayPublisher != nil`.

| Boundary | Relay mode (`relayPublisher != nil`) | Dapr mode (`clientProvider != nil`, publisher nil) | Direct mode (both nil) |
| --- | --- | --- | --- |
| `deliverPendingNodeEvents` | publish head async | arm ack reminder only (unchanged) | `flushPendingNodeEventAcks` (unchanged) |
| `ReminderCall(node-ack-retry)` | publish head async | `flushPendingNodeEventAcks` (unchanged) | `flushPendingNodeEventAcks` (unchanged) |
| `StartOrResume` | `QUEUED_SLOT` + wake, return immediately | inline dispatch (unchanged) | inline dispatch (unchanged) |
| `OnWorkerDead` | `QUEUED_SLOT` + wake, `error == nil` | inline dispatch (unchanged) | inline dispatch (unchanged) |
| `SubmitDecision` (auto-resume) | `QUEUED_SLOT` + wake, return immediately | inline dispatch (unchanged) | inline dispatch (unchanged) |
| `EnqueueInterjection` (wake) | `QUEUED_SLOT` + wake, return immediately | inline dispatch (unchanged) | inline dispatch (unchanged) |
| `upsertPendingEventAck` / pruning | `TrapAnswer` preservation | `TrapAnswer` preservation | `TrapAnswer` preservation |

`ClientProvider != nil` with `RelayPublisher == nil` therefore keeps today's synchronous
`StartOrResume → StatusRunning`, which `TestNodeActor_DaprModePersistsAndSchedulesAckRelayWithoutCallingRunActor`
asserts. The `TrapAnswer` fix is unconditional, as required.

## File Map

| File | Change |
| --- | --- |
| `internal/actor/node/types.go` | `Options.RelayPublisher relay.Publisher`; `NodeOutboxMessageID`; `TryDispatchReq`; `TryDispatchResp` |
| `internal/actor/node/actor.go` | `relayPublisher` field + constructor wiring; `upsertPendingEventAck` / `prunePendingIntermediateEventsBelowEpoch` / `removePendingEventAckByID`; `publishPendingNodeEventsAsync`; `AckOutbox`; `TryDispatch`; `wakeTryDispatchAsync`; four wake paths |
| `internal/actor/node/node_test.go` | Three new tests + a relay-mode rig helper (append only) |
| `specs/108-node-actor-async-outbox-and-fast-intake/**` | This specification package |

## Risk Register

| Risk | Impact | Mitigation |
| --- | --- | --- |
| Making the async gate depend on `clientProvider` | Breaks the pinned Dapr-mode test that asserts synchronous `StatusRunning` | Gate is exactly `relayPublisher != nil`; the Dapr-mode test is re-run unmodified |
| A duplicate `AckOutbox` for a stale `MessageID` deleting a different row | Lost notification | Removal is by exact `NodeOutboxMessageID`, never by `(Epoch, Status)` |
| Head-of-line relay re-publishing the same head forever | Duplicate deliveries | `RunActor.OnNodeEvent` is idempotent per `(Epoch, Status)` / `(Epoch, CardID)`; the retry reminder is the only re-publisher and is unregistered on empty |
| In-memory bus test hanging on the non-reentrant turn lock | Flaky/slow suite | All waits use `context.WithTimeout`; assertions on latency use `time.Since` around the call, never sleep loops |
| Async wake makes an existing direct-mode test see `QUEUED_SLOT` | Regression | Async wake only arms when a publisher is injected, which no pre-existing test does |
| `wakeTryDispatchAsync` publishing after the node is paused/terminal | Ghost dispatch | `TryDispatch` re-checks `QUEUED_SLOT && !ManualPaused && Dispatch != nil` under the lock, and `dispatchCurrentEpoch` re-checks the captured epoch |
