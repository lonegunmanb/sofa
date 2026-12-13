# Feature Specification: Recover Stale Codex Tool Reservations

**Feature Branch**: `fix-issue74-codex-inflight-reservation`

**Created**: 2026-12-13

**Status**: Draft

**Input**: User description: "Fix stale inFlightNonHost reservations in Codex sessions so completed or interrupted non-host tools cannot block sofa handoff tools indefinitely."

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Completed Codex tools release their reservation (Priority: P1)

As an agent running through the Codex harness, I need every allowed non-host tool call to release its host-side reservation as soon as the call is known to be complete, so I can hand work off without waiting for a second turn.

**Why this priority**: A stale reservation prevents the primary completion workflow from finishing and can trap the agent in an indefinite retry loop.

**Independent Test**: Start one allowed non-host call, deliver its completion lifecycle event without relying on a separate post hook, and verify a handoff tool is accepted in the same turn.

**Acceptance Scenarios**:

1. **Given** an allowed non-host Codex tool reservation, **When** the tool reports completion, **Then** the reservation is released even if the dedicated post-use hook is missing.
2. **Given** an allowed tool whose execution fails, **When** completion is reported, **Then** the reservation is released and the failure is available to quota accounting.

---

### User Story 2 - Interrupted Codex tools are paired (Priority: P1)

As an operator, I need approved tools that terminate without normal hook callbacks to still produce a terminal notification, so cancellation, interruption, and harness-side failure cannot leak tool reservations.

**Why this priority**: Harness control-plane failures must not leave safety accounting in a permanently inconsistent state.

**Independent Test**: Approve a tool hook, end the turn without a normal post-use callback, and verify the harness emits a failed terminal notification before returning the turn result.

**Acceptance Scenarios**:

1. **Given** an approved non-host call, **When** Codex reports a failed or canceled item, **Then** the harness emits a failed post-use notification.
2. **Given** an approved call with no item terminal event, **When** the turn ends or is interrupted, **Then** the harness emits a failed post-use notification for that outstanding call.
3. **Given** a pre-use decision denies the call, **When** the turn ends, **Then** no post-use notification is emitted for that denied call.

---

### User Story 3 - Stale-state recovery is explainable (Priority: P2)

As a model blocked by a stale tool reservation, I need the rejection to explain how to reset turn-scoped accounting, so I do not repeatedly call tools and retry the same blocked handoff.

**Why this priority**: Clear recovery guidance bounds operator-visible stalls when an external harness violates lifecycle guarantees.

**Independent Test**: Create a stale reservation, call a handoff tool, and verify the rejection includes the instruction to finish the turn with plain text before retrying in the next turn.

**Acceptance Scenarios**:

1. **Given** a handoff rejection caused by other active tool reservations, **When** the model reads the rejection, **Then** it is told that a plain-text turn can reset abnormal residual counters.

### Edge Cases

- Successful and failed post-use callbacks may both arrive for a call; processing must remain idempotent.
- Empty or repeated tool-call identifiers must not make the matching reservation grow.
- Host-managed tools remain exempt from non-host hook accounting.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: An approved non-host tool MUST have a terminal host notification for every observed completion, failure, cancellation, or turn termination.
- **FR-002**: A tool execution completion event MUST reconcile a matching outstanding reservation even if a dedicated post-use callback is absent.
- **FR-003**: Repeated terminal notifications for the same call MUST be harmless.
- **FR-004**: Denied non-host tools MUST NOT emit a terminal notification for a reservation that was never created.
- **FR-005**: Handoff rejection text MUST provide the plain-text end-of-turn recovery procedure when other tool calls appear active.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: 100% of tested approved Codex calls that complete without a normal post-use callback release their reservation in the same turn.
- **SC-002**: 100% of tested approved calls left outstanding at turn termination receive a failed terminal notification.
- **SC-003**: A handoff blocked by a stale reservation identifies the reset procedure in its first rejection.
- **SC-004**: Duplicate terminal notifications do not change the active-tool count below zero or over-repay quota.

## Assumptions

- Tool execution completion events retain the same stable tool-call identifier used by the pre-use request.
- A turn-scoped reservation may be conservatively closed as failed if the turn ends before a normal terminal callback arrives.
- This fix does not alter HCL, scheduler, actor topology, or dashboard behavior.
