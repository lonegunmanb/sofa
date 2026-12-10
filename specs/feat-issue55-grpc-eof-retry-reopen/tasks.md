# Tasks: Transient harness gRPC disconnect retry + session reopen (Issue #55)

**Feature Directory**: `specs/feat-issue55-grpc-eof-retry-reopen/`

## Story 1 — Transport classification

- [x] T001 (Red) Add `internal/session/transport_retry_test.go` table tests for `Unavailable`, `EOF`,
      `ErrUnexpectedEOF`, the five transport substrings, and the authentication-handshake guard.
- [x] T002 (Green) Add `isTransientTransportError`, use it from `isModelCallRetryable` and
      `isOpenRetryable`, and treat gRPC `InvalidArgument` as permanent.

## Story 2 — Reopen a dead session

- [x] T003 (Red) Add a `RunTurn` `Unavailable`/`error reading from server: EOF` test asserting one
      close, one backoff sleep, a `session_warning` event, reopen with the latest session ID, and a
      successful continuation turn.
- [x] T004 (Red) Add `resumeWithRetry` tests for `Unavailable` and
      `forcibly closed by the remote host`, asserting reopen and successful recovery.
- [x] T005 (Green) Add reopen/close hooks to `WatchdogTurnOptions` and implement bounded
      close/backoff/warning/reopen in `RunTurnWithRetryAndWatchdog` and `resumeWithRetry`.
- [x] T006 (Green) Wire `RunWorkPhase`/`RunQCPhase` (and negotiation/arbitration phases) to reopen via
      their `Opener`, update the active session pointer, and call `OnSessionOpened` on ID change.

## Story 3 — Bounds, permanence, cancellation

- [x] T007 (Red) Add tests for retry-budget exhaustion, authentication/`InvalidArgument` zero-retry
      behavior, and cancellation during backoff.
- [x] T008 (Green) Enforce `ModelCallRetries`/`LifecycleRetries`, permanent-before-retry ordering, and
      `ctx.Err()` propagation.

## Story 4 — Verification

- [x] T009 Run `go test ./internal/session -count=1` and targeted transport tests. Evidence:
      `go test ./internal/session -count=1` passes, including the new transport retry tests.
- [x] T010 Run `go run ./scripts/check-go-quality.go`. Evidence: gofmt, `go vet ./...`, and
      `go test ./... -count=1 -p 1` all pass.
- [x] T011 Write `/.sofa/artifacts/summary.md`.
