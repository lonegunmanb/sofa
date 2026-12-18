# Feature Specification: Host `nib/session` Bounded `max_output_tokens` Recovery

**Feature Branch**: `fix-issue100-session-truncation`

**Created**: 2026-12-18

**Status**: Approved

**Input**: GitHub Issue #100 reviewed design (`fix(codex,session): handle 'Incomplete response returned, reason: max_output_tokens' without fatally failing the node`), host-only `nib/session` scope.

## Background

A Codex turn can end with `Incomplete response returned, reason: max_output_tokens` when a
single-turn response (reasoning, patch, or tool arguments) reaches the provider's output-token
limit. This is distinct from input context exhaustion (`context_length_exceeded`). Treating it as a
permanent node failure loses recoverable work; blindly retrying the identical prompt with the same
large task also risks repeating the truncation.

This slice implements the host-owned recovery layer inside `nib/session` only. Plugin
classification, `harness.proto`, and `internal/**` wiring are out of scope for this sibling slice.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Output truncation never causes blind identical-prompt retries (Priority: P1)

As a run operator, I need `nib/session` to recognize output-token truncation errors and avoid the
generic model-call retry path, so the host can guide the model to split its work instead of
re-sending the identical prompt.

**Acceptance Scenarios**:

1. **Given** an error message such as `Incomplete response returned, reason: max_output_tokens`,
   **When** `isOutputTruncatedMessage` evaluates it, **Then** it returns `true`.
2. **Given** HTTP 400 parameter/config validation errors mentioning `max_output_tokens` (for
   example `unsupported`, `invalid value`, `must be`, `unknown parameter`, or `unrecognized`),
   **When** evaluated, **Then** they return `false` and are never treated as truncation.
3. **Given** a `*runtime.HarnessError` with `ErrorCategoryInternal` or
   `ErrorCategoryUnspecified` and a truncation message, **When** `isOutputTruncatedError` runs,
   **Then** it returns `true`; permanent categories or non-Harness errors return `false`.
4. **Given** `RetryPolicy.ErrorMessageRegex` matches `incomplete` or `500`, **When**
   `RetryExecutor.isModelCallRetryable` sees an output-truncation `HarnessError`, **Then** it
   returns `false` and performs zero blind retries.

### User Story 2 - Bounded in-session continuation nudge recovers single truncations (Priority: P1)

As a worker session, when a turn hits `max_output_tokens`, I need the same live session to receive
a phase-aware nudge to continue in smaller steps, while bounded counters prevent infinite loops.

**Acceptance Scenarios**:

1. **Given** a Work session whose first turn returns output truncation, **When** the host handles
   the error, **Then** it emits an `EventSessionWarning` containing `1/3` and the original error,
   sends a smaller-step continuation prompt on the same session (no close/reopen), and completes
   when the next turn succeeds.
2. **Given** three consecutive truncations, **When** the third nudge also truncates, **Then** the
   host surfaces the original `*runtime.HarnessError` instead of looping forever.
3. **Given** eight truncation recoveries spread across a phase (successful turns reset only the
   consecutive counter), **When** the ninth truncation occurs, **Then** the phase stops and
   surfaces the original `*runtime.HarnessError`.
4. **Given** negotiation-only or protocol-reminder phases, **When** the nudge is built, **Then** it
   tells the model to keep output/arguments concise and invoke `NativeTerminalTool` without
   instructing locked workspace tools or patches.
5. **Given** a QC phase, **When** the nudge is built, **Then** it uses read-only audit wording,
   splits inspection into smaller steps, and finishes with `sofa_qc_submit_verdict`.
6. **Given** active gate reminders and deferred mid-turn interjections, **When** the nudge is
   built, **Then** pause/checkpoint/human reminders and drained deferred interjections are merged
   without clearing `pendingTurnInterjections`.

### User Story 3 - Watermark handoff wins over a locked-session nudge (Priority: P1)

As a full-context Work session, I need a ready 80% context handoff to rotate to a fresh 0%-load
session instead of nudging a tool-locked full session.

**Acceptance Scenarios**:

1. **Given** `PendingTurnPreempt() == TurnPreemptContextHandoff` when an output-truncation error
   arrives, **When** the loop handles the error, **Then** `maybeHandleTurnPreemption` runs first,
   rotates to a fresh session, and sends the handoff prompt rather than the truncation nudge.

### User Story 4 - Turn-zero truncation + Issue #82 recovery preserves pre-turn board messages (Priority: P1)

As an operator who sent a board message before the first turn, I need a turn-zero truncation
followed by an orphaned-tool-call recovery to retain both the original task prompt and the pre-turn
human message, so Gate 4 cannot deadlock completion.

**Acceptance Scenarios**:

1. **Given** a pre-turn human board message and a first turn that truncates with
   `max_output_tokens`, **When** the nudge triggers Issue #82 `No tool output found for tool call`
   and a fresh session opens, **Then** the fresh session's reopening prompt contains the saved
   `initialTaskPrompt` (original prompt plus merged pre-turn interjections, excluding recent diary
   summary) plus a concise split-work note and active human-pause reminder.
