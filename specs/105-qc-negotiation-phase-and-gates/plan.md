# Implementation Plan: QC Negotiation Phase and Hard Tool Gates

**Branch**: `main` | **Date**: 2026-12-02 | **Spec**:
`specs/105-qc-negotiation-phase-and-gates/spec.md`

## Summary

Add a host-enforced Worker/QC negotiation phase between a `revise` verdict and Work
rework. The Worker evaluates every open blocker in a locked session; QC adjudicates only
disputed blockers in a read-only resumed session. Ledger history is the sole source of
truth, and the WorkerRunner owns round accounting, direct-pass, and failure semantics.

## Technical Context

**Language/Version**: Go (repository `go.mod`)

**Primary Dependencies**: Existing harness runtime, session gate controller, QCLedger,
WorkerRunner, provider retry policy; no new dependency

**Storage**: Existing epoch-fenced `QCLedgerSnapshot`

**Testing**: Go Tier 1 tests with scripted sessions; no new external daemons

**Target Platform**: Host/container parity through the existing SessionLauncher boundary

**Project Type**: Single Go backend repository

**Constraints**: Prompt text is advisory only; `PreToolUse` and `WrapHostTool` are the
physical security boundary. Explicit negotiation `0` must never be defaulted to `10`.

**Scale/Scope**: One worker node's post-QC negotiation state machine and two host tools.

## Constitution Check

| Principle | Gate | Evidence |
| --- | --- | --- |
| I - Spec-First | Spec and plan precede Go changes | this directory |
| II - TDD | New tests precede handlers and orchestration | `tasks.md` |
| III - Pure core | Gate, validation, and ledger logic stay deterministic | no new process/network code |
| IV - Runtime enforcement | Non-negotiation tools are denied in both hook layers | direct gate tests |
| V - Traceability | Every exchange is appended to persisted ledger history | scripted end-to-end tests |
| VI - Golden reuse | No HCL, variable, meta-attribute, or DAG code is added | file scope below |

Post-design re-check: **PASS**.

## Project Structure

### Documentation

```text
specs/105-qc-negotiation-phase-and-gates/
├── spec.md
├── plan.md
├── research.md
├── data-model.md
├── contracts/
├── quickstart.md
├── checklists/requirements.md
└── tasks.md
```

### Source Code

```text
internal/session/
├── gates.go
├── protocol_tools.go
├── runner.go
└── negotiation_test.go

internal/worker/runner/
├── prompt_contract.go
├── worker_runner.go
└── qc_negotiation_test.go
```

**Structure Decision**: Extend the existing Work/QC Session runner and WorkerRunner
pipeline. No new package or control-plane store is needed.

## Design Decisions

1. `GateControllerConfig.NegotiationOnly` plus `SetNegotiationOnly` exposes an explicit
   runtime lock. `PreToolUse` rejects all non-host calls before any other gate path.
2. Separate negotiation protocol constructors mount only the allowed host tool. The
   response handlers validate the full ID set before atomically updating the ledger.
3. `QCNegotiationTurnState` records accepted/disputed/upheld IDs for the runner without
   duplicating ledger state.
4. `RunWorkNegotiationTurn` and `RunQCNegotiationTurn` reuse `driveTurnLoop` with a
   negotiation-specific continuation prompt and `MaxProtocolAttempts`.
5. WorkerRunner stores the last Work/QC base session config and resumes the exact
   session IDs. Work negotiation uses the Work sandbox and mount layout; QC negotiation
   uses the read-only QC sandbox and same session store.
6. The review ledger history is appended to both negotiation prompts and the normal Work
   rework contract whenever open blockers exist.
7. A labeled outer Work/QC loop supports immediate publish after a fully resolved
   dispute set, while accepted blockers continue through the normal rework path.

## Complexity Tracking

No constitution violations. The state machine is intentionally kept in existing
`WorkerRunner` and session packages to preserve SessionLauncher/Dapr parity.
