# Implementation Plan: Node-to-Run Outbox and Relay Recovery

**Branch**: `bugfix-handoff-03-node-outbox-and-relay` | **Date**: 2026-12-02 | **Spec**: [spec.md](./spec.md)

**Input**: Feature specification from `specs/bugfix-handoff-03-node-outbox-and-relay/spec.md`

## Summary

Close the NodeActor to RunActor handoff by persisting node lifecycle events until RunActor returns a settling acknowledgement, applying the shared protocol outbox table, and using a persistent node acknowledgement reminder for retries. Make RunActor node-event handling idempotent at the `(epoch, status)` level so outbox retries cannot double-charge fallback budgets or repeat cascade side effects. In Dapr mode, detach downstream work through immediate actor reminders while using independent 30-second contexts for each outbound actor call.

## Technical Context

**Language/Version**: Go 1.27.3

**Primary Dependencies**: Dapr Go SDK actors/reminders, existing sofa actor state managers, `internal/protocol`

**Storage**: Existing persisted actor state snapshots

**Testing**: Go unit tests using in-memory state managers and fake actor controllers/schedulers

**Target Platform**: sofa control plane in in-memory and Dapr actor modes

**Project Type**: Actor-based Go service

**Performance Goals**: Immediate acknowledgement handoff uses a ten-millisecond relay reminder; pending outbox retry cadence is five seconds; each downstream actor step has an independent 30-second deadline

**Constraints**: Do not modify `internal/worker/daemon/*`; preserve existing snapshots and unrelated worktree changes; no commit or push in this worker execution

**Scale/Scope**: NodeActor outbox and reminder handling, RunActor node-event idempotency and relay scheduling, and notifier adapter/test adaptations

## Constitution Check

*GATE: Must pass before Phase 0 research. Re-check after Phase 1 design.*

- **Spec-first delivery**: PASS. This slice has an active specification, plan, research, data model, contract, quickstart, and ordered tasks before production edits.
- **Strict TDD**: PASS. The three mandatory regression tests precede model and actor implementation tasks.
- **Pure core and explicit boundaries**: PASS. Transition decisions come from `internal/protocol`; persistence and Dapr remain adapter concerns.
- **Runtime enforcement**: PASS. Epoch watermarks and persisted outbox entries enforce idempotency and fencing without prompt trust.
- **Parity and traceability**: PASS. Direct mode flushes synchronously; Dapr mode persists and schedules the same semantics through reminders.
- **Research-first and surgical scope**: PASS. Existing protocol and actor behavior were inspected; WorkerDaemon work is excluded.

Post-design re-check: PASS. No constitutional exception is required.

## Project Structure

### Documentation

```text
specs/bugfix-handoff-03-node-outbox-and-relay/
├── spec.md
├── plan.md
├── research.md
├── data-model.md
├── quickstart.md
├── checklists/requirements.md
├── contracts/node-run-outbox.md
└── tasks.md
```

### Source Code

```text
internal/actor/node/
├── types.go
├── actor.go
└── node_test.go

internal/actor/run/
├── run_actor.go
└── run_test.go
```

**Structure Decision**: Modify only the frozen slice files. `internal/protocol` is reused unchanged. `internal/worker/daemon/*` is explicitly out of scope.

## Phase 0 Research

See [research.md](./research.md). The transport decoding, outbox transition, reminder behavior, and idempotency design are resolved from current source.

## Phase 1 Design

- Persisted entities and validation rules: [data-model.md](./data-model.md)
- Node-to-Run boundary contract: [contracts/node-run-outbox.md](./contracts/node-run-outbox.md)
- Verification guide: [quickstart.md](./quickstart.md)

## Complexity Tracking

No constitution violations or complexity exceptions.
