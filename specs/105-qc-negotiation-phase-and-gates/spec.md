# Feature Specification: QC Negotiation Phase and Hard Tool Gates

**Feature Directory**: `specs/105-qc-negotiation-phase-and-gates/`

**Created**: 2026-12-02

**Status**: Implemented by this slice

**Blueprint**: `docs/stage5/feature-qc-negotiation-phase-and-gates.md` (verbatim authority)

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Negotiate QC blockers without changing code (Priority: P1)

As a Worker, after QC requests a revision, I can evaluate each open blocker against the
original requirements and the complete QC review history before any workspace tool is
available. I may accept genuine defects or dispute false, contradictory, or non-blocking
findings with evidence.

**Why this priority**: This prevents both blind compliance and uncontrolled rework before
the host has established which findings are legitimate.

**Independent Test**: Exercise the negotiation gate and protocol handlers directly, then
run a Worker/QC scripted flow in which blockers are accepted, disputed, or mixed.

**Acceptance Scenarios**:

1. **Given** negotiation mode is active, **When** the Worker invokes any non-host tool or
   any host tool other than `sofa_qc_respond_review`, **Then** the host rejects it.
2. **Given** two open blockers, **When** the Worker accepts both, **Then** both decisions
   are appended to the ledger and the negotiation turn completes.
3. **Given** two open blockers, **When** the Worker omits one, duplicates one, uses an
   invalid action, or supplies a blank rationale, **Then** the entire response is rejected
   and the turn remains active.

---

### User Story 2 - Let QC adjudicate only disputed blockers (Priority: P1)

As QC, I can inspect the read-only frozen state and adjudicate each Worker dispute by
withdrawing, downgrading, or upholding it. QC must rule on every disputed blocker and no
other issue.

**Why this priority**: Only QC adjudication can settle a factual disagreement while keeping
the ledger and prompt history auditable.

**Independent Test**: Run scripted end-to-end scenarios for all-accept, all-dispute with
withdraw/downgrade, partial accept/dispute, and repeated uphold.

**Acceptance Scenarios**:

1. **Given** all blockers are accepted, **When** negotiation ends, **Then** Worker tools
   unlock and only the accepted open blockers are sent to Work rework.
2. **Given** every disputed blocker is withdrawn or downgraded, **When** no open blocker
   remains, **Then** the node skips rework and proceeds directly to publish.
3. **Given** a subset is accepted and a subset disputed, **When** QC downgrades the
   disputed subset, **Then** only the accepted blockers are sent to Work rework.
4. **Given** QC upholds every dispute, **When** the next dispute exceeds the configured
   negotiation budget, **Then** the node fails with
   `qc negotiation exhausted after <max> rounds` and never enters `WAITING_HUMAN`.

---

### User Story 3 - Preserve direct rework compatibility (Priority: P2)

As a workflow author, setting `max_qc_negotiation_rounds = 0` preserves the existing
direct Work rework path without negotiation turns.

**Why this priority**: Existing workflows and the immediately preceding slice depend on
the disabled setting being a real opt-out.

**Independent Test**: Run a scripted revise flow with the setting set to zero and verify
that the next Work launch receives normal Work tools and the QC rework prompt.

**Acceptance Scenarios**:

1. **Given** `max_qc_negotiation_rounds = 0`, **When** QC requests revision, **Then** no
   negotiation tool is mounted and the existing Work rework prompt is used.

### Edge Cases

- A model returns text without calling the required negotiation tool; protocol attempts
  are bounded and the phase fails after exhaustion.
- A negotiation response references an unknown, closed, suggestion, or non-blocker ID.
- A successful response attempts a second call after the turn is complete.
- QC downgrades a blocker; it remains visible as a suggestion but no longer blocks pass.
- The negotiation budget is exhausted after the Worker response but before QC can
  adjudicate the over-budget dispute.
- Ledger persistence fails during or after negotiation and must surface as node failure.

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: `GateController` MUST support a `HostToolNegotiation` category and a
  negotiation-only mode.
