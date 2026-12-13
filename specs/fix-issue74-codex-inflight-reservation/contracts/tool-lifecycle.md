# Tool Lifecycle Contract

1. A host-approved, non-host Codex tool call receives exactly one logical terminal notification.
2. Terminal notification identity is the tool-call ID; hook-specific IDs are transport-only.
3. A denied pre-use request does not enter terminal tracking.
4. `tool_execution_complete` is an authoritative terminal fallback when it arrives before, or instead
   of, a dedicated post-use hook.
5. At turn termination, unresolved approved calls are terminally reported as failures.
6. Consumers must tolerate duplicate terminal notifications.
