# Feature Specification: Consecutive No-Change Checkpoint Watchdog and Nudge Guidance

**Feature Branch**: `fix-issue87-no-change-checkpoint-watchdog`

**Created**: 2026-12-15

**Status**: Draft

**Input**: GitHub Issue #87 (`feat(session): add consecutive no-change sofa_checkpoint watchdog and nudge guidance`).

## Background

During large cross-module tasks, an Agent can fall into a read-large-files -> context-compaction -> re-read loop without modifying the workspace. Periodic forced `sofa_checkpoint` calls silently succeed even when the checkpoint has no workspace diff, so the loop can continue indefinitely. The Work session must detect consecutive no-progress checkpoints and escalate guidance before the Agent burns hours without producing artifacts or code.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Detect consecutive no-change checkpoints (Priority: P1)

As a sofa operator, I need the Work session gate to count successful `sofa_checkpoint` calls that produced no workspace change so repeated no-op checkpoints are visible and actionable.

**Why this priority**: Progress detection is the foundation for both soft and hard nudges.

**Independent Test**: Invoke `sofa_checkpoint` repeatedly with a callback reporting no workspace changes and observe `consecutive_no_change_checkpoints` in the accepted response payload.

**Acceptance Scenarios**:

1. **Given** a Work session with no prior checkpoints, **When** a checkpoint succeeds with no workspace changes, **Then** the consecutive no-change count becomes `1` and the response includes `consecutive_no_change_checkpoints: 1`.
2. **Given** a non-empty consecutive no-change count, **When** a checkpoint succeeds with real workspace changes (or reports an advanced `CommitSHA`), **Then** the count resets to `0` and the response omits `consecutive_no_change_checkpoints` and any warning/guidance.
3. **Given** a callback that supplies the legacy zero-value `NoChanges` with a distinct non-empty `CommitSHA`, **When** the checkpoint succeeds, **Then** it is treated as progress and never produces a false no-change count.
4. **Given** a callback that supplies the same non-empty `CommitSHA` as the previous checkpoint and does not explicitly report changes, **When** the checkpoint succeeds, **Then** it is treated as no workspace change.
5. **Given** consecutive clean checkpoints reporting the same non-empty `CommitSHA` (`A`), **When** a subsequent checkpoint still reports `NoChanges: true` but supplies a distinct non-empty `CommitSHA` (`B`), **Then** it is treated as progress: the remembered SHA becomes `B`, the consecutive no-change count resets to `0`, and the response omits the counter and any warning/guidance; a following clean checkpoint at `B` counts as `1`.

### User Story 2 - Guide the Agent at soft and hard thresholds (Priority: P1)

As a sofa operator, I need escalating guidance in the `sofa_checkpoint` response when the Agent keeps checkpointing without workspace progress.

**Why this priority**: The model must receive actionable instructions at the point it submits the no-op checkpoint.

**Independent Test**: Submit 4 and 8 consecutive no-change checkpoints against the default thresholds and inspect the accepted response payloads.

**Acceptance Scenarios**:

1. **Given** the defaults `DefaultNoChangeCheckpointSoftThreshold = 4` and `DefaultNoChangeCheckpointHardThreshold = 8`, **When** fewer than 4 consecutive no-change checkpoints occur, **Then** the response contains no `warning` or `guidance` field.
2. **Given** `consecutiveNoChangeCheckpoints >= softThreshold` and `< hardThreshold`, **When** `sofa_checkpoint` succeeds, **Then** the response includes an explicit `warning` and `guidance` instructing the Agent to stop re-reading files, immediately persist confirmed findings into a spec/research/plan file on disk, and begin implementing the first task.
3. **Given** `consecutiveNoChangeCheckpoints >= hardThreshold`, **When** `sofa_checkpoint` succeeds, **Then** the response includes a stronger escalation `warning` and `guidance` instructing the Agent to make concrete file progress immediately or call `sofa_request_decision` to report what is blocking it instead of looping.
4. **Given** custom soft/hard thresholds configured on the gate, **When** the thresholds are reached, **Then** the corresponding guidance follows the configured thresholds.

### User Story 3 - Exempt read-only roles and preserve backward compatibility (Priority: P1)

As a sofa maintainer, I need read-only sessions (`qc`, `expert1`, `expert2`) and existing `CheckpointResult` callers to remain unaffected.

**Why this priority**: Read-only roles do not own writes, and existing integrations must not break or receive false watchdog warnings.

**Independent Test**: Run no-change checkpoints under read-only roles and with legacy callback shapes and verify zero warnings and zero exposed counters.

**Acceptance Scenarios**:

1. **Given** a session whose role is `qc`, `expert1`, or `expert2` (case-insensitive), **When** any number of no-change checkpoints succeed, **Then** the consecutive no-change count stays `0` and the response contains no warning, guidance, or counter.
2. **Given** an existing `ControlHooks` implementation that only implements `OnCheckpointRequested(ctx, diary) error`, **When** `sofa_checkpoint` succeeds, **Then** it continues to compile and succeed without false no-change warnings.
3. **Given** a runner callback that records a clean checkpoint (`InitialSHA == FinalSHA`), **When** it reports to the gate, **Then** `NoChanges` is true; **Given** the commit SHA advanced (`InitialSHA != FinalSHA`), **Then** `NoChanges` is false and the counter resets.

## Requirements

- Add `DefaultNoChangeCheckpointSoftThreshold = 4` and `DefaultNoChangeCheckpointHardThreshold = 8` in `nib/session`.
- Add a backward-compatible `CheckpointResult` with `NoChanges bool` and `CommitSHA string`, plus an optional result-returning hooks interface so existing `ControlHooks` implementations keep working.
- Track `consecutiveNoChangeCheckpoints` on `GateController`, configured by session role and optional thresholds.
- Include `warning` and `guidance` fields in the accepted `sofa_checkpoint` JSON payload at soft/hard thresholds, and `consecutive_no_change_checkpoints` whenever it is greater than zero.
- Wire `internal/worker/runner` checkpoint persistence so a completed checkpoint reports `NoChanges` when its commit SHA did not advance.
- Compare the reported non-empty `CommitSHA` against the last remembered non-empty SHA before incrementing on `NoChanges: true`; when the SHA advanced between checkpoints, reset the streak and suppress guidance while still counting a first clean checkpoint as `1`.
- Keep all production Go functions compliant with `nibboundary`, `funlen <= 80`, and `gocognit <= 30`.

## Success Criteria

- Focused unit tests in `nib/session` cover below-soft, soft N=4, hard N=8, reset-on-change, read-only roles, and backward-compatible commit SHA behavior.
- A focused `internal/worker/runner` test proves the checkpoint callback sets `NoChanges` accurately for clean versus dirty worktrees.
- `go run ./cmd/nibboundary ./nib/...`, `go test -race ./nib/session/... ./internal/worker/runner/...`, and `go run ./scripts/check-go-quality.go` pass.
