# Feature Specification: Re-inject Recent `sofa_checkpoint` Diary Summaries Across Compaction and Session Resume

**Feature Branch**: `fix-issue88-checkpoint-diary-reinjection`

**Created**: 2026-12-15

**Status**: Draft

**Input**: GitHub Issue #88 (`feat(session): re-inject recent sofa_checkpoint diary summaries across compaction and session resume`).

## Background

During long-running Work sessions, harness context compaction, session rotation, corrupted-history recovery, or crash/pause resume can drop the model's memory of earlier tool output and exploration context. `sofa_checkpoint` already persists structured diary records (`completed`, `next_steps`, `decisions`, hypotheses, test evidence, and open questions), but the Worker does not consistently receive a compact reminder of its latest diary progress when it resumes after interruption or continues in a compacted context. The Worker then wastes turns re-reading the codebase instead of resuming from persisted `next_steps`.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Format a bounded recent checkpoint diary summary (Priority: P1)

As a sofa maintainer, I need a pure, deterministic formatter for the latest checkpoint diaries so every prompt re-injection is concise, sequence-aware, and strictly bounded.

**Why this priority**: A shared bounded formatter is the foundation for every session and Worker recovery path.

**Independent Test**: Call the `nib/session` formatter with more than two diaries, oversized multibyte content, empty input, and optional sections; verify selection, ordering, content omission, validity, and strict byte limits.

**Acceptance Scenarios**:

1. **Given** no diary entries, **When** the formatter runs, **Then** it returns an empty string.
2. **Given** four chronological diary entries, **When** the formatter runs with defaults, **Then** only the latest two entries appear, ordered oldest-to-newest, each identified by its `seq`.
3. **Given** entries larger than the byte budget, **When** the formatter runs with the default `4096`-byte budget, **Then** the result is at most `4096` bytes, valid UTF-8, and contains no split multibyte rune.
4. **Given** an entry with non-empty `completed`, `next_steps`, `decisions`, `blockers`, and notes, **When** format runs, **Then** those sections appear; empty optional sections are omitted.
5. **Given** a custom `maxEntries` or `maxBytes`, **When** format runs, **Then** the custom limits are respected without changing the default behavior.

### User Story 2 - Re-inject recent diaries into Work resume and recovery prompts (Priority: P1)

As a sofa operator, I need Work sessions to receive their latest two checkpoint diary summaries after cross-epoch resume, session rotation/recovery, or continuation so the Worker resumes directly from `next_steps`.

**Why this priority**: Losing checkpoint progress after compaction or resume defeats the purpose of persisted checkpoint diaries.

**Independent Test**: Drive a Work session through SESSION_NOT_FOUND fallback, corrupted-history recovery, stall/transport recovery, and continuation turns; verify the latest two diaries are attached and older entries are excluded.

**Acceptance Scenarios**:

1. **Given** a Work session resuming across epochs with restored checkpoint records, **When** the first resumed Work prompt is assembled, **Then** the Worker receives the latest two checkpoint diary summaries unless an existing interleaved timeline already contains those diary items.
2. **Given** a Work session whose session history is corrupted, **When** `nib/session` opens a fresh session, **Then** the recovery prompt includes the latest two submitted checkpoint diaries, bounded to 4 KiB, in place of the previous latest-one-only summary.
3. **Given** a Work session resumes after a stall or dead transport, **When** the watchdog retries the turn, **Then** the continuation prompt includes the bounded recent checkpoint diary summary.
4. **Given** a Work session resumes after SESSION_NOT_FOUND or rotates to a fresh session, **When** the fallback session opens, **Then** the recent persisted diary summary is included in the recovery context.
5. **Given** a Work session continues after a turn with checkpoints, **When** the next continuation prompt is built, **Then** it includes the latest two diary summaries so an in-session context compaction still leaves the model anchored on completed work and `next_steps`.
6. **Given** a Work rework or arbitration-resume turn in `WorkerRunner`, **When** the prompt is assembled, **Then** the recent diary summary is appended when the prompt does not already contain those diary items.

### User Story 3 - Add progress reminder to Issue #87 watchdog guidance (Priority: P1)

