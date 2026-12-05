# Tasks: Actor Relay Envelope and Lock-Free Relay Bus Foundation

**Input**: Design documents from `specs/106-actor-relay-envelope-and-bus/`

**Prerequisites**: `plan.md`, `spec.md`, `research.md`, `data-model.md`,
`contracts/relay-bus.md`

**Tests**: Mandatory. Every implementation task follows a failing test task.

**Write scope**: `internal/protocol/handoff.go`, `internal/protocol/table.go`,
`internal/protocol/handoff_test.go`, `internal/actor/relay/bus.go`,
`internal/actor/relay/bus_test.go`, `specs/106-actor-relay-envelope-and-bus/**`.

## Phase 1: Setup

- [x] T001 Read `AGENTS.md` §2–§5, `.specify/memory/constitution.md`,
  `docs/stage7/106-actor-relay-envelope-and-bus.md`, and
  `docs/stage7/actor-async-messaging-and-lock-free-reads-design.md` §2.1–§2.5
- [x] T002 Read `internal/protocol/{handoff.go,table.go,validate.go,step_ctx.go,handoff_test.go}`
  and record the existing 3 boundaries, 12-row `BoundaryMergeToRun` block, and
  `validateOutboxTables` release-lease rule
- [x] T003 Author `spec.md`, `plan.md`, `research.md`, `data-model.md`, `quickstart.md`, and
  `contracts/relay-bus.md`

## Phase 2: Protocol envelope contract (US1, US2)

### Tests

- [x] T004 [US2] Add failing `TestRegistryToOwner_BoundaryMetadataAndCoverage` asserting the
  constant value, its presence in `allHandoffBoundaries`, the 12 unique
  `(state, verdict)` directives, and `ReleaseWorkerLease == false` in
  `internal/protocol/handoff_test.go`
- [x] T005 [US1] Add failing `TestRelayEnvelopes_StableJSONRoundTrip` asserting exact JSON field
  names and round-trip equality for `OutboxEnvelope`, `WakeEnvelope`, `AckOutboxReq`, and
  `AckOutboxResp` in `internal/protocol/handoff_test.go`
- [x] T006 [US1] Add failing `TestProtocolRelayTimeoutsAndTopics` asserting the 5s/2s bounds and
  both topic strings in `internal/protocol/handoff_test.go`
- [x] T007 Run `go test ./internal/protocol/... -count=1` and record the expected compile
  failures before production edits

### Implementation

- [x] T008 [US1] Add `DefaultFastActorRPCTimeout`, `DefaultRelayPublishTimeout`,
  `TopicActorBus`, `TopicActorWake` to `internal/protocol/handoff.go`
- [x] T009 [US1] Add `OutboxEnvelope`, `AckOutboxReq`, `AckOutboxResp`, `WakeEnvelope` with the
  `data-model.md` JSON tags to `internal/protocol/handoff.go`
- [x] T010 [US2] Add `BoundaryRegistryToOwner` additively to `internal/protocol/handoff.go`
  without reordering existing constants
- [x] T011 [US2] Append the boundary to `allHandoffBoundaries` and add its 12 rows mirroring
  `BoundaryMergeToRun` (all `outboxSettled(false)`; `outboxRetry` per state) in
  `internal/protocol/table.go`
- [x] T012 Run `go test ./internal/protocol/... -count=1` and confirm green plus
  `ValidateAllTables() == nil`

## Phase 3: Relay bus core (US1, US2, US3)

### Tests

- [x] T013 [US1] Add failing `TestDefaultClassifyVerdict` table covering invoke error,
  stale flag, `DELETED`, all seven poison-pill codes, duplicate, accepted, `ok`, `handled`,
  and the retryable default in `internal/actor/relay/bus_test.go`
- [x] T014 [US1] Add failing `TestRelayBus_OutboxRoundTripSettlesSenderOutbox` proving payload
  round-trip, target identity, and the `AckOutbox` settlement request
