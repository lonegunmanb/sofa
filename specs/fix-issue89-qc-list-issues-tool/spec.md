# Feature Specification: Read-Only `sofa_qc_list_issues` Built-In Tool

**Feature Branch**: `fix-issue89-qc-list-issues-tool`

**Created**: 2026-12-15

**Status**: Draft

**Input**: GitHub Issue #89 (`feat(session): add read-only sofa_qc_list_issues built-in tool for work and qc sessions`).

## Background

`nib/session/protocol_tools.go` exposes write/control QC tools (`sofa_qc_open_issues`, `sofa_qc_resolve_issues`, `sofa_qc_submit_verdict`, and negotiation tools) but no read-only way to query the host-owned `QCLedger`. When a Work session undergoes context compaction or resumes across an epoch during QC rework, the exact open-issue list from the original rework prompt can be lost and the Worker has no tool to re-fetch it.

## User Scenarios & Testing

### User Story 1 - Query the QC ledger read-only (Priority: P1)

As a Worker or QC agent, I need a deterministic read-only tool that returns the current QC ledger so I can recover the exact issue list after compaction or cross-epoch resume.

**Acceptance Scenarios**:

1. **Given** a provided `QCLedger` and omitted `status`, **When** `sofa_qc_list_issues` is invoked, **Then** it returns `open_count` and only open issues.
2. **Given** a provided `QCLedger` and `status: "all"`, **When** invoked, **Then** it returns every issue (open and resolved) and `open_count` still reports the number of unresolved issues.
3. **Given** an invalid `status` value, an explicit `null`, a non-string value, an unknown field, or a mis-cased key such as `STATUS`, **When** invoked, **Then** the tool returns a `modelProtocolRejection` envelope and does not touch the ledger.
4. **Given** an empty ledger or zero open issues, **When** invoked, **Then** it returns `open_count: 0` and an empty `issues` array (`[]`).
5. **Given** `StripRepairHints: true` or an issue superseded by arbitration (`resolution_evidence == "superseded_by_arbitration"`), **When** invoked, **Then** that issue omits `repair_hint`; other issues preserve their hints.
6. **Given** any invocation, **When** it runs, **Then** no mutating `QCLedger` method or workspace operation is called.

### User Story 2 - Mount the read-only tool on Work and QC sessions (Priority: P1)

As a sofa operator, I need the built-in tool registered on Work and QC sessions whenever a `QCLedger` exists while preserving existing behavior when the ledger is nil.

**Acceptance Scenarios**:

1. **Given** `WorkProtocolTools` with a non-nil ledger, **When** tools are built, **Then** `sofa_qc_list_issues` is registered as a `HostToolReadOnly` handler.
2. **Given** `QCProtocolTools` with a non-nil ledger, **When** tools are built, **Then** `sofa_qc_list_issues` is registered alongside the three existing QC protocol tools.
3. **Given** a nil ledger — including a nil concrete `*session.QCLedger` that must not be assigned as a typed-nil interface — **When** `WorkProtocolTools` or `QCProtocolTools` is called, **Then** the tool is not registered and the pre-existing tool sets are unchanged.
4. **Given** a Work session with `QCLedger` wired and `sessionRole: "work"`, **When** a turn invokes `sofa_qc_list_issues`, **Then** it returns the ledger issues; the same works from a QC session.

### User Story 3 - Recover QC issues during rework after compaction (Priority: P1)

As a Worker reworking QC findings, I need the runner to wire the live QC ledger into Work sessions and direct me to `sofa_qc_list_issues` after context loss, without leaking stale repair hints after arbitration.

**Acceptance Scenarios**:

1. **Given** a normal QC revise rework, **When** the Work session is configured, **Then** it receives the current `QCLedger` and its rework prompt mentions `sofa_qc_list_issues`.
2. **Given** post-arbitration rework (`duo_review` E3 proceed or arbitration resume), **When** the Work session is configured, **Then** `StripRepairHints` is true so `sofa_qc_list_issues` omits `repair_hint` just as the arbitration rework prompt does.
3. **Given** post-arbitration rework interrupted by an artifact/gatekeeper retry or resumed across an epoch without a new directive, **When** the next Work attempt is configured, **Then** repair hints remain omitted from the list tool, Work system prompt, and recovered Work prompt while the same rejected issues are still open; ordinary QC rework keeps its hints.
4. **Given** a fresh post-arbitration QC session, **When** it calls `sofa_qc_list_issues` with `status: "all"`, **Then** arbitration-superseded history is still listed as resolved but omits the withheld `repair_hint`, while newly opened QC issues keep their hints.
5. **Given** a Work session with `sofa_qc_list_issues` mounted, **When** the no-change watchdog emits soft or hard guidance, **Then** the guidance mentions `sofa_qc_list_issues`; when the tool is absent, guidance remains byte-for-byte backward compatible.

## Functional Requirements

- **FR-001**: Export `ToolSofaQCListIssues = "sofa_qc_list_issues"` from `nib/session`.
- **FR-002**: `sofa_qc_list_issues` accepts an optional strict JSON object with the exact, case-sensitive property `status` (`"open"` default, `"all"`). Explicit `null`, non-string values, mis-cased keys, unknown fields, and invalid enum values are rejected through `modelProtocolRejection` without reading the ledger.
- **FR-003**: Success output is structured JSON with `open_count` and `issues`; each issue contains `id`, `criterion`, `code`, `severity`, `status`, `path`, `message`, `evidence`, `repair_hint`, `opened_round`, and `resolved_round`.
- **FR-004**: Per-issue `status` is `"open"` or `"resolved"`. `repair_hint` is omitted when `StripRepairHints` is enabled or when the issue's resolution evidence is `superseded_by_arbitration`; all other issues keep the hint. `resolved_round` is included for schema compatibility.
- **FR-005**: The handler only uses `OpenIssuesSnapshot`/`AllIssues`; it never mutates the ledger or workspace.
- **FR-006**: `WorkProtocolTools` registers the tool when `WorkProtocolOptions.Ledger != nil`, wrapping it as `HostToolReadOnly`; `QCProtocolTools` registers it when `ledger != nil`. Runner config builders assign the concrete `*session.QCLedger` into an interface field only when non-nil so gatekeeper-only and no-QC sessions never advertise a typed-nil tool.
- **FR-007**: `WorkSessionConfig` carries `Ledger` and `StripRepairHints` into `WorkProtocolOptions`.
- **FR-008**: `internal/worker/runner` wires `runState.qcLedger` into every Work attempt, keeps `StripRepairHints` in effect for post-arbitration rework across artifact/gatekeeper retries and epoch recovery, applies the same suppression to Work system and recovered prompt projections without mutating the ledger, and mentions `sofa_qc_list_issues` in the QC rework prompt and QC audit prompt.
- **FR-009**: `nib/session/checkpoint_watchdog.go` appends a `sofa_qc_list_issues` recovery hint to no-change guidance only when the tool is mounted on the gate controller.

## Success Criteria

- `nib/session` and `internal/worker/runner` unit tests cover filtering, invalid status, hint stripping, empty ledger, registration/invocation, runner wiring, prompt mentions, and watchdog guidance.
- `go run ./cmd/nibboundary ./nib/...`, `go test -race ./nib/session/... ./internal/worker/runner/...`, and `go run ./scripts/check-go-quality.go` pass.

## Scope Boundaries

- Strictly limited to `nib/session/**`, `internal/worker/runner/**`, and this feature's `specs/` folder.
- No changes to the concrete product `internal/session/QCLedger` implementation, Stage 10 arbitration semantics, or workspace mutation behavior.
