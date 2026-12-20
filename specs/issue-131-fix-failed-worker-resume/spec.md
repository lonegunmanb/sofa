# Issue #131 — Resuming a FAILED Run with a FAILED Worker

## Problem

`POST /api/v1/runs/{id}/resume` on a `FAILED` run containing a `FAILED` worker returned
HTTP 500 (`error invoking binding RunActor/...: (500)`) and left the run in an inconsistent
state: `Run.Status == RUNNING`, `ErrorMessage == ""`, while the failed worker remained
`FAILED` on the same epoch and never re-dispatched.

Observed in production on both real failure shapes:

- `qc negotiation exhausted`
- transient harness failure (`502 Bad Gateway`)

## Root Cause

1. `resumeNodeRecord` reset a `FAILED` node to `PENDING` but preserved its `TaskID`, which
   pointed at a terminal `FAILED` nib task.
2. `reserveNibResumeTargets` / `nibResumeRequestForNode` therefore treated the node as a
   resumable parked task and `resumeOneNibTask` issued nib `ResumeTask`.
3. nib's `TaskActor.Resume` only permits `DECISION_ANSWERED` or `PAUSED`. A terminal task
   returns `ResumeRejected` ("task is not resumable"), which `nib/server` maps to HTTP 409
   `RESUME_REJECTED`.
4. `resumeOneNibTask` did not recognize that rejection, so `ResumeRun` returned an error
   after the state had already been saved as `RUNNING` with the node `PENDING` — the 500.
5. The next `Reconcile` re-submitted the same `(TaskID, Generation)` identity; nib's
   idempotent submit answered with the existing terminal `FAILED` status, folding the node
   back to `FAILED` while the run stayed `RUNNING`.

## Requirements

- Resuming a `FAILED` run with one or more `FAILED` workers must return HTTP 200, advance
  each failed worker to a fresh retryable nib generation/task identity, preserve checkpoints
  and work-branch state where appropriate, and leave all `SUCCEEDED` siblings untouched.
- `ResumeRun` must trigger `Reconcile` so the failed worker transitions
  `FAILED -> PENDING -> QUEUED_SLOT/RUNNING` and actually executes, and must not leave the
  run `RUNNING` with a permanently stranded `FAILED` worker when a downstream wake RPC fails.
- A `RESUME_REJECTED` ("task is not resumable") answer from nib must self-heal by
  invalidating the identity and re-dispatching a fresh generation instead of surfacing 500.
- Existing resume/pause/decision contracts must remain unchanged (see `plan.md`
  Old-Path Parity Table).
- Operator messages on a `FAILED` worker (`POST /api/v1/runs/{id}/nodes/{node}/messages`)
  continue to travel `handlePostBoardMessage -> daprBackend.EnqueueInterjection -> NodeActor`;
  `RunActor.WakeFailedNode` already bumps the nib generation via
  `advanceNibGenerationOnWake`, so the wake path uses a fresh generation and does not rely
  on mutating a terminal nib task in place.

## Acceptance

- Actor-level regression tests cover both QC-exhausted and harness-502 failed workers whose
  prior nib task is terminal `FAILED`, verifying no error/500, fresh generation submission,
  no `ResumeTask` on the terminal identity, idempotent second resume, untouched `SUCCEEDED`
  sibling, and completion to `SUCCEEDED` after the retry succeeds.
- Server-level regression test verifies `POST /api/v1/runs/{id}/resume` returns HTTP 200
  and the subsequent run read shows consistent run/node state.
