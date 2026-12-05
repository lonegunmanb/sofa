# Research: `NodeActor` async outbox, `TrapAnswer` preservation, fast intake

All findings below come from reading the current sources, not from assumptions.

## R1 — Current `PendingEventAcks` merge semantics

`upsertPendingEventAck` (`internal/actor/node/actor.go`) is keyed by `(Epoch, Status)`:

1. exact `(Epoch, Status)` match → replace in place;
2. if the new event is intermediate (`QUEUED_SLOT`/`RUNNING`): a same-epoch **terminal** pending
   entry causes an immediate `return` (**the drop**); otherwise a same-epoch intermediate entry is
   replaced;
3. if the new event is terminal (`SUCCEEDED`/`WAITING_HUMAN`/`FALLBACK_TRIGGERED`/`FAILED`/`PAUSED`):
   same-epoch intermediate entries are removed and the terminal event is inserted at the position of
   the first removed one;
4. otherwise append.

`prunePendingIntermediateEventsBelowEpoch` drops every entry with `Epoch < epoch` whose status is
intermediate.

`flushPendingNodeEventAcks` (direct mode) delivers `PendingEventAcks[0]` synchronously and settles it
with `removePendingEventAck(epoch, status)` — also keyed by `(Epoch, Status)`.

## R2 — Why `TrapAnswer` needs `(Epoch, CardID)` identity

`SubmitDecision` answers a trap card **without** bumping the epoch: the `trap "human"` branch keeps
`state.CurrentEpoch`, flips `WAITING_HUMAN → RUNNING`, and upserts
`{Epoch: E, Status: RUNNING, TrapAnswer: card}`. Therefore:

- The trap event always looks like an intermediate `RUNNING` event, so step 2 of R1 drops it whenever
  the same epoch still has an unacked `SUCCEEDED`.
- Two traps answered in the same epoch both carry `Status: RUNNING`, so the exact `(Epoch, Status)`
  match in step 1 makes trap #2 silently overwrite trap #1.
- A later terminal status event (`SUCCEEDED`, `PAUSED`, …) in the same epoch runs step 3, whose
  filter removes same-epoch intermediate entries — which includes unacked trap answers.

The `RunActor` side already dedups trap answers by `(Epoch, TrapAnswer.CardID)`
(`applyTrapAnswerLocked` / `LastAckedTrapCardID` semantics), so `(Epoch, CardID)` is the natural and
already-supported outbox identity.

## R3 — Why the async gate must not include `clientProvider`

`TestNodeActor_DaprModePersistsAndSchedulesAckRelayWithoutCallingRunActor` (`node_test.go:920`) builds
`rig.newDaprModeActor()` — `ClientProvider != nil` (`func() daprclient.Client { return nil }`) and
`RelayPublisher == nil` — then asserts that `StartOrResume` returns `StatusRunning` and that no
`RunActor` call happens. Gating on `clientProvider` would flip that call to `QUEUED_SLOT` and break
the pinned contract. The gate is therefore exactly `a.relayPublisher != nil`.

## R4 — How the trap flows call `RaiseTrapDecision` / `SubmitDecision`

- `081a` (web UI) and `060c` (agent-driven trap) both reach `NodeActor.RaiseTrapDecision`, which
  appends a `DecisionCard{Kind: trap_human, Category: release_gate}` and parks `WAITING_HUMAN`
  **without** touching the epoch or the lease.
- The human then calls `NodeActor.SubmitDecision`; the `trap_human` branch validates the option and
  `require_feedback`, persists the answered card, and upserts the `TrapAnswer` notification described
  in R2. It then calls `deliverPendingNodeEvents` and returns (no dispatch on the trap path).
- `RunActor.OnNodeEvent` consumes the `TrapAnswer`, resolves the parked `after` step through
  `applyTrapAnswerLocked`, and advances the chain. A dropped answer means the chain never advances.

## R5 — `relay.Publisher` and `InMemoryBus` capabilities already available

- `relay.Publisher` has `PublishOutbox(ctx, protocol.OutboxEnvelope) error` and
  `PublishWake(ctx, protocol.WakeEnvelope) error`; `InMemoryBus` admits work under
  `context.WithoutCancel` and a bounded `publishTimeout`, so a hot actor turn is never held.
- `InMemoryBus.WaitIdle(ctx)` gives deterministic test synchronisation with no sleep loops.
- `relay.NewTurnLockedInvoker(invoker)` reproduces Dapr's non-reentrant per-actor turn lock, so a
  test can prove that the async path does not re-enter the sender actor inside its own turn.
- `RelayBus.DispatchOutbox` settles the sender with `AckOutbox` exactly when
  `LookupOutboxTransition(BoundaryNodeToRun, OutboxPendingAck, verdict).ClearOutboxItem` is true, and
  passes the envelope `MessageID` back verbatim. That is why the sender's removal must be by exact
  message ID rather than by `(Epoch, Status)`.

## R6 — `OutboxEnvelope` sender identity

`RelayBus.settleOutbox` only calls `AckOutbox` when both `SenderActorType` and `SenderActorID` are
non-empty. `NodeActor.effectiveActorID()` is `strings.TrimSpace(a.ID())`, which is empty for an actor
constructed without `SetID`, so the publisher falls back to `EncodeNodeActorID(head.RunID,
head.NodeAddr)` — the repository's single lossless actor-ID encoder; no `NodeActorID` helper exists
today, and this slice does not add one. In production `a.ID()` is always set by the Dapr host.

## R7 — Latency bounds

`protocol.DefaultFastActorRPCTimeout` is 5 s and `DefaultRelayWakeDelay` is 10 ms
(`internal/protocol/handoff.go`). The slice's own budget for the four wake paths is `< 5ms` per the
blueprint and `< 15ms` in the test (allowing scheduler jitter); the observed synchronous cost of a
300 ms dispatcher is bounded away by three orders of magnitude, so the assertion cannot be satisfied
by accident.
