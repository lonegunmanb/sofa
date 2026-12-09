# Feature Specification: Copilot Resume Resilience (`fix-issue37-copilot-resume-resilience`)

**Feature Branch**: `fix-issue37-copilot-resume-resilience`

**Created**: 2026-12-09

**Status**: Implemented

**Input**: GitHub Issue #37 — `bug(session,copilot): stalled-session Resume aborts node on transient
'failed to disconnect session: unknown error'`.

## Problem

When the Copilot harness plugin's stdio pipe to `copilot-runtime` dies mid-turn, the host's
`StallWatchdog` aborts the turn and calls `Session.Resume` to continue. Two defects turn that
recovery into a hard node failure:

1. `plugins/sofa-harness-copilot/internal/server/server.go` — `ResumeSession` returns the raw
   `Disconnect()` error. copilot-sdk/go frequently reports swallowed teardown failures as
   `failed to disconnect session: unknown error` even though the handle is already unusable. The RPC
   aborts, `managed.sdk` keeps pointing at the dead handle (so does the dead client), and every later
   retry fails the same way: the node never recovers.
2. The Resume failure is classified `ERROR_CATEGORY_INTERNAL`, so
   `internal/session/watchdog.go` performs a single unretried `sess.Resume(ctx)` and aborts the node.
   SDK pipe teardown strings (`closed pipe`, `file already closed`, `client not connected`,
   `client is not running`, `process exited`, `eof`) are not recognised as transient.

## Requirements

- **R1** `managedSession` retains reconstruction metadata (`cliPath`, `childEnv`) and guards the
  `client` field with a mutex so a rebuilt client can be swapped safely.
- **R2** `ResumeSession` always clears the retired SDK handle: a `Disconnect` error or timeout is
  logged as a warning and ignored, then `managed.replaceSDK(nil)` runs unconditionally.
- **R3** On a non-permanent, non-`SESSION_NOT_FOUND` resume failure, `ResumeSession` stops the stale
  client with `boundedSDKCall`, constructs and `Start`s a fresh `sdkClient` from the saved metadata,
  swaps it onto `managedSession`, and retries `ResumeSession` exactly once.
- **R4** `ResumeSession` never silently calls `CreateSession`; a missing session propagates
  `ERROR_CATEGORY_SESSION_NOT_FOUND`.
- **R5** `isTransientMessage` classifies SDK pipe/subprocess teardown errors as
  `ERROR_CATEGORY_TRANSIENT`.
- **R6** The stall-recovery path in `internal/session/watchdog.go` retries `Session.Resume` through
  `resumeWithRetry` using backoff up to `LifecycleRetries`, with a budget independent of
  `stallRecoveries`; permanent categories and `SESSION_NOT_FOUND` are never retried.

## Acceptance

- `plugins/sofa-harness-copilot` unit tests cover disconnect-error/timeout ignore, transient rebuild
  & single retry, permanent/SESSION_NOT_FOUND no-retry, retry-exhaustion propagation, and new
  transient message classification.
- `internal/session` unit tests cover transient resume retry, no-retry for `SESSION_NOT_FOUND` and
  permanent categories, retry exhaustion, and the independent retry budget.
- `(cd plugins/sofa-harness-copilot && go test ./... -count=1)` and
  `go run ./scripts/check-go-quality.go` pass.
