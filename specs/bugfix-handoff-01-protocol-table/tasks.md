# Tasks: Unified Handoff Protocol Tables

**Input**: Design documents from `specs/bugfix-handoff-01-protocol-table/`

**Prerequisites**: `plan.md`, `spec.md`, `research.md`, `data-model.md`, `contracts/protocol.md`

**Tests**: Mandatory. Every story starts with failing tests and verifies the expected red state before production implementation.

## Format: `[ID] [P?] [Story] Description`

- **[P]**: Can run in parallel; only used for disjoint files.
- **[Story]**: User story identifier.
- Every implementation task includes an exact file path.

## Phase 1: Setup

- [X] T001 Create the protocol package and specification artifact directories under `internal/protocol/` and `specs/bugfix-handoff-01-protocol-table/`.
- [X] T002 Record research and frozen API decisions in `specs/bugfix-handoff-01-protocol-table/research.md` and `specs/bugfix-handoff-01-protocol-table/contracts/protocol.md`.

---

## Phase 2: Foundational (Blocking Prerequisites)

**Purpose**: Define the shared vocabulary and table container types needed by all stories.

- [X] T003 [P] Write `TestValidateAllTables` skeleton cases in `internal/protocol/handoff_test.go` that reference the planned shared types and expect undefined-symbol failure first.
- [X] T004 Implement constants and enum/result types in `internal/protocol/handoff.go`, covering `data-model.md` `HandoffBoundary.Value`, `AckVerdict.Value`, `OutboxState.Value`, `MergeTrackState.Value`, and `MergeEvent.Value`.
- [X] T005 Implement table key/container types, exhaustive default tables, direct lookups, and `DefaultTables` in `internal/protocol/table.go`, covering `data-model.md` `OutboxTransitionKey.Boundary`, `OutboxTransitionKey.CurrentState`, `OutboxTransitionKey.Verdict`, `MergeTransitionKey.CurrentState`, `MergeTransitionKey.Event`, `MergeTransitionKey.SameEpoch`, `Tables.Outbox`, and `Tables.Merge`.

**Checkpoint**: The package compiles and tests reach behavior assertions.

---

## Phase 3: User Story 1 - Merge Recovery and Ordering (Priority: P1) MVP

**Goal**: Recover deduplicated completed tickets, preserve terminal states, and deduct rework once.

**Independent Test**: Run the three merge protocol tests against the pure tables with no actor dependencies.

### Tests for User Story 1

- [X] T006 [US1] Add the failing `TestMergeProtocol_ReplayProductionContextCanceledScenario` in `internal/protocol/handoff_test.go`.
- [X] T007 [US1] Add the failing `TestMergeProtocol_LateEnqueueResponseNeverOverwritesReworkOrMerged` in `internal/protocol/handoff_test.go`.
- [X] T008 [US1] Add the failing `TestMergeProtocol_DuplicateReworkIncrementsCounterExactlyOnce` in `internal/protocol/handoff_test.go`.

### Implementation for User Story 1

- [X] T009 [US1] Encode every same-epoch and older-epoch merge rule in `internal/protocol/table.go`, covering `data-model.md` `MergeTransition.NextState`, `MergeTransition.Verdict`, `MergeTransition.RequestSourceAdvance`, `MergeTransition.AllowSourceDispatch`, and `MergeTransition.FailMergeNodeAndRun`.
- [X] T010 [US1] Add merge transition invariants from `data-model.md` `MergeTransition.IncrementReworkCount`, `MergeTransition.ClearNodeErrorMessage`, `MergeTransition.AdvanceTargetTipSHA`, and `MergeTransition.WakeReconcileImmediate` to `internal/protocol/validate.go`.

**Checkpoint**: Merge replay and ordering tests pass independently.

---

## Phase 4: User Story 2 - Outbox Settlement and Static Validation (Priority: P2)

**Goal**: Make outbox settlement deterministic and reject every damaged table copy.

