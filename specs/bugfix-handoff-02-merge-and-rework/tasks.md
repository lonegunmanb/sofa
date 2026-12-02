# Tasks: Merge Actor to Run Actor Handoff Recovery

**Input**: Design documents from `specs/bugfix-handoff-02-merge-and-rework/`

**Prerequisites**: `plan.md`, `spec.md`, `research.md`, `data-model.md`, `contracts/merge-run-handoff.md`

**Tests**: Mandatory. Every implementation task follows a failing test task.

## Phase 1: Setup

- [x] T001 Confirm the prerequisite protocol tables are present in `internal/protocol/table.go`
- [x] T002 Confirm the active slice boundaries and existing actor interfaces in `internal/actor/merge`, `internal/actor/node`, and `internal/actor/run`

## Phase 2: Foundational TDD

- [x] T003 [US1] Add failing `TestRunActor_MergeEnqueueCanceledThenDeduplicatedCompletedSettlesSucceeded` in `internal/actor/run/run_test.go`
- [x] T004 [US2] Add failing `TestMergeActor_OutboxStopsRetryingOnStaleOrDeletedRun` in `internal/actor/merge/merge_test.go`
- [x] T005 [US3] Add failing `TestRunActor_MergeReworkDuplicateDeliveryAndFailedAdvanceNeverDoubleCountsOrDispatchesStaleEpoch` in `internal/actor/run/run_test.go`
- [x] T006 [US4] Add failing `TestRunActor_OutOfOrderMergeRecoveryPreservesLatestTargetSHA` in `internal/actor/run/run_test.go`
- [x] T007 [US5] Add failing `TestMergeActor_DeduplicatesFailedTicketButAllowsRetryAfterCancelled` in `internal/actor/merge/merge_test.go`
- [x] T008 Add a failing NodeActor expected-epoch idempotency test in `internal/actor/node/node_test.go`

## Phase 3: User Story 1 - Durable Merge Acknowledgement

**Goal**: Persist terminal notices and settle deduplicated completed tickets.

- [x] T009 [US1] Implement `PendingAcks`, cloning, acknowledgement DTO/classification, and retry reminder dispatch in `internal/actor/merge/types.go` and `internal/actor/merge/actor.go`
- [x] T010 [US1] Persist notices transactionally and add in-memory/Dapr delivery modes in `internal/actor/merge/actor.go`
- [x] T011 [US1] Implement the merge candidate ledger and completed-enqueue settlement in `internal/actor/run/types.go` and `internal/actor/run/run_actor.go`

## Phase 4: User Story 2 - Stale Acknowledgement Termination

**Goal**: Clear pending notices on stale/deleted acknowledgements.

- [x] T012 [US2] Drive acknowledgement removal through `LookupOutboxTransition` and unregister the reminder when empty in `internal/actor/merge/actor.go`
- [x] T013 [US2] Extend `ReminderCall` to flush `merge-ack-retry` in `internal/actor/merge/actor.go`

## Phase 5: User Story 3 - Idempotent Rework Advancement

**Goal**: Prevent duplicate rework charging and stale epoch dispatch.

- [x] T014 [US3] Add `ExpectedEpoch` and idempotent alignment in `internal/actor/node/types.go` and `internal/actor/node/actor.go`
- [x] T015 [US3] Add `MergeCandidateTrack`, `MergeCandidates`, and legacy mirror compatibility in `internal/actor/run/run_actor.go`
- [x] T016 [US3] Implement two-phase rework, quota handling, retry state, and exact epoch confirmation in `internal/actor/run/run_actor.go`
- [x] T017 [US3] Add residual rework-advancing reconciliation with independent 30-second step contexts in `internal/actor/run/run_actor.go`

## Phase 6: User Story 4 - Monotonic Merge Tip

**Goal**: Preserve the newest target SHA under out-of-order delivery.

- [x] T018 [US4] Resolve non-shared completions against the authoritative merge tip and clear stale errors in `internal/actor/run/run_actor.go`
- [x] T019 [US4] Prevent late terminal notices from regressing merged, failed, or advancing states in `internal/actor/run/run_actor.go`

## Phase 7: User Story 5 - Failed versus Canceled Tickets

**Goal**: Deduplicate hard failures while allowing retry after cancellation.

- [x] T020 [US5] Include `TicketStatusFailed` in terminal deduplication while excluding `TicketStatusCancelled` in `internal/actor/merge/actor.go`
- [x] T021 [US5] Consume canceled and failed enqueue responses through the protocol table in `internal/actor/run/run_actor.go`

## Phase 8: Cross-Cutting Completion

- [x] T022 Preserve in-flight merge completion during `PAUSING` and clear all cascade tracking fields in `internal/actor/run/run_actor.go`
- [x] T023 Add Dapr-mode ten-millisecond reconcile relay after merge notice persistence in `internal/actor/run/run_actor.go`
- [x] T024 Add independent 30-second step contexts to every Reconcile outbound call in `internal/actor/run/run_actor.go`
- [x] T025 Adapt all `RunMergeNotifier` implementations and test fakes to the acknowledgement contract
- [x] T026 Run `gofmt -l .`, `go vet ./...`, focused tests, and full package tests; refactor until green

## Dependencies & Execution Order

- T001-T002 block all work.
- T003-T008 block their corresponding implementation phases.
- T009-T010 precede T011.
- T012-T013 depend on T009.
- T014 can proceed independently after foundational tests.
- T015-T017 depend on T005.
- T018-T019 depend on T006.
- T020-T021 depend on T007.
- T022-T025 follow their relevant story implementations.
- T026 is the final gate.

## Implementation Strategy

Deliver User Story 1 first because it restores the production deadlock recovery path. Then close stale acknowledgement cleanup, implement exact-once rework advancement, add monotonic tip protection, and finish terminal failure/cancellation semantics. Final refactoring preserves the one-slice boundary.
