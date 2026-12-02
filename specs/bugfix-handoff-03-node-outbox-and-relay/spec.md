# Feature Specification: Node-to-Run Outbox and Relay Recovery

**Feature Branch**: `bugfix-handoff-03-node-outbox-and-relay`

**Created**: 2026-12-02

**Status**: Ready for implementation

**Input**: Stage 5 slice `bugfix-handoff-03-node-outbox-and-relay`, covering durable NodeActor to RunActor event acknowledgement, stale/deleted acknowledgement retirement, duplicate fallback protection, and Dapr relay detachment.

## User Scenarios & Testing

### User Story 1 - Retry a node event until RunActor acknowledges it (Priority: P1)

As a Run operator, I need a completed node event to remain pending until RunActor acknowledges it, so a transient delivery failure cannot leave the node and Run falsely `RUNNING`.

**Why this priority**: Lost node completion notifications are the direct cause of the production liveness failure.

**Independent Test**: Return two retryable notification failures followed by acceptance, drive the acknowledgement reminder, and verify the pending event clears while the Run advances to `SUCCEEDED`.

**Acceptance Scenarios**:

1. **Given** a node reaches a terminal or human-input status and the first notification attempt fails, **When** NodeActor persists the event, **Then** the event remains in a durable ordered outbox and the acknowledgement reminder is registered.
2. **Given** a pending node event, **When** RunActor accepts it on a later reminder tick, **Then** the event is removed and the now-empty outbox unregisters the reminder.
3. **Given** a retryable failure, **When** the reminder is driven again, **Then** the same event is resent without losing order or duplicating the persisted event.

---

### User Story 2 - Retire stale or deleted node events immediately (Priority: P1)

As a system operator, I need acknowledgements for fenced or deleted Runs to settle immediately, so obsolete node events do not retry forever.

**Why this priority**: Permanent retries waste resources and obscure completed lifecycle cleanup.

**Independent Test**: Return stale-epoch and not-found verdicts and verify the matching outbox entry and reminder disappear in one step.

**Acceptance Scenarios**:

1. **Given** a pending node event, **When** RunActor reports a stale epoch, **Then** NodeActor removes the event and unregisters its retry reminder.
2. **Given** a pending node event, **When** RunActor reports the Run is deleted or not found, **Then** NodeActor removes the event and unregisters its retry reminder.

---

### User Story 3 - Apply duplicate fallback reports at most once (Priority: P1)

As a workflow owner, I need duplicate fallback notifications to be idempotent, so they cannot consume multiple fallback allowances or repeatedly reset downstream work.

**Why this priority**: Duplicate delivery is expected under the new outbox and must never mutate counters or cascade state twice.

**Independent Test**: Deliver the same fallback event three times with `max_reworks = 1`; verify one count, one source advancement, and three accepted responses.

**Acceptance Scenarios**:

1. **Given** a fallback event is accepted for a node epoch, **When** the identical event is delivered again, **Then** its fallback count remains unchanged and no downstream reset or merge cancellation is repeated.
2. **Given** the original out-of-lock source advancement has not completed, **When** a duplicate arrives, **Then** RunActor may retry only the idempotent advancement with the expected epoch and then accepts the duplicate.
3. **Given** the source has already advanced, **When** the duplicate arrives, **Then** RunActor accepts it without another epoch increment.

---

### User Story 4 - Detach Dapr acknowledgement from downstream reconciliation (Priority: P2)

As a distributed system operator, I need NodeActor and RunActor to persist state and schedule an immediate independent relay turn before returning, so worker and node response deadlines do not accumulate downstream processing time.

**Independent Test**: In Dapr mode, persist a node event and verify RunActor schedules the reconciliation relay and returns after saving, while NodeActor schedules the outbox reminder before returning.

**Acceptance Scenarios**:

1. **Given** Dapr mode and a newly persisted node event, **When** NodeActor reports the outcome, **Then** it registers a ten-millisecond due, five-second periodic acknowledgement reminder and returns.
2. **Given** Dapr mode and a node event requiring reconciliation, **When** RunActor accepts it, **Then** it persists and schedules the reconcile reminder with a ten-millisecond due time and configured period before returning acknowledgement.
3. **Given** one outbound node-controller or merge-controller step, **When** it executes, **Then** it has an independent 30-second deadline.

### Edge Cases

- The same epoch reports `QUEUED_SLOT`, then `RUNNING`, then a terminal status before the first delivery succeeds.
- A terminal event exists for an epoch that is reset or advanced before delivery.
- A duplicate arrives while `AdvanceForRework` is still running outside the RunActor lock.
- The first advancement fails and a duplicate arrives later.
- Outbox contains multiple epochs and the middle entry is acknowledged.
- A retryable error follows a stale or accepted response for a different entry.
- The Run is already terminal when a node event arrives.
- A legacy node snapshot has no pending outbox field.

