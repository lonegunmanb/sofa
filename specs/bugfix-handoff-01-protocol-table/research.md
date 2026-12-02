# Research: Unified Handoff Protocol Tables

## R1: Existing Handoff Failure Modes

- **Decision**: Model merge recovery as one same-epoch transition table and treat older epochs as an explicit key dimension.
- **Rationale**: `internal/actor/run/run_actor.go` stores merge source lifecycle in bare strings, overwrites deduplicated completion as ENQUEUED, and deletes ENQUEUING state on RPC failure. The frozen blueprint requires direct UNTRACKED/ENQUEUING completion recovery and terminal protection.
- **Alternatives considered**: Add more branches to RunActor now. Rejected because this slice is intentionally the independent pure base, and actor/worker changes belong to later slices.

## R2: Exhaustive Table Representation

- **Decision**: Key outbox entries by `(boundary, current state, verdict)` and merge entries by `(current state, event, sameEpoch)`.
- **Rationale**: Direct map lookup prevents runtime rollback logic or epoch branches from leaking into callers. Including `sameEpoch` preserves the requested lookup shape while making stale behavior explicit table data.
- **Alternatives considered**: A boolean branch before a smaller map, or separate state-machine code per caller. Rejected because both make transition behavior implicit and harder to statically validate.

## R3: Custom Damaged-Table Validation

- **Decision**: Expose cloneable `Tables`, `DefaultTables()`, and `ValidateTables(Tables)`, with `ValidateAllTables()` delegating to the default copy.
- **Rationale**: Production lookups remain fast and immutable, while tests can corrupt a clone and prove the validator rejects unsafe tables.
- **Alternatives considered**: Mutate package globals in tests. Rejected because it risks cross-test contamination and does not demonstrate caller-supplied validation.

## R4: Same-Epoch Rework Cardinality

- **Decision**: Validate at-most-once deduction using bounded graph reachability over `(merge state, observed increment count)` while excluding the epoch-advance edge from same-epoch traversal.
- **Rationale**: Repeated events form cycles; a local duplicate check alone cannot prove arbitrary reachable paths stay within one increment.
- **Alternatives considered**: Inspect only REWORK_ADVANCING duplicate entries. Rejected because an unsafe path can re-enter UNTRACKED or otherwise reach a second increment.

## R5: Independent Step Contexts

- **Decision**: Build step contexts from `context.Background()` with their own timeout and return the standard cancel function, ignoring caller deadlines/cancellation.
- **Rationale**: The required signature has no separate shutdown context, and the production fault was caused by an upstream five-second deadline propagating through multiple hops. The caller can explicitly invoke the returned cancel function for process-level shutdown handling.
- **Alternatives considered**: Deriving from the caller context. Rejected because it reproduces deadline propagation and fails the mandatory decoupling test.

## R6: Backoff Convention

- **Decision**: `attempt <= 0` returns the initial delay, then each additional attempt doubles until the maximum. Non-positive initial/max values return zero.
- **Rationale**: The blueprint sequence 500ms, 1s, 2s, 4s, 5s maps naturally to attempts 0 through 4. r42's retry helpers also use retry index zero for the first backoff.
- **Alternatives considered**: Treat attempt one as the initial delay. Rejected because it makes the first wait inconsistent with the documented sequence and common retry-loop counters.

## R7: Reference Implementation Alignment

- **Decision**: Keep the state machine deterministic and side-effect isolated, with precise validation errors.
- **Rationale**: `D:\project\r42\internal\workflow\state.go` separates pure transitions from external sessions and returns deterministic transition/budget errors. This aligns with sofa's constitution and the protocol slice.
- **Alternatives considered**: Embed transport concerns in transition lookup. Rejected by the pure-core boundary and the blueprint's scope.
