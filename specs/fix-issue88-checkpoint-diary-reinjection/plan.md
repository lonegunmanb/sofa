# Implementation Plan: Re-inject Recent `sofa_checkpoint` Diary Summaries Across Compaction and Session Resume

## Technical Context

- `nib/session/diary.go` defines `DiaryInput` and the existing unbounded `FormatDiarySummary`; `nib/checkpoint` owns persisted `CheckpointRecord` with `Seq` and `Diary`.
- `nib/session/gates.go` tracks submitted diaries on `GateController` and owns session role information.
- `nib/session/checkpoint_watchdog.go` builds the Issue #87 no-change guidance payload.
- `nib/session/recovery.go` builds fresh-session recovery prompts after corrupted history.
- `nib/session/watchdog.go` builds continuation prompts after stall and transport reopen.
- `nib/session/runner.go` owns `WorkSessionConfig`, `WorkResult`, work/QC phase setup, turn continuation prompts, and session reopen wiring.
- `internal/worker/runner/run_state.go`, `run_attempt_helpers.go`, and `run_phases.go` restore checkpoint history, compose Work prompts, and absorb Work attempt diaries.

## Constitution Check

- **Spec-First**: This spec, plan, and TDD task list are written before production edits.
- **TDD**: Failing `nib/session` and `internal/worker/runner` tests precede production implementation and are verified red first.
- **Pure Core**: Formatting and recent-diary selection are pure deterministic functions on plain DTOs with no I/O or dependency on sofa-private packages.
- **Runtime Enforcement**: Role exemption is deterministic state on `GateController` and explicit phase configuration, not prompt trust.
- **Backward Compatibility**: `DiaryInput`, `CheckpointRecord`, and existing `FormatDiarySummary` remain unchanged; the new projection is a prompt-only DTO.
- **Quality Gates**: New code stays under `funlen <= 80` and `gocognit <= 30`, respects `nibboundary`, and adds no `//nolint` abuse.

## Design

### 1. Bounded Recent Diary Projection (`nib/session/recent_diary.go`)

- Add `CheckpointDiary` with prompt-projection fields: `Seq`, `Completed`, `NextSteps`, `Decisions`, `Blockers`, and `Notes`. It has no persisted checkpoint replacement semantics.
- Add conversion helpers:
  - `CheckpointDiaryFromInput(seq, DiaryInput)` maps `Decisions` directly, `OpenQuestions` to blockers, and `Hypotheses` + `TestEvidence` to notes.
  - `CheckpointDiaryFromTimeline(TimelineCheckpoint)` and `CheckpointDiaryFromRecord(nibcheckpoint.CheckpointRecord)` preserve `Seq` and map the persisted diary.
- Add constants `DefaultRecentDiaryMaxEntries = 2` and `DefaultRecentDiaryMaxBytes = 4096`.
- Add `FormatRecentDiarySummary(diaries []CheckpointDiary) string` and `FormatRecentDiarySummaryWithLimit(diaries []CheckpointDiary, maxEntries, maxBytes int) string`.
- Select the latest N entries in input chronological order, render blocks in chronological order, and budget from newest to oldest so the newest `next_steps` survive truncation.
- Normalize whitespace, skip empty items/sections, and append a truncation suffix only when it fits. All truncation uses UTF-8 rune boundaries and guarantees valid UTF-8 and `len(out) <= maxBytes`.

### 2. Session Gate Tracking and Watchdog Reminder

- Add `GateControllerConfig.InitialRecentDiaries []TimelineCheckpoint` and `WorkSessionConfig.InitialRecentDiaries []TimelineCheckpoint`; `GateController` converts them into prompt-only `CheckpointDiary` entries while preserving the restored sequence watermark.
- `GateController` keeps the existing full `diaries` slice for `WorkResult` compatibility and adds a bounded `recentDiaries` window plus a monotonic local sequence.
- `resetCheckpointCountersLocked` appends accepted diaries to `recentDiaries` only for non-read-only roles and trims to the latest two.
- Add `GateController.RecentDiarySummary() string`, which returns empty for `qc`, `expert1`, and `expert2` and otherwise formats the bounded window.
- In `GateController.completeCheckpoint`, when Issue #87 soft/hard guidance is emitted, include `RecentDiarySummary()` in the guidance string so the Worker receives its latest completed work and `next_steps` alongside the nudge.

