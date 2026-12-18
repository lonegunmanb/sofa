# Data Model: Host `nib/session` Bounded `max_output_tokens` Recovery

## Output-Truncation Classification

| Concept | Definition |
| --- | --- |
| Validation exclusion | Case-insensitive match for `unsupported`, `invalid value`, `must be`, `unknown parameter`, or `unrecognized`; immediately returns `false`. |
| Truncation context | Case-insensitive match for `max_output_tokens` co-occurring with `incomplete`, `reason`, `truncated`, `exceeded`, `reached`, `hit`, `limit`, or `stopped`. |
| Reason phrases | `output token limit`, `output tokens limit`, `reason`/`stop_reason`/`finish_reason` + `max_tokens`, `finish_reason` + `length`, tolerating whitespace and JSON quotes; `finish_reason_max_tokens`, `stop_reason_max_tokens`; `incomplete response returned` with `max_tokens` or `length`. |
| Structured error | `*runtime.HarnessError` with category `ErrorCategoryInternal` or `ErrorCategoryUnspecified` and a truncation message. |

## Loop State

| Field | Scope | Reset rule |
| --- | --- | --- |
| `maxConsecutiveOutputTruncations` | Constant `3` | N/A |
| `maxOutputTruncationsPerPhase` | Constant `8` | N/A |
| `consecutive` | Per-phase `driveTurnLoop` | Reset to `0` on any turn returning `err == nil`; incremented on each truncation error. |
| `total` | Per-phase `driveTurnLoop` | Incremented on each truncation error; never reset in the same phase. |
| `atTurnZero` | Per-phase `driveTurnLoop` | Set when truncation occurs while `turns == 0`; consumed when the next nudge triggers fresh-session recovery. |
| `initialTaskPrompt` | Per-phase `driveTurnLoop` | Saved once from the first turn's initial prompt plus merged pre-turn interjections, excluding recent diary summary. |

## Gate State

| Method | Behavior |
| --- | --- |
| `DrainDeferredInterjections()` | Nil-receiver safe; clones and clears `deferredInterjections`; leaves `pendingTurnInterjections` unchanged. |
| `PendingTurnInterjections()` | Unchanged; still replays mid-turn (including deferred) interjections into fresh recovery system prompts. |

## Prompt Composition

1. `initialTaskPrompt` = `p.InitialPrompt`, merged with first-turn `DrainTurnInterjections` output via
   `mergePreTurnInterjections` when non-empty (no recent diary summary, no pause reminder yet).
2. `outputTruncationContinuationPrompt` = phase-specific split-work guidance (negotiation/protocol,
   QC, or Work) + active gate reminders (`PauseRequested`, `CheckpointPending`,
   `MustPauseForHuman`) + merged `DrainDeferredInterjections` output.
3. Turn-zero recovery rebuild = `initialTaskPrompt` + concise split-work note + active
   `PauseRequested` / `MustPauseForHuman` reminders.
