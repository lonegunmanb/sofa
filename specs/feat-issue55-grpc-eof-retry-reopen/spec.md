# Feature Specification: Transient harness gRPC disconnect retry + session reopen (Issue #55)

**Feature Directory**: `specs/feat-issue55-grpc-eof-retry-reopen/`

**Issue**: GitHub Issue #55 — `feat(session): retry with backoff and session reopen on transient harness gRPC Unavailable/EOF`

## Problem

When a harness plugin's gRPC / stdio transport dies mid-turn (`Unavailable`, `EOF`, `transport is
closing`, `connection reset by peer`, a broken pipe, or a Windows "forcibly closed by the remote
host"), the host either classifies the failure as non-retryable or retries the same dead session
handle. The node then fails permanently even though reopening the session would resume the
conversation and finish the turn.

## Scope

In scope:

- `internal/session/watchdog.go`: transport classification and reconnect handling in
  `RunTurnWithRetryAndWatchdog` and `resumeWithRetry`.
- `internal/session/runner.go`: wire the phase-level `Opener`/`SessionConfig` into a reopen callback
  that updates the active session pointer and reports a changed session ID.
- Tier 1 unit tests in `internal/session/`.

Out of scope:

- HCL schema, Actor topology, web UI, worker-runner behavior, and all suspended Stage 7 Track A IM
  types (`082`–`093`).

## Requirements

- **FR-1** `isTransientTransportError` recognizes `status.Code(err) == codes.Unavailable`,
  `errors.Is(err, io.EOF)`, `errors.Is(err, io.ErrUnexpectedEOF)`, and case-insensitive message
  substrings `error reading from server: eof`, `transport is closing`,
  `connection reset by peer`, `broken pipe`, and `forcibly closed by the remote host`.
- **FR-2** `authentication handshake failed` is transient only when the error is also an
  `Unavailable`/transport failure; it is never transient for `ErrorCategoryAuthentication`.
- **FR-3** `isPermanentError` and `ctx.Err()` are checked before retry classification. Authentication,
  authorization, quota, context-limit, unsupported-capability, and gRPC `InvalidArgument` failures
  are never retried.
- **FR-4** On a transient transport failure in `RunTurnWithRetryAndWatchdog`, the executor closes the
  dead handle, sleeps with bounded exponential backoff + jitter through `RetryPolicy`, emits a
  structured `session_warning` event, reopens the session via `Opener` with the latest `SessionID` as
  `ResumeSessionID`, updates the active pointer, reports `OnSessionOpened` when the ID changes, and
  retries the turn with the continuation prompt.
- **FR-5** `resumeWithRetry` applies the same close/backoff/warning/reopen sequence when `Resume`
  fails with a transient transport error, then returns the reopened session for the continuation
  turn.
- **FR-6** Reopen attempts are bounded by `LifecycleRetries`; model-call turn retries are bounded by
  `ModelCallRetries`. A permanently dead plugin fails cleanly without an infinite loop.
- **FR-7** Context cancellation during backoff aborts immediately and returns `ctx.Err()`.

## Success Criteria

- `RunTurn` returning `status.Error(codes.Unavailable, "error reading from server: EOF")` retries,
  reopens, uses the continuation prompt, and succeeds.
- Stalled-session recovery whose `Resume` returns `codes.Unavailable` or
  `forcibly closed by the remote host` reopens the session and succeeds.
- Exhausting the retry budget returns the underlying error without looping forever.
- Authentication-category and `codes.InvalidArgument` failures fail with zero transport retries.
- Cancellation during backoff returns `context.Canceled`.
- `go run ./scripts/check-go-quality.go` passes.
