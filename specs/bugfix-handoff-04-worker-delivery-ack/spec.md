# Feature Specification: Worker Delivery Acknowledgement and Lease Protection

**Feature Branch**: `bugfix-handoff-04-worker-delivery-ack`

**Created**: 2026-12-02

**Status**: Draft

**Input**: User description: "Implement the final worker delivery acknowledgement slice described by docs/stage5/bugfix-handoff-protocol-overview.md and docs/stage5/bugfix-handoff-04-worker-delivery-ack.md."

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Retain a node result until the control plane acknowledges it (Priority: P1)

An operator needs a completed worker node result to remain assigned to that worker until the control plane confirms receipt, so temporary network or actor failures cannot discard the result and leave the node falsely running.

**Why this priority**: Lost node outcomes cause the primary production deadlock and waste the entire execution that produced the result.

**Independent Test**: Return retryable node-report failures three times followed by success, then verify the worker slot remains occupied until the successful acknowledgement and is released exactly once afterward.

**Acceptance Scenarios**:

1. **Given** a node result and a pending acknowledgement, **When** the first three report attempts fail, **Then** the result and lease remain pending and the slot is not released.
2. **Given** the same pending node result, **When** the fourth report attempt succeeds, **Then** the complete result is acknowledged and the slot is released exactly once.

---

### User Story 2 - Retain a merge result until the control plane acknowledges it (Priority: P2)

An operator needs a completed merge candidate result to follow the same acknowledgement rules as node results, so merge execution cannot be silently dropped during transient failures.

**Why this priority**: Merge outcomes use a separate reporter but suffered from the identical fire-and-release defect.

**Independent Test**: Return retryable merge-report failures twice followed by success, then verify the merge result is preserved, its slot remains occupied during retries, and it is released once after acknowledgement.

**Acceptance Scenarios**:

1. **Given** a merge result and a pending acknowledgement, **When** the first two report attempts fail, **Then** the merge result and lease remain pending and the slot is not released.
2. **Given** the same pending merge result, **When** the third report attempt succeeds, **Then** the complete merge result is acknowledged and the slot is released exactly once.

---

### User Story 3 - Stop retrying when the worker generation is fenced (Priority: P3)

An operator needs a superseded worker generation to stop immediately without sending stale outcomes or releasing a lease that the control plane has already taken over.

**Why this priority**: Generation fencing is a runtime safety invariant; an old generation must never continue acting after takeover.

**Independent Test**: Fence the daemon while a node report is waiting for retry, then verify no further report reaches the control plane and no slot release occurs.

**Acceptance Scenarios**:

1. **Given** a pending report retry, **When** the daemon generation advances, **Then** retry exits immediately, no further stale report is sent, and no slot release occurs.

---

### User Story 4 - Shut down promptly during acknowledgement retry (Priority: P4)

An operator needs graceful daemon shutdown to interrupt pending acknowledgement retries immediately and wait for task goroutines to exit cleanly.

**Why this priority**: An unbounded retry wait would delay shutdown or leak background work.

**Independent Test**: Keep a merge report failing and stop the daemon, then verify shutdown completes in milliseconds, no further reports arrive, and no task remains active.

**Acceptance Scenarios**:

1. **Given** a merge report that keeps returning retryable errors, **When** the daemon is stopped, **Then** the retry wait exits promptly without leaving a task goroutine active.

### Edge Cases

- A report reporter is not configured.
- A report attempt succeeds immediately.
- A retry delay reaches or exceeds the configured ceiling.
- A generation change races with entering or leaving a backoff wait.
- Shutdown occurs before the first report attempt or during a backoff wait.
- A task is aborted while its completed outcome is being delivered.
- The lease identifiers are both empty.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: The worker daemon MUST expose one internal delivery helper with the signature `deliverWithAckRetry(generation uint64, deliverFn func(stepCtx context.Context) error) bool`.
- **FR-002**: Every delivery attempt MUST use an independently timed step context created through `protocol.NewStepContext(d.stopCtxOrBackground(), stepTimeout)`.
- **FR-003**: The single-step timeout MUST default to `protocol.DefaultStepRPCTimeout` and MAY be overridden through worker daemon options for deterministic tests.
- **FR-004**: Backoff MUST use `protocol.NextBackoff`, defaulting to 500ms, 1s, 2s, 4s, and a 5s ceiling derived from protocol timing constants, with optional millisecond-scale test overrides.
- **FR-005**: A nil delivery error MUST map to `protocol.AckAccepted`; any non-nil error MUST map to `protocol.AckRetryableError`.
- **FR-006**: Delivery decisions MUST be obtained from `protocol.LookupOutboxTransition(protocol.BoundaryWorkerToActor, protocol.OutboxPendingAck, verdict)`.
- **FR-007**: The worker slot lease MUST be released only when the lookup directive clears the outbox item and releases the worker lease.
- **FR-008**: A retry directive MUST keep the live task and slot occupied while waiting for the next attempt.
- **FR-009**: Retry MUST stop before another attempt when the daemon generation is no longer current.
- **FR-010**: Generation fencing MUST terminate retry immediately without calling slot release.
- **FR-011**: Daemon stop/close MUST cancel any delivery backoff wait promptly and wait for the task goroutine to exit.
- **FR-012**: Both `runNodeTask` node outcomes and `runMergeTask` merge outcomes MUST use the same acknowledgement retry behavior.
- **FR-013**: The slice MUST NOT modify control-plane actor code, protocol code, or files outside its declared specification and worker daemon scope.
- **FR-014**: Automated tests MUST cover node retry, merge retry, generation fencing, and daemon shutdown before production implementation.

### Key Entities

- **Outcome Delivery Attempt**: One bounded attempt to report a node or merge result, with its step deadline, error, and acknowledgement verdict.
- **Retry Policy**: The current generation, backoff attempt index, initial delay, maximum delay, and single-step timeout controlling delivery.
- **Worker Slot Lease**: The capacity reservation that remains attached to a task until settlement, fencing, or daemon shutdown.
- **Reported Outcome**: The immutable node or merge result retained across attempts.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: A node result survives three consecutive retryable failures and is released exactly once after the fourth successful acknowledgement.
- **SC-002**: A merge result survives two consecutive retryable failures and is released exactly once after the third successful acknowledgement.
- **SC-003**: A generation fence during retry produces zero additional stale reports and zero slot releases.
- **SC-004**: Daemon shutdown during retry completes within 500ms in the deterministic test and leaves zero active tasks.
- **SC-005**: All four mandatory regression tests fail before implementation for the expected missing behavior and pass afterward.
- **SC-006**: All requested formatting, vet, focused daemon, and internal/cmd/pkg test commands pass.

## Assumptions

- The existing `Options` type is the worker daemon's `DaemonOptions` contract in this codebase.
- Abort requests still deliver an outcome marked as aborted; only generation fencing and daemon shutdown cancel delivery.
- Generation fencing delegates lease recovery to the control plane and therefore must not release the old lease locally.
- Graceful shutdown cancels the task and delivery retry without a new stale release call; ProcessRegistry lifecycle recovery owns lease cleanup.
- The protocol package's `DefaultStepRPCTimeout` and `DefaultOutboxRetryPeriod` are the canonical timing defaults reused by this slice.

## Out of Scope

- Control-plane `NodeActor`, `MergeActor`, or `RunActor` changes.
- Changes to `internal/protocol`.
- Persistent worker outboxes across process restarts.
- Commit or push operations; the host QC owns final integration.
