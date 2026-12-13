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

## Decision: Add the existing Codex failure hook name

`PostToolUseFailure` will share the hook bridge's post-use terminal path and report `succeeded=false`.
The existing `PostToolUse` success path remains unchanged.

**Rationale**: The Claude and Copilot harnesses already support an explicit failure hook, while Codex
currently only installs the success hook.

**Alternatives considered**: Relying only on item completion leaves the known hook failure path
unhandled.

## Decision: Keep denial recovery guidance in the gate message

The handoff rejection will state that abnormal residual counters can be reset by finishing the
current turn without another tool call and retrying on the next turn.

**Rationale**: This is a deterministic fallback for harnesses outside Codex and avoids an unsafe
automatic clear while real calls may be active.
