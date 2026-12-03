# Feature Specification: Remove `qc.sandbox` and Bind QC/Gatekeeper to `worker.sandbox`

**Feature Directory**: `specs/056-remove-qc-sandbox-schema/`

**Created**: 2026-12-03

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/056-remove-qc-sandbox-schema.md` (verbatim authority)

## Goal

Delete the `sandbox` attribute from the `qc` block schema and from every downstream
artifact, and make the QC phase and the deterministic Gatekeepers always execute with the
owning worker's `sandbox` configuration. The QC session remains a separate, read-only
session (with the existing host shallow-clone isolation when the worker sandbox runtime is
`host`); only its sandbox binding changes.

## Non-Goals

- No shared long-lived epoch container or `exec` support (slice `057`).
- No `merge.target_branch` change (slice `056b`).
- No web/UI change.
- No re-implementation of any `golden` capability and no second, parallel key allowlist:
  `qcAllowedAttrs` validation stays delegated to `validateNestedBlockSchema`, and list
  elements keep the existing `object_source.go` → synthesized `qc` block → `decodeQC`
  path.
- No backward-compatible `sandbox` wire/JSON field.

## Frozen Contracts

1. **Rejection text** (block form and list-element object form):
   `unsupported argument "sandbox" in qc block`
2. **Binding invariant**: QC and Gatekeeper always execute with the owning worker's
   `sandbox` config. `EffectiveSessionSettings.Sandbox` always equals
   `BlockAddress(worker.Sandbox)`; `EffectiveSessionSettings.SandboxOverridden` no longer
   exists.
3. **Exported `.sofaplan` shape**: the `qc` cty object has no `sandbox` attribute. It keeps
   `criteria`, `harness`, `model_provider`, `model_provider_set`, `model`, `profile`,
   `reasoning_effort`, `permission`, `max_qc_rounds`, `max_qc_negotiation_rounds`,
   `max_gatekeeper_reworks`, `max_gatekeeper_reworks_set`, `gatekeepers`, `tool_ids`,
   `tool_call_quota`, `allowed_tools`, `disallowed_tools`, `skill_directories`, `skills`,
   `disabled_skills`, `retry`.
4. **Node session summary**: the QC `SessionConfigSummary.Sandbox` reports the worker
   sandbox address.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Reject `sandbox` inside `qc` (Priority: P1)

As a workflow author, declaring `sandbox` inside a `qc` block or a `qc = { ... }` worker
element must fail at plan/apply decode with a single stable message, so a workflow can
never silently select a second sandbox for QC.

**Acceptance Scenarios**:

1. **Given** `worker "w" { qc { sandbox = sandbox.go_env } }`, **When** the plan runs,
   **Then** it fails with `unsupported argument "sandbox" in qc block`.
2. **Given** `worker "w" { qc { sandbox = null } }`, **When** the plan runs, **Then** it
   fails with the same message (no compatibility escape hatch).
3. **Given** a `dynamic_worker` element with `qc = { sandbox = sandbox.go_env }`,
   **When** the plan runs, **Then** it fails with the same message.
4. **Given** a `serialized_worker` element with `qc = { sandbox = sandbox.go_env }`,
   **When** the plan runs, **Then** it fails with the same message.
5. **Given** `qc { harness = ...; model_provider = ...; model = ...; profile = ...;
   criteria = ... }` with no `sandbox`, **When** the plan runs, **Then** it succeeds and
   all other QC dimensions are preserved.

### User Story 2 - QC inherits the worker sandbox at runtime (Priority: P1)

As an operator, the QC session and every Gatekeeper must run in exactly the worker's
sandbox, so isolation and image selection are owned by one block.

**Acceptance Scenarios**:

1. **Given** a worker sandbox `sandbox.work`, **When** the runner launches QC, **Then**
   the QC launch request and the resolved effective settings both report `sandbox.work`.
2. **Given** a host-runtime worker sandbox, **When** QC runs, **Then** the existing host
   shallow-clone isolation is used and no separate QC sandbox is consulted.
3. **Given** a completed node, **When** the node state is read, **Then**
   `qc_session.sandbox` equals the worker sandbox address.

### User Story 3 - Exported plans and examples stay consistent (Priority: P2)

As a consumer of `.sofaplan` or the shipped self-host example, no `sandbox` QC key or
`qc_audit` sandbox survives.

**Acceptance Scenarios**:

1. **Given** an exported plan for a worker with QC, **When** the `qc` object is inspected,
   **Then** it has no `sandbox` attribute and `profile`/`harness` survive.
2. **Given** `examples/copilot-agy-self-host`, **When** it is planned, **Then** it succeeds,
   contains no `sandbox "qc_audit"` node, and its QC inherits `sandbox.go_dev`.
3. **Given** `internal/actor/config/plan_refs.go` and `internal/server/handlers.go`,
   **When** reviewed, **Then** they contain no QC-sandbox-specific scanning (verified, no
   code change).

## Requirements *(mandatory)*

- **FR-001**: `qcAllowedAttrs` MUST NOT contain `sandbox`.
- **FR-002**: `QCConfig` MUST NOT contain a `Sandbox` field.
- **FR-003**: `QCConfig` JSON marshal/unmarshal MUST NOT contain a `Sandbox` wire field.
- **FR-004**: `EffectiveSessionSettings` MUST NOT contain `SandboxOverridden`;
  `.Sandbox` MUST always be the worker sandbox address.
- **FR-005**: The exported `qc` object MUST NOT contain `sandbox`; applyeval MUST NOT read
  a legacy `sandbox` key.
- **FR-006**: `WorkerRunner` MUST set `qcSandbox := workSandbox` and
  `qcIsHost := workIsHost` unconditionally and MUST NOT resolve a QC sandbox reference.
- **FR-007**: All other QC dimensions and their decode/export behavior MUST be
  byte-identical.
- **FR-008**: `docs/hcl-contract.md` and `examples/copilot-agy-self-host` MUST contain no
  `qc.sandbox` or `sandbox "qc_audit"`.

## Success Criteria *(mandatory)*

- `gofmt -l .` is empty.
- `go vet ./...` is clean.
- Targeted packages and `go test ./... -count=1` pass.
- `grep -rn "QC\.Sandbox\|qc\.sandbox" --include=*.go internal examples` yields only
  intentional contract/spec strings (ideally none).
- `grep -rn "sandbox = sandbox.qc_audit\|sandbox \"qc_audit\"" examples` is empty.
