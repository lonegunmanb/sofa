# Implementation Plan: Consecutive No-Change Checkpoint Watchdog and Nudge Guidance

## Technical Context

- `nib/session/gates.go` owns `GateController`, checkpoint pending counters, and accepted checkpoint accounting.
- `nib/session/protocol_tools.go` builds the `sofa_checkpoint` handler and accepted JSON response.
- `nib/session/diary.go` defines `DiaryInput` and `ControlHooks`.
- `internal/worker/runner/run_attempt_helpers.go` builds `CheckpointFn` from `runState.saveCheckpoint`, which returns `checkpoint.CheckpointRecord` with `InitialSHA` and `FinalSHA`.
- Read-only roles are identified by `SessionRole`; `qc`, `expert1`, and `expert2` must never accumulate no-change counts.

## Constitution Check

- **Spec-First**: Feature spec, plan, and TDD tasks exist before production edits.
- **TDD**: Failing tests are added before implementation and observed red.
- **Pure Core**: The watchdog is deterministic state on `GateController`; runner Git access stays behind the existing `git.Adapter` and checkpoint manager boundaries.
- **Backward Compatibility**: Existing `ControlHooks.OnCheckpointRequested` remains unchanged; result metadata is reported through an optional interface.
- **Quality Gates**: Production changes remain small, dependency-boundary compliant, and within linter limits.

## Design

### Session Data Model

- `CheckpointResult{NoChanges bool, CommitSHA string}` in `nib/session`.
- `CheckpointResultHooks` optional interface:
  `OnCheckpointRequestedWithResult(ctx, diary) (CheckpointResult, error)`.
- `CheckpointProgressHooks` optional primitive interface:
  `OnCheckpointRequestedWithProgress(ctx, diary) (noChanges bool, commitSHA string, err error)`,
  so `internal/worker/runner` can report progress without adding a `nib/session` import to the
  architecture dependency graph.
- `GateControllerConfig` adds:
  - `SessionRole string`
  - `NoChangeCheckpointSoftThreshold int` (zero -> `DefaultNoChangeCheckpointSoftThreshold`)
  - `NoChangeCheckpointHardThreshold int` (zero -> `DefaultNoChangeCheckpointHardThreshold`)
- `WorkSessionConfig` forwards the same optional thresholds and role into `GateControllerConfig`.
- `GateController` tracks `consecutiveNoChangeCheckpoints` and the latest non-empty checkpoint `CommitSHA`.

### Progress Classification

1. Read-only roles (`qc`, `expert1`, `expert2`) always keep the count at `0`.
2. If `result.NoChanges` is true:
   - when both `result.CommitSHA` and the remembered SHA are non-empty and differ, the commit
     advanced between checkpoints, so remember the new SHA, reset the count to `0`, and suppress
     guidance;
   - otherwise increment the count and remember a non-empty current SHA. This retains the first
     clean checkpoint count of `1` when no previous SHA is known and accumulates when the SHA is
     unchanged or absent.
3. Otherwise, when `result.CommitSHA` is non-empty:
   - same non-empty SHA as the previous checkpoint -> increment;
   - new/different SHA -> reset to `0` and remember the SHA.
4. Otherwise (no explicit flag and no commit metadata), treat as changed/reset to `0` to avoid false positives for legacy callers.
5. When no commit SHA is reported and no explicit no-change flag is set, clear the remembered SHA so stale comparisons cannot create false positives.

### Response Payload

- Start with `{"accepted": true}`.
- If `consecutive_no_change_checkpoints > 0`, add `consecutive_no_change_checkpoints`.
- At `>= softThreshold` and `< hardThreshold`, add `warning` and `guidance` with soft nudge text.
- At `>= hardThreshold`, add stronger `warning` and `guidance` escalation mentioning `sofa_request_decision`.
- Below soft threshold, add neither `warning` nor `guidance`.

### Runner Wiring

- `runState.saveCheckpoint` already yields a `CheckpointRecord` whose `InitialSHA` and `FinalSHA` are populated by `checkpoint.Manager.SaveCheckpoint`.
- Change the Work checkpoint callback contract to return `session.CheckpointResult` (using `nib/session` directly in `internal/worker/runner`):
  - `NoChanges: rec.InitialSHA == rec.FinalSHA`
  - `CommitSHA: rec.FinalSHA`
- `workerControlHooks` implements `CheckpointProgressHooks` and keeps the legacy `OnCheckpointRequested` method working.

## Files Touched

- `nib/session/checkpoint_watchdog.go` (new): constants, `CheckpointResult`, optional interface, watchdog helpers/guidance.
- `nib/session/gates.go`: config fields, gate state, role/result accounting, getters.
- `nib/session/protocol_tools.go`: use result-returning hook when available, emit accepted payload fields.
- `nib/session/runner.go`: pass session role and optional thresholds into the gate.
- `internal/worker/runner/worker_runner.go`: callback/hook signatures and result-returning hook implementation.
- `internal/worker/runner/run_attempt_helpers.go`: return `CheckpointResult` from `saveCheckpoint` record.
- `nib/session/no_change_checkpoint_watchdog_test.go` (new): session TDD coverage.
- `internal/worker/runner/no_change_checkpoint_watchdog_test.go` (new): runner clean/dirty callback coverage.

## Risks & Mitigations

- **False positives for legacy hooks**: treat missing metadata and zero-value `NoChanges` with an empty SHA as changed, never as no-change.
- **Role mismatch**: honor both `GateControllerConfig.SessionRole` and `WorkProtocolOptions.SessionRole` when mounting tools.
- **Counter races**: update and read watchdog state under `GateController.mu`.
- **Function-size limits**: keep guidance formatting and progress classification in small helpers.
