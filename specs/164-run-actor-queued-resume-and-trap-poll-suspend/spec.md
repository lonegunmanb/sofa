# Spec — Slice 164: `ResumeRun` queued during `PAUSING`, resume reducer and `trap` poll suspension

Binding blueprint: `docs/stage10/164-run-actor-queued-resume-and-trap-poll-suspend.md`
Parent design: `docs/stage10/cooperative-pause-design.md` (D11, D12, D14, D15, §4)
Prerequisite: slice `163` (`PauseRun{Reason, GraceSeconds, Immediate}`, `PauseGraceDeadline`, `PausedAt`).

## 1. Goal

Make `Resume` race-free against a cooperative pause that is still draining:

- `ResumeRun` on a `PAUSING` run no longer half-resumes: it **queues** the resume
  (`ResumeQueued`) and answers `Queued: true`, leaving the grace deadline armed so a straggler is
  still force-terminated.
- The queued resume is applied by a **pure reducer** (`applyResumeReducerLocked`) that is shared with
  the immediate resume path, so both paths clear exactly the same state (pause flags, grace deadline,
  `PausedAt`, node/after-step resets, poll re-arm) in one atomic save.
- The queued resume is applied **only inside a `Reconcile` turn** — never inside an
  `OnNodeEvent` / `OnAfterStepResult` / `ReminderCall` callback stack, where the caller already holds
  the `NodeActor` turn lock.
- `PauseRun` cancels a queued resume (the operator clicked pause again).
- An `ARMED` polling `trap` (`probe` / `github_pr`) stops polling while the run is paused and is
  re-polled immediately on resume; the paused wall-clock window never counts towards its outer
  timeout.

## 2. Functional requirements

- **FR-1** `run.ResumeRunResp` gains `Queued bool `json:"queued,omitempty"`` (blueprint §3.1).
- **FR-2** `persistedRunState` gains `ResumeQueued bool `json:"resume_queued,omitempty"`` after
  `PausedAt`.
- **FR-3** `ResumeRun` on `Status == PAUSING` only queues: it saves `ResumeQueued = true`, keeps
  `PauseGraceDeadline` **untouched** (forced termination must stay possible while draining) and returns
  `Queued: true` with the current `PAUSING` status. No dispatch, no node RPC.
- **FR-4** `applyResumeReducerLocked(st *persistedRunState) (waitingWorkers []string)` is a pure
  state mutation (called with `a.mu` held, issues **no** RPC) that in one save:
  - clears `ManualPaused`, sets `Status = RUNNING`, clears `ErrorMessage`, `ResumeQueued`,
    `PauseGraceDeadline`, and clears `PausedAt` after the loop has used it;
  - resets every `QUEUED_SLOT` after step to `PENDING` (also clearing `NextSlotRetryAt` and the
    `DispatchInFlight`/`DispatchStartedAt` token — a queued step never dispatched, and a stale token
    would make `planAfterStepDispatchesLocked` skip the fresh attempt for the whole 30-minute grace)
    and every `RUNNING` after step to `PENDING` **unless** `afterDispatchStillInFlight(step, Clock())`
    — a still-running `action` keeps its single attempt because the after-result fence only knows
    `epoch` + step status, never an attempt token;
  - re-arms `ARMED` polling steps: `PollLastAt` zeroed, `TrapPollReminders[canon]` dropped (the
    re-registration path skips an identical due time, so the marker must be deleted), and, when
    `PausedAt` is set and the clock moved, **both** `ArmedAt` and `DeadlineAt` shifted by the paused
    duration (shifting only `ArmedAt` cancels out in `trapPollTimeout` and can even go negative);
  - keeps the pre-existing projection work: `PAUSED`/`FAILED` nodes back to `PENDING` with a cleared
    error, `worker` hosts in `WAITING_HUMAN` collected, `dynamic_worker`/`serialized_worker`
    aggregates refreshed.
- **FR-5** `ResumeRun` keeps its rejections (`DELETED`/`DELETING`/`SUCCEEDED` → conflict), then calls
  the reducer, sorts `waitingWorkers`, saves once, unlocks, and only then runs the RPC-bearing
  `wakeAnsweredWaitingWorkers` helper extracted from the old inline block.
- **FR-6** `Reconcile` applies a queued resume at the **top of its loop**, before the terminal/paused
  early return: reload + re-verify `PAUSED && ResumeQueued`, run the reducer, save, unlock,
  `wakeAnsweredWaitingWorkers`, reload the latest state, `syncOperatorAndEvents` (otherwise the run
  stays `PAUSED` in `/api/v1/runs` because the loop's own re-read no longer observes a transition), and
  re-`EnsureReconcileReminder` (the paused reminder teardown may have dropped it). Then it continues
  looping so the same pass plans the resumed run.
- **FR-7** The paused branch of `planReconcileActionsLocked` sets `a.reconcileWake = true` whenever
  `st.Status == PAUSED && st.ResumeQueued`, so a convergence observed inside the planner (this slice's
  natural settle and slice `165`'s grace-expiry settle) also leaves the loop for a resumed pass.
- **FR-8** `OnNodeEvent`'s `node.StatusPaused` branch reconciles when
  `!st.ManualPaused || (st.Status == PAUSED && st.ResumeQueued)`, and skips the transitional `PAUSED`
  broadcast when a queued resume is pending (async mode keeps `wakeReconcileAsync` only).
- **FR-9** The after-chain settle point (`after_chain.go`) skips the transitional `PAUSED` broadcast
  when a queued resume is pending; its existing wake (`wakeReconcileAsync("after_step")` in async mode,
  inline `Reconcile` in sync mode) is unconditional, so the queued resume is always applied.
- **FR-10** `PauseRun` clears `ResumeQueued` right after setting `ManualPaused`, and its post-RPC
  settle never broadcasts a transitional `PAUSED` while a concurrent resume is queued: it wakes the
  reconciler instead (`wakeReconcileAsync` in async mode, inline `Reconcile` in sync mode).
- **FR-11** `ReminderCall` handles polling reminders in a fixed two-step order: terminal / `DELETING` /
  (`PAUSED` and not a poll reminder) unregister first — `ManualPaused` must never block teardown — then
  a poll reminder that fires while `ManualPaused` / `PAUSING` / `PAUSED` returns without polling and
  **without** unregistering. Timer-type trap reminders keep their exact current behaviour.
- **FR-12** No changes to `hasInFlightExecution`, to the three `PAUSING → PAUSED` convergence guards, or
  to `internal/actor/{node,merge,registry}/**`, `contracts/actors/**`,
  `internal/actor/gen/{merge,registry}/**`, `verification/tla/**`, `wontonsched/**`.

## 3. Out of scope

- Reconcile resend + grace expiry + watchdog tick (`165`), REST/MCP/CLI/UI contracts (`166`/`167`).
- Any change to the `NodeActor` cooperative pause state machine (`162`) or to the harness-level
  `sofa_pause` tool (`160`).

## 4. Acceptance

`go run ./scripts/check-go-quality.go` passes (gofmt + `go vet ./...` + `go test ./... -count=1`),
including the new Tier 1 suite `internal/actor/run/pause_resume_queue_test.go` which pins every
blueprint §3.7 case (15 tests), and no pre-existing test is deleted or weakened.
