# Feature Specification — QC Severity and Review Ledger

**Feature directory**: `specs/104-qc-severity-and-review-ledger/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage5/feature-qc-severity-and-review-ledger.md` (verbatim authority)

## 1. Summary

QC findings are currently all blocking. This slice introduces `blocker` and `suggestion`
severity, persists round and negotiation history on every issue, restores unresolved
blocking findings into the first Work prompt after recovery, and carries
`qc.max_qc_negotiation_rounds` through HCL, deferred evaluation, and `.sofaplan`.

The negotiation phase state machine, negotiation tools, and `negotiationOnly` tool lock
are explicitly out of scope and belong to `feature-qc-negotiation-phase-and-gates`.

## 2. User Stories

### US-1 — Severity-aware verdicts (P1)

As an operator, only unresolved engineering blockers prevent QC approval. Documentation,
style, and wording suggestions remain visible but do not force rework.

**Acceptance scenarios**

1. One open suggestion and zero open blockers: `pass` succeeds and `revise` is rejected.
2. One open blocker plus one open suggestion: `pass` is rejected and `revise` succeeds.
3. Downgrading the blocker to a suggestion makes `pass` succeed.
4. An omitted severity is treated as `blocker` for compatibility.
5. An invalid severity rejects the entire issue batch without consuming an issue ID.

### US-2 — Persistent review history (P1)

As a Worker resuming after an interruption, I receive the complete unresolved blocker
context and prior review history in my first turn, so I can repair the issue without an
extra QC round or manual interjection.

**Acceptance scenarios**

1. Snapshot and restore preserve severity, opened round, and negotiation history.
2. A legacy snapshot without severity restores each issue as a blocker.
3. Formatted history lists every issue in deterministic `QC-001..N` order with status,
   severity, finding details, evidence, and negotiation entries.
4. Recovery with at least one unresolved blocker appends the open issues and review
   history to the first Work prompt.
5. Recovery with no ledger, no open issues, all issues resolved, or only suggestions
   leaves the original first Work prompt byte-for-byte unchanged.

### US-3 — Negotiation-round configuration (P2)

As a workflow author, I can configure the future negotiation budget in both `qc {}` and
object-form `dynamic_worker.qc`, and the value survives deferred evaluation and archive
round trips.

**Acceptance scenarios**

1. Omitted or null values default to `10`.
2. `0` is valid and represents disabled negotiation.
3. Negative, fractional, string, and unknown values fail during plan or apply decoding.
4. Legacy `.sofaplan` archives without the field decode as `10`.
5. `dynamic_worker` object-form values survive plan export and apply-time evaluation,
   including delayed `workers = [for ...]`.

## 3. Functional Requirements

- FR-001: `QCIssueInput` accepts optional `severity`; omitted defaults to `blocker`.
- FR-002: only `blocker` and `suggestion` are valid persisted severities.
- FR-003: `pass` requires zero open blockers; `revise` requires at least one open blocker.
- FR-004: `OpenIssuesSnapshot` includes both severities in open order.
- FR-005: `OpenBlockerIssuesSnapshot` includes only unresolved blockers.
- FR-006: new issues record the current QC round and support atomic negotiation appends.
- FR-007: an open blocker can be downgraded atomically with a QC-authored audit entry.
- FR-008: ledger snapshots remain backward compatible with legacy issues lacking severity.
- FR-009: prompt history formatting is deterministic and includes all review evidence.
- FR-010: recovery injects unresolved blocker context only when at least one blocker is open.
- FR-011: each QC round sets the ledger current round before QC opens issues.
- FR-012: `qc.max_qc_negotiation_rounds` defaults to `10`, allows `0`, and rejects negatives
  and non-integers.
- FR-013: the setting survives `qc {}`, object-form `dynamic_worker.qc`, deferred
  evaluation, planner export, `.sofaplan` load, and legacy archive fallback.

## 4. Edge Cases

- A suggestion may remain open when QC submits `pass`.
- A resolved blocker no longer blocks `pass` and is never injected on recovery.
- A failed batch containing an invalid severity must not increment `next_seq`.
- Unknown severity in a restored snapshot is rejected rather than admitted as partial state.
- Snapshot copies must not alias mutable negotiation-history slices.
- A QC ledger with criteria is required before recovery injection can be evaluated.

## 5. Out of Scope

- Negotiation-phase state machine and turn sequencing.
- `sofa_qc_respond_review`, `sofa_qc_resolve_disputes`, and `negotiationOnly` tool locks.
- Changes to GateController negotiation categories or Worker negotiation prompts.
- Any Stage 6 or Stage 7 behavior.

## 6. Key Entities

- **QC Issue**: deterministic host-owned finding with severity, resolution state, opening
  round, evidence, and negotiation trail.
- **QC Ledger**: thread-safe cross-round collection of criteria and issues.
- **QC Negotiation Entry**: immutable audit record for one Worker/QC exchange.
- **QC Config**: worker-local QC configuration including review and negotiation budgets.
- **`.sofaplan` QC object**: serialized runtime representation of QC configuration.

## 7. Success Criteria

- 100% of the five mandated TDD groups in the blueprint have direct automated coverage.
- A suggestion-only ledger reaches `pass` while a blocker-bearing ledger cannot.
- Recovery with an unresolved blocker includes its ID and history in the first Work turn.
- Recovery without unresolved blockers performs no prompt augmentation.
- `gofmt -l .` is empty, `go vet ./...` passes, and the required test suite passes.

## 8. Assumptions

- Existing QC issues without an explicit severity are blockers.
- `max_qc_negotiation_rounds = 0` disables only future negotiation; current direct rework
  behavior remains unchanged in this slice.
- The blueprint's file list is authoritative; no new negotiation runtime behavior is added.
