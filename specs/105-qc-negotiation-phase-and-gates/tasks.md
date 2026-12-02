# Tasks: QC Negotiation Phase and Hard Tool Gates

Legend: **RED** includes writing and running a failing test before the corresponding
production implementation.

## Phase 1 - Specification and Investigation

- [X] T001 Read `AGENTS.md`, the constitution, the frozen blueprint, current gate/ledger/runner code, and the `r42` repeated-session reference.
- [X] T002 Create the active `specs/105-qc-negotiation-phase-and-gates/` specification, plan, research, data model, contracts, checklist, and task list.

## Phase 2 - Foundational Protocol and Gates

- [X] T003 **RED** Add `internal/session/negotiation_test.go` for exact negotiation-mode denial text, host-tool allowlisting, strict response schemas, full blocker-set validation, atomic ledger entries, and turn completion.
- [X] T004 **GREEN** Add `HostToolNegotiation`, `NegotiationOnly`, and `SetNegotiationOnly` enforcement in `internal/session/gates.go`.
- [X] T005 **GREEN** Add `ToolSofaQCRespondReview`, `ToolSofaQCResolveDisputes`, schemas, handlers, and turn state to `internal/session/protocol_tools.go`.
- [X] T006 **RED** Add `internal/worker/runner/qc_negotiation_test.go` covering all six blueprint flow groups and prompt requirements.
- [X] T007 **GREEN** Add critical Worker/QC negotiation and Work-rework prompt sections in `internal/worker/runner/prompt_contract.go`.
- [X] T008 **GREEN** Add `RunWorkNegotiationTurn` and `RunQCNegotiationTurn` to `internal/session/runner.go`.

## Phase 3 - WorkerRunner State Machine

- [X] T009 [US2] **RED** Verify the scripted runner fails before negotiation wiring for all-accept, all-dispute/direct-pass, partial, exhaustion, and disabled paths.
- [X] T010 [US2] **GREEN** Persist ledger state, resume exact Worker/QC sessions, and implement the blueprint negotiation loop in `internal/worker/runner/worker_runner.go`.
- [X] T011 [US2] GREEN Implement direct-publish after full withdraw/downgrade and persisted `StatusFailed` after negotiation exhaustion.
- [X] T012 [US3] GREEN Preserve explicit `max_qc_negotiation_rounds = 0` direct-rework behavior.

## Phase 4 - Verification and Refactor

- [X] T013 Run targeted negotiation/severity/checkpoint tests and fix regressions.
- [X] T014 Run `gofmt -l .` and apply formatting until output is empty.
- [X] T015 Run `go vet ./...`.
- [X] T016 Run `go test ./internal/... ./cmd/... ./pkg/... -count=1`.
- [X] T017 Re-run the targeted verbose test command and record final results.
