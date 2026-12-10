# Plan — Slice 164: `ResumeRun` queued during `PAUSING`, resume reducer and `trap` poll suspension

Binding blueprint: `docs/stage10/164-run-actor-queued-resume-and-trap-poll-suspend.md`
Design source: `docs/stage10/cooperative-pause-design.md` (D11, D12, D14, D15, §4)

## 1. Touch list (blueprint §2)

| Op | Path | Change |
| :-: | :--- | :--- |
| Modify | `internal/actor/run/types.go` | `ResumeRunResp.Queued` |
| Modify | `internal/actor/run/run_actor.go` | `persistedRunState.ResumeQueued`; `ResumeRun` split into `applyResumeReducerLocked` + `wakeAnsweredWaitingWorkers` + queued branch; `PauseRun` clears/queued-settle; `Reconcile` loop-top queued-resume reducer; planner paused-branch `reconcileWake`; `OnNodeEvent` paused branch reconcile + broadcast skip; `ReminderCall` two-step polling suspension |
| Modify | `internal/actor/run/after_chain.go` | settle point: skip transitional `PAUSED` broadcast while a queued resume is pending (existing wake is unconditional already) |
| Create | `internal/actor/run/pause_resume_queue_test.go` | 15 Tier 1 tests (blueprint §3.7) |

Deliberately untouched: `internal/actor/{node,merge,registry}/**`, `internal/actor/run/after_chain_poll.go`
(`isTrapPollStep`, `afterDispatchStillInFlight`, `rearmTrapPollReminderLocked` already carry every
predicate this slice needs), `contracts/actors/**`, `verification/tla/**`, `wontonsched/**`.

## 2. Design

### 2.1 Queued resume state machine

```
RUNNING --PauseRun--> PAUSING --ResumeRun--> PAUSING + ResumeQueued
PAUSING + ResumeQueued --(node paused event | after-chain settle | planner settle | PauseRun settle)-->
        PAUSED  (never broadcast)  --wake-->  Reconcile loop top
Reconcile loop top: reload, re-verify PAUSED && ResumeQueued, reducer -> RUNNING (broadcast) -> continue planning
```

The queue flag is cleared by exactly two writers: the reducer (in the same save that sets `RUNNING`) and
`PauseRun` (operator pause cancels the queued resume). There is therefore no window in which a stale
`ResumeQueued` can resurrect a run.

### 2.2 Why the reducer and not `ResumeRun`

`OnNodeEvent`, `OnAfterStepResult` and `ReminderCall` may run on the caller's `NodeActor` turn; calling
`ResumeRun` there would issue Node RPCs back into the actor whose turn lock the caller holds. The queue
flag + `wakeReconcileAsync` in async mode keeps the callback stack RPC-free, and the reducer makes the
actual state transition happen on the `Reconcile` turn only.

### 2.3 Trap poll suspension

A polling `trap` is parked with an `ARMED` after step and a periodic reminder. While paused the reminder
keeps firing (Dapr owns its cadence) but must not poll; on resume the step re-arms immediately
(`PollLastAt` zeroed, marker dropped so the re-registration is not skipped) and the paused window is
excluded from the outer timeout by shifting `ArmedAt` **and** `DeadlineAt` together.

## 3. TDD order

1. **Red** — author `internal/actor/run/pause_resume_queue_test.go` with the 15 blueprint §3.7 tests; it
   fails to compile (`ResumeRunResp.Queued`, `resume_queued`) and the reminder/poll expectations fail.
2. **Green** — `types.go` → `persistedRunState` → `applyResumeReducerLocked` + `wakeAnsweredWaitingWorkers`
   + `ResumeRun` queued branch → `Reconcile` loop top → planner wake → `OnNodeEvent` → after-chain settle →
   `PauseRun` → `ReminderCall`.
3. **Refactor** — `gofmt`, `go vet`, keep the reducer RPC-free and the lock/unlock rhythm unchanged.

## 4. Verification

```
gofmt -l internal        # empty
go vet ./...
go test ./internal/actor/run/... -count=1
go test ./... -count=1
go run ./scripts/check-go-quality.go
```

Formal-verification red line: `git diff --name-only HEAD` must not touch `contracts/actors`,
`internal/actor/gen/{merge,registry}`, `verification/tla`, `wontonsched`.

## 5. Risks

- Double-apply: `ResumeQueued` is cleared in the same save that flips the run to `RUNNING`, and the
  `Reconcile` branch re-verifies both fields after re-locking, so a concurrent pass cannot apply twice.
- Lost broadcast: the `Reconcile` branch re-reads state and broadcasts `RUNNING` explicitly, because the
  loop's own `prevStatus` comparison would otherwise compare `RUNNING` with `RUNNING`.
- Lost reconcile reminder: the paused reminder teardown may unregister during the transitional window, so
  the branch re-`EnsureReconcileReminder`s like `ResumeRun` does.
- Timeout arithmetic: shifting only `ArmedAt` would make `trapPollTimeout` negative; the reducer shifts
  both timestamps and the test pins the shifted values.