- **FR-002**: In negotiation-only mode, `PreToolUse` MUST reject every non-host tool with
  the blueprint's exact denial text.
- **FR-003**: In negotiation-only mode, `WrapHostTool` MUST permit only
  `sofa_qc_respond_review`; all other host tools MUST fail.
- **FR-004**: `sofa_qc_respond_review` MUST expose the frozen strict JSON schema and
  require exactly one accept/dispute decision for every pending open blocker.
- **FR-005**: Every negotiation rationale MUST contain non-whitespace content.
- **FR-006**: A valid Worker response MUST atomically append Worker negotiation entries,
  return accepted/disputed IDs, and complete the negotiation turn.
- **FR-007**: `sofa_qc_resolve_disputes` MUST expose the frozen strict JSON schema and
  require exactly one ruling for every disputed blocker in the current negotiation round.
- **FR-008**: `withdraw` MUST resolve the issue with negotiation evidence, `downgrade`
  MUST convert it to a suggestion, and `uphold` MUST leave it as an open blocker; all
  three MUST append a positive-round QC audit entry.
- **FR-009**: Work negotiation MUST resume `lastWorkSessionID` in a host-locked session,
  inject pending blockers plus complete ledger history, and use
  `MaxProtocolAttempts`.
- **FR-010**: QC negotiation MUST resume `lastQCSessionID` in the read-only QC sandbox,
  expose only the dispute-resolution host protocol, and inject disputes plus complete
  ledger history.
- **FR-011**: Worker and QC system prompts MUST enforce critical evaluation, historical
  contradiction checks, non-blocking severity checks, and evidence-backed disputes.
- **FR-012**: On `revise`, the runner MUST persist the ledger before entering negotiation.
- **FR-013**: Fully resolved disputes with zero remaining open blockers MUST bypass Work
  rework and proceed directly to publish.
- **FR-014**: Negotiation exhaustion MUST return `StatusFailed` without
  `WAITING_HUMAN`, after persisting the latest ledger.
- **FR-015**: `max_qc_negotiation_rounds = 0` MUST preserve direct rework; non-zero values
  MUST enable negotiation with the already-decoded default of `10`.

### Key Entities

- **QC Negotiation Turn**: One bounded Worker表态 or QC ruling exchange.
- **QC Decision**: `issue_id`, `accept|dispute`, and non-empty rationale.
- **QC Ruling**: `issue_id`, `withdraw|downgrade|uphold`, and non-empty rationale.
- **QC Ledger**: Host-owned source of open blockers, severity, current QC round, and
  immutable negotiation history.
- **Negotiation Budget**: Maximum Worker dispute round that may be sent to QC.

## Success Criteria *(mandatory)*

### Measurable Outcomes

- **SC-001**: All six blueprint TDD groups pass in deterministic unit tests.
- **SC-002**: 100% of workspace/shell and non-negotiation host tool attempts are denied in
  negotiation-only mode.
- **SC-003**: Every accepted/disputed/upheld/withdrawn/downgraded decision is visible in
  the persisted review history after the node completes or fails.
- **SC-004**: Fully resolved disputes produce zero additional Work turns.
- **SC-005**: The required formatting, vet, broad test, and targeted test commands pass.

## Assumptions

- The preceding `104` slice remains authoritative for severity and
  `max_qc_negotiation_rounds` decoding/defaults.
- Negotiation `QCNegotiationEntry.Round` is the positive 1-based negotiation round.
- QC negotiation remains read-only and may inspect workspace facts through normal
  read-only harness tools.
- No new HCL fields, APIs, schedulers, or golden capabilities are introduced.

## Out of Scope

- Stage 6/7 work, UI, IM, scheduler, Dapr, and frontend behavior.
- Replacing or wrapping golden HCL/DAG behavior.
- Persisting new control-plane schema beyond the existing `QCLedgerSnapshot`.
