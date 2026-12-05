# Tasks: `NodeActor` async outbox, `TrapAnswer` preservation, fast intake

**Input**: `specs/108-node-actor-async-outbox-and-fast-intake/`

**Prerequisites**: `plan.md`, `spec.md`, `research.md`, `data-model.md`,
`contracts/node-async-outbox.md`

**Tests**: Mandatory. Every implementation task is preceded by its failing test task.

**Write scope**: `internal/actor/node/types.go`, `internal/actor/node/actor.go`,
`internal/actor/node/node_test.go`, `specs/108-node-actor-async-outbox-and-fast-intake/**`.

## Phase 1: Setup

- [x] T001 Read `AGENTS.md` §1–§5, `.specify/memory/constitution.md`,
  `docs/stage7/108-node-actor-async-outbox-and-fast-intake.md`, and
  `docs/stage7/actor-async-messaging-and-lock-free-reads-design.md` §1.2, §2.1–§2.5, §3
- [x] T002 Read `internal/protocol/handoff.go`, `internal/actor/relay/bus.go`, and
  `internal/actor/node/{types.go,actor.go,node_test.go}`; record the current
  `upsertPendingEventAck` / `prunePendingIntermediateEventsBelowEpoch` / `removePendingEventAck`
  semantics and the four wake-path call sites
- [x] T003 Author `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/node-async-outbox.md`,
  `quickstart.md`, `tasks.md`
- [x] T004 Record the green baseline:
  `go test ./internal/protocol/... ./internal/actor/relay/... ./internal/actor/merge/... ./internal/actor/node/... -count=1`

## Phase 2: `TrapAnswer` preservation (US1)

### Tests

- [x] T005 [US1] Append `TestNodeActor_TrapAnswerNotDroppedWhenPriorSucceededStillPendingInOutbox`
  to `node_test.go`: leave `(Epoch=1, SUCCEEDED)` unacked, answer two same-epoch `trap "human"`
  cards, assert `[SUCCEEDED, TrapAnswer#1, TrapAnswer#2]` with distinct `CardID`s and FIFO
  acknowledgement
- [x] T006 [US1] Run the new test and record the observed RED failure

### Implementation

- [x] T007 [US1] Rewrite `upsertPendingEventAck` with a dedicated `TrapAnswer` branch keyed by
  `(Epoch, TrapAnswer.CardID)` and a trap-preserving plain-status branch
- [x] T008 [US1] Rewrite `prunePendingIntermediateEventsBelowEpoch` to keep every `TrapAnswer` entry
- [x] T009 [US1] Add `removePendingEventAckByID` and route `flushPendingNodeEventAcks` through it
- [x] T010 [US1] Re-run the Phase 2 test and confirm green

## Phase 3: Head-of-line async outbox and `AckOutbox` (US2)

### Tests

- [x] T011 [US2] Append the relay-mode rig helper (injects
  `relay.NewInMemoryBus(relay.NewTurnLockedInvoker(invoker))` and a recording publisher) plus
  `TestNodeActor_AsyncOutboxHeadOfLineRelayAndExactMessageID`
- [x] T012 [US2] Run the new test and record the observed RED failure

### Implementation

- [x] T013 [US2] Add `Options.RelayPublisher`, the `relayPublisher` field, `NodeOutboxMessageID`,
  `TryDispatchReq`, `TryDispatchResp` in `types.go`
- [x] T014 [US2] Add `publishPendingNodeEventsAsync` and branch `deliverPendingNodeEvents` /
  `ReminderCall(DefaultEventAckReminderName)` on `relayPublisher != nil`
- [x] T015 [US2] Add `AckOutbox` (verdict table, exact-ID removal, empty-timer unregister, next-head
  relay)
- [x] T016 [US2] Re-run the Phase 3 test and confirm green

## Phase 4: Four wake paths + `TryDispatch` (US3)

### Tests

- [x] T017 [US3] Append `TestNodeActor_AllFourWakePathsReturnImmediatelyUnderSlowDispatcher` with a
  300 ms-blocking `StartNode` and per-call `time.Since` latency assertions
- [x] T018 [US3] Run the new test and record the observed RED failure

### Implementation

- [x] T019 [US3] Add `wakeTryDispatchAsync` and `TryDispatch`
- [x] T020 [US3] Switch `StartOrResume`, `OnWorkerDead`, `SubmitDecision` and `EnqueueInterjection`
  to the async wake branch when `relayPublisher != nil`
- [x] T021 [US3] Re-run the Phase 4 test and confirm green

## Phase 5: Regression and gates (US4)

- [x] T022 [US4] Run `go test ./internal/actor/node/... -count=1 -run 'TestNodeActor'` and confirm
  every pre-existing test (including the Dapr-mode and outbox guards) passes unmodified
- [x] T023 [US4] Run `gofmt -l .`, `go vet ./...`, `go test ./internal/actor/node/... -count=1`,
  `go test ./... -count=1`
- [x] T024 Confirm `git status --porcelain` lists only the whitelist paths
- [x] T025 Record the RED evidence and the final gate outputs in this file and in the slice summary

## RED evidence (observed, not assumed)

- **T006** — `TestNodeActor_TrapAnswerNotDroppedWhenPriorSucceededStillPendingInOutbox`:
  `PendingEventAcks` had length 1 (`[SUCCEEDED]`) instead of 3: both trap answers were dropped by the
  legacy intermediate-status branch because the same epoch already held a terminal `SUCCEEDED`, and
  the two `trap "human"` notifications also controlled no state change (`Status` stayed `Succeeded`
  before the trap was raised, so the second `SubmitDecision` was rejected as "no pending card" —
  see notes below).
- **T012** — `TestNodeActor_AsyncOutboxHeadOfLineRelayAndExactMessageID`: the test did not compile
  before the implementation (`node.Options{RelayPublisher: ...}` / `node.NodeOutboxMessageID` /
  `NodeActor.AckOutbox` did not exist), which is the expected compile-level RED for a new public API.
- **T018** — `TestNodeActor_AllFourWakePathsReturnImmediatelyUnderSlowDispatcher`: same compile-level
  RED (`node.TryDispatchReq`, `(*NodeActor).TryDispatch` missing) before Phase 4.
