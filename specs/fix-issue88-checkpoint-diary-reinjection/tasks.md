# Tasks: Re-inject Recent `sofa_checkpoint` Diary Summaries Across Compaction and Session Resume

**Input**: Design documents from `specs/fix-issue88-checkpoint-diary-reinjection/`

## Phase 1: Specification & Red Tests

- [x] T001 Confirm current diary schema, formatter, recovery, watchdog, turn-loop, and WorkerRunner prompt seams; record design in `spec.md` and `plan.md`.
- [x] T002 [US1] Add failing `nib/session` tests for empty input, latest-two selection/order, optional sections, default and custom byte limits, and UTF-8-safe 4 KiB truncation.
- [x] T003 [US2] Add failing `nib/session` tests for Work corrupted-history recovery, stall/transport continuation, in-session continuation, and SESSION_NOT_FOUND fallback re-injection using the latest two diaries.
- [x] T004 [US3] Add failing `nib/session` tests proving Issue #87 soft/hard guidance includes the bounded recent diary summary while below-threshold responses remain unchanged.
- [x] T005 [US4] Add failing `nib/session` tests proving `qc`, `expert1`, and `expert2` roles never receive recent diary injection.
- [x] T006 [US2/US4] Add failing `internal/worker/runner` tests for cross-epoch restored diary seeding, rework/rotation prompt injection, deduplication against the interleaved timeline, and read-only exclusion.

## Phase 2: Bounded Formatter

- [x] T007 Implement `CheckpointDiary`, conversion helpers, default limits, latest-window selection, concise section rendering, and UTF-8-safe byte truncation in `nib/session/recent_diary.go`.
- [x] T008 Run the new formatter tests and confirm they pass without changing `DiaryInput`, `CheckpointRecord`, or existing `FormatDiarySummary` behavior.

## Phase 3: Session Integration

- [x] T009 Add `InitialRecentDiaries []TimelineCheckpoint`, bounded `GateController` tracking, role exemption, and `RecentDiarySummary()` wiring in `nib/session/gates.go` and `nib/session/runner.go`.
- [x] T010 Append the bounded recent diary summary to Issue #87 soft/hard watchdog guidance in `GateController.completeCheckpoint` (`nib/session/gates.go`) only when guidance is emitted.
- [x] T011 Make `sessionRecovery` role-aware and bounded to the latest two diaries in `nib/session/recovery.go`; wire initial and dynamic reopen summaries in `nib/session/runner.go`.
- [x] T012 Append recent diary summaries to stall/transport continuation prompts in `nib/session/watchdog.go` and Work turn-loop continuation prompts in `nib/session/runner.go`.

## Phase 4: WorkerRunner Integration

- [x] T013 Add bounded recent diary tracking to `runState` and seed it from restored checkpoints and bootstrap records in `internal/worker/runner/run_state.go` and `internal/worker/runner/recent_diary.go`.
- [x] T014 Absorb submitted Work attempt diaries into `runState` in `internal/worker/runner/run_phases.go` and pass `InitialRecentDiaries` on every Work attempt in `run_attempt_helpers.go`.
- [x] T015 Pass restored/submitted `[]TimelineCheckpoint` windows into Work sessions so `nib/session` injects and deduplicates summaries for cross-epoch/arbitration/rework prompts without adding a `nib/session` import to `internal/worker/runner`.

## Phase 5: Verification & Summary

- [x] T016 Run `gofmt` on modified Go files and `go test -race ./nib/session/... ./internal/worker/runner/...`; fix all failures.
- [x] T017 Run `go run ./cmd/nibboundary ./nib/...` and `go run ./scripts/check-go-quality.go`; fix all findings.
- [x] T018 Review the diff for strict scope, mark tasks complete, and write `/.sofa/artifacts/summary.md`.

## Dependencies & Execution Order

- T001 precedes all red tests and implementation.
- T002–T006 must fail before T007–T015.
- T007–T008 precede T009–T012.
- T013–T015 follow T009–T012 where session APIs are consumed.
- T016–T018 run only after implementation is complete.
