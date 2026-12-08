# Implementation Plan: `sofa runs wait` Exits on `WAITING_HUMAN` with a Distinct Exit Code (`fix-issue24-runs-wait-waiting-human`)

**Branch**: `fix-issue24-runs-wait-waiting-human` | **Date**: 2026-12-08 | **Spec**: [spec.md](spec.md)

## Summary

Teach `sofa runs wait` that `WAITING_HUMAN` is an outcome rather than something to block on. The
wait already maintains a linearizable Subscribe-Before-Snapshot protocol over SEP-3415; this slice
extends it with a fourth settling state, a dedicated sentinel error, a dedicated exit code, and an
opt-out flag, without touching the terminal-state paths.

## Technical Context

- **Language**: Go 1.27, `internal/cli` only (wire client). No server or Actor changes.
- **Touched files**:
  - `internal/cli/command.go` — `ExitWaitingHuman = 3`, `waitingHumanError`, `ExitCode` mapping,
    stderr suppression in `Run`.
  - `internal/cli/events_cmd.go` — `runRunsWait` signature + `WAITING_HUMAN` settling paths,
    aggregate subscription over `sofa.run.state_changed` + `sofa.decision.requested`,
    `settleRunWait` waiting-human branch.
  - `internal/cli/ops_cmd.go` — `--ignore-waiting-human` flag wiring.
  - `internal/cli/events_cmd_test.go` — new unit tests.
  - `docs/stage8/121-cli-runs-wait-and-events-watch.md` — exit-code contract note.
- **Not touched**: `internal/server`, `internal/mcpserver`, `internal/actor/*`, Stage 7 Track A
  `082`–`093` IM code, `web/`.

## Design Decisions

1. **Sentinel error, not a status return.** `settleRunWait` is the single place that writes the
   stdout payload and decides the error. A `waitingHumanError{runID}` keeps the "write first, then
   classify" order and lets `ExitCode` map it without leaking CLI concerns into the wait loop.
   `cli.Run` skips `writeError` for that type so exit `3` produces no `error:` line.

2. **Initial snapshot short-circuits before the stream.** A run already parked will never emit a
   transition, so opening a stream would block until timeout. Settling uses the snapshot already in
   hand; the subscribe (`events/poll` tail anchor) still happens first to preserve the documented
   Subscribe-Before-Snapshot ordering and the no-cache assertions.

3. **Both announcements on one cursor.** `sofa.run.state_changed` and `sofa.decision.requested` may
   be appended in either order, so the wait subscribes to `sofa.control.event` with an
   `event_names` filter through the existing `eventSubscription` helper. One stream keeps one
   contiguous cursor; no extra reconnect semantics are introduced.

4. **Decision card is not authoritative.** `sofa.decision.requested` has no status field. Acting on
   it directly could report `WAITING_HUMAN` for a card the run has already absorbed. The handler
   therefore performs the existing `checkSnapshot` reconcile; the run projection is what settles.

5. **`--ignore-waiting-human` only removes the new settle points.** The flag gates the startup
   check, `checkSnapshot`, and the `onEvent` classification. Decision-card events are ignored
   entirely under the flag (no reconcile), keeping the previous request pattern byte-for-byte
   comparable for callers that opt out.

6. **Terminal wins races.** The existing final `no-cache` read is reused for a
   `sofa.run.state_changed` `WAITING_HUMAN` event: the event status is only used when the projection
   has not caught up (`!isTerminalRunStatus`), so a run that settled meanwhile still exits `0`/`1`.

## Delivery

Single atomic slice; tests first, then implementation, then docs. No schema, API, or Actor changes,
so no migration or compatibility gate is required.