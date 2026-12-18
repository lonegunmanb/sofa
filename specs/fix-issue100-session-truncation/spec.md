# Issue 100: Host `nib/session` bounded `max_output_tokens` recovery

## Goal

Recover an active Agent session when the model stops early because of its
per-turn `max_output_tokens` output budget, without blind-retrying the identical
prompt and without losing pre-turn human board messages across a subsequent
Issue #82 fresh-session recovery.

## Scope

Only `nib/session/**` and this specification directory are in scope. Plugins,
protobuf definitions, and `internal/**` remain unchanged.

## Requirements

1. **Output-truncation classification**
   - Parameter/config validation errors (`unsupported`, `invalid value`,
     `must be`, `unknown parameter`, `unrecognized`) are excluded first, so
     HTTP 400 errors mentioning `max_output_tokens` are never treated as
     output truncation.
   - True output truncation matches:
     - `max_output_tokens` together with truncation context (`incomplete`,
       `reason`, `truncated`, `exceeded`, `reached`, `hit`, `limit`,
       `stopped`);
     - `output token limit` / `output tokens limit`;
     - `reason: max_tokens`, `stop_reason: max_tokens`,
       `finish_reason: max_tokens`, or `finish_reason: length`, tolerating
       optional whitespace and JSON quotes around `:`;
     - `finish_reason_max_tokens` / `stop_reason_max_tokens`.
   - `isOutputTruncatedError` accepts only `*runtime.HarnessError` with
     `ErrorCategoryInternal` or `ErrorCategoryUnspecified` whose message
     matches the output-truncation matcher.

2. **No blind retry**
   - `RetryExecutor.isModelCallRetryable` returns `false` for every
     output-truncation error, even when `RetryPolicy.ErrorMessageRegex` matches
     substrings such as `incomplete` or `500`.

3. **Deferred interjection draining**
   - `GateController.DrainDeferredInterjections` is nil-safe, returns a copy of
     the deferred interjections, and clears only the deferred buffer while
     preserving `pendingTurnInterjections` for later Issue #82 recovery.

4. **Bounded in-session continuation**
   - `driveTurnLoop` bounds output-truncation recovery with
     `maxConsecutiveOutputTruncations = 3` (reset to `0` on `err == nil`) and
     `maxOutputTruncationsPerPhase = 8`.
   - When a truncation error arrives and
     `p.Gates.PendingTurnPreempt() == TurnPreemptContextHandoff`, context
     handoff rotation runs first instead of nudging the full session.
   - Otherwise an allowed truncation emits `EventSessionWarning` with the
     `1/3`, `2/3`, or `3/3` consecutive counter and the original error, then
     issues `outputTruncationContinuationPrompt(p)`:
     - Negotiation phases (`NegotiationOnly()` or non-empty
       `ProtocolReminder`) ask for concise output/arguments and the native
       terminal tool without mentioning patches or locked workspace tools.
     - QC phases ask for a read-only audit perspective, smaller inspection
       steps, and `sofa_qc_submit_verdict` (via the terminal tool).
     - Work phases ask for smaller incremental edits, no oversized patches or
       full-file rewrites, and checking current workspace state.
     - Active pause, checkpoint, and human-pause reminders are appended, and
       deferred interjections are merged into the nudge prompt.
   - Exhausting either bound surfaces the original `*runtime.HarnessError`.

5. **Turn-zero truncation -> Issue #82 recovery parity**
   - Save the first-turn task prompt (`InitialPrompt` plus merged pre-turn
     interjections, excluding the recent diary summary).
   - If a `turns == 0` truncation nudge runs into Issue #82 fresh-session
     recovery, rebuild the fresh session's prompt from the saved task prompt
     plus a concise split-work note and any active pause/human-pause reminder.
   - Pre-turn board messages are preserved and can be answered with
     `sofa_post_message`, avoiding a Gate 4 deadlock.

6. **Arbitrator recovery parity**
   - `openArbitratorPhaseSession` wires `newSessionRecovery` the same way as
     `openQCPhaseSession`, and `RunArbitratorPhase` passes the recovery
     callback into `driveTurnLoop`.

## Acceptance

- Pure unit tests cover matcher positive/negative cases, exclusion of HTTP 400
  configuration errors, deferred-interjection draining, and phase-aware
  continuation prompts.
- Work-phase tests cover single truncation recovery, consecutive and
  per-phase bounds, no blind regex retry, context-handoff priority, and the
  turn-zero pre-turn-message -> truncation -> Issue #82 recovery flow.
- QC, arbitrator, and work-negotiation phase tests verify their specific
  continuation guidance; arbitrator tests also verify fresh-session recovery.
- `go test -race ./nib/session`, `golangci-lint run ./nib/session/...`, and
  `go run ./cmd/nibboundary ./nib/...` pass.
