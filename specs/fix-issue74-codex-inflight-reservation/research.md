# Research: Recover Stale Codex Tool Reservations

## Decision: Use terminal events as an idempotent fallback

The runtime receives streamed `tool_execution_complete` events with stable tool-call IDs. It can
feed an equivalent `PostToolUse` observation into the registered hook, while duplicate post hooks
remain harmless because the gate releases reservations by ID only once.

**Rationale**: The event stream already provides the authoritative completion signal described in
the production logs. It closes reservations even when a harness-specific hook is interrupted.

**Alternatives considered**: Clearing all reservations when a handoff is rejected would permit
overlapping real calls. Retrying cleanup by timeout could release calls that are still executing.

## Decision: Track approved Codex calls per turn

The Codex server will retain tool name and call ID for pre-use decisions that were approved. Normal
post hooks and observed item completions mark the call terminal; turn completion closes any
remaining approved call as failed.

**Rationale**: Codex can omit a post hook or item completion on interruption. Per-turn tracking is
the only local way to guarantee pairing for already-approved calls.

**Alternatives considered**: Treating `item/started` as approval would reserve calls that never
passed the host gate. Tracking by `hook_call_id` would not correlate pre and post events.

## Decision: Do not configure a Codex failure hook

The bundled Codex 0.174.0 binary only recognizes `PreToolUse` and `PostToolUse`; it has no
`PostToolUseFailure` hook. The hook bridge retains defensive parsing of a `PostToolUseFailure`
payload for forward compatibility, but `config.toml`, `overrideArgs`, and `hooks.state` only ever
declare the two real hooks. Terminal coverage for failed/interrupted calls is instead guaranteed by
`handleItemCompleted` and the turn-end `closeOutstandingToolCalls` fallback.

**Rationale**: Writing an unrecognized hook to `config.toml` is silently ignored by Codex 0.174.0 and
breaks strict-config parsing; the authoritative completion signal already arrives via
`item/completed` or the turn-end fallback.

**Alternatives considered**: Declaring `PostToolUseFailure` was rejected because the binary does not
implement it.

## Decision: Keep denial recovery guidance in the gate message

The handoff rejection will state that abnormal residual counters can be reset by finishing the
current turn without another tool call and retrying on the next turn.

**Rationale**: This is a deterministic fallback for harnesses outside Codex and avoids an unsafe
automatic clear while real calls may be active.
