# Fix Issue #51 — WebUI Delete Run uses `?no_wait=true` and shows immediate DELETING feedback

## Problem

The server already supports asynchronous deletion (`DELETE /api/v1/runs/{run_id}?no_wait=true`),
which marks the run `DELETING` and returns immediately while branch/blob cleanup continues in the
background (the same contract the CLI `sofa delete --no-wait` and MCP `sofa_delete_run.no_wait` use).

The WebUI still issues a synchronous `DELETE /api/v1/runs/{run_id}`. That call blocks until every
work branch is deleted, so an operator clicks **Delete** and sees nothing happen for a long time; a
slow or stuck cleanup makes the UI look frozen and invites double submits.

## Goals

1. `deleteRun(runId)` in `web/src/api/client.ts` defaults to
   `DELETE /api/v1/runs/${encodeURIComponent(runId)}?no_wait=true` and returns the
   `{ deleted, status }` acknowledgement (`DELETE` returns `run.DeleteRunResp`).
2. The Delete Run buttons in the WebUI give **immediate** feedback:
   - per-run in-flight state (`deletingRunIds`) disables that row's action buttons and renders
     `Deleting…` while the request is outstanding;
   - once acknowledged, the row flips to `DELETING` locally (no extra round trip), or is removed
     when the server reported `deleted === true` (nothing left to clean up);
   - acknowledgement warnings and failures are surfaced in `errorMessage`;
   - the `DELETING` badge is visually distinct (amber/red-ish pending-cleanup styling);
   - WebSocket `sofa.run.events` list refreshes keep working, including the final `DELETING →
     DELETED` transition.
3. `RunDetailView`'s Delete button (the other Delete Run button in `web/`) uses the same
   non-blocking acknowledgement.

## Non-Goals

- No server, actor, REST, CLI or MCP changes — the `no_wait` contract already exists.
- No new dependency; only existing Vitest + Vue Test Utils.

## Acceptance Criteria

- `web/src/api/client.spec.ts` proves the outgoing URL carries `no_wait=true` and that the
  `{ deleted, status }` payload is returned.
- `web/src/views/RunsView.spec.ts` proves that clicking **Delete** immediately disables the row's
  buttons / shows `Deleting…`, and that the row becomes `DELETING` as soon as the (deferred)
  acknowledgement resolves — with no synchronous cleanup wait. It also proves `deleted === true`
  removes the row and a rejected delete surfaces the error and re-enables the buttons.
- `npm run typecheck`, `npx vitest run` and `npm run build` pass in `web/`.
