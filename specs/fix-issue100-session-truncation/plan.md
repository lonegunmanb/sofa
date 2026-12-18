# Implementation Plan

## Investigation

`nib/session/runner.go` drives every phase through `driveTurnLoop`, which
currently handles turn errors only through `recoverTurnAfterError`. Because
`RetryExecutor.isModelCallRetryable` falls through to
`RetryPolicy.ErrorMessageRegex`, an output-truncation `HarnessError` can be
blind-retried with the identical prompt and can never reach a phase-aware
continuation. `GateController` already records deferred mid-turn interjections
separately from `pendingTurnInterjections`, but has no drain accessor for the
deferred subset. `openQCPhaseSession` already constructs `sessionRecovery`,
while `openArbitratorPhaseSession` does not.

## Design

- Add `nib/session/output_truncation.go` with the message/error matchers,
  bounded constants, warning helper, and phase-aware
  `outputTruncationContinuationPrompt`.
- Add a nil-safe `GateController.DrainDeferredInterjections` that clears only
  `deferredInterjections`.
- Reject output truncation at the top of `RetryExecutor.isModelCallRetryable`.
- Extend `driveTurnLoop` with consecutive/per-phase truncation counters,
  context-handoff priority, in-session nudge recovery, and preserved
  `initialTaskPrompt` for turn-zero truncation followed by Issue #82 recovery.
- Split first-turn prompt construction so the task prompt (without the recent
  diary summary) is available for recovery rebuilds.
- Wire `newSessionRecovery` into `openArbitratorPhaseSession` and pass
  `RecoverSession` in `RunArbitratorPhase`.

## Old-Path Parity Table

All modified seams were checked with `rg` across `nib/session` before editing.

| Seam | Old behavior | New behavior parity |
| --- | --- | --- |
| `isModelCallRetryable` (`watchdog.go:851`) | Permanent errors, transient transport, transient/rate-limit categories, and regex matches are retryable. | Output truncation returns `false` before transient/regex checks; all other retry decisions are unchanged. |
| `RetryExecutor.retryTurnFailure` (`watchdog.go:335`) | Calls `isModelCallRetryable` and returns terminal error when false or retries exhausted. | Unchanged; output truncation now reaches the terminal error path immediately. |
| `GateController.deferredInterjections` (`gates.go:222`, `gates.go:605`, `gates.go:1183`) | Deferred items are copied into `TurnAccounting` at `EndTurn`, cleared at `EndTurn`, and cleared by `MarkRecoveryInterjectionsDelivered`. | New `DrainDeferredInterjections` clears only the deferred slice and leaves `pendingTurnInterjections` intact; `EndTurn` and recovery behavior remain unchanged when not drained. |
| `driveTurnLoop` error path (`runner.go:1232`) | Every turn error calls `recoverTurnAfterError`, then returns the error if not recovered. | Non-truncation errors follow the exact old path; truncation errors perform handoff check, bounded nudge, or original-error return. |
| `firstTurnPrompt` (`runner.go:1340`) | Drains pre-turn interjections once, merges them, appends pause reminder and diary summary. | Replaced by `firstTurnPrompts`, which returns the task prompt without diary summary plus the full first prompt; the emitted first prompt text is identical. |
| `nextTurnPromptAfterResult` (`runner.go:1360`) | Unchanged for successful turns. | Unchanged. |
| `openArbitratorPhaseSession` (`runner.go:937`) | No `RecoverSession`; `reopen` passed nil `OnSessionOpened`; emitter captured initial session ID. | Adds QC-style `sessionRecovery`, dynamic session-ID emitter, `OnSessionOpened` parity on reopen, and `RunArbitratorPhase` passes `RecoverSession`. Normal success paths remain identical. |
| `RunQCPhase` (`runner.go:654`) | Uses `driveTurnLoop` without `ProtocolReminder`, `IsQC=true`. | Unchanged config; gains truncation nudge behavior through `driveTurnLoop` with QC-specific prompt guidance. |
| `RunWorkNegotiationTurn` (`runner.go:994`) | Uses `driveTurnLoop` with `ProtocolReminder` and negotiation terminal tool. | Unchanged config; gains negotiation-specific truncation nudge behavior through `driveTurnLoop`. |

## Negative / Adversarial Coverage

- Config/parameter errors mentioning `max_output_tokens` are rejected by the
  matcher and stop the phase without a nudge or warning.
- Non-internal/unspecified `HarnessError` categories are rejected.
- Regexes matching `incomplete` and `500` cannot retry output truncation.
- Consecutive and per-phase bounds both surface the original
  `*runtime.HarnessError`.
- Deferred interjection drain preserves `pendingTurnInterjections`.
- Turn-zero pre-turn board message survives truncation -> nudge -> Issue #82
  recovery and clears Gate 4 via `sofa_post_message`.
- Context handoff wins over truncation nudge when a handoff checkpoint is
  ready, verified both end-to-end and through a deterministic direct-branch
  test with no preempt-channel signal.

## Constitution Check

- Spec-first artifacts are created before production code.
- Tests are written first and verified red before implementation.
- Changes stay inside `nib/session/**` and this spec directory, with zero Git
  process usage or `os/exec` imports.
- Logic remains deterministic and unit-testable with no new external daemons.
