# Tasks: Read-Only `sofa_qc_list_issues` Built-In Tool

**Input**: Design documents from `specs/fix-issue89-qc-list-issues-tool/`

## Phase 1: Specification & Red Tests

- [x] T001 Confirm current `WorkProtocolTools`, `QCProtocolTools`, `QCLedger`, watchdog, and WorkerRunner arbitration seams; record design in `spec.md` and `plan.md`.
- [x] T002 [US1] Add failing `nib/session` tests for default open filtering, `status: "all"`, invalid status rejection, empty ledger, `StripRepairHints` omission, and non-mutation guard.
- [x] T003 [US2] Add failing `nib/session` tests for Work/QC registration with and without a ledger and handler invocation through `RunWorkPhase`/`RunQCPhase`.
- [x] T004 [US3] Add failing `nib/session` tests for watchdog guidance mentioning `sofa_qc_list_issues` only when mounted.
- [x] T005 [US2/US3] Add failing `internal/worker/runner` tests proving Work sessions receive the live ledger, the QC rework prompt mentions the tool, and post-arbitration rework strips repair hints from `sofa_qc_list_issues`.

## Phase 2: Session Tool Implementation

- [x] T006 Add `ToolSofaQCListIssues`, schema, projection, status filtering, `StripRepairHints`, and snapshot-only handler in `nib/session/protocol_tools.go`.
- [x] T007 Register the tool conditionally in `WorkProtocolTools` and `QCProtocolTools`, add `WorkProtocolOptions.Ledger`/`StripRepairHints`, and wire `WorkSessionConfig` in `nib/session/runner.go`.
- [x] T008 Add `GateController.SetQCListIssuesAvailable` and conditional `sofa_qc_list_issues` no-change guidance in `nib/session/checkpoint_watchdog.go`.
- [x] T009 Run the `nib/session` tests and confirm all new tests pass without regressing existing tests.

## Phase 3: WorkerRunner Wiring

- [x] T010 Add `Ledger`/`StripRepairHints` to `workAttemptParams` and populate `WorkSessionConfig` from `runState.qcLedger` and `runState.stripRepairHints`.
- [x] T011 Set and clear `stripRepairHints` across arbitration proceed/resume and normal QC/negotiation/artifact/gatekeeper rework transitions.
- [x] T012 Mention `sofa_qc_list_issues` in `formatQCRevisePrompt`, `buildQCPrompt`, and (when a ledger exists) Work/QC runtime contract prompts.
- [x] T013 Run the `internal/worker/runner` tests and confirm all new tests pass without regressing existing tests.

## Phase 4: Verification & Summary

- [x] T014 Run `gofmt` on modified Go files.
- [x] T015 Run `go test -race ./nib/session/... ./internal/worker/runner/...`.
- [x] T016 Run `go run ./cmd/nibboundary ./nib/...` and `go run ./scripts/check-go-quality.go`.
- [x] T017 Review the diff for strict scope, mark tasks complete, and write `/.sofa/artifacts/summary.md`.

## Phase 5: QC Blocker Rework (QC-001 through QC-005)

- [x] T018 [QC-001] Assign `WorkSessionConfig`/`QCSessionConfig`/negotiation `Ledger` interfaces only when the concrete `*session.QCLedger` is non-nil; add runner no-QC and gatekeeper-only coverage proving the tool and watchdog hint are absent.
- [x] T019 [QC-002] Keep `stripRepairHints` in effect across artifact and gatekeeper validation retries, and reconstruct the post-arbitration stripping policy on epoch recovery without changing ordinary QC rework.
- [x] T020 [QC-003] Suppress withheld repair hints in the Work system prompt and recovered Work prompt projections without mutating the ledger.
- [x] T021 [QC-004] Suppress repair hints for arbitration-superseded history in `sofa_qc_list_issues` while preserving open/all filtering and normal QC hints; cover status `all` during fresh QC through the runner.
- [x] T022 [QC-005] Parse `sofa_qc_list_issues` arguments against the exact case-sensitive `status` key, rejecting explicit `null`, non-string values, unknown/mis-cased fields, and invalid enum values before reading the ledger.

## Dependencies & Execution Order

- T001 precedes T002–T005.
- T002–T005 must fail before T006–T013.
- T006–T008 precede T009; T010–T012 precede T013.
- T014–T017 run only after implementation is complete.
