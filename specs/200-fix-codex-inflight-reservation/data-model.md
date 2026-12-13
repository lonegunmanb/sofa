# Data Model: Recover Stale Codex Tool Reservations

## Approved Tool Lifecycle

- **Tool call ID**: Stable correlation identifier shared by pre-use and terminal signals.
- **Tool name**: Tool identity used for anonymous accounting and diagnostics.
- **Terminal state**: Success or failure.
- **Terminal-observed flag**: Prevents duplicate release and duplicate synthesized post-use events.

### State transitions

1. `unapproved` → `approved` only after the host allows pre-use.
2. `approved` → `terminal` on a normal post-use hook, observed item completion, failure hook, or
   turn-end fallback.
3. `terminal` absorbs duplicate callbacks without further quota or reservation changes.

## Gate Reservation

- **Identified reservation**: keyed by stable tool-call ID.
- **Anonymous reservation**: counted by tool name when no stable ID exists.

Terminal reconciliation removes at most one matching reservation.
