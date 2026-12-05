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
- [x] T003 Author `spec.md`, `plan.md`, `research.md`, `data-model.md`,
  `contracts/node-async-outbox.md`, `quickstart.md`, `tasks.md`
- [x] T004 Record the green baseline:
  `go test ./internal/protocol/... ./internal/actor/relay/... ./internal/actor/merge/... ./internal/actor/node/... -count=1`

## Phase 2: Additive API scaffolding (no behaviour change)

Scaffolding lands first so the later RED tests fail on *behaviour* rather than on missing
identifiers. It is purely additive and cannot change any existing path.

- [x] T005 Add `NodeOutboxMessageID`, `TryDispatchReq`, `TryDispatchResp` to `types.go`
- [x] T006 Add `Options.RelayPublisher relay.Publisher` (documented as the single async switch),
  the `NodeActor.relayPublisher` field, and the constructor assignment in `actor.go`
- [x] T007 Re-run the baseline suites and confirm still green

## Phase 3: `TrapAnswer` preservation (US1)

### Tests

- [x] T008 [US1] Append `blockEventDelivery` (deterministic "RunActor is retryable" hook) and
  `TestNodeActor_TrapAnswerPreservedBehindUnackedSucceededInDirectMode` to `node_test.go`: leave
  `(Epoch=1, SUCCEEDED)` unacked, answer two same-epoch `trap "human"` cards, assert
  `[SUCCEEDED, TrapAnswer#1, TrapAnswer#2]` with distinct `CardID`s and FIFO acknowledgement
- [x] T009 [US1] Run the new test and record the observed RED failure (see RED evidence R1)

### Implementation

- [x] T010 [US1] Rewrite `upsertPendingEventAck` with a dedicated `TrapAnswer` branch keyed by
  `(Epoch, TrapAnswer.CardID)` and a trap-preserving plain-status branch
- [x] T011 [US1] Rewrite `prunePendingIntermediateEventsBelowEpoch` to keep every `TrapAnswer` entry
- [x] T012 [US1] Add `removePendingEventAckByID`, route `flushPendingNodeEventAcks` through it, and
  delete the now-dead `removePendingEventAck` (grep-confirmed: no remaining callers)
- [x] T013 [US1] Re-run the Phase 3 test and confirm green

## Phase 4: Head-of-line async outbox and `AckOutbox` (US2)

### Tests

- [x] T014 [US2] Append the relay-mode rig (`recordingRelayPublisher`,
  `rig.newRelayModeActor`, `relayNodeInvoker`, `waitBusIdle`, `outboxIDsOf`, `indexOfString`,
  `raiseAndAnswerTrap`, `readLiveNodeState`) plus
  `TestNodeActor_AsyncOutboxHeadOfLineRelayAndExactMessageID`
- [x] T015 [US2] Run the new test and record the observed RED failure (see RED evidence R2)

### Implementation

- [x] T016 [US2] Add `publishPendingNodeEventsAsync` (clone head → `ensureEventAckReminder` →
  `OutboxEnvelope` → `PublishOutbox`, unregister the reminder when the outbox drains) and branch
  `deliverPendingNodeEvents` / `ReminderCall(DefaultEventAckReminderName)` on `relayPublisher != nil`
- [x] T017 [US2] Add `AckOutbox` (verdict table, exact-ID removal, empty-timer unregister, next-head
  relay)
- [x] T018 [US2] Re-run the Phase 4 test and confirm green

## Phase 5: Four wake paths + `TryDispatch` (US3)

### Tests

- [x] T019 [US3] Append `slowWorkerDispatcher` and
  `TestNodeActor_AllFourWakePathsReturnImmediatelyUnderSlowDispatcher` with a 300 ms-blocking
  `StartNode` and per-call `time.Since` latency assertions
- [x] T020 [US3] Run the new test and record the observed RED failure (see RED evidence R3)

### Implementation

- [x] T021 [US3] Add `wakeTryDispatchAsync` (slot-retry reminder + `PublishWake`) and `TryDispatch`
  (precondition `StatusQueuedSlot && !ManualPaused && Dispatch != nil`)
- [x] T022 [US3] Switch `StartOrResume`, `OnWorkerDead`, `SubmitDecision` (resume branch) and
  `EnqueueInterjection` (wake branch) to the async wake branch when `relayPublisher != nil`
- [x] T023 [US3] Re-run the Phase 5 test and confirm green

## Phase 6: Regression and gates (US4)

- [x] T024 [US4] Run `go test ./internal/actor/node/... -count=1 -run 'TestNodeActor'` and confirm
  every pre-existing test (including `TestNodeActor_DaprModePersistsAndSchedulesAckRelayWithoutCallingRunActor`
  and the outbox guards) passes unmodified
- [x] T025 [US4] Run `gofmt -l .`, `go vet ./...`, `go test ./internal/actor/node/... -count=1`,
  `go test ./... -count=1`
- [x] T026 Confirm `git status --porcelain` lists only the whitelist paths
- [x] T027 Record the RED evidence and the final gate outputs in this file and in the slice summary

## Phase 7: QC rework — QC-001 (`OUTBOX_LOAD_FAILURE_DROPS_RETRY`)

### Tests