- [x] T015 [US2] Add failing `TestRelayBus_PoisonPillClearsWithoutRetry` and
  `TestRelayBus_StaleOrDeletedClearsWithoutRetry`
- [x] T016 [US2] Add failing `TestRelayBus_TransientFailureRetriesAfterRetryPeriod` using a
  injected fake retry timer and asserting no `AckOutbox` call
- [x] T017 [US1] Add failing `TestDaprRelayBus_PublishSurvivesCancelledCallerContext` asserting
  a 2s publisher-owned deadline and topic selection
- [x] T018 [US1] Add failing `TestDaprRelayBus_HandleOutboxEventAcknowledgesToDapr` asserting
  `(false, nil)` for accepted, poison-pill, and transient outcomes
- [x] T019 Run `go test ./internal/actor/relay/... -count=1` and record the expected compile
  failure

### Implementation

- [x] T020 [US1] Add `Publisher` (+ `RelayPublisher` alias), `ActorInvoker`,
  `VerdictClassifier`, `OutboxDispatcher` (+ `LocalOutboxDispatcher` alias), and `WakeHandler`
- [x] T021 [US2] Implement `DefaultClassifyVerdict` with the terminal-first priority order and
  the seven-code poison-pill set
- [x] T022 [US1] Implement `RelayBus` with `DispatchOutbox` (5s step context, table lookup,
  guarded `AckOutbox`, retry-period honoring) and `NewRelayBus` options
- [x] T023 [US1] Implement `DaprRelayBus` publish (`WithoutCancel` + 2s) and
  `common.TopicEventHandler` methods
- [x] T024 Run `go test ./internal/actor/relay/... -count=1` and confirm green

## Phase 4: Wake coalescing (US3)

### Tests

- [x] T025 [US3] Add failing
  `TestRelayBus_WakeUsesBusBaseContextNotCancelledCallerContext` asserting a 30s invocation
  deadline and completion after caller cancellation
- [x] T026 [US3] Add failing `TestRelayBus_WakeCoalescingSingleFlightAndOneRerun` (50
  concurrent wakes ⇒ at most 2 runs; a mid-flight wake ⇒ exactly 1 rerun) and
  `TestRelayBus_DifferentWakeTargetsRunConcurrently`
- [x] T027 [US3] Add failing `TestDaprRelayBus_HandleWakeEventDecodesEnvelope`
- [x] T027a [US3] Add failing `TestRelayBus_WakeBeforeSettlementIsHonouredNotLost`,
  `TestRelayBus_WakeInCompletionWindowIsNotLost` (wake injected via the unexported
  `afterWakeSettleCheck` seam between the rerun check and the slot release ⇒ exactly one extra
  run, never a dropped wake), and `TestRelayBus_WakeAfterSettlementStartsFreshRun`

### Implementation

- [x] T028 [US3] Implement wake coalescing in `RelayBus` with `baseCtx`/`Shutdown`, per-key
  `{running, rerun}`, and a 30s deadline per attempt
- [x] T029 [US3] Implement `DaprRelayBus.HandleWakeEvent` decoding via `e.Struct`
- [x] T029a [US3] Implement `settleWake`/`takeRerun`: consume a pending rerun, then re-read
  `state.rerun` under the same mutex that deletes the map entry, so a wake coalescing in the
  completion window is rerun rather than lost

## Phase 5: In-memory bus and turn lock (US4, US5)

### Tests

- [x] T030 [US5] Add failing `TestInMemoryBus_SlowTargetDoesNotHeadOfLineBlock`
- [x] T031 [US4] Add failing `TestInMemoryBus_WaitIdleAndClose` (deterministic drain, publish
  after close returns `ErrBusClosed`, nil invoker returns an error)
- [x] T032 [US4] Add failing `TestNewTurnLockedInvoker_SerializesSameActorAndAllowsDistinct`
  and `TestNewTurnLockedInvoker_HonorsContextCancellation`
