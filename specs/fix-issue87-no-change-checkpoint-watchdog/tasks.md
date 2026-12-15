# Tasks: Consecutive No-Change Checkpoint Watchdog and Nudge Guidance

**Input**: Design documents from `specs/fix-issue87-no-change-checkpoint-watchdog/`

## Phase 1: Specification & Red Tests

- [x] T001 Confirm checkpoint handler, gate accounting, optional hook shape, and runner checkpoint record fields.
- [x] T002 [US1] Add failing `nib/session` tests for below-soft counting, soft N=4 guidance, hard N=8 escalation, reset on change, read-only role exemption, and backward-compatible commit SHA behavior.
- [x] T003 [US3] Add a failing `internal/worker/runner` test proving the Work checkpoint callback reports `NoChanges` for a clean checkpoint and resets the watchdog when a dirty checkpoint advances the commit SHA.

## Phase 2: Session Watchdog Implementation

- [x] T004 Implement `DefaultNoChangeCheckpointSoftThreshold`, `DefaultNoChangeCheckpointHardThreshold`, `CheckpointResult`, and optional result-reporting hooks interfaces in `nib/session`.
- [x] T005 Add gate state, role exemption, configurable thresholds, progress classification, and guidance helpers in `nib/session/gates.go` / `nib/session/checkpoint_watchdog.go`.
- [x] T006 Wire checkpoint handler to persist via the result-returning hook when available, update watchdog state, and include `consecutive_no_change_checkpoints`, `warning`, and `guidance` in accepted payloads.
- [x] T007 Wire session role and optional thresholds through `WorkSessionConfig` into `GateControllerConfig`.

## Phase 3: Runner Wiring

- [x] T008 Update `internal/worker/runner` checkpoint callback and `workerControlHooks` to report no-change progress from `InitialSHA == FinalSHA` plus `FinalSHA`, without adding an architecture-boundary import.

## Phase 4: Verification & Summary

- [x] T009 Run `gofmt` on modified Go files and `go test -race ./nib/session/... ./internal/worker/runner/...`.
- [x] T010 Run `go run ./cmd/nibboundary ./nib/...` and `go run ./scripts/check-go-quality.go`; fix all findings.
- [x] T011 Review final diff, mark tasks complete, and write `/.sofa/artifacts/summary.md`.

## Phase 5: QC-001 Regression Fix

- [x] T012 [US1] Add failing `nib/session` regression test proving a clean checkpoint reporting a distinct non-empty `CommitSHA` resets the streak and suppresses guidance, while a first clean checkpoint still counts as `1`.
- [x] T013 [US3] Add failing `internal/worker/runner` regression test where HEAD advances between clean checkpoints (`InitialSHA == FinalSHA` at the new SHA) and the watchdog resets instead of warning.
- [x] T014 Compare current and remembered non-empty SHAs before incrementing in the `NoChanges` branch of `updateNoChangeWatchdogLocked`, preserving first-checkpoint counting and legacy commit-only behavior.
- [x] T015 Re-run focused race tests, `nibboundary`, and `check-go-quality.go`; update summary.

## Dependencies & Execution Order

- T001 precedes T002/T003.
- T002 and T003 must fail before T004–T008.
- T009–T011 run after all implementation tasks and require green verification.
