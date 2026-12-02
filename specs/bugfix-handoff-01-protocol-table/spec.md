# Feature Specification: Unified Handoff Protocol Tables

**Feature Branch**: `bugfix-handoff-01-protocol-table`

**Created**: 2026-12-02

**Status**: Draft

**Input**: User description: "Implement the pure in-memory handoff protocol table slice described by docs/stage5/bugfix-handoff-protocol-overview.md and docs/stage5/bugfix-handoff-01-protocol-table.md."

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Recover merge handoff without a false RUNNING state (Priority: P1)

An operator whose merge candidate was already completed by a downstream actor needs a retried enqueue or late notification to settle the merge immediately, while stale responses can never overwrite a newer rework, merged, or failed outcome.

**Why this priority**: This is the production deadlock that motivated the protocol slice. A lost acknowledgement or canceled RPC currently leaves a completed merge looking RUNNING forever.

**Independent Test**: Replay begin, canceled enqueue, and completed-history deduplication against the protocol table and verify the result becomes MERGED with immediate reconciliation requested. Separately delay active/failed responses until rework or completion has won and verify no rollback occurs.

**Acceptance Scenarios**:

1. **Given** an enqueue attempt fails with a retryable error, **When** a later deduplicated response reports the historical ticket completed, **Then** the track becomes MERGED, clears the stale node error, advances the authoritative target tip, and requests immediate reconciliation.
2. **Given** a track has advanced to REWORK_ADVANCING or MERGED, **When** an older active or failed enqueue response arrives, **Then** the state and all side-effect permissions remain unchanged.
3. **Given** repeated REWORK_REQUIRED deliveries for one source epoch, **When** all deliveries are processed, **Then** the rework counter is incremented at most once and later deliveries receive a duplicate no-op verdict.
4. **Given** a result belongs to an older epoch, **When** it is looked up, **Then** the result is treated as stale, the current state is retained, and no side effect is authorized.

---

### User Story 2 - Settle sender outboxes deterministically (Priority: P2)

Node, merge, and worker senders need one shared rule for deciding whether a pending acknowledgement is removed, a retry timer remains active, and a worker slot lease may be released.

**Why this priority**: Without this rule, retryable delivery failures can drop outcomes or release worker capacity before the control plane has durably accepted the result.

**Independent Test**: Inspect every sender boundary, outbox state, and acknowledgement verdict combination, then corrupt copies of the tables and verify static validation rejects unsafe retry, stale, duplicate, rework, and terminal rollback rules.

**Acceptance Scenarios**:

1. **Given** a pending acknowledgement receives accepted, duplicate, or stale/deleted verdict, **When** the outbox transition is applied, **Then** the item may be cleared and a worker lease may be released only on the worker boundary.
2. **Given** a pending acknowledgement receives a retryable error, **When** the outbox transition is applied, **Then** the item remains pending, the retry timer remains enabled, and no worker lease is released.
3. **Given** a complete valid table set, **When** static validation runs, **Then** it succeeds.
4. **Given** a damaged table copy with a coverage hole, retry-loss rule, repeated rework deduction, stale/duplicate non-clear, or terminal rollback, **When** static validation runs, **Then** it returns a precise error identifying the violated invariant.

---

### User Story 3 - Bound each outbound step independently (Priority: P3)

A worker delivery attempt needs its own deadline and deterministic exponential backoff so an upstream caller's short deadline cannot abort a downstream handoff, and retries cannot spin or exceed the configured ceiling.

**Why this priority**: Independent deadlines and bounded retry cadence are required for the later actor and worker integrations to use the protocol safely.

**Independent Test**: Start a step context from a caller deadline that expires immediately, verify the step remains live until its own timeout, and verify backoff progresses from the configured initial delay to the configured maximum.

**Acceptance Scenarios**:

1. **Given** a caller context that expires after one millisecond, **When** a step context is created with a longer timeout, **Then** the step context remains live after the caller expires and later ends with its own deadline.
2. **Given** an initial 500ms backoff and a 5s ceiling, **When** attempts zero through four are calculated, **Then** the delays are 500ms, 1s, 2s, 4s, and 5s.

### Edge Cases