### 3. Session Recovery, Rotation, and Continuation Prompts

- `sessionRecovery` receives the session role and prefers `gates.RecentDiarySummary()`; it falls back to the supplied `DiarySummary` only for work roles. Corrupted-history recovery now injects up to two bounded diaries rather than the previous latest-one unbounded summary.
- `RetryExecutor.recoverStalledTurn` and `reopenTurnAfterTransportFailure` build the continuation prompt by appending `gates.RecentDiarySummary()` to the configured continuation prompt when non-empty.
- `driveTurnLoop` appends `gates.RecentDiarySummary()` to Work continuation prompts after each turn for non-QC contexts, covering in-session compaction and protocol continuations.
- `openWorkPhaseSession` derives the initial fallback summary from seeded gates when available, else `cfg.DiarySummary`, and uses a dynamic summary provider for transport/session reopen fallback. QC and arbitrator paths continue passing empty summaries.

### 4. WorkerRunner Cross-Epoch and Rework Tracking

- Add a bounded recent diary window to `runState`, seeded from:
  - restored `RecoveryResult.ChronologicalDiaries` in `recoverRunCheckpoint`;
  - complete bootstrap checkpoint records (up to restored sequence) in `loadBootstrapTimeline`.
- Append newly submitted diaries from `WorkResult.Diaries` after each Work attempt, assigning monotonic local sequence values and retaining the latest two.
- Pass the current `[]TimelineCheckpoint` window as `WorkSessionConfig.InitialRecentDiaries` on every Work attempt.
- Let `nib/session` seed the Work `GateController` from that window and inject the bounded summary through `firstTurnPrompt`, default/protocol continuations, recovery, stall/transport retry, and reopen prompts, covering cross-epoch first turns, arbitration resume, and rework/rotation turns.
- Deduplicate against existing interleaved timeline items inside `nib/session` with `AppendRecentDiarySummaryIfMissing`, so restored timeline entries are not rendered twice and `internal/worker/runner` needs no direct `nib/session` import.
- QC sessions and `expert1`/`expert2` arbitration sessions never receive the Work window.

## Files Touched

- `nib/session/recent_diary.go` (new): projection, conversions, bounded formatter.
- `nib/session/recent_diary_test.go` (new): formatter and re-injection tests.
- `nib/session/gates.go`: recent diary window, seed config, guarded summary accessor, and Issue #87 watchdog guidance progress reminder.
- `nib/session/recovery.go`: role-aware bounded recovery summary.
- `nib/session/watchdog.go`: stall/transport continuation summary.
- `nib/session/runner.go`: WorkSessionConfig seed, turn continuation injection, initial/reopen summary wiring.
- `internal/worker/runner/recent_diary.go` (new): runState TimelineCheckpoint window helpers and cloning.
- `internal/worker/runner/run_state.go`: recent diary state and recovery/bootstrap seeding.
- `internal/worker/runner/run_attempt_helpers.go`: WorkSessionConfig seeding for every Work attempt.
- `internal/worker/runner/run_phases.go`: absorb submitted diaries into the recent window.
- `internal/worker/runner/recent_diary_test.go` (new): runner cross-epoch/rework/rotation/exemption tests.

## Risks & Mitigations

- **Duplicate prompt text**: Existing interleaved timelines already carry checkpoint diaries. `nib/session.AppendRecentDiarySummaryIfMissing` skips appending when every recent diary item is already present in the prompt.
- **Oversized prompts**: Every formatted summary is bounded to 4 KiB and at most two entries before it can enter a prompt or watchdog guidance.
- **Read-only leakage**: `GateController` never seeds or records recent Work diaries for `qc`/`expert1`/`expert2`, and `sessionRecovery` re-checks the role before using a fallback summary.
- **Schema drift**: `DiaryInput` and `CheckpointRecord` are untouched; the new projection is prompt-only.
- **Linters**: Formatting, selection, and prompt checks are split into small helpers below the repository complexity limits.
