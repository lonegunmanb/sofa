# Implementation Plan: Non-Blocking Node Rerun

**Branch**: `copilot/bugfixrerun-node-hang-deadlock` | **Date**: 2026-12-13 | **Spec**: [spec.md](spec.md)

## Summary

Make node rerun intake a short durable reduction: validate and persist the cascade plus recoverable reset/cancel actions, return acceptance, and use the existing follow-up Reconcile wake for side effects. Reconcile consumes actions in order, checkpoints successful resets, and delays normal dispatch until the rerun cascade is complete.

## Technical Context

**Language/Version**: Go 1.25+
**Primary Dependencies**: Dapr Go Actor SDK, existing RelayPublisher/reminder wake path, actor state manager
**Storage**: Persisted RunActor state snapshot
**Testing**: Go unit tests with fake controllers and persisted-state cold reconstruction
**Target Platform**: Linux/macOS/Windows control-plane hosts with embedded Dapr
**Project Type**: Backend Actor orchestration bug fix
**Performance Goals**: Rerun intake performs no dependent Node, Merge, or Reconcile RPC after persistence
**Constraints**: Preserve cascade, conflict, target-intent, epoch fencing, and cold-restart semantics; no deadlocking re-entry
**Scale/Scope**: One RunActor rerun path plus the NodeActor reset idempotency fence

## Constitution Check

- **Spec-First Delivery**: PASS — the focused feature spec exists.
- **Strict TDD**: PASS — the plan requires a failing non-blocking/cold-recovery test before production edits.
- **Pure Core & Real-Dependency Boundaries**: PASS — existing Node/Merge/relay interfaces remain the side-effect boundary.
- **Runtime Enforcement**: PASS — reset replay is fenced by persisted expected execution epochs, not prompts.
- **Single/Distributed Parity**: PASS — synchronous direct mode is retained while distributed mode takes the durable wake path.
- **Surgical Scope**: PASS — one recovery defect, no unrelated subsystem expansion.

## Project Structure

### Documentation

```text
specs/200-fix-rerun-node-deadlock/
├── spec.md
├── plan.md
├── research.md
├── data-model.md
├── quickstart.md
├── contracts/
│   └── rerun-recovery.md
├── checklists/
│   └── requirements.md
└── tasks.md
```

### Source Code

```text
nib/actor/run/
├── run_actor.go
└── types.go

nib/actor/node/
├── actor.go
└── types.go

internal/actor/run/
└── run_actor_test.go

internal/actor/node/
└── node_test.go
```

**Structure Decision**: Reuse the existing RunActor/NodeActor implementation and test harness; no new package or service.

## Complexity Tracking

No constitution violations.
