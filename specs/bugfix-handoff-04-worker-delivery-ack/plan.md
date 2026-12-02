# Implementation Plan: Worker Delivery Acknowledgement and Lease Protection

**Branch**: `bugfix-handoff-04-worker-delivery-ack` | **Date**: 2026-12-02 | **Spec**: [spec.md](./spec.md)

**Input**: Feature specification from `specs/bugfix-handoff-04-worker-delivery-ack/spec.md`

## Summary

Wire both worker outcome delivery paths through one acknowledgement retry helper driven by the existing worker-to-actor protocol table. Each attempt receives an independent thirty-second step context. Retryable failures back off from 500ms to a 5s ceiling while the live task and lease remain occupied. A settling acknowledgement permits one best-effort slot release; generation fencing and daemon shutdown interrupt retry without stale reports or stale lease release.

## Technical Context

**Language/Version**: Go 1.27.3

**Primary Dependencies**: Existing `internal/protocol` tables and step-context helpers; existing worker daemon reporter and registry interfaces

**Storage**: No new persistence; the slot lease in ProcessRegistry remains the delivery reservation

**Testing**: Go unit tests with scripted reporters, fake registry, fake service handlers, and millisecond-scale override timings

**Target Platform**: sofa worker daemon in standalone and distributed modes

**Project Type**: Go worker service

**Performance Goals**: Default retry cadence is 500ms, 1s, 2s, 4s, then 5s; each report attempt has an independent 30s timeout; shutdown interruption is immediate

**Constraints**: Modify only `internal/worker/daemon/` and `specs/bugfix-handoff-04-worker-delivery-ack/`; do not modify actor or protocol code; preserve unrelated worktree changes; no commit or push

**Scale/Scope**: One retry helper, two task entry-point integrations, three optional timing fields on `Options`, and four mandatory regression tests

## Constitution Check

*GATE: Must pass before Phase 0 research. Re-check after Phase 1 design.*

- **Spec-first delivery**: PASS. Spec, plan, research, data model, contract, quickstart, and ordered TDD tasks are created before production edits.
- **Strict TDD**: PASS. All four mandatory failing tests precede any production implementation task.
- **Pure core and explicit boundaries**: PASS. Transition choices come from `internal/protocol`; reporters and registry remain consumer-defined interfaces.
- **Runtime enforcement**: PASS. Generation checks, bounded step contexts, and protocol-table lease permissions enforce delivery safety without trusting worker prose.
- **Parity and traceability**: PASS. Node and merge entry points share the same helper and observable state transitions in standalone and distributed worker modes.
- **Research-first and surgical scope**: PASS. Current daemon flows, lifecycle, protocol APIs, and prior slice patterns were inspected; actor and protocol edits are explicitly excluded.

Post-design re-check: PASS. No constitutional exception is required.

## Project Structure

### Documentation

```text
specs/bugfix-handoff-04-worker-delivery-ack/
├── spec.md
├── plan.md
├── research.md
├── data-model.md
├── quickstart.md
├── checklists/requirements.md
├── contracts/worker-delivery-ack.md
└── tasks.md
```

### Source Code

```text
internal/worker/daemon/
├── daemon.go
└── delivery_ack_test.go
```

**Structure Decision**: Extend the existing worker daemon only. The new test file reuses existing test harness helpers and keeps regression coverage isolated. `internal/protocol` is consumed unchanged.

## Phase 0 Research

See [research.md](./research.md). Research resolves how to expose test timing overrides, how to wake a backoff wait on generation change, and how to preserve existing task/live-slot cleanup order.

## Phase 1 Design

- Delivery retry entities and timing constraints: [data-model.md](./data-model.md)
- Worker-to-actor acknowledgement contract: [contracts/worker-delivery-ack.md](./contracts/worker-delivery-ack.md)
- Focused validation guide: [quickstart.md](./quickstart.md)

## Complexity Tracking

No constitution violations or complexity exceptions.