As a sofa operator, when the no-change watchdog warns a looping Worker, I want the warning to remind the Worker what it already completed and what it planned next.

**Why this priority**: A nudge that only says "stop re-reading" is stronger when paired with the Worker's own persisted completion and next-step diary entries.

**Independent Test**: Submit repeated no-change checkpoints past soft and hard thresholds and inspect the accepted payload's guidance for the latest diary summary.

**Acceptance Scenarios**:

1. **Given** soft or hard no-change guidance is emitted, **When** `sofa_checkpoint` returns, **Then** the guidance includes the bounded latest two diary summaries with `completed` and `next_steps`.
2. **Given** the no-change count is below the soft threshold, **When** `sofa_checkpoint` returns, **Then** no warning, guidance, or diary reminder is added.

### User Story 4 - Exempt read-only roles and preserve compatibility (Priority: P1)

As a sofa maintainer, I need `qc`, `expert1`, and `expert2` sessions to remain free of Work diary re-injection, and I need persisted checkpoint diary JSON/schema compatibility preserved.

**Why this priority**: Read-only roles have different context contracts and existing checkpoint state must remain deserializable.

**Independent Test**: Run checkpoint and recovery paths under read-only session roles and assert no diary summary is injected; verify `DiaryInput` and `CheckpointRecord` serialization contracts remain untouched.

**Acceptance Scenarios**:

1. **Given** a session role of `qc`, `expert1`, or `expert2` (case-insensitive), **When** continuation, recovery, or watchdog paths run, **Then** no recent Work diary summary is injected.
2. **Given** existing `DiaryInput` and checkpoint record JSON, **When** decoded and re-encoded, **Then** the schema and field names remain unchanged.
3. **Given** existing `FormatDiarySummary` callers, **When** the new bounded formatter is added, **Then** the old function remains available and backward compatible.

## Requirements

- Add a pure, deterministic `CheckpointDiary` prompt projection and formatter in `nib/session` with:
  - default maximum `2` entries;
  - default strict byte budget `4096` bytes / `4 KiB`;
  - latest-entry selection rendered oldest-to-newest with `seq`;
  - concise `completed`, `next_steps`, and non-empty `decisions`, `blockers`, and notes sections;
  - UTF-8-safe truncation such that `len(output) <= budget` and `utf8.ValidString(output)` is always true;
  - empty output when no diary entries exist or no renderable content exists.
- Map existing persisted `DiaryInput` data into the projection without changing `DiaryInput` or `CheckpointRecord` fields or JSON tags. Existing open questions map to blockers and hypotheses/test evidence map to notes.
- Track a bounded latest-two diary window on the Work session's `GateController` and on `WorkerRunner.runState`.
- Seed a Work `GateController` with restored recent checkpoint diaries so SESSION_NOT_FOUND fallback, corrupted-history recovery, and subsequent continuation prompts can use them.
- Attach the bounded recent diary summary to Work session resume, recovery, rotation, stall/transport retry, and continuation prompts.
- Deduplicate Worker prompt injection when the existing interleaved timeline already contains every item of the recent diary entries, so restored timeline entries are not rendered twice.
- Keep `qc`, `expert1`, and `expert2` exempt from diary seeding, tracking, and prompt injection.
- Append the bounded recent diary summary to the Issue #87 soft/hard no-change watchdog `guidance` only when guidance is emitted.
- Keep production Go functions under `funlen <= 80` and `gocognit <= 30`, with zero new `//nolint` suppressions, and keep `nib/session` free of `internal/*` imports.

## Success Criteria

- Focused unit tests in `nib/session` cover empty input, latest-two ordering, optional sections, default and custom byte bounds, UTF-8-safe truncation, work recovery/continuation/stall injection, and read-only role exemption.
- Focused unit tests in `internal/worker/runner` cover restored recent diary seeding, work resume/rework/rotation prompt injection, deduplication against the interleaved timeline, and QC/expert exclusion.
- `go run ./cmd/nibboundary ./nib/...`, `go test -race ./nib/session/... ./internal/worker/runner/...`, and `go run ./scripts/check-go-quality.go` pass.