## Requirements

### Functional Requirements

- **FR-001**: NodeActor MUST persist `PendingEventAcks` in node state and preserve insertion order.
- **FR-002**: NodeActor MUST deduplicate pending events by `(Epoch, Status)`.
- **FR-003**: A terminal update for an epoch MUST supersede older unsent `QUEUED_SLOT` or `RUNNING` notifications for that epoch while preserving the position of the epoch's pending event family.
- **FR-004**: `ResetForRerun` and `AdvanceForRework` MUST remove unsent intermediate-epoch events when `CurrentEpoch` advances.
- **FR-005**: NodeActor MUST expose `DefaultEventAckReminderName = "node-ack-retry"`.
- **FR-006**: `RunNotifier.NotifyNodeEvent` MUST return an acknowledgement verdict rather than only a transport error.
- **FR-007**: A transport error MUST map to `AckRetryableError`.
- **FR-008**: An accepted response MUST map to `AckAccepted` or `AckDuplicateNoOp`.
- **FR-009**: A stale epoch, `NOT_FOUND` error code, or `DELETED` Run status MUST map to `AckStaleOrDeleted`.
- **FR-010**: NodeActor MUST apply `LookupOutboxTransition(BoundaryNodeToRun, OutboxPendingAck, verdict)` to decide whether to clear an entry or retain it with a retry reminder.
- **FR-011**: Clearing the final pending event MUST save state and unregister `node-ack-retry`.
- **FR-012**: Retryable outcomes MUST preserve pending state and ensure the five-second reminder.
- **FR-013**: NodeActor's reminder handler MUST support both slot retry and event acknowledgement flushing.
- **FR-014**: Every outbound acknowledgement attempt MUST use an independent 30-second step context.
- **FR-015**: In Dapr mode, NodeActor MUST persist pending notifications, schedule `node-ack-retry` with a ten-millisecond due time and five-second period, and return immediately.
- **FR-016**: In in-memory mode, NodeActor MUST synchronously flush pending notifications once with an independent 30-second step context; failure MUST retain the queue for reminder-driven retry.
- **FR-017**: RunActor MUST persist `LastAckedEventEpoch`, `LastAckedEventStatus`, and fallback advancement protection in each node record.
- **FR-018**: RunActor MUST treat repeated terminal events for the same `(Epoch, Status)` as duplicate no-ops.
- **FR-019**: Repeat fallback notifications in the same epoch MUST NOT increment `FallbackCounts` again.
- **FR-020**: Repeat notifications MUST NOT repeat downstream reset or merge cancellation side effects.
- **FR-021**: A duplicate may idempotently retry only an incomplete source `AdvanceForRework` with its expected epoch.
- **FR-022**: Every accepted or duplicate no-op node event MUST return `OnNodeEventResp{Accepted: true}`.
- **FR-023**: In Dapr mode with reconciliation required, RunActor MUST persist, schedule `EnsureReconcileReminder` with a ten-millisecond due time and configured interval, and return acknowledgement before reconciliation.
- **FR-024**: All out-of-lock node-controller and merge-controller calls in the affected node-event path MUST use independent 30-second step contexts.
- **FR-025**: Legacy snapshots without the new fields MUST remain readable with zero-value defaults.

### Key Entities

- **Pending Node Event**: A durable `NodeEventNotification` awaiting RunActor acknowledgement.
- **Acknowledgement Verdict**: Accepted, duplicate no-op, stale/deleted, or retryable disposition.
- **Node Event Watermark**: The latest epoch/status combination already accounted for by RunActor.
- **Fallback Advancement Guard**: State that records an in-progress or completed source epoch advancement so duplicates do not repeat accounting.

## Success Criteria

### Measurable Outcomes

- **SC-001**: Two injected notification failures followed by acceptance leave zero pending node events and zero acknowledgement reminders.
- **SC-002**: Stale-epoch and deleted-run acknowledgements each clear their pending entry on the first response.
- **SC-003**: Three identical fallback notices with a limit of one produce exactly one fallback count and one source epoch advancement.
- **SC-004**: All three mandatory regression tests pass, followed by formatting, vet, focused tests, and the full package test gate.

## Assumptions

- The transition tables in `internal/protocol` are authoritative and already implemented.
- Slice 02's merge/rework behavior is present on `main`.
- WorkerDaemon delivery retry is out of scope for this slice.
- Existing in-memory unit tests remain synchronous unless they explicitly drive acknowledgement reminders.
- Dapr reminder delivery invokes NodeActor and RunActor in independent serialized actor turns.
