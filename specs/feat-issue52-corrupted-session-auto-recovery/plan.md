# Plan — Issue #52 Corrupted Session Auto-Recovery

## Constitution Check

- Spec-first: this directory defines the slice before production code.
- TDD: Tier 1 tests are authored first and must fail before implementation.
- Pure core boundary: recovery is a deterministic policy in `internal/session`; plugins only expose
  `Open`, `RunTurn`, `Close`, and capabilities through existing runtime interfaces.
- Runtime enforcement: classification is an exact message allowlist plus status/category checks,
  not prompt trust.
- Surgical scope: only the session engine, its configs/callers for session-open notification, tests,
  and this spec slice change.

## Design

1. Add `internal/session/recovery.go` with:
   - a case-insensitive allowlist matcher over `runtime.HarnessError.Message`;
   - eligibility gate for status `400` or internal/unspecified category with no status;
   - a small per-phase recovery controller holding the clean `SessionConfig`, opener, retry
     executor, gate diaries, the non-resumed/resumed bit, and the two-reset budget.
2. Extend the shared turn loop with an optional recovery hook. On an eligible `RunTurn` error it
   closes the current session, emits the warning, asks the controller for a fresh session, and
   retries the same prompt. Ineligible errors and budget exhaustion return the original error.
3. Build the fresh system prompt from the latest diary committed through `sofa_checkpoint` during
   the phase, or from the phase `DiarySummary` when none exists, plus the workspace handoff note.
   Clear `SessionID`/`ResumeSessionID` so the open is clean.
4. Add optional `OnSessionOpened(sessionID, capabilities)` to Work/QC configs. It fires on the
   initial successful open and after every recovery open; `WorkResult.SessionID` and
   `QCResult.SessionID` report the final live session ID.
5. Replace fixed-session deferred closes with a close of the current active session so the poisoned
   session is closed exactly once by the recovery path and the replacement is closed at phase end.

## Risks and Mitigations

- False-positive 400 recovery: only the frozen substring allowlist is accepted; broad regex retry
  configuration remains independent.
- Infinite recovery: the controller allows at most two resets and the turn loop fails on the third
  corruption.
- Duplicate/leaked sessions: close happens before open; deferred close targets the latest session.
- Lost context: recovery prompt carries diary plus an explicit on-disk workspace handoff note.

## Verification

- Focused: `go test ./internal/session -run 'CorruptedHistory|SessionRecovery' -count=1`.
- Full gate: `go run ./scripts/check-go-quality.go`.