**Independent Test**: Run `TestValidateAllTables` with valid defaults and all named corrupted clones.

### Tests for User Story 2

- [X] T011 [US2] Complete failing coverage, retry, stale/duplicate, duplicate-rework, and late-response corruption cases in `TestValidateAllTables` in `internal/protocol/handoff_test.go`.
- [X] T012 [US2] Add focused assertions for worker lease release and retry timer directives in `internal/protocol/handoff_test.go`.

### Implementation for User Story 2

- [X] T013 [US2] Encode all outbox boundary/state/verdict directives in `internal/protocol/table.go`, covering `data-model.md` `OutboxDirective.NextState`.
- [X] T014 [US2] Implement `ValidateAllTables` and `ValidateTables` with all five invariants in `internal/protocol/validate.go`.
- [X] T015 [US2] Encode outbox invariants from `data-model.md` `OutboxDirective.ClearOutboxItem`, `OutboxDirective.ReleaseWorkerLease`, `OutboxDirective.EnsureRetryTimer`, and `OutboxDirective.UnregisterTimer` in `internal/protocol/validate.go`.

**Checkpoint**: Default tables validate and every damaged clone is rejected.

---

## Phase 5: User Story 3 - Independent Step Timeout and Backoff (Priority: P3)

**Goal**: Isolate each outbound step deadline and provide deterministic bounded backoff.

**Independent Test**: Run the step-context decoupling and backoff tests without external dependencies.

### Tests for User Story 3

- [X] T016 [US3] Add the failing `TestStepContext_DecoupledFromCallerDeadline` in `internal/protocol/handoff_test.go`.
- [X] T017 [US3] Add a focused backoff sequence/edge-case test in `internal/protocol/handoff_test.go`.

### Implementation for User Story 3

- [X] T018 [US3] Implement `NewStepContext` and `NextBackoff` in `internal/protocol/step_ctx.go`.

**Checkpoint**: Step and backoff tests pass independently.

---

## Phase 6: Polish and Verification

- [X] T019 Review `internal/protocol/table.go` and `internal/protocol/validate.go` to ensure lookup paths contain direct map reads and no implicit transition branches.
- [X] T020 Run `gofmt -l .` and confirm empty output.
- [X] T021 Run `go vet ./...` and confirm zero findings.
- [X] T022 Run `go test ./internal/protocol/... -v -count=1` and confirm all tests pass.
- [X] T023 Run `go test ./internal/... ./cmd/... ./pkg/... -count=1` and confirm all selected packages pass.
- [X] T024 Verify `git diff --name-only -- internal/actor internal/worker` is empty and the pre-existing `specs/047-dynamic-worker-list-schema-and-runtime/tasks.md` plus untracked `examples/copilot-agy-self-host/copilot.auto.sofavars` were not modified by this slice.

## Dependencies & Execution Order

- Foundational T003-T005 block all user stories.
- US1 T006-T010 depends on the shared table container from T005.
- US2 T011-T015 depends on the shared table container from T005 and can be implemented after US1 to avoid simultaneous edits to the same files.
- US3 T016-T018 is file-disjoint from `table.go` and `validate.go`, but its test lives in the shared `handoff_test.go`, so execution is ordered after the merge/outbox tests.
- Polish T019-T024 depends on all user stories.

## Parallel Opportunities

- Documentation tasks can run independently.
- `internal/protocol/handoff.go` and `internal/protocol/step_ctx.go` are disjoint implementation files.
- Tests in `handoff_test.go`, `table.go`, and `validate.go` share sequencing constraints and are therefore executed sequentially.

## Implementation Strategy

1. Complete shared vocabulary and table containers.
2. Deliver US1 as the MVP fix for the production merge deadlock.
3. Add outbox settlement and full damaged-table validation.
4. Add independent step timing and backoff primitives.
5. Run all required gates and scope-preservation checks.
