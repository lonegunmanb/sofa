# Feature Specification: `NodeActor` async outbox, `TrapAnswer` preservation, fast intake

**Feature Directory**: `specs/108-node-actor-async-outbox-and-fast-intake/`

**Created**: 2026-12-05

**Status**: Implemented by this slice

**Blueprint**: `docs/stage7/108-node-actor-async-outbox-and-fast-intake.md` (verbatim authority),
`docs/stage7/actor-async-messaging-and-lock-free-reads-design.md` §1.2 (H1/H3, P0-2), §2.1–§2.5, §3 row `108`

## Problem

`NodeActor` owns the durable `PendingEventAcks` outbox that carries `NodeEventNotification`s to
`RunActor.OnNodeEvent`. Three defects make that outbox both lossy and slow:

1. **P0-2 — `TrapAnswer` silently dropped or overwritten.** `upsertPendingEventAck` keys pending
   entries by `(Epoch, Status)`. A resolved `trap "human"` answer is submitted as
   `{Status: RUNNING, TrapAnswer: card}`. When an earlier same-epoch `SUCCEEDED` notification is
   still unacked, the intermediate-status branch sees a same-epoch terminal entry and **returns
   without appending**, so the answer is lost. When two traps resolve in the same epoch, both
   carry `Status: RUNNING`, so the second **replaces** the first. The terminal-insert path can also
   filter an unacked trap entry out of the outbox entirely. A lost trap answer means the `after`
   chain never resumes: the run hangs forever.
2. **H1 — sender-turn blocking.** `flushPendingNodeEventAcks` loops `NotifyNodeEvent` synchronously
   inside the `NodeActor` Dapr turn, so a slow or dead `RunActor` freezes every inbound node call
   for up to `DefaultStepRPCTimeout` per retry.
3. **H3 — four blocking wake paths.** `StartOrResume`, `OnWorkerDead`, `SubmitDecision`
   (auto-resume) and `EnqueueInterjection` (wake) all run `dispatchCurrentEpoch` inline, chaining
   `ConfigActor`, `ProcessRegistryActor` and `WorkerDaemon` calls inside the actor turn. A slow
   worker start or a saturated registry holds the node's turn lock, and `OnWorkerDead` returns a
   dispatch error to `ProcessRegistryActor`, which then retries the death notice that was already
   applied.

## Scope

In scope — exactly three Go files plus this spec directory:

- `internal/actor/node/types.go`: `Options.RelayPublisher`, `NodeOutboxMessageID`, `TryDispatchReq`,
  `TryDispatchResp`.
- `internal/actor/node/actor.go`: unconditional `TrapAnswer` preservation, head-of-line async
  publish, `AckOutbox`, `TryDispatch`, and the four async wake paths.
- `internal/actor/node/node_test.go`: new tests appended; **no existing test is modified**.

Out of scope: `NodeActor → RunActor.RegisterManagedBranch` decoupling (slice `108b`), `RunActor`,
`MergeActor`, `ProcessRegistryActor`, `internal/server`, `web/**`.

## User Scenarios & Testing *(mandatory)*

### User Story 1 — A trap answer can never be lost (Priority: P0)

As a human operator answering two `trap "human"` cards while an earlier `SUCCEEDED` notification is
still awaiting acknowledgement, I need both answers to reach the `RunActor` in FIFO order, because a
lost answer permanently stalls the `after` chain.

**Acceptance**

1. Given `PendingEventAcks == [SUCCEEDED(epoch 1)]`, when trap #1 is raised and answered, then the
   outbox is `[SUCCEEDED, TrapAnswer#1]`.
2. When trap #2 is raised and answered in the same epoch, the outbox is
   `[SUCCEEDED, TrapAnswer#1, TrapAnswer#2]`; the two trap entries keep distinct `CardID`s and are
   never merged.
3. A plain status notification (including a terminal one) never overwrites, absorbs, or prunes a
   `TrapAnswer` entry.
4. Epoch advancement never prunes a `TrapAnswer` entry, whatever its epoch.

### User Story 2 — Head-of-line async relay with exact acknowledgement (Priority: P0)

As the `NodeActor`, after persisting outbox entries I want to publish only the head to the relay bus
and return, then let the target's acknowledgement settle exactly that entry and relay the next head.

**Acceptance**

1. Every persisted entry maps to exactly one deterministic `NodeOutboxMessageID`
   (`run|node|epoch|STATE|status` or `run|node|epoch|TRAP|card`).
2. `AckOutbox` clears only the entry whose message ID matches; a duplicate acknowledgement of an
   already-cleared message ID is a no-op that can never remove a later entry.
3. When the outbox still holds entries after a clear, the new head is published immediately; when it
   becomes empty the retry reminder is unregistered.
4. The retry reminder publishes the current head without any synchronous target RPC.

### User Story 3 — Every wake path returns immediately (Priority: P0)

