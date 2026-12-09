# Implementation Plan: `fix-issue37-copilot-resume-resilience`

**Input**: `spec.md`

## Scope

Only three production files and their tests change:

- `plugins/sofa-harness-copilot/internal/server/server.go`
- `plugins/sofa-harness-copilot/internal/server/errors.go`
- `internal/session/watchdog.go`

No Actor, scheduler, HCL, or web code is touched.

## Design

### Plugin: `managedSession` metadata & client guard

Add `clientMu sync.RWMutex` plus `cliPath string` / `childEnv []string` to `managedSession`, with
`currentClient()` / `replaceClient()` helpers mirroring the existing `currentSDK()` /
`replaceSDK()` pair. `OpenSession` records the resolved CLI path and a cloned child environment, and
`cleanupManagedSession` stops the client through `currentClient()`.

### Plugin: `ResumeSession`

1. Retrieve the managed session; unknown ID ⇒ `SESSION_NOT_FOUND` (existing behaviour).
2. If a current SDK handle exists, `boundedSDKCall("disconnect", s.sdkStopTimeout(), cur.Disconnect)`.
   Log any error/timeout with `log.Printf` and unconditionally `managed.replaceSDK(nil)`.
3. `client.ResumeSession(ctx, managed.id, cloneResumeSessionConfig(managed.resumeCfg))`.
4. On failure, `isResumeRebuildable(err)` returns false for `AUTHENTICATION`, `AUTHORIZATION`,
   `QUOTA`, `CONTEXT_LIMIT`, `UNSUPPORTED_CAPABILITY` and `SESSION_NOT_FOUND`; those propagate.
   Otherwise stop the stale client with `boundedSDKCall`, rebuild via `s.clientFactory(cliPath,
   childEnv)`, `Start(ctx)` the fresh client (stopping it if `Start` fails), `replaceClient`, then
   retry `ResumeSession` once and propagate any second failure.
5. `CreateSession` is never invoked; `replaceSDK(resumed)` only on success.

### Plugin: transient classification

Extend `isTransientMessage` with SDK teardown needles: `closed pipe`, `file already closed`,
`client not connected`, `client is not running`, `process exited`, `eof`.

### Host: `resumeWithRetry`

Extract the stalled-turn resume into `(*RetryExecutor).resumeWithRetry(ctx, sess)`. It calls
`sess.Resume(ctx)` and retries while the error is not permanent, not `SESSION_NOT_FOUND`, and
`r.isOpenRetryable(err)` is true, sleeping with `r.sleepBackoff(ctx, attempt)` up to
`r.Policy.LifecycleRetries` retries. The counter is local, so it does not consume
`stallRecoveries`.

## Testing

TDD Red → Green → Refactor per file:

- `plugins/.../server_test.go`: fake clients now count `Start()` calls; new tests assert
  disconnect-error/timeout are ignored and the retired handle cleared, the transient path rebuilds
  and retries once (stale `Stop`, fresh `Start`), permanent and `SESSION_NOT_FOUND` never rebuild or
  `CreateSession`, retry failure propagates with transient category, and pipe-teardown messages
  classify as transient.
- `internal/session/resume_retry_test.go`: a stalling fake session verifies transient retry with
  backoff, no retry for `SESSION_NOT_FOUND` / permanent, `LifecycleRetries` exhaustion, and the
  retry budget independence.

## Verification

- `(cd plugins/sofa-harness-copilot && go test ./... -count=1)`
- `go test ./internal/session -count=1`
- `go run ./scripts/check-go-quality.go`
