# Feature Specification: Async Run Deletion (`--no-wait`) with Dapr Reminder, Completion Event and CLI Timeout

**Feature Branch**: `fix-issue21-async-delete`

**Created**: 2026-12-07

**Status**: Implemented

**Input**: GitHub Issue #21 — `feat(run,cli): support async delete (--no-wait) with Dapr reminder, completion event, and --timeout flag`.

## Problem

Deleting a large Run can take a long time: the RunActor pauses every active worker, cancels merge
nodes, deletes every managed branch, purges blob objects and the config scope, and removes the
OperatorActor index entry. Today `DELETE /api/v1/runs/{run_id}` blocks the HTTP request for the whole
cleanup and the CLI's 30 second HTTP timeout aborts the client while the actor keeps working. A
client disconnect or timeout leaves the operator unable to tell whether deletion is still running,
and a crash mid-cleanup leaves the Run in a partially deleted state forever.

## Required Behavior

1. **New status**: `RunStatusDeleting = "DELETING"` marks a Run whose async cleanup is in flight. It is
   non-terminal: `DELETED` remains the only deleted terminal status.
2. **Async delete contract**: `DeleteRunReq.NoWait == true` MUST
   - return `{Deleted: true, Status: DELETED}` idempotently (and drop any delete reminder) when the
     Run is already `DELETED`;
   - otherwise persist `DELETING`, publish a projection event with `status = DELETING`, register a
     deterministic Dapr delete reminder, and return promptly with
     `{Deleted: false, Status: DELETING}`;
   - run the actual cleanup detached from the caller context (`context.WithoutCancel`) so an HTTP
     client disconnect or timeout never aborts deletion;
   - arm the durable delete reminder on a **detached, bounded** context as well (never the caller's
     cancellable request context), and *before* the background cleanup starts, so a disconnect can
     neither cancel the registration mid-flight nor let the cleanup unregister a reminder that is
     armed afterwards;
   - surface a reminder-arming failure as a non-fatal `warning` on the acknowledgement
     (`DeleteRunResp.Warning`, printed on stderr by the CLI) instead of swallowing it: the cleanup
     still runs, but the caller must learn that the durable retry is missing.
3. **Reminder retry**: when the delete reminder fires while the Run is `DELETING`, cleanup MUST be
   retried until it reaches `DELETED`. A fired delete reminder for a Run that is no longer
   `DELETING` MUST be unregistered.
4. **Mandatory reminder cleanup**: whenever cleanup succeeds, both `no_wait=true` and `no_wait=false`
   MUST unregister the delete reminder in addition to the reconcile and trap-poll reminders. No
   zombie reminders may survive a successful delete.
5. **Self-cleaning reminders**: `ReminderCall` MUST unregister a fired reminder when the Run state no
   longer exists (state load succeeded, `exists == false`), including the delete reminder. A
   transient state load error keeps the reminder so Dapr can retry.
6. **Deleting fence**: while a Run is `DELETING`, `Reconcile`, `OnNodeEvent`, `ResumeRun`, `PauseRun`,
   `RerunNode`, `WakeFailedNode`, `SubmitTrapDecision` and `StartRun` MUST NOT move it back to
   `RUNNING`; they reject with `CONFLICT` (or return the current status without mutating state).
7. **Completion event**: successful async deletion MUST emit `DELETED` through the `EventPublisher`,
   and the server's event observation bridge MUST ingest both `DELETING` and `DELETED` transitions into
   `MCPEventJournalActor`/`EventIngestor` (`sofa.run.state_changed` and `sofa.control.event`) so
   `sofa events watch` reliably observes the Run reaching `DELETED`. The 2 second run-state cache MUST
   be invalidated for delete transitions so a stale `DELETING` snapshot can never hide `DELETED`.
8. **Server API**: `DELETE /api/v1/runs/{run_id}?no_wait=true` MUST forward `NoWait` through
   `Backend.DeleteRun(ctx, runID, noWait)`; the MCP `delete_run` tool MUST honor `no_wait` too.
9. **CLI**: `sofa delete <run_id>` MUST accept `--no-wait` (bool) and `--timeout` (duration,
   overriding the default 30s HTTP client timeout).

## Acceptance Criteria

- Async `DELETE ...?no_wait=true` returns `DELETING` immediately and the Run eventually reaches
  `DELETED` with the delete reminder unregistered.
- A sync delete unregisters a pre-registered delete reminder.
- A fired delete reminder retries a failed cleanup until `DELETED`.
- A reminder for a vanished Run unregisters itself instead of firing forever.
- The server ingests `DELETING` → `DELETED` and emits `sofa.run.state_changed`.
- A cancelled caller context cannot prevent the delete reminder from being armed.
- A reminder-arming outage yields a `DELETING` acknowledgement carrying a warning, and the run still
  reaches `DELETED`.
- `sofa delete --no-wait` sends `no_wait=true`; `sofa delete --timeout` bounds the HTTP call; a
  degraded acknowledgement prints its warning on stderr without failing the command.
- The `DELETING` -> `DELETED` transitions are readable end-to-end through the real `/mcp`
  `events/poll` wire protocol, not only through in-process ingestion.

## Out of Scope

- Dapr workflow/actor reimplementation outside the RunActor delete path.
- Frontend changes for the `DELETING` status.
