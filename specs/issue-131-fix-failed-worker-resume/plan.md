# Plan — Issue #131 Fix FAILED Worker Resume

## Root Cause & Fix Design

1. **Fresh generation for FAILED nodes** (`internal/actor/run/run_actor.go`, `resumeNodeRecord`):
   split `StatusFailed` from `StatusPaused`. A failed node's nib task is terminal, so bump
   its deterministic generation via `bumpNibTaskGenerationIfOwned(rec)` (which clears
   `TaskID`, increments `Generation`, resets `ControlVersion`, and clears terminal/decision
   markers while preserving work branch/checkpoint fields) before resetting to `PENDING` and
   clearing `ErrorMessage`. `PAUSED` nodes keep their exact identity for `ResumeTask`.

2. **Self-heal unexpected terminal resume rejection** (`internal/actor/run/run_actor.go`,
   `resumeOneNibTask`; `internal/actor/run/nib_task_bridge.go`, `isNibResumeNotResumable`):
   recognize nib HTTP 409 `RESUME_REJECTED` with message "task is not resumable" and treat
   it like a missing task — call `invalidateMissingNibTask`, which advances generation and
   lets `Reconcile` submit a fresh task instead of returning 500.

3. **Convergence even on transient wake error** (`internal/actor/run/run_actor.go`, `ResumeRun`):
   capture the `wakeAnsweredWaitingWorkers` error, always reload state, sync operator/events,
   ensure the reconcile reminder, and call `Reconcile(ctx, &ReconcileReq{Reason: "resume"})`.
   The wake error is then surfaced (preserving the existing lost-reply contract), joined with
   any reconcile error if both failed. Because reconcile already converged the workers,
   retrying resume is idempotent and no FAILED worker is left stranded.

4. **Message path contract**: no production change required. `handlePostBoardMessage`
   forwards to `daprBackend.EnqueueInterjection` (NodeActor). `RunActor.WakeFailedNode`
   already calls `advanceNibGenerationOnWake`, which bumps the nib generation for a woken
   failed node, matching the fresh-generation contract.

## Old-Path Parity Table

| Existing Invariant | Production Caller / Location | Regression Coverage |
| --- | --- | --- |
| PAUSED node resume keeps exact nib TaskID/Generation and uses `ResumeTask` (not fresh Submit) | `resumeNodeRecord` `StatusPaused` branch (`internal/actor/run/run_actor.go:8186`), `nibResumeRequestForNode` | `TestQC213bQueuedDispatchStaysActiveAcrossReconcileAndPublicPauseResume`, `TestQC213bAnsweredDecisionPausedThenResumedKeepsExactKey`, `TestIssue131ResumeNodeRecordBumpsFailedGenerationOnly` |
| Answered WAITING_HUMAN decision resume keeps exact TaskID/DecisionID/ControlVersion | `resumeNodeRecord` WAITING_HUMAN branch, `wakeAnsweredWaitingWorkers` (`internal/actor/run/run_actor.go:8195`) | `TestQC213bDecisionPendingThenAnsweredFence` |
| Force-pause cancel remains terminal and resumes with a fresh generation | `resumeOneNibTask` / `reconcile` cancel handling | `TestQC213bForcePauseCancelIsTerminalAndResumeSubmitsNewGeneration`, `TestQC213bGraceExpiredForceCancelAndFreshGenerationResume` |
| Resume writeback CAS preserves superseding state | `recordNibTaskResumedOutcome` / `invalidateMissingNibTask` | `TestQC213bResumeWritebackCASPreservesSupersedingState` |
| Resume/control save errors still propagate | `resumeOneNibTask` / save path in `ResumeRun` | `TestQC213bResumeAndControlSaveErrorsPropagate` |
| Fresh generation dispatch preserves node checkpoint/work branch state | `bumpNibTaskGenerationIfOwned` / `advanceNibTaskGenerationForRework` (`internal/actor/run/nib_terminal_ack.go`) | `TestIssue131ResumeNodeRecordBumpsFailedGenerationOnly`, `TestIssue131ResumeFailedWorkerWithTerminalNibTask` |
| SUCCEEDED sibling nodes are untouched by failed-worker resume | `applyResumeReducerLocked` only rewinds Paused/Failed/WaitingHuman records | `TestIssue131ResumeFailedWorkerWithTerminalNibTask`, `TestIssue131ResumeFailedWorkerAPI` |
| `POST /runs/{id}/resume` surfaces backend error as HTTP 500 only when backend fails; success is HTTP 200 | `handleResumeRun` (`internal/server/handlers.go:1147`) | `TestIssue131ResumeFailedWorkerAPI`, `TestResumeRun_QueuedFlagPassedThrough` |
| Messages on FAILED worker route through NodeActor interjection; RunActor wake bumps nib generation | `handlePostBoardMessage` (`internal/server/handlers.go:2234`), `daprBackend.EnqueueInterjection` (`internal/server/handlers.go:232`), `RunActor.WakeFailedNode` (`internal/actor/run/run_actor.go:8940`), `advanceNibGenerationOnWake` (`internal/actor/run/run_actor.go:9014`) | Documented contract in `spec.md`; existing node wake tests unchanged |

## Test Strategy

- Actor-level (`internal/actor/run/issue131_failed_worker_resume_test.go`): stateful fake nib
  client enforcing terminal FAILED semantics (409 RESUME_REJECTED on resume, idempotent
  duplicate submit returning existing FAILED). Two-worker plan, sibling `SUCCEEDED`, failed
  worker re-dispatched on generation 2 with new TaskID, no ResumeTask calls, idempotent
  second resume, completion to `SUCCEEDED`. Covers both QC-exhausted and harness-502 reasons.
- Actor-level self-heal: paused node whose nib task becomes terminal FAILED before resume ->
  `RESUME_REJECTED` handled via invalidation + fresh generation.
- Actor-level transient wake failure absorbed by reconcile convergence.
- White-box: `resumeNodeRecord` FAILED vs PAUSED, `isNibResumeNotResumable` matching.
- Server-level (`internal/server/issue131_resume_api_test.go`): HTTP POST resume returns 200
  and subsequent GET run returns consistent RUNNING/cleared error + fresh worker + succeeded
  sibling.

## Files Touched

- `internal/actor/run/run_actor.go`
- `internal/actor/run/nib_task_bridge.go`
- `internal/actor/run/issue131_failed_worker_resume_test.go` (new)
- `internal/actor/run/issue131_failed_worker_resume_internal_test.go` (new)
- `internal/server/issue131_resume_api_test.go` (new)
- `specs/issue-131-fix-failed-worker-resume/{spec,plan,tasks}.md` (new)