- [x] T028 [US2] Append `TestNodeActor_AckRetryReminderSurvivesStateLoadFailure` plus the
  `memoryStateManager.setFailReads` toggle, `fakeReminderScheduler.unregisteredNames` and
  `readPersistedAcks` helpers: stage one durable trap-answer row, fail every state read, fire
  `ReminderCall(DefaultEventAckReminderName)`, and assert the ack reminder is **not** unregistered
  and the row stays durable
- [x] T029 [US2] Run the new test and record the observed RED failure (see RED evidence R4)

### Implementation

- [x] T030 [US2] Split the collapsed `err != nil || len(state.PendingEventAcks) == 0` branch in
  `publishPendingNodeEventsAsync`: a load error unlocks and returns **without** touching the
  reminder; only a successful read of an actually empty outbox unregisters it
- [x] T031 [US2] Re-run the Phase 7 test and the full node suite and confirm green
- [x] T032 [US2] Re-run all four verification gates

## RED evidence (observed, not assumed)

### R1 — `T008` / `TestNodeActor_TrapAnswerPreservedBehindUnackedSucceededInDirectMode`

Legacy (relay-less) mode, every `RunActor.OnNodeEvent` delivery retryable via `blockEventDelivery`:

```
Error: "[{run-node-trap-direct worker.trap.direct 1 SUCCEEDED ...}]" should have 3 item(s), but has 1
```

`PendingEventAcks` held only the unacked `SUCCEEDED` row: both `trap "human"` notifications were
dropped. Root cause confirmed by reading the code — trap notifications are published with
`Status = state.Status` (`RUNNING`) on the same epoch, so the legacy `(Epoch, Status)` merge rules
treated them as intermediate status events superseded by the pending terminal `SUCCEEDED`, and the
two answers then collapsed onto each other. This is P0-2.

### R2 — `T015` / `TestNodeActor_AsyncOutboxHeadOfLineRelayAndExactMessageID`

Compile-level RED, as expected for a brand-new public surface: the package failed to build with
`actor.TryDispatch undefined` (the test also needed `NodeOutboxMessageID` and the relay rig, which
did not exist yet). The test could not run at all until `AckOutbox` / `TryDispatch` / the relay rig
existed, so the behavioural assertions were unverifiable before Phase 4.

### R3 — `T020` / `TestNodeActor_AllFourWakePathsReturnImmediatelyUnderSlowDispatcher`

Same compile-level RED (`node.TryDispatchReq`, `(*NodeActor).TryDispatch` missing) before Phase 5.

### R3b — wrong assertion in the test itself, caught by the first green run

The first green run of `TestNodeActor_AllFourWakePathsReturnImmediatelyUnderSlowDispatcher` did not
compile: `EnqueueInterjectionResp.Status` is an `InterjectionStatus` (`PENDING`), not a
`NodeStatus`, so it can never be compared against `StatusQueuedSlot`. The assertion was replaced
with `assert.Greater(t, intResp.Epoch, uint64(0))` — the queued-slot outcome is already proven by
the subsequent `TryDispatch` advancing the node to `StatusRunning`. No production code changed for
this fix.

### R4 — `T029` / `TestNodeActor_AckRetryReminderSurvivesStateLoadFailure` (QC-001)

```
--- FAIL: TestNodeActor_AckRetryReminderSurvivesStateLoadFailure (0.00s)
    node_test.go:4796:
        	Error:      	[]string{"node-ack-retry"} should not contain "node-ack-retry"
        	Messages:   	a failed state read must never disarm the ack retry reminder
FAIL
```

Confirmed QC-001: `publishPendingNodeEventsAsync` collapsed the load-error and empty-outbox cases
into one branch that unconditionally called `unregisterEventAckReminder`. In async mode that reminder
is the only recurring driver of outbox delivery, so a transient read failure disarmed the sole retry
while the `PendingEventAcks` head stayed durable — the message was stranded until some unrelated
event happened to deliver it. The sibling helper `flushPendingNodeEventAcks` already had the correct
split (return on error, unregister only on a confirmed-empty read); the two now agree.

## Verification gates (observed)

```
$ gofmt -l .
# (no output)

$ go vet ./...
# (no output)

$ go test ./internal/actor/node/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/node	1.245s

$ go test ./... -count=1
ok  	github.com/lonegunmanb/sofa/internal/protocol	0.085s
ok  	github.com/lonegunmanb/sofa/internal/server	1.361s
ok  	github.com/lonegunmanb/sofa/internal/worker/runner	1.856s
... (all packages ok, exit 0)

$ go test ./internal/actor/node/... -count=1 -race -run 'TestNodeActor_(AckRetryReminder|TrapAnswer|AsyncOutbox|AllFourWakePaths|Outbox|DaprMode)'
ok  	github.com/lonegunmanb/sofa/internal/actor/node	2.305s
```

## Notes / deviations from the blueprint

- `Options` is declared in `actor.go` (not `types.go` as the blueprint states), so
  `Options.RelayPublisher` was added there; `types.go` only received the new exported helpers.
- `NodeActorID` does not exist in the codebase; the envelope sender identity falls back to
  `EncodeNodeActorID(head.RunID, head.NodeAddr)`.
- `NodeActor → RunActor.RegisterManagedBranch` decoupling is explicitly **out of scope** (slice
  `108b`); no upward RPC was added or removed here.
