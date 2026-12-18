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
| `isOutputTruncatedMessage` (`output_truncation.go:60`) | Round-2 matcher accepted reason values only when followed immediately by punctuation/end-of-string, rejected any `invalid <word>:` prefix (including generic `Invalid response:` wrappers), and ran validation patterns over a diagnostic truncated at any `captured tool stdout`/`stderr` mention (including inside quoted JSON). | Recognizes reviewed incomplete-response variants (`max_tokens`/`length` as a complete delimited reason), matches whole JSON reason keys (`reason`/`stop_reason`/`finish_reason`, quoted or standalone) with no `.`/`_`/`-` suffix leakage, accepts LF/CRLF metadata lines and parenthesized annotations after a complete reason value, limits invalid-field validation to parameter/config diagnostics (snake_case or known model-parameter identifiers and explicit parameter/field/config markers), and rejects those diagnostics only in the primary provider diagnostic before an appended captured-output section. |
| `primaryOutputTruncationDiagnostic` (`output_truncation.go:91`) | Cut the diagnostic at the first substring occurrence of any captured-output marker, even when the marker sits inside a JSON string value or prose. | Scans outside double-quoted JSON strings (requires a JSON delimiter plus a matching, escape-aware closing quote; resets at raw line breaks) and strips only a captured-output marker that begins an appended section after `;`, `,`, a line break, `|`, or `(`, preserving later structured reason fields such as `"finish_reason":"length"` while still dropping captured tool stderr such as `invalid patch:`. |
| `isModelCallRetryable` (`watchdog.go:851`) | Permanent errors short-circuited to `false`; transient transport, transient/rate-limit categories, and regex matches were retryable. | Permanent-error short-circuit is unchanged; output truncation also returns `false` before transient/regex checks, while all other retry decisions are unchanged. |
| `RetryExecutor.retryTurnFailure` (`watchdog.go:332`) | Permanent errors returned terminal; transient transport failures reopened when `Reopen != nil`; other errors used `isModelCallRetryable` and regex backoff. | Permanent errors remain terminal; recognized output truncation is returned to the phase loop before the separate transport-reopen and regex branches; ordinary `io.ErrUnexpectedEOF`/transport failures still reopen unchanged. |
| `GateController.deferredInterjections` (`gates.go:222`, `gates.go:605`, `gates.go:1183`) | Deferred items are copied into `TurnAccounting` at `EndTurn`, cleared at `EndTurn`, and cleared by `MarkRecoveryInterjectionsDelivered`. | New `DrainDeferredInterjections` clears only the deferred slice and leaves `pendingTurnInterjections` intact; `EndTurn` and recovery behavior remain unchanged when not drained. |
| `driveTurnLoop` error path (`runner.go:1232`) | Every turn error calls `recoverTurnAfterError`, then returns the error if not recovered. | Non-truncation errors follow the exact old path; truncation errors perform handoff check, bounded nudge, or original-error return. After every turn the phase refreshes its active session handle from the phase holder so a watchdog transport reopen propagates to the next nudge and to recovery. |
| `firstTurnPrompt` (`runner.go:1340`) | Drains pre-turn interjections once, merges them, appends pause reminder and diary summary. | Replaced by `firstTurnPrompts`, which returns the task prompt without diary summary plus the full first prompt; the emitted first prompt text is identical. |
| `nextTurnPromptAfterResult` (`runner.go:1360`) | Unchanged for successful turns. | Unchanged. |
| `openArbitratorPhaseSession` (`runner.go:937`) | No `RecoverSession`; `reopen` passed nil `OnSessionOpened`; emitter captured initial session ID. | Adds QC-style `sessionRecovery`, dynamic session-ID emitter, `OnSessionOpened` parity on reopen, and `RunArbitratorPhase` passes `RecoverSession`. Normal success paths remain identical. |
| `RunQCPhase` (`runner.go:654`) | Uses `driveTurnLoop` without `ProtocolReminder`, `IsQC=true`. | Unchanged config; gains truncation nudge behavior through `driveTurnLoop` with QC-specific prompt guidance. |
| `RunWorkNegotiationTurn` (`runner.go:994`) | Uses `driveTurnLoop` with `ProtocolReminder` and negotiation terminal tool. | Unchanged config; gains negotiation-specific truncation nudge behavior through `driveTurnLoop`. |

## Negative / Adversarial Coverage

- Config/parameter errors mentioning `max_output_tokens`, including HTTP 400
  numeric-range and provider-maximum diagnostics, are rejected by the matcher
  and stop the phase without a nudge or warning; a same-status `Incomplete
  response returned, reason: max_output_tokens` positive control still nudges.
- The reviewed `Incomplete response returned (max_tokens)` and `Incomplete
  response returned (length)` variants nudge, while `Incomplete response
  returned: input context length exceeded` does not match the incidental word
  `length`.
- JSON reason keys match only whole keys, so
  `previous_finish_reason: length` and `previous.finish_reason: length` are
  rejected while `finish_reason: length` with JSON quotes and optional
  whitespace is accepted.
- Incomplete-response reason values must be complete delimited tokens, so
  `Incomplete response returned: length of input context exceeds the context
  window` is rejected while `Incomplete response returned (length)` and
  `Incomplete response returned, reason: max_output_tokens` are accepted.
- Validation-pattern rejection is scoped to the primary provider diagnostic,
  so captured tool stderr such as `invalid patch:` cannot suppress a genuine
  `Incomplete response returned, reason: max_output_tokens` recovery.
- Complete `finish_reason`/`stop_reason` values remain recognized when followed
  by an LF/CRLF metadata line (`request_id: ...`) or a parenthesized annotation;
  input-context prose such as `finish_reason: length of input context` is still
  rejected because the value is not followed by a delimiter.
- Generic provider wrappers such as `Invalid response: Incomplete response
  returned, reason: max_output_tokens` are not treated as request parameter
  validation errors, while snake_case/known parameter diagnostics and the
  HTTP 400 minimum/maximum range messages remain excluded.
- Captured-output stripping does not cut inside JSON string values, so
  `{"message":"captured tool stdout was empty","finish_reason":"length"}`
  retains its structured truncation reason while an appended
  `; captured tool stderr: invalid patch: ...` section is still dropped.
- Non-internal/unspecified `HarnessError` categories are rejected.
- Regexes matching `incomplete` and `500` cannot retry output truncation.
- A recognized truncation whose diagnostic contains transport-like text nudges
  the same session instead of triggering transport reopen; a genuine
  `io.ErrUnexpectedEOF` still reopens, and the subsequent truncation nudge is
  sent to the reopened handle.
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
