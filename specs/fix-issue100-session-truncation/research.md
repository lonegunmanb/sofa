# Research: Host `nib/session` Bounded `max_output_tokens` Recovery

## Findings

- `runtime.HarnessError` carries `Category`, `HTTPStatusCode`, and `Message`; output truncation
  from Codex arrives as `ErrorCategoryInternal` (HTTP 500) with the original message. The reviewed
  design keeps recovery in `nib/session` and recognizes truncation only for `Internal` /
  `Unspecified` categories, excluding permanent categories such as `ContextLimit`.
- `nib/session/recovery.go` already centralizes provider-error predicate logic and
  `isPermanentRecoveryCategory`; the new truncation matcher belongs there to reuse that exclusion
  semantics and stay adjacent to Issue #82 corrupted-history recovery.
- `RetryExecutor.isModelCallRetryable` falls through to `RetryPolicy.ErrorMessageRegex` after
  category checks. An explicit truncation check before regex matching is required so a broad
  `incomplete`/`500` regex cannot blind-retry an identical prompt.
- `driveTurnLoop` owns all five phase loops. Truncation handling must be shared, while prompt
  wording depends on phase signals available in `turnLoopParams` (`Gates.NegotiationOnly()`,
  `ProtocolReminder`, `IsQC`, `NativeTerminalTool`).
- `GateController.recordMidTurnInterjectionsLocked` tracks mid-turn interjections in both
  `pendingTurnInterjections` (for Issue #82 fresh-session system-prompt replay) and
  `deferredInterjections` (for deferred delivery). Draining only the deferred slice for a nudge
  preserves fresh-session recovery input.
- `firstTurnPrompt` merges drained pre-turn board messages into the first prompt and appends recent
  diary summary. When a turn-zero truncation nudge later triggers Issue #82 recovery, the original
  task prompt and pre-turn messages must be reconstructed without duplicating the diary summary
  (which `sessionRecovery.recoveryPrompt` already injects).
- `openQCPhaseSession` wires `sessionRecovery`, while `openArbitratorPhaseSession` only wires
  `newSessionReopener` and does not pass `RecoverSession` to `driveTurnLoop`. Mirroring QC gives
  arbitrator phases the same fresh-session recovery parity.

## Decisions

- Parameter/config validation exclusion runs first in `isOutputTruncatedMessage`.
- JSON quotes and whitespace around reason/stop_reason/finish_reason separators are tolerated with
  package-level compiled regular expressions.
- Truncation retry counters live per `driveTurnLoop` phase: consecutive counter resets on any
  `err == nil`, per-phase counter never resets within the phase.
- Handoff priority runs on truncation errors before building a nudge; if the bound is already
  exhausted, the original error is surfaced.
- Turn-zero recovery rebuild uses the saved diary-free `initialTaskPrompt` plus a phase-aware
  split-work note and active pause/human reminders.
