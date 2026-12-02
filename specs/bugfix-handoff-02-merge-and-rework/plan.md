# Implementation Plan: Merge Actor to Run Actor Handoff Recovery

**Branch**: `bugfix-handoff-02-merge-and-rework` | **Date**: 2026-12-02 | **Spec**: [spec.md](./spec.md)

**Input**: Feature specification from `specs/bugfix-handoff-02-merge-and-rework/spec.md`

## Summary

Close the `MergeActor` to `RunActor` handoff by persisting terminal candidate notices until acknowledged, driving Run-side merge lifecycle changes through `internal/protocol`, and making conflict rework a two-phase operation that advances the source epoch before allowing redispatch. Preserve the newest target SHA under out-of-order delivery and keep failed versus canceled tickets behaviorally distinct.

## Technical Context

**Language/Version**: Go, using the repository's current toolchain

**Primary Dependencies**: Dapr Go SDK actors/reminders, existing sofa actor persistence, `internal/protocol`

**Storage**: Existing actor state managers and persisted JSON snapshots

**Testing**: Go unit tests with in-memory state managers; repository validation commands from the task

**Target Platform**: sofa control plane in in-memory and Dapr actor modes

**Project Type**: Go service with actor-based orchestration

**Performance Goals**: No synchronous multi-actor chain under worker report deadlines; retry cadence is five seconds and relay wake is ten milliseconds

**Constraints**: Preserve old snapshots; no ordinary NodeActor Outbox or WorkerDaemon delivery retry changes; one 30-second context per outbound step

**Scale/Scope**: MergeActor, RunActor merge tracking, NodeActor `AdvanceForRework`, and minimal notifier adapter adaptation

## Constitution Check

*GATE: Must pass before Phase 0 research. Re-check after Phase 1 design.*

- **Spec-first delivery**: PASS. The slice has an active specification, plan, data model, contracts, and ordered tasks.
- **Strict TDD**: PASS. All five mandatory regression tests are scheduled before implementation.
- **Pure core and explicit boundaries**: PASS. State-table decisions remain in `internal/protocol`; actor and Dapr boundaries remain transport adapters.
- **Runtime enforcement**: PASS. Epoch advancement, terminal acknowledgement, and idempotency are persisted state-machine rules rather than prompt behavior.
- **Parity and traceability**: PASS. In-memory and Dapr paths share persisted semantics; all outstanding notices are durable.
- **Research-first and surgical scope**: PASS. Source behavior was inspected and this plan excludes later slices.

Post-design re-check: PASS. No complexity exception is required.

## Project Structure

### Documentation

```text
specs/bugfix-handoff-02-merge-and-rework/
├── spec.md
├── plan.md
├── research.md
├── data-model.md
├── quickstart.md
├── contracts/
│   └── merge-run-handoff.md
└── tasks.md
```

### Source Code

```text
internal/actor/merge/
├── types.go
├── actor.go
└── merge_test.go

internal/actor/node/
├── types.go
├── actor.go
└── node_test.go

internal/actor/run/
├── types.go
├── run_actor.go
└── run_test.go
```

**Structure Decision**: Modify only the actor packages named by the frozen slice blueprint. The protocol package is already complete and remains the source of transition semantics.

## Phase 0 Research

See [research.md](./research.md). All implementation decisions are resolved.

## Phase 1 Design

- Persisted data and migration rules: [data-model.md](./data-model.md)
- Boundary behavior: [contracts/merge-run-handoff.md](./contracts/merge-run-handoff.md)
- Verification guide: [quickstart.md](./quickstart.md)

## Complexity Tracking

No constitution violations or complexity exceptions.
