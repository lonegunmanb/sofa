# Tasks: `fix-issue37-copilot-resume-resilience`

**Input**: `spec.md`, `plan.md`

## Phase 1 — RED (failing coverage first)

- [x] T001 Add plugin test asserting a `Disconnect()` error (`failed to disconnect session: unknown
      error`) is ignored, the retired handle is cleared, and a later resume never re-disconnects it.
- [x] T002 Add plugin test asserting a timed-out `Disconnect()` does not block resume and the hung
      handle is dropped (`WithStopTimeout(50ms)`).
- [x] T003 Add plugin test asserting a transient `ResumeSession` failure stops the stale client,
      starts a rebuilt one, and retries exactly once.
- [x] T004 Add plugin table test asserting `AUTHENTICATION` / `AUTHORIZATION` / `QUOTA` /
      `CONTEXT_LIMIT` / `UNSUPPORTED_CAPABILITY` never rebuild or stop the client.
- [x] T005 Add plugin test asserting `SESSION_NOT_FOUND` propagates without retry, rebuild, or
      `CreateSession`.
- [x] T006 Add plugin test asserting a failed retry propagates the second (transient) error and
      `Start` was called on the rebuilt client.
- [x] T007 Add plugin test asserting `closed pipe`, `file already closed`, `client not connected`,
      `client is not running`, `process exited`, and `eof` classify as `ERROR_CATEGORY_TRANSIENT`.
- [x] T008 Add `internal/session/resume_retry_test.go` covering transient resume retry with backoff,
      no-retry for `SESSION_NOT_FOUND` and permanent categories, `LifecycleRetries` exhaustion, and
      the independent retry budget.

## Phase 2 — GREEN (minimal implementation)

- [x] T009 `managedSession`: add `clientMu`, `cliPath`, `childEnv`, and `currentClient()` /
      `replaceClient()`; record metadata in `OpenSession`; stop via `currentClient()` in
      `cleanupManagedSession`.
- [x] T010 `Server.ResumeSession`: bounded `Disconnect` with warning-only logging and unconditional
      `replaceSDK(nil)`.
- [x] T011 `Server.ResumeSession`: on rebuildable failure stop the stale client, rebuild via
      `clientFactory(cliPath, childEnv)`, `Start`, swap, retry once; add `isResumeRebuildable`.
- [x] T012 `errors.go`: extend `isTransientMessage` with the SDK pipe/subprocess teardown needles.
- [x] T013 `watchdog.go`: add `RetryExecutor.resumeWithRetry` and use it in the stall-recovery path
      with a budget separate from `stallRecoveries`.

## Phase 3 — REFACTOR & VERIFY

- [x] T014 Format with `gofmt`; run `(cd plugins/sofa-harness-copilot && go test ./... -count=1)`.
- [x] T015 Run `go test ./internal/session -count=1`.
- [x] T016 Run `go run ./scripts/check-go-quality.go` from the repo root.
