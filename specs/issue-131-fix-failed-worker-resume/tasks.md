# Tasks — Issue #131 Fix FAILED Worker Resume

- [x] T001 Root-cause trace of `ResumeRun` -> `resumeNodeRecord` -> `resumeNibTasks` ->
  `resumeOneNibTask` -> nib `ResumeTask` 409 `RESUME_REJECTED` and reconcile duplicate-submit
  folding back to `FAILED`.
- [x] T002 Update `resumeNodeRecord` to bump nib task generation for `StatusFailed` nodes while
  keeping `PAUSED` identity intact.
- [x] T003 Add `isNibResumeNotResumable` in `nib_task_bridge.go` and self-heal in
  `resumeOneNibTask` via `invalidateMissingNibTask`.
- [x] T004 Make `ResumeRun` converge through `Reconcile` even when wake RPC returns a transient
  error, while preserving the existing lost-reply error surface; retrying resume is idempotent.
- [x] T005 Add white-box tests for `resumeNodeRecord` FAILED/PAUSED parity and
  `isNibResumeNotResumable`.
- [x] T006 Add actor-level adversarial regression tests for QC-negotiation-exhausted and
  transient harness-502 FAILED workers with terminal FAILED nib tasks: no error/500, fresh
  generation/task, SUCCEEDED sibling untouched, idempotent resume, completion to SUCCEEDED.
- [x] T007 Add actor-level regression tests for RESUME_REJECTED self-healing and transient
  wake-error convergence.
- [x] T008 Add server-level regression test verifying `POST /api/v1/runs/{id}/resume` returns
  HTTP 200 and consistent run/node state.
- [x] T009 Document message endpoint contract for FAILED workers (NodeActor interjection +
  `WakeFailedNode` generation bump; no in-place mutation of terminal nib task).
- [x] T010 Run targeted tests with `-race` and lint touched packages; write summary artifact.
