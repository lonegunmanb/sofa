# Data Model: Recover Orphaned Codex Tool Calls After Mid-Turn Interjection

## Gate Interjection Buffers

- **Deferred interjections**: Interjections drained mid-turn that were intentionally not injected as hook `AdditionalContext` because another non-host tool call was in flight. Consumed when merged into the next safe turn prompt or when a fresh-session recovery prompt includes them.
- **Pending turn interjections**: All interjections drained during the current turn (pre-tool, host-tool). Kept for recovery context until a successful turn finalizes; cleared by `EndTurn`.
- **Pre-turn interjections**: Drained before the first turn and merged into the initial prompt; not duplicated into recovery context because recovery re-sends the pending prompt.

### State transitions

1. `drained` -> `pending turn` for every mid-turn drain.
2. `drained` -> `deferred` when another non-host tool reservation is live at `PreToolUse` time.
3. `deferred` -> `delivered in next prompt` on successful turn completion (`EndTurn`).
4. `deferred` / `pending turn` -> `included in fresh-session recovery prompt` when a corrupted-history reset occurs.
5. Successful `EndTurn` clears pending turn buffers; failed turns keep them for the next recovery attempt.

## Corrupted History Classification

- **Status**: Acceptable when `HTTPStatusCode == 400`, or `0` with `ErrorCategoryInternal`/`ErrorCategoryUnspecified`.
- **Message allowlist**: Existing reasoning/tool-use corruption patterns plus `no tool output found for tool call` and `no tool output found for function call`.
- **Permanent categories**: `Authentication`, `Authorization`, `Quota`, `ContextLimit`, `UnsupportedCapability` never trigger reset.
- **Orphan turn-zero rule**: An orphaned-tool-call error may reset even when `completedTurns == 0 && !resumed`; other allowlisted patterns retain the turn-zero guard.

## Session Recovery Budget

- `maxAutomaticSessionResetsPerEpoch = 2`.
- Each reset closes the poisoned session once, increments the reset counter, emits one `EventSessionWarning` with `n/2`, opens a fresh session with empty `SessionID` and `ResumeSessionID`, and appends the recovery prompt to the preserved base system prompt.
- After two resets, the third corruption is surfaced unchanged.

## Codex Turn Settlement

- **Active Codex turn ID**: ID returned by `turn/start`, stored on the session for the duration of the turn.
- **Settle timeout**: 2 seconds after `turn/interrupt` on stream cancellation.
- **Stale completion rule**: A `turn/completed` notification with a non-empty turn ID that differs from the active turn ID is ignored.
