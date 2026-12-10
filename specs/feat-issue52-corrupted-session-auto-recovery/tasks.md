# Tasks — Issue #52 Corrupted Session Auto-Recovery

## Story 1 (P1) — Allowlisted corrupted-history reset in `internal/session`

- [ ] T001 Write failing Tier 1 tests for every allowlist pattern, resumed first-turn recovery,
  later-turn recovery, non-allowlisted 400 failure, brand-new turn-0 failure, and the two-reset
  budget.
- [ ] T002 Implement the case-insensitive corruption matcher and 400/internal category guard.
- [ ] T003 Add the bounded recovery controller that closes the poisoned session, emits one
  `session_warning`, opens a clean session with diary/handoff context, and reports the new ID.

## Story 2 (P2) — Session-open notification and final-session reporting

- [ ] T004 Add `OnSessionOpened(sessionID, capabilities)` to Work/QC configs and invoke it on the
  initial and recovery opens.
- [ ] T005 Track and return the replacement session ID from `RunWorkPhase`/`RunQCPhase`, and close
  only the current live session at phase end.

## Verification

- [ ] T006 Run focused `go test ./internal/session/... -count=1`.
- [ ] T007 Run `go run ./scripts/check-go-quality.go`.
- [ ] T008 Write `/.sofa/artifacts/summary.md`.
