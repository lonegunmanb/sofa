# Tasks: Worker Delivery Acknowledgement and Lease Protection

**Input**: Design documents from `specs/bugfix-handoff-04-worker-delivery-ack/`

**Prerequisites**: `plan.md`, `spec.md`, `research.md`, `data-model.md`, `contracts/worker-delivery-ack.md`

**Tests**: Mandatory. Every production implementation task follows the failing regression tests.

## Phase 1: Setup

- [x] T001 Confirm protocol APIs, daemon lifecycle, reporter interfaces, and existing test harnesses in `internal/protocol/`, `internal/worker/daemon/daemon.go`, and `internal/worker/daemon/daemon_test.go`
- [x] T002 Confirm exclusive slice scope and preserve `specs/047-dynamic-worker-list-schema-and-runtime/tasks.md`, the untracked `.sofavars` file, and all actor/protocol sources

## Phase 2: Foundational TDD

- [x] T003 [US1] Add failing `TestWorkerDaemon_NodeOutcomeRetriesUntilAckBeforeReleasingSlot` in `internal/worker/daemon/delivery_ack_test.go`
- [x] T004 [US2] Add failing `TestWorkerDaemon_MergeOutcomeRetriesUntilAckBeforeReleasingSlot` in `internal/worker/daemon/delivery_ack_test.go`
- [x] T005 [US3] Add failing `TestWorkerDaemon_OutcomeRetryAbortsImmediatelyOnGenerationFence` in `internal/worker/daemon/delivery_ack_test.go`
- [x] T006 [US4] Add failing `TestWorkerDaemon_OutcomeRetryRespectsDaemonShutdown` in `internal/worker/daemon/delivery_ack_test.go`
- [x] T007 Run the four named tests with `go test -v ./internal/worker/daemon/... -run <names> -count=1` and record the expected red result before production edits

## Phase 3: User Story 1 - Node Outcome Retry

**Goal**: Keep a node result and slot lease pending until acknowledgement.

**Independent Test**: Three retryable failures followed by success produce one release after the fourth report.

### Implementation

- [x] T008 [US1] Add normalized `Options.OutcomeReportTimeout`, `Options.OutcomeRetryInitialBackoff`, and `Options.OutcomeRetryMaxBackoff` fields from `data-model.md` `DeliveryRetryPolicy.OutcomeReportTimeout`, `DeliveryRetryPolicy.OutcomeRetryInitialBackoff`, and `DeliveryRetryPolicy.OutcomeRetryMaxBackoff` in `internal/worker/daemon/daemon.go`
- [x] T009 [US1] Add daemon-owned stop signaling and generation-change wake-up primitives in `internal/worker/daemon/daemon.go`
- [x] T010 [US1] Implement `deliverWithAckRetry` with per-attempt `protocol.NewStepContext`, verdict mapping, protocol lookup, and `protocol.NextBackoff` retry in `internal/worker/daemon/daemon.go`
- [x] T011 [US1] Route `runNodeTask` `ReportNodeOutcome` through `deliverWithAckRetry` and release only after settlement in `internal/worker/daemon/daemon.go`

## Phase 4: User Story 2 - Merge Outcome Retry

**Goal**: Give merge outcomes the same acknowledgement and lease protection.

**Independent Test**: Two retryable failures followed by success produce one release after the third merge report.

### Implementation

- [x] T012 [US2] Route `runMergeTask` `ReportCandidateResult` through the shared helper and release only after settlement in `internal/worker/daemon/daemon.go`

## Phase 5: User Story 3 - Generation Fence Safety

**Goal**: Abort stale delivery immediately without touching the old lease.

**Independent Test**: Heartbeat fencing during a retry produces no further report and zero releases.

### Implementation

- [x] T013 [US3] Close and replace the generation-change wake channel on self-fence and stop transitions in `internal/worker/daemon/daemon.go`
- [x] T014 [US3] Recheck generation before every attempt and interrupt backoff select on generation change without releasing the lease in `internal/worker/daemon/daemon.go`

## Phase 6: User Story 4 - Shutdown Responsiveness

**Goal**: Interrupt pending delivery retry immediately when the daemon stops.

**Independent Test**: `Stop` returns promptly while a merge report keeps failing, and no task remains active.

### Implementation

- [x] T015 [US4] Cancel `stopCtxOrBackground` from `WorkerDaemon.Stop` and interrupt backoff select on shutdown in `internal/worker/daemon/daemon.go`
- [x] T016 [US4] Ensure task and live-slot defer cleanup runs after shutdown without sending another stale report or release in `internal/worker/daemon/daemon.go`

## Phase 7: Cross-Cutting Completion

- [x] T017 Adapt any affected existing worker daemon tests and formatting while preserving current abort, cleanup, and self-fence behavior in `internal/worker/daemon/daemon.go` and `internal/worker/daemon/delivery_ack_test.go`
- [x] T018 Run the four mandatory tests through Red, Green, and Refactor checkpoints until all pass in `internal/worker/daemon/delivery_ack_test.go`
- [x] T019 Run `gofmt -l .`, `go vet ./...`, `go test -v ./internal/worker/daemon/... -count=1`, and `go test ./internal/... ./cmd/... ./pkg/... -count=1`
- [x] T020 Verify changed paths are confined to `specs/bugfix-handoff-04-worker-delivery-ack/` and `internal/worker/daemon/`, with unrelated worktree changes untouched

## Dependencies & Execution Order

- T001-T002 block all work.
- T003-T007 block every production implementation task.
- T008-T011 establish the shared helper and node path.
- T012 reuses the helper for merge delivery.
- T013-T014 harden generation fencing.
- T015-T016 harden shutdown.
- T017-T020 are final refactor and repository gates.

## Parallel Opportunities

- The four regression tests target one new file and are authored sequentially to avoid same-file conflicts.
- Production tasks all target `daemon.go` and are therefore sequential.

## Implementation Strategy

Deliver the failing node and merge regressions first. Implement the common helper and node entry point next, immediately reuse it for merge, then complete safety exits for fencing and shutdown. Finish with the full worker daemon and repository validation gates.
