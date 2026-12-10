# Plan: Transient harness gRPC disconnect retry + session reopen (Issue #55)

**Feature Directory**: `specs/feat-issue55-grpc-eof-retry-reopen/`

## Approach

1. **Red tests** (`internal/session/transport_retry_test.go`): transport classification table,
   `RunTurn` `Unavailable`/EOF reopen success, stalled `Resume` reopen success, budget exhaustion,
   permanent failures, and cancellation during backoff.
2. **Green classification** (`internal/session/watchdog.go`): add `isTransientTransportError`,
   teach `isModelCallRetryable`/`isOpenRetryable` about it, and treat gRPC `InvalidArgument` as
   permanent while keeping `ErrorCategoryAuthentication` non-retryable.
3. **Green reconnect** (`internal/session/watchdog.go`): add optional reopen/close hooks to
   `WatchdogTurnOptions`; on a transport failure close the dead handle, back off, emit
   `EventSessionWarning`, reopen with the latest session ID, and continue with the continuation
   prompt. Apply the same path to `resumeWithRetry`.
4. **Runner wiring** (`internal/session/runner.go`): build reopen callbacks from the phase `Opener`
   and `SessionConfig`, update the active session pointer, and notify `OnSessionOpened` when the ID
   changes; thread the hooks through `turnLoopParams`.
5. **Verification**: focused session tests, `go test ./internal/session -count=1`, and
   `go run ./scripts/check-go-quality.go`.

## Constitution Check

- **I. Spec-First Delivery**: spec/plan/tasks exist before production edits. PASS.
- **II. Strict TDD**: transport tests are written and observed failing before the fix. PASS.
- **III. Pure Core & Real-Dependency Boundaries**: all changes stay inside the session core and its
  existing runtime interfaces. PASS.
- **IV. Runtime Enforcement Over Prompt Trust**: retry/reopen is deterministic host code. PASS.
- **V. Parity & Traceability**: the same executor path serves Work and QC phases. PASS.
- **VI. Research-First & Surgical Sizing**: the change is limited to `internal/session/` plus tests
  and spec artifacts. PASS.

## Complexity Tracking

No constitutional exceptions are required.