As the control plane, I need `StartOrResume`, `OnWorkerDead`, `SubmitDecision` and
`EnqueueInterjection` to persist `QUEUED_SLOT` and return in milliseconds even when the worker
dispatcher is slow, because the actual dispatch is driven asynchronously by `TryDispatch`.

**Acceptance**

1. With a dispatcher that blocks 300 ms, all four entry points return in well under 15 ms with
   `Status: QUEUED_SLOT`.
2. `OnWorkerDead` returns `(Handled: true, error: nil)` so the registry outbox settles once.
3. A subsequent `TryDispatch` performs the delayed dispatch and advances the node to `StatusRunning`.
4. `TryDispatch` on a node that is not `QUEUED_SLOT`, is manually paused, or has no dispatch spec
   reports `Dispatched: false` and changes nothing.

### User Story 4 — Dapr/legacy behaviour is untouched (Priority: P1)

As a maintainer, I need the relay-less modes to keep today's synchronous semantics, because the
existing suite pins them.

**Acceptance**

1. With `RelayPublisher == nil` and `ClientProvider != nil`, `StartOrResume` still dispatches inline
   and returns `StatusRunning`; `deliverPendingNodeEvents` still only arms the ack reminder.
2. With both nil, `deliverPendingNodeEvents` still flushes the outbox synchronously.
3. Every pre-existing `internal/actor/node` test passes unmodified.

## Functional Requirements

- **FR-001** `upsertPendingEventAck` MUST treat any event with `TrapAnswer != nil` as an independent
  outbox entry keyed by `(Epoch, TrapAnswer.CardID)`: replace in place when that identity already
  exists, otherwise append. It MUST NOT consult intermediate/terminal status rules and MUST NOT be
  suppressed by any other pending entry.
- **FR-002** For events with `TrapAnswer == nil`, the same-epoch replace/merge rules apply only to
  other trap-less entries. Trap entries are never overwritten, and the terminal-insert path MUST
  preserve them in the output slice.
- **FR-003** `prunePendingIntermediateEventsBelowEpoch` MUST keep every `TrapAnswer != nil` entry
  regardless of epoch and prune only trap-less intermediate status events below the epoch.
- **FR-004** `NodeOutboxMessageID(ev)` MUST be deterministic and stable for a given event, using
  `run|node|epoch|TRAP|<trimmed card id>` for trap answers and `run|node|epoch|STATE|<status>`
  otherwise.
- **FR-005** `removePendingEventAckByID(state, msgID)` MUST remove exactly the matching entry and
  report whether anything changed.
- **FR-006** The async path MUST be enabled **strictly** by `relayPublisher != nil`. `ClientProvider`
  MUST NOT participate in that decision.
- **FR-007** In async mode `deliverPendingNodeEvents` and `ReminderCall(DefaultEventAckReminderName)`
  MUST publish only `PendingEventAcks[0]` to the relay bus as an `OutboxEnvelope`
  (`BoundaryNodeToRun` → `RunActor.OnNodeEvent`), after arming the outbox retry reminder, and return.
- **FR-008** `AckOutbox(ctx, *protocol.AckOutboxReq)` MUST consult
  `protocol.LookupOutboxTransition(BoundaryNodeToRun, OutboxPendingAck, verdict)`. It clears the entry
  whenever `directive.ClearOutboxItem` is set, unregisters the ack reminder when the outbox becomes
  empty and `directive.UnregisterTimer` is set, and relays the next head when entries remain and
  something was cleared.
- **FR-009** `TryDispatch(ctx, *TryDispatchReq)` MUST dispatch only when
  `Status == QUEUED_SLOT && !ManualPaused && Dispatch != nil`, using the epoch captured under the lock.
- **FR-010** In async mode all four wake paths MUST persist `QUEUED_SLOT`, deliver pending events,
  arm the slot-retry reminder, publish a `WakeEnvelope{TargetMethod: "TryDispatch"}` and return
  without calling `dispatchCurrentEpoch`. `OnWorkerDead` MUST return a nil error.
- **FR-011** `StartOrResume` MUST still return `StatusPaused` when the node is manually paused, and
  MUST keep the relay-less behaviour intact.

## Success Criteria

- `go test ./internal/actor/node/... -count=1` is green, including the unmodified
  `TestNodeActor_DaprModePersistsAndSchedulesAckRelayWithoutCallingRunActor` and the pre-existing
  outbox tests.
- A `TrapAnswer` produced while an earlier same-epoch `SUCCEEDED` is unacked survives in the outbox
  and is delivered after that `SUCCEEDED`.
- Two trap answers answered in the same epoch both survive with distinct `CardID`s.
- With a 300 ms-blocking dispatcher, all four wake paths return in `< 15ms`, and the node is advanced
  to `RUNNING` only by the asynchronous `TryDispatch`.
