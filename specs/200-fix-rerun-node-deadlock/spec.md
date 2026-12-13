# Feature Specification: Non-Blocking Node Rerun

**Feature Branch**: `200-fix-rerun-node-deadlock`

**Created**: 2026-12-13

**Status**: Draft

**Input**: User description: "Fix RerunNode hanging and deadlocking the RunActor turn after restart or cold activation."

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Rerun a failed node without blocking the Run (Priority: P1)

An operator reruns a failed node and receives a prompt acknowledgement while the affected nodes are reset and reconciled in the background, even when the Run has multiple failed and running nodes.

**Why this priority**: The current hang makes the recovery operation unusable and can prevent every subsequent operation on the affected Run.

**Independent Test**: Start from a persisted failed Run with a downstream running merge, invoke the node rerun, and verify that the request completes without waiting for node or merge reset operations.

**Acceptance Scenarios**:

1. **Given** a persisted Run containing a failed target node, another failed node, and a running merge node, **When** the operator reruns the failed target, **Then** the rerun request is accepted promptly without blocking later Run operations.
2. **Given** node or merge reset work is slow, **When** the rerun request is accepted, **Then** that reset work does not execute on the accepting request's Run operation.

---

### User Story 2 - Recover rerun work after cold activation (Priority: P1)

An operator reruns a node after the Run orchestration component has been restarted and the accepted rerun continues to completion through the normal recovery mechanism.

**Why this priority**: The bug is reproducible after restart, so recovery must be durable rather than dependent on the original request remaining alive.

**Independent Test**: Persist the rerun intent, recreate the Run orchestration component from persisted state, and verify that a recovery pass completes the pending resets and resumes reconciliation.

**Acceptance Scenarios**:

1. **Given** a rerun was accepted and its follow-up work has not completed, **When** the Run orchestration component is cold-activated, **Then** the pending reset work is replayed safely.
2. **Given** the same recovery pass is triggered more than once, **When** a reset has already completed, **Then** the system does not advance that node's execution generation again.

---

### User Story 3 - Preserve structured rerun validation (Priority: P2)

Operators continue to receive the existing validation, not-found, and conflict responses without exposing partial rerun state.

**Why this priority**: The asynchronous recovery change must not weaken the safety checks that protect externally merged work.

**Independent Test**: Submit invalid, missing-node, and externally merged rerun requests and verify that no asynchronous reset work is created.

**Acceptance Scenarios**:

1. **Given** an invalid or unknown target node, **When** rerun is requested, **Then** the request is rejected without scheduling reset work.
2. **Given** the cascade contains work confirmed as externally merged, **When** rerun is requested, **Then** the request is rejected with the existing conflict outcome and the Run remains unchanged.

### Edge Cases

- A reset call fails after the rerun has been accepted; the pending work remains recoverable and is retried without duplicating already completed resets.
- One affected merge has a live in-flight candidate while another affected worker is already failed; cancellation and reset progress independently without holding the Run operation.
- A recovery wake is lost or the original HTTP request is cancelled after acceptance; persisted state still permits a later reminder or wake to continue.
- The target and downstream cascade include serialized workers, dynamic workers, and merges; existing cascade semantics remain unchanged.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: The system MUST durably accept a valid node rerun before performing dependent node or merge control operations.
- **FR-002**: The rerun acceptance operation MUST NOT synchronously wait for node resets, merge cancellation, or reconciliation after the durable state transition.
- **FR-003**: The system MUST record enough pending rerun information to resume every unfinished cascade reset after restart or repeated recovery delivery.
- **FR-004**: The recovery process MUST checkpoint successful resets and MUST NOT repeat a completed reset for the same accepted rerun.
- **FR-005**: Merge cancellation failures and node reset failures MUST remain retryable while completed portions of the cascade are preserved.
- **FR-006**: The system MUST schedule reconciliation only after all pending rerun cancellation and reset actions for that acceptance are complete.
- **FR-007**: Existing rerun validation and externally merged-work protection MUST complete before pending work is scheduled.
- **FR-008**: The system MUST preserve target-only operator intent, including clear-conversation behavior and rerun reason, while resetting downstream nodes with cascade-only intent.
- **FR-009**: Repeated, stale, or superseded rerun recovery work MUST NOT regress the Run or overwrite a newer accepted rerun state.

### Key Entities *(include if feature involves data)*

- **Rerun Acceptance**: The durable decision to reopen a Run and reset a target plus its downstream cascade, including the target-specific operator intent.
- **Pending Rerun Action**: One recoverable merge cancellation or node reset, ordered and checkpointed independently.
- **Rerun Recovery Wake**: A follow-up trigger that resumes unfinished accepted rerun work after the acceptance operation has returned.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: A valid rerun acceptance returns without waiting for any deliberately blocked reset or cancellation operation.
- **SC-002**: Following cold activation, 100% of unfinished accepted rerun actions are replayed from durable state and allow reconciliation to resume.
- **SC-003**: Repeated recovery attempts result in exactly one successful generation advance per node for a given accepted rerun.
- **SC-004**: Invalid, missing, and externally protected rerun attempts create zero pending rerun actions and leave the Run unchanged.
- **SC-005**: Existing rerun and downstream cascade behavior remains green across worker, serialized worker, dynamic worker, merge, and after-chain tests.

## Assumptions

- An existing follow-up wake or reminder mechanism remains the retry source for asynchronous Run recovery.
- Prompt acceptance means the request is not coupled to the duration of node or merge control operations; no exact external latency target is imposed beyond the existing actor intake budget.
- A later accepted rerun may supersede pending recovery work for an older rerun only through the system's existing execution-generation fencing.
