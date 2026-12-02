# Implementation Plan: Unified Handoff Protocol Tables

**Branch**: `bugfix-handoff-01-protocol-table` | **Date**: 2026-12-02 | **Spec**: [spec.md](spec.md)

**Input**: Feature specification from `specs/bugfix-handoff-01-protocol-table/spec.md`

## Summary

Create a pure Go `internal/protocol` package that owns immutable outbox and merge transition tables, a static validator that accepts damaged copies, and independent step timeout/backoff primitives. The package defines the frozen handoff vocabulary for later actor and worker slices without modifying actor or worker production code in this slice.

## Technical Context

**Language/Version**: Go 1.27.3

**Primary Dependencies**: Go standard library; `github.com/stretchr/testify` for test assertions only

**Storage**: N/A; immutable in-memory tables and caller-owned outbox state

**Testing**: `go test` with table-driven unit tests and deterministic context timing checks

**Target Platform**: Repository backend packages on Windows and Unix-like Go platforms

**Project Type**: Single Go module with pure internal domain package

**Performance Goals**: Constant-time map lookup for every transition; validation over a bounded finite state space

**Constraints**: No I/O, processes, network, Dapr, Git, container runtime, or filesystem access; no changes under `internal/actor` or `internal/worker`

**Scale/Scope**: 3 outbox boundaries, 3 outbox states, 4 verdicts, 6 merge states, 8 merge events, and same/older epoch dimensions

## Constitution Check

*GATE: Must pass before Phase 0 research. Re-check after Phase 1 design.*

- **Spec-First Delivery**: PASS. This plan and the linked specification precede production code.
- **Strict TDD**: PASS. `handoff_test.go` contains all mandatory failing tests before implementation, including custom damaged-table rejection.
- **Pure Core & Real-Dependency Boundaries**: PASS. The package is deterministic and has no external dependencies.
- **Runtime Enforcement Over Prompt Trust**: PASS. Safety rules are explicit table data and validator invariants, not prose or model behavior.
- **Parity and Traceability**: PASS. Same transition tables can be consumed by standalone and Dapr actor implementations; event dimensions encode epochs.
- **Research-First & Surgical Sizing**: PASS. Existing run/merge/node/worker handoff code and r42 workflow/backoff patterns were inspected. This slice is limited to protocol primitives.
- **Golden capability rule**: PASS. No HCL or golden capability is involved.
- **Scope red lines**: PASS. Production changes are limited to `internal/protocol`; no actor or worker production files are touched.

## Project Structure

### Documentation (this feature)

```text
specs/bugfix-handoff-01-protocol-table/
├── spec.md
├── plan.md
├── research.md
├── data-model.md
├── quickstart.md
├── contracts/
│   └── protocol.md
└── tasks.md
```

### Source Code

```text
internal/protocol/
├── handoff.go       # Domain constants and transition result/value types
├── table.go         # Complete immutable default tables and direct lookup entry points
├── validate.go      # Clone-safe static validation over supplied table copies
├── step_ctx.go      # Caller-deadline-decoupled step contexts and bounded backoff
└── handoff_test.go  # Mandatory Red-Green-Refactor tests
```

**Structure Decision**: A new single-purpose internal package keeps protocol rules independent from actor topology and transport while making the tables available to later slices.

## Complexity Tracking

No constitution violations or exceptions are required.