- [x] T033 [US4] Add failing `TestInMemoryBus_CoalescesConcurrentWakes`

### Implementation

- [x] T034 [US5] Implement `InMemoryBus` worker pool (`DefaultInMemoryWorkers = 16`),
  `WaitIdle`, `Close`, `WithWorkers`, and error returns for nil invoker/closed bus
- [x] T035 [US4] Implement `turnLockedInvoker` with refcounted per-actor cap-1 channels and
  context-aware acquisition

## Phase 6: Verification

- [x] T036 Run `go test ./internal/protocol/... ./internal/actor/relay/... -count=1 -race`
- [x] T037 Run `gofmt -l internal/protocol internal/actor/relay` and `go vet ./...`
- [x] T038 Run `go test ./... -count=1` and confirm existing actor/server suites are untouched
- [x] T039 Confirm `go.mod`/`go.sum` are unchanged, `internal/protocol` has no Dapr imports, and
  exactly five Go files changed

## Phase 7: QC repair (round 2)

### Tests (Red first)

- [x] T040 [US3] Add failing `TestRelayBus_WakeDuringRerunStartsFreshCycle`: a wake delivered
  *during* the rerun must not extend the busy period — run 3 must start on a different slot
  pointer, exactly 3 runs occur, and no wake is lost at the handoff
- [x] T041 [US4] Add failing `TestInMemoryBus_PublishAdmissionIsDetachedAndBounded` (saturated
  queue with one blocked worker ⇒ `ErrPublishTimeout` under an injected bound; a pre-cancelled
  caller ctx still delivers) and `TestInMemoryBus_CloseUnblocksBlockedPublisher` (a publisher
  blocked on a full queue returns `ErrBusClosed` promptly and `Close` never hangs)
- [x] T042 [US1] Add failing `TestInMemoryBus_SenderTurnOutboxPublishAndAck`: publish from
  inside the held sender turn through `InMemoryBus` + `NewTurnLockedInvoker`, have the target
  call back into the sender, assert byte-identical payload, exactly one `AckOutbox` with
  `AckAccepted`, and an empty turn-lock map
- [x] T043 [US5] Rewrite `TestInMemoryBus_SlowTargetDoesNotHeadOfLineBlock` to signal on the
  fast message's `AckOutbox`, keep the slow target blocked across the measurement, warm up
  first, assert `< 20ms`, exactly one ack per message, and `slowReturned == false`
- [x] T044 [US3] Add failing `TestDaprRelayBus_WakeRerunUsesFreshBusContext`: two
  `HandleWakeEvent` deliveries, first subscription ctx cancelled, both attempts see
  `ctx.Err() == nil`, a deadline, and a fresh ~30s budget; exactly 2 invocations

### Implementation

- [x] T045 [US3] Bound each busy period: `wakeState.runs` + `wakeMaxRunsPerSlot = 2`; when the
  budget is spent and a wake is pending, `settleWake` atomically releases the slot and installs
  a fresh `*wakeState` (identity-guarded delete) so the pending wake continues on a new cycle
- [x] T046 [US4] Make `InMemoryBus` admission detached and bounded: drop `sendMu`, select on
  `{queue <- job, <-stop, <-admissionCtx.Done()}` with
  `context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)`; add
  `WithPublishTimeout` / `ErrPublishTimeout`; `Close` closes `stop` once (`sync.Once`) to
  unblock blocked admissions, drains `pending`, then closes `quit` and joins the workers

### Verification

- [x] T047 Run `go test ./internal/actor/relay/ -count=20 -race -run 'SlowTarget|SenderTurn|PublishAdmission|CloseUnblocks|WakeRerunUsesFresh|WakeDuringRerun'`
  (no flaky 20ms bound, no hangs)
- [x] T048 Run `go test ./... -count=1`, `go vet ./...`, `gofmt -l .` — all clean
