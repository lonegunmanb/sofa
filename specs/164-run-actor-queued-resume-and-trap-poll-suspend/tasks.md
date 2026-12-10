# Tasks — Slice 164: `ResumeRun` queued during `PAUSING`, resume reducer and `trap` poll suspension

Red → Green → Refactor order. Tasks are ticked as they complete.

## Phase 1 — Red (failing tests first)

- [x] T1 Author `internal/actor/run/pause_resume_queue_test.go` with the 15 blueprint §3.7 tests
      (`DuringPausingIsQueued`, `QueuedResumeAppliesInReconcileAfterNodeHandIn`,
      `QueuedResumeNotAppliedInsideNodeEventCallback`, `QueuedResumeAppliesViaReconcileSettle`,
      `QueuedResumeAppliesViaAfterChainSettle`, `PauseRun_ClearsQueuedResume`,
      `WhenPausedStillResumesImmediately`, `ClearsDeadlineAndPausedAt`,
      `DoesNotRestartInFlightAfterAction`, `QueuedSlotAfterStepIsResetToPending`,
      `TrapPoll_ReminderSkippedWhilePausedAndNotUnregistered`,
      `TrapPoll_ReminderUnregisteredWhenRunTerminalOrDeleting`,
      `TrapPoll_ReconcileReminderStillUnregisteredWhenPaused`, `TrapPoll_ResumePollsImmediately`,
      `TrapPoll_PausedDurationNotCountedTowardsTimeout`) plus the local `pauseResumeQueueState` reader.
- [x] T2 Confirm Red: `go test ./internal/actor/run/ -run 'TestResumeRun|TestPauseRun_ClearsQueued|TestTrapPoll_'`
      fails for the expected reasons (`Queued` / `resume_queued` unknown, poll reminder not skipped).

## Phase 2 — Green (implementation)

- [x] T3 `types.go`: `ResumeRunResp.Queued` with the blueprint §3.1 comment.
- [x] T4 `run_actor.go`: `persistedRunState.ResumeQueued` after `PausedAt`.
- [x] T5 `run_actor.go`: `applyResumeReducerLocked` — pure reducer (no RPC) clearing pause flags /
      deadline / `PausedAt`, resetting `QUEUED_SLOT` steps, keeping in-flight `RUNNING` after steps,
      re-arming polling traps (`PollLastAt` zeroed, marker deleted, `ArmedAt`/`DeadlineAt` shifted) and
      keeping the projection work (PAUSED/FAILED → PENDING, `WAITING_HUMAN` collection, dynamic aggregates).
- [x] T6 `run_actor.go`: extract `wakeAnsweredWaitingWorkers` (the RPC-bearing answered-card probe) and
      rewrite `ResumeRun` around the reducer + queued branch (`Queued: true`, deadline untouched).
- [x] T7 `run_actor.go`: `Reconcile` loop-top queued-resume application (re-verify, reducer,
      `wakeAnsweredWaitingWorkers`, reload, `syncOperatorAndEvents`, `EnsureReconcileReminder`, continue).
- [x] T8 `run_actor.go`: planner paused branch fallback `a.reconcileWake = true` on `PAUSED && ResumeQueued`.
- [x] T9 `run_actor.go`: `OnNodeEvent` paused branch reconcile condition + transitional broadcast skip.
- [x] T10 `after_chain.go`: settle point skips the transitional `PAUSED` broadcast when a resume is queued.
- [x] T11 `run_actor.go`: `PauseRun` clears `ResumeQueued` and wakes instead of broadcasting when a
      concurrent resume is queued.
- [x] T12 `run_actor.go`: `ReminderCall` two-step polling suspension (unregister first, then skip polls).
- [x] T13 `go test ./internal/actor/run/ -count=1` → green.

## Phase 3 — Verification / Refactor

- [x] T14 `gofmt -w internal/actor/run` and `go vet ./...` clean.
- [x] T15 `go test ./... -count=1` green and `go run ./scripts/check-go-quality.go` passes.
- [x] T16 Forbidden-area diff audit (`contracts/actors`, `internal/actor/gen/{merge,registry}`,
      `verification/tla`, `wontonsched`) empty; write `/.sofa/artifacts/summary.md`.
