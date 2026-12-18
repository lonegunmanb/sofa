# Contract: `nib/session` Output-Truncation Recovery

## Matcher Contract

```go
func isOutputTruncatedMessage(message string) bool
func isOutputTruncatedError(err error) bool
```

- Validation/config messages containing any of `unsupported`, `invalid value`, `must be`,
  `unknown parameter`, `unrecognized` return `false` first.
- True output-truncation forms from Issue #100 return `true`.
- `isOutputTruncatedError` returns `false` for `nil`, non-`HarnessError`, permanent categories, and
  categories other than `ErrorCategoryInternal` / `ErrorCategoryUnspecified`.

## Retry Contract

```go
func (r *RetryExecutor) isModelCallRetryable(err error) bool
```

- Output-truncation errors always return `false`, even when `ErrorMessageRegex` matches the error
  text (`incomplete`, `500`, etc.).
- All existing transient, rate-limit, and regex behavior for other errors remains unchanged.

## Gate Contract

```go
func (g *GateController) DrainDeferredInterjections() []HumanInterjection
```

- Calling on a nil receiver returns `nil` without panicking.
- Returns a cloned copy of deferred interjections and clears only `deferredInterjections`.
- `pendingTurnInterjections` and `PendingTurnInterjections()` remain intact for later Issue #82
  recovery.

## Loop Contract

- `driveTurnLoop` emits `EventSessionWarning` with `n/3` and the original error for each processed
  truncation nudge.
- Consecutive truncations allow at most 3 nudges; a 4th surfaces the original `*runtime.HarnessError`.
- Per-phase truncations allow at most 8 recoveries; a 9th surfaces the original `*runtime.HarnessError`.
- Any turn returning `err == nil` resets the consecutive counter only.
- If `PendingTurnPreempt() == TurnPreemptContextHandoff`, rotation runs instead of nudging.
- Turn-zero truncation followed by Issue #82 recovery rebuilds the prompt from `initialTaskPrompt` +
  split-work note + active pause/human reminders.
- `RunArbitratorPhase` wires `sessionRecovery` with fresh-session semantics equivalent to
  `RunQCPhase`.