- A table key is absent, a state or event value is unknown, or a map is nil.
- A retryable acknowledgement tries to clear an outbox item or release a worker lease.
- A duplicate or stale/deleted acknowledgement leaves an outbox item pending forever.
- Repeated rework events form a cycle that increments the same-epoch counter more than once.
- A late active or failed-enqueue response arrives after a terminal or advancing state.
- A step timeout or backoff input is zero or negative.
- Backoff multiplication would overflow or exceed its maximum.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: The protocol package MUST expose the default single-step RPC timeout of 30 seconds, relay wake delay of 10 milliseconds, and outbox retry period of 5 seconds.
- **FR-002**: The protocol package MUST distinguish worker-to-actor, node-to-run, and merge-to-run boundaries and the accepted, duplicate, stale/deleted, and retryable acknowledgement verdicts.
- **FR-003**: Sender outbox transitions MUST cover every boundary, outbox state, and acknowledgement verdict without fallback state logic.
- **FR-004**: Retryable acknowledgements MUST preserve the outbox item, retain any worker lease, and keep the retry timer enabled on every boundary.
- **FR-005**: Duplicate and stale/deleted acknowledgements MUST clear the outbox item so senders can settle and stop retry timers.
- **FR-006**: Merge tracking transitions MUST cover every current state, event, and same-epoch/older-epoch combination without runtime transition branching.
- **FR-007**: A completed historical ticket discovered from UNTRACKED or ENQUEUING MUST move directly to MERGED, clear stale node errors, permit authoritative target-tip advancement, and request immediate reconciliation.
- **FR-008**: REWORK_REQUIRED MUST require source advancement and authorize a rework-count increment only on the first same-epoch entry to REWORK_ADVANCING.
- **FR-009**: Once a track is MERGED, REWORK_ADVANCING, or FAILED, late failed-enqueue or active responses MUST preserve the current state and authorize no side effects.
- **FR-010**: A confirmed source epoch advancement MUST return the track to UNTRACKED, permit source dispatch, clear stale errors, and request immediate reconciliation.
- **FR-011**: Older-epoch inputs MUST be classified as stale/deleted with unchanged state and zero side effects.
- **FR-012**: Static table validation MUST perform all five required checks: complete coverage, retry preservation, stale/duplicate clearing, at-most-once same-epoch rework deduction, and terminal late-response immunity.
- **FR-013**: Static validation MUST accept a caller-supplied table copy so damaged tables can be rejected in tests without mutating production defaults.
- **FR-014**: A new step context MUST ignore caller deadlines/cancellation, use its own timeout, default zero/non-positive timeouts to 30 seconds, and expose the standard cancel function.
- **FR-015**: Backoff MUST be deterministic exponential growth from the initial delay, cap at the maximum, and return zero for non-positive inputs.
- **FR-016**: The protocol package MUST remain pure in-memory Go with no external service, process, network, Dapr, Git, container-runtime, or filesystem dependency.
- **FR-017**: This slice MUST NOT modify production files under `internal/actor` or `internal/worker`.

### Key Entities

- **Handoff Boundary**: The role pair exchanging a delivery and acknowledgement.
- **Acknowledgement Verdict**: The receiver's decision about whether a delivery was accepted, already processed, stale/deleted, or temporarily undeliverable.
- **Sender Outbox**: The durable sender-side record that retains an item until a settling verdict.
- **Outbox Directive**: The exact state, clearing, lease-release, retry-timer, and timer-unregistration permissions resulting from one acknowledgement.
- **Merge Track**: The controlled lifecycle of one candidate at one merge/source epoch.
- **Merge Transition**: The exact next state and side-effect permissions resulting from one merge event.
- **Protocol Tables**: The complete immutable default maps plus cloneable copies accepted by static validation.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: The production deadlock replay reaches MERGED in one transition after deduplicated completion, with zero false ENQUEUED overwrites.
- **SC-002**: Five repeated same-epoch rework events produce exactly one increment and four duplicate no-op verdicts.
- **SC-003**: One hundred percent of declared outbox and merge key combinations are present and validated; any single missing key fails validation.
- **SC-004**: Every damaged-table scenario named in the blueprint is rejected by static validation with a non-nil error.
- **SC-005**: A caller deadline 50 milliseconds shorter than a step timeout never expires the step context early.
- **SC-006**: All required repository checks finish green, including `gofmt -l .`, `go vet ./...`, targeted protocol tests, and the requested internal/cmd/pkg test suite.

## Assumptions

- The default protocol tables are internal contracts consumed by later slices 02, 03, and 04; this slice only publishes the pure rules and does not wire actors or workers.
- Epoch comparison is represented as an explicit `sameEpoch` table dimension so lookup remains a direct map operation.
- The caller cancellation ignored by `NewStepContext` is a per-call deadline; a process shutdown owner may invoke the returned cancel function or close the process lifecycle.
- Backoff attempt zero represents the first wait after the first failed delivery, matching the blueprint's 500ms-to-5s sequence.
- Type names and table APIs are implementation contracts internal to the repository, while specification outcomes remain observable through deterministic unit tests.
