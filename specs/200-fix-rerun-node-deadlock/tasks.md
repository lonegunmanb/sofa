# Tasks: Non-Blocking Node Rerun

**Input**: Design documents from `/specs/200-fix-rerun-node-deadlock/`

**Prerequisites**: plan.md, spec.md, research.md, data-model.md, contracts/rerun-recovery.md

**Tests**: Mandatory TDD. Every story has failing tests before implementation.

## Phase 1: Setup

- [ ] T001 Verify the focused pre-change rerun and reset tests in `/home/runner/work/sofa/sofa/internal/actor/run/run_actor_test.go` and `/home/runner/work/sofa/sofa/internal/actor/node/node_test.go`

## Phase 2: Foundational

- [ ] T002 Add pending rerun cascade/action types to persisted state in `/home/runner/work/sofa/sofa/nib/actor/run/run_actor.go`, constrained by `data-model.md` → `Pending Rerun Cascade` and `Pending Rerun Action`
- [ ] T003 Add rerun-sequence fencing fields to reset input in `/home/runner/work/sofa/sofa/nib/actor/node/types.go`, constrained by `data-model.md` → `Pending Node Reset.accepted monotonic rerun sequence`

## Phase 3: User Story 1 - Non-blocking acceptance (Priority: P1)

**Goal**: A valid rerun request returns without waiting for Merge, Node, or Reconcile calls.

**Independent Test**: Configure an async RunActor whose reset controller blocks, call RerunNode, and prove it returns and emits a follow-up wake while no reset was invoked on that stack.

### Tests

- [ ] T004 [P] [US1] Add an async RerunNode non-blocking regression test in `/home/runner/work/sofa/sofa/internal/actor/run/run_actor_test.go`
- [ ] T005 [P] [US1] Add assertions that acceptance persists reopened state and pending action data in `/home/runner/work/sofa/sofa/internal/actor/run/run_actor_test.go`

### Implementation

- [ ] T006 [US1] Refactor RerunNode to persist recoverable cascade actions and return immediately in async mode in `/home/runner/work/sofa/sofa/nib/actor/run/run_actor.go`
- [ ] T007 [US1] Schedule a relay/reminder Reconcile wake after async acceptance in `/home/runner/work/sofa/sofa/nib/actor/run/run_actor.go`
- [ ] T008 [US1] Ensure direct-mode RerunNode behavior remains compatible in `/home/runner/work/sofa/sofa/nib/actor/run/run_actor.go`

## Phase 4: User Story 2 - Durable cold recovery (Priority: P1)

**Goal**: A cold-activated RunActor resumes pending rerun actions exactly once before normal reconciliation.

**Independent Test**: Recreate the actor over the same state manager and relay publisher, call Reconcile, and verify persisted actions drain with no duplicate NodeActor epoch advance.

### Tests

- [ ] T009 [P] [US2] Add a cold-reconstruction pending-rerun recovery test in `/home/runner/work/sofa/sofa/internal/actor/run/run_actor_test.go`
- [ ] T010 [P] [US2] Add a failed-reset retry and completed-reset checkpoint test in `/home/runner/work/sofa/sofa/internal/actor/run/run_actor_test.go`
- [ ] T011 [P] [US2] Add ResetForRerun sequence idempotency and legacy compatibility tests in `/home/runner/work/sofa/sofa/internal/actor/node/node_test.go`

### Implementation

- [ ] T012 [US2] Consume pending merge cancellations and node resets at the start of Reconcile in `/home/runner/work/sofa/sofa/nib/actor/run/run_actor.go`, applying `data-model.md` → `Pending Merge Cancellation` and `Pending Node Reset`
- [ ] T013 [US2] Persist successful action removal after every response and schedule retries for failures in `/home/runner/work/sofa/sofa/nib/actor/run/run_actor.go`
- [ ] T014 [US2] Fence ResetForRerun with rerun sequence and return a no-op current state for replay in `/home/runner/work/sofa/sofa/nib/actor/node/actor.go`
- [ ] T015 [US2] Preserve target-only reset intent and clear after-step mirrors on completed action replay in `/home/runner/work/sofa/sofa/nib/actor/run/run_actor.go`

## Phase 5: User Story 3 - Validation and safety parity (Priority: P2)

**Goal**: Invalid and protected reruns remain rejected without creating pending work.

**Independent Test**: Exercise invalid, missing-node, and external-merge reruns and verify state and wake output remain unchanged.

### Tests

- [ ] T016 [P] [US3] Add async validation/conflict no-wake tests in `/home/runner/work/sofa/sofa/internal/actor/run/run_actor_test.go`
- [ ] T017 [P] [US3] Verify existing serialized/dynamic/after-chain rerun cascade tests remain green via the focused RerunNode test selection in `/home/runner/work/sofa/sofa/internal/actor/run/`

### Implementation

- [ ] T018 [US3] Keep all plan and external-merge validation before pending cascade persistence in `/home/runner/work/sofa/sofa/nib/actor/run/run_actor.go`
- [ ] T019 [US3] Keep target reset reason, clear conversation, and downstream clear-base semantics unchanged in `/home/runner/work/sofa/sofa/nib/actor/run/run_actor.go`

## Phase 6: Polish and Verification

- [ ] T020 Run gofmt on changed Go files
- [ ] T021 Run affected package tests per `/home/runner/work/sofa/sofa/specs/200-fix-rerun-node-deadlock/quickstart.md`
- [ ] T022 Run `/home/runner/work/sofa/sofa/scripts/check-go-quality.go` and inspect scoped failures
- [ ] T023 Scan changed files for secrets and run CodeQL review

## Dependencies & Execution Order

- Phase 2 completes the persisted primitives required by all stories.
- US1 proves prompt acceptance and creates the pending durable work.
- US2 consumes that work across retries and cold reconstruction.
- US3 verifies no regression to validation and cascade safety.
- Red → green: T004/T005, T009-T011, and T016 precede implementation in their phase.

## Parallel Opportunities

- T004 and T005 can be authored together in one test file but should be separate test functions.
- NodeActor idempotency tests (T011) can proceed independently from RunActor recovery tests (T009/T010).
- Validation tests (T016) are independent of cold-recovery implementation tests after foundational types exist.

## Implementation Strategy

1. Deliver US1 first: durable non-blocking acceptance.
2. Add US2 replay/idempotency and prove cold activation.
3. Complete US3 safety parity and run focused quality gates.
