# Tasks: Node-to-Run Outbox and Relay Recovery

**Input**: Design documents from `specs/bugfix-handoff-03-node-outbox-and-relay/`

**Prerequisites**: `plan.md`, `spec.md`, `research.md`, `data-model.md`, `contracts/node-run-outbox.md`

**Tests**: Mandatory. Every implementation task follows a failing test task.

## Phase 1: Setup

- [x] T001 Confirm the prerequisite protocol outbox table and actor boundaries in `internal/protocol/table.go`, `internal/actor/node/actor.go`, and `internal/actor/run/run_actor.go`
- [x] T002 Confirm the slice excludes `internal/worker/daemon/*` and preserves unrelated worktree changes

## Phase 2: Foundational TDD

- [x] T003 [US1] Add failing `TestNodeActor_OutboxRetriesNotifyNodeEventUntilRunActorAcks` with two retryable failures, one accepted acknowledgement, reminder verification, and eventual Run success in `internal/actor/node/node_test.go`
- [x] T004 [US2] Add failing `TestNodeActor_OutboxClearsImmediatelyOnStaleEpochOrDeletedRun` for stale and not-found verdicts in `internal/actor/node/node_test.go`
- [x] T005 [US3] Add failing `TestRunActor_DuplicateFallbackNodeEventNeverDoubleCountsOrDoubleResets` for three identical fallback notices in `internal/actor/run/run_test.go`
- [x] T006 Run only the three new tests in `internal/actor/node/node_test.go` and `internal/actor/run/run_test.go` and record the expected failures before production edits

## Phase 3: User Story 1 - Durable Node Event Retry

**Goal**: Persist and retry node events until RunActor acknowledges them.

**Independent Test**: Two retryable failures followed by acceptance clear the outbox and reminder and allow the Run to settle.

### Tests

- [x] T007 [US1] Extend the T003 fake notifier doubles to return scripted acknowledgement verdicts and expose pending-event/reminder assertions in `internal/actor/node/node_test.go`

### Implementation

- [x] T008 [US1] Add `DefaultEventAckReminderName` and change `RunNotifier.NotifyNodeEvent` to return `protocol.AckVerdict` in `internal/actor/node/types.go`
- [x] T009 [US1] Add ordered `persistedNodeState.PendingEventAcks` with clone, `(Epoch, Status)` deduplication, terminal-event replacement, and epoch-advance cleanup rules from `data-model.md` `PendingEventAcks` in `internal/actor/node/actor.go`
- [x] T010 [US1] Decode the RunActor node-event acknowledgement and transport errors into `protocol.AckVerdict` in `daprRunNotifier.NotifyNodeEvent` in `internal/actor/node/actor.go`
- [x] T011 [US1] Persist generated node events, drive acknowledgement removal through `protocol.LookupOutboxTransition(protocol.BoundaryNodeToRun, protocol.OutboxPendingAck, verdict)`, and register/unregister `node-ack-retry` in `internal/actor/node/actor.go`
- [x] T012 [US1] Flush pending events from `NodeActor.ReminderCall` with one `protocol.NewStepContext(..., 30*time.Second)` per hop in `internal/actor/node/actor.go`
- [x] T013 [US1] Implement direct-mode synchronous flush and Dapr-mode ten-millisecond detach for all node-event-producing paths in `internal/actor/node/actor.go`

## Phase 4: User Story 2 - Stale and Deleted Event Retirement

**Goal**: Clear pending node events immediately for fenced or deleted Runs.

### Tests

- [x] T014 [US2] Assert stale epoch, `NOT_FOUND`, and `DELETED` responses clear the matching pending event and unregister the reminder in `internal/actor/node/node_test.go`

### Implementation

- [x] T015 [US2] Map stale/deleted response fields to `protocol.AckStaleOrDeleted` and persist immediate outbox removal in `internal/actor/node/actor.go`

## Phase 5: User Story 3 - Idempotent Run Node Events

**Goal**: Prevent duplicate fallback accounting and repeated cascade side effects.

### Tests

- [x] T016 [US3] Extend `internal/actor/run/run_test.go` with assertions for one fallback count, one source advancement, and three accepted responses

### Implementation

- [x] T017 [US3] Add `LastAckedEventEpoch`, `LastAckedEventStatus`, and `FallbackAdvancing` using `data-model.md` `LastAckedEventEpoch`, `LastAckedEventStatus`, and `FallbackAdvancing` in `internal/actor/run/run_actor.go`
- [x] T018 [US3] Detect duplicate `(Epoch, Status)` node events and bypass fallback increments and downstream reset/cancel side effects in `internal/actor/run/run_actor.go`
- [x] T019 [US3] Persist and clear fallback advancement protection and idempotently retry only incomplete `AdvanceForRework` with `ExpectedEpoch` in `internal/actor/run/run_actor.go`

## Phase 6: User Story 4 - Dapr Relay Detach

**Goal**: Return acknowledgement before downstream reconciliation in Dapr mode.

### Tests

- [x] T020 [US4] Add `TestNodeActor_DaprModePersistsAndSchedulesAckRelayWithoutCallingRunActor`, `TestRunActor_DaprModeRelaysReconcileAfterNodeEventPersistence`, and `TestRunActor_DaprFallbackRelayPersistsAdvanceAndResets` in `internal/actor/node/node_test.go` and `internal/actor/run/run_test.go`

### Implementation

- [x] T021 [US4] Schedule `node-ack-retry` with due `10ms` and period `5s` before returning from Dapr-mode node-event paths in `internal/actor/node/actor.go`
- [x] T022 [US4] Schedule RunActor reconciliation after persistence with due `10ms` and configured interval when Dapr mode requires reconciliation in `internal/actor/run/run_actor.go`
- [x] T023 [US4] Use `protocol.NewStepContext(..., 30s)` for all affected out-of-lock `NodeController` and `MergeController` calls in `internal/actor/run/run_actor.go`

## Phase 7: Cross-Cutting Completion

- [x] T024 Adapt every `RunNotifier` implementation and test fake to the acknowledgement verdict contract in `internal/actor/node/actor.go`, `internal/actor/node/node_test.go`, and `internal/actor/node/node_integration_test.go`
- [x] T025 Run the three mandatory tests in `internal/actor/node/node_test.go` and `internal/actor/run/run_test.go` and refactor while keeping them green
- [x] T026 Run repository-root `gofmt -l .`, `go vet ./...`, focused node/run/protocol tests, and full `internal`, `cmd`, and `pkg` tests from `D:\project\sofa`
- [x] T027 Verify only slice artifacts and allowed source/test files changed under `specs/bugfix-handoff-03-node-outbox-and-relay/`, `internal/actor/node/`, and `internal/actor/run/`; do not modify `specs/047-dynamic-worker-list-schema-and-runtime/tasks.md`, the untracked `.sofavars`, or `internal/worker/daemon/*`

## Dependencies & Execution Order

- T001-T002 block all work.
- T003-T006 block production implementation.
- T007-T013 implement durable retry and block stale settlement verification.
- T014-T015 depend on T008-T012.
- T016-T019 can proceed after T005 but remain within the same RunActor file.
- T020-T023 depend on the NodeActor outbox and RunActor watermark.
- T024-T027 are final gates.

## Parallel Opportunities

- The mandatory regression tests for NodeActor and RunActor target different files and may be authored in parallel.
- Research and contract review are complete; no parallel implementation is safe within the same actor files.

## Implementation Strategy

Deliver durable retry first because it restores liveness. Add stale/deleted retirement next. Implement RunActor event watermarks before enabling repeated fallback delivery in tests. Finish with Dapr relay scheduling and the full repository gates.
