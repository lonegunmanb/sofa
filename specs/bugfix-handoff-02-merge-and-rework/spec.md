# Feature Specification: Merge Actor to Run Actor Handoff Recovery

**Feature Branch**: `bugfix-handoff-02-merge-and-rework`

**Created**: 2026-12-02

**Status**: Ready for implementation

**Input**: Stage 5 slice `bugfix-handoff-02-merge-and-rework`, including merge result acknowledgement, idempotent rework advancement, and terminal-state recovery.

## User Scenarios & Testing

### User Story 1 - Recover a completed merge whose acknowledgement was lost (Priority: P1)

As a Run operator, I need a merge that completed in the merge queue to settle the Run successfully even when the original acknowledgement or enqueue response was lost, so a Run never remains falsely `RUNNING`.

**Why this priority**: This is the production incident that motivated the handoff protocol repair.

**Independent Test**: Enqueue a completed candidate after a canceled enqueue, retry its pending acknowledgement, and verify the merge node and Run reach success with the latest target SHA and no stale error.

**Acceptance Scenarios**:

1. **Given** a merge result is persisted but its Run acknowledgement fails, **When** the acknowledgement reminder fires, **Then** the result is retried until the Run accepts it.
2. **Given** a retried enqueue deduplicates to a completed ticket, **When** the Run consumes that response, **Then** the merge node is marked merged, its error is cleared, the target tip is preserved, and the Run can settle successfully.

---

### User Story 2 - Stop retrying acknowledgements for stale or deleted Runs (Priority: P1)

As a system operator, I need obsolete merge acknowledgements to terminate immediately, so deleted or fenced Runs do not leave permanent retry loops.

**Why this priority**: Infinite retries consume resources and obscure the actual Run lifecycle.

**Independent Test**: Return a stale or not-found acknowledgement and verify the pending acknowledgement and its timer are cleared.

**Acceptance Scenarios**:

1. **Given** a pending merge acknowledgement, **When** the Run reports the candidate task as stale, **Then** the acknowledgement is removed and its reminder is unregistered.
2. **Given** a pending merge acknowledgement, **When** the Run no longer exists, **Then** the acknowledgement is removed and its reminder is unregistered.

---

### User Story 3 - Apply conflict rework exactly once and only after epoch advancement (Priority: P1)

As a workflow owner, I need duplicate conflict reports to consume at most one rework allowance and I need a stale source epoch to remain blocked until its epoch is advanced, so retries cannot double-charge quotas or dispatch stale work.

**Why this priority**: Duplicate delivery currently risks exhausting retry budgets and re-dispatching an obsolete source version.

**Independent Test**: Deliver the same conflict three times with the first epoch advancement failing; verify one rework count, no stale dispatch, and a later idempotent advancement to exactly the next epoch.

**Acceptance Scenarios**:

1. **Given** a candidate receives one conflict report, **When** that report is delivered repeatedly, **Then** the rework count increases by exactly one.
2. **Given** a source node must advance from epoch one to epoch two, **When** the first advancement attempt fails, **Then** epoch one is not dispatched again.
3. **Given** epoch advancement succeeds or is retried idempotently, **When** the source reaches exactly epoch two, **Then** it becomes dispatchable and cannot be advanced again by the same request.

---

### User Story 4 - Preserve the newest merge tip under out-of-order recovery (Priority: P2)

As a Run operator, I need late historical merge notifications to leave the recorded merge tip at the newest commit, so recovered Runs do not regress to an earlier branch state.

**Why this priority**: Tip regression can cause incorrect downstream inputs and repeated integration work.

**Independent Test**: Deliver completed notices for later merges before an older merge notice and verify the final recorded tip remains the newest SHA.

**Acceptance Scenarios**:

1. **Given** later merge notifications have advanced the target tip, **When** an older completed notice arrives, **Then** the recorded target tip does not move backward.
2. **Given** a merge completion is accepted, **When** it advances the tip, **Then** any stale merge error message is cleared.

---

### User Story 5 - Distinguish hard failure from temporary cancellation (Priority: P2)

As a Run operator, I need failed merge tickets to remain terminal while canceled tickets can be retried after resume, so hard faults stop promptly without preventing a legitimate resume.

**Why this priority**: Failed tickets currently requeue indefinitely, while cancellations must remain recoverable.

**Independent Test**: Enqueue the same failed ticket twice and verify deduplication; then cancel a ticket, resume the Run, and verify a new ticket can complete.

**Acceptance Scenarios**:

1. **Given** a merge ticket reached `FAILED`, **When** the same ticket is enqueued again, **Then** the terminal failure is deduplicated and the Run fails instead of endlessly redispatching.
2. **Given** a merge ticket was canceled by immediate pause, **When** the Run resumes, **Then** the same merge/source epoch can be enqueued as a new ticket and succeed.

### Edge Cases

- A delayed acknowledgement arrives after its pending item was already settled.
- A duplicate conflict notice arrives after the source epoch advanced.
- An epoch advancement response is lost after the source actor committed it.
- A merge finishes while the Run is `PAUSING`.
- A legacy snapshot contains only the string enqueue ledger.
- A merge tip response is older than the tip already persisted by the Run.
- A hard dispatch failure occurs before a worker begins.
- A source node is already beyond the requested rework epoch.

## Requirements

### Functional Requirements

- **FR-001**: The merge boundary MUST durably retain every terminal candidate notice until Run acknowledgement or explicit stale/deleted disposition.
- **FR-002**: A failed acknowledgement MUST retain the notice and schedule a five-second retry.
- **FR-003**: Accepted, duplicate, and stale/deleted acknowledgements MUST clear the matching pending notice; clearing the final notice MUST remove the retry reminder.
- **FR-004**: In distributed operation, worker result reporting MUST persist the terminal state and pending notice before immediately acknowledging the worker.
- **FR-005**: The merge actor MUST deduplicate completed, rework-required, and failed terminal tickets for the same merge/source epoch.
- **FR-006**: Canceled tickets MUST remain eligible for a fresh enqueue for the same merge/source epoch.
- **FR-007**: The Run MUST consume enqueue responses and merge notices through the shared handoff transition table.
- **FR-008**: A completed enqueue response for an existing ticket MUST settle the merge record as merged even when the original response was canceled.
- **FR-009**: A failed merge ticket MUST fail the merge node and Run without automatic requeue.
- **FR-010**: A canceled merge ticket MUST release the tracked candidate without failing the Run.
- **FR-011**: A first conflict notice MUST move the candidate to rework-advancing and consume exactly one rework allowance.
- **FR-012**: Duplicate conflict notices MUST not consume additional rework allowance or regress terminal state.
- **FR-013**: The source node MUST remain non-dispatchable until a rework advancement confirms the exact target source epoch.
- **FR-014**: Rework advancement MUST be idempotent for an expected epoch and MUST never advance beyond it.
- **FR-015**: The Run MUST clear a merge node's prior error when a valid completion advances the merge state.
- **FR-016**: The Run MUST preserve the newest target tip when notifications arrive out of order.
- **FR-017**: `PAUSING` MUST allow in-flight merge completion and final Run settlement.
- **FR-018**: A cascade reset MUST clear all per-candidate merge tracking, rework counts, and pinned base information.
- **FR-019**: Every outbound merge/rework/reconcile operation MUST use an independent 30-second step deadline.
- **FR-020**: In distributed operation, a merge notice MUST persist Run state and schedule a 10-millisecond reconciliation relay before returning acknowledgement.
- **FR-021**: Existing snapshots containing only the string enqueue ledger MUST remain readable.

### Key Entities

- **Merge Candidate Notice**: A terminal merge result awaiting Run acknowledgement.
- **Merge Candidate Track**: The Run-side lifecycle record for one source at one source epoch.
- **Rework Advancement**: The source-node epoch transition from the conflicted epoch to exactly its successor.
- **Target Tip**: The newest commit known on the merge target branch.
- **Acknowledgement Verdict**: The Run's accepted, duplicate, stale/deleted, or retryable disposition.

## Success Criteria

### Measurable Outcomes

- **SC-001**: The named production-recovery regression completes with zero falsely `RUNNING` merge nodes.
- **SC-002**: Three duplicate conflict deliveries increase the rework count by exactly one.
- **SC-003**: A failed epoch advancement causes zero dispatches at the stale epoch.
- **SC-004**: Out-of-order delivery of four merge notices leaves the final tip at the newest of the four SHAs.
- **SC-005**: Stale/deleted acknowledgements leave zero pending acknowledgement timers.
- **SC-006**: All five required regression tests pass, followed by the repository's formatting, vet, focused tests, and full package tests.

## Assumptions

- The frozen protocol transition tables from `bugfix-handoff-01-protocol-table` are authoritative.
- `NodeActor` result Outbox and `WorkerDaemon` delivery retry remain out of scope for later slices.
- Existing single-node and Dapr actor behavior must retain persistence parity.
- The merge actor's current target tip is authoritative when an older notice must be compared with a newer accepted tip.