2. **Given** the recovered session receives the preserved prompt, **When** it replies with
   `sofa_post_message` and completes work, **Then** Gate 4 acknowledges the board message and the
   phase completes without deadlock.
3. **Given** a QC-safe reading of the same recovery, **When** the prompt is rebuilt, **Then** the
   split-work note remains phase-aware and no locked workspace mutation guidance appears in
   negotiation/protocol phases.

### User Story 5 - Cross-phase parity for QC, Arbitrator, and Negotiation (Priority: P1)

As a controller running read-only or negotiation phases, I need the same bounded truncation recovery
and arbitrator fresh-session recovery parity, so these phases do not fail fatally on recoverable
output truncation.

**Acceptance Scenarios**:

1. **Given** `RunQCPhase`, **When** a turn truncates, **Then** the QC session receives the QC-aware
   nudge and completes with a verdict on the next turn.
2. **Given** `RunArbitratorPhase`, **When** a turn truncates and a later nudge returns an orphaned
   tool-call error, **Then** the arbitrator phase opens a fresh session through `sessionRecovery`
   and retains the pending prompt/interjections.
3. **Given** `RunWorkNegotiationTurn`, **When** a turn truncates, **Then** the nudge references the
   negotiation terminal tool and never instructs patches or locked workspace tools.

## Requirements *(mandatory)*

- **FR-001**: `isOutputTruncatedMessage` MUST exclude parameter/config validation messages first:
  `unsupported`, `invalid value`, `must be`, `unknown parameter`, `unrecognized` (case-insensitive).
- **FR-002**: `isOutputTruncatedMessage` MUST match `max_output_tokens` with truncation context
  (`incomplete`, `reason`, `truncated`, `exceeded`, `reached`, `hit`, `limit`, `stopped`);
  `output token limit` / `output tokens limit`; reason/stop_reason/finish_reason pairs for
  `max_tokens` and `finish_reason: length` tolerating whitespace and JSON quotes; and
  `finish_reason_max_tokens` / `stop_reason_max_tokens`.
- **FR-003**: `isOutputTruncatedError` MUST match only `*runtime.HarnessError` (including wrapped)
  with `ErrorCategoryInternal` or `ErrorCategoryUnspecified` and a matching message.
- **FR-004**: `RetryExecutor.isModelCallRetryable` MUST explicitly return `false` for output
  truncation even when `ErrorMessageRegex` matches `incomplete` or `500`.
- **FR-005**: `GateController.DrainDeferredInterjections` MUST be nil-receiver safe, return and clear
  `deferredInterjections`, and leave `pendingTurnInterjections` intact.
- **FR-006**: `driveTurnLoop` MUST bound consecutive truncations at 3 (reset to 0 on any `err == nil`)
  and per-phase truncations at 8, surfacing the original `*runtime.HarnessError` when exhausted.
- **FR-007**: Truncation handling MUST prioritize `TurnPreemptContextHandoff` rotation over nudging.
- **FR-008**: Truncation nudges MUST emit `EventSessionWarning` with `n/3` and original error, adapt
  guidance to negotiation/protocol, QC, or Work phase, append active gate reminders, and merge
  drained deferred interjections.
- **FR-009**: `driveTurnLoop` MUST save `initialTaskPrompt` (initial prompt plus first-turn merged
  pre-turn interjections, excluding recent diary summary) and rebuild the reopening prompt after a
  turn-zero truncation nudge triggers Issue #82 recovery.
- **FR-010**: `RunArbitratorPhase` MUST wire `sessionRecovery` through
  `openArbitratorPhaseSession` with the same fresh-session semantics as `RunQCPhase`.
- **FR-011**: All code MUST stay within `nib/session/**` and obey `[NIB001]`/`[NIB002]`, `hookspurity`,
  `git_free_guard_test.go`, and root `.golangci.yml` (`funlen <= 80`, `gocognit <= 30`).

## Success Criteria *(mandatory)*

- **SC-001**: 100% of positive truncation variants match and 100% of parameter/config validation
  negative controls do not.
- **SC-002**: Output truncation is never retried by `RetryExecutor` regardless of regex policy.
- **SC-003**: A single truncation recovers in-session with no close/reopen and a `1/3` warning.
- **SC-004**: Consecutive and per-phase truncation loops terminate at 3 and 8 respectively and
  surface the original `*runtime.HarnessError`.
- **SC-005**: Turn-zero truncation plus Issue #82 recovery preserves original prompt and pre-turn
  board messages and passes Gate 4 via `sofa_post_message`.
- **SC-006**: Ready context handoff rotates before nudging; QC, arbitrator, and negotiation phases
  all recover with phase-appropriate prompts.

## Assumptions

- Only `nib/session/**` and `specs/fix-issue100-session-truncation/**` are modified; plugin
  classification and `internal/**` wiring are handled by sibling slices.
- `isOutputTruncatedError` intentionally ignores `ErrorCategoryContextLimit` (permanent input
  context exhaustion), matching the reviewed Issue #100 design.
