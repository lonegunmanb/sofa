# Plan — Fix Issue #51

## Contract facts (verified against the repo)

- `internal/server/handlers.go` `handleDeleteRun` parses `?no_wait=<bool>` and returns
  `run.DeleteRunResp` (`deleted`, `status`, optional `warning` / `error_code`).
- `internal/actor/run/types.go` defines `RunStatusDeleting = "DELETING"` and `DeleteRunResp`.
- `internal/server/async_delete_api_test.go` pins `deleted=false, status=DELETING` for a `no_wait`
  delete of a running run.
- `internal/cli/ops_cmd.go` (`sofa delete --no-wait`) is the reference client behaviour.

## Changes

### 1. Types — `web/src/api/types.ts`

- Add `DELETING` to `RunStatus` (the server projects it, and `sofa.run.events` streams it).
- Add `DeleteRunResponse` mirroring `run.DeleteRunResp`: `deleted: boolean`, `status: RunStatus`,
  optional `deleted_branches`, `error_code`, `error_message`, `warning`.

### 2. API client — `web/src/api/client.ts`

- `deleteRun(runId): Promise<DeleteRunResponse>` → `DELETE /api/v1/runs/{id}?no_wait=true`.
  A path-plus-query literal (not `URLSearchParams`) keeps the URL byte-identical to the CLI.

### 3. `web/src/views/RunsView.vue`

- `deletingRunIds = ref<Set<string>>(new Set())` + `deleting`, `isDeleting(runId)` helpers; an
  immutable `Set` replacement on every mutation keeps Vue reactivity honest.
- `quickAction` records the run in `deletingRunIds` **before** awaiting `deleteRun`, so the row is
  disabled and shows `Deleting…` synchronously on click.
- On acknowledgement (typed `DeleteRunResponse | undefined`, because a test/older server may
  resolve `void`):
  - `deleted === true` → drop the row locally (nothing left to clean up);
  - otherwise patch the row's `status` to `DELETING` (server `status` wins when returned) so the
    badge flips immediately without waiting for a WebSocket frame or a list round trip;
  - `warning` is surfaced in `errorMessage`.
- On rejection the run id leaves `deletingRunIds` (buttons re-enabled) and the message lands in
  `errorMessage`.
- The periodic `loadRuns()` refresh is skipped while any delete is in flight, so a stale projection
  cannot resurrect the row as `RUNNING` mid-request; the WebSocket `sofa.run.events` debounce is
  untouched and resumes naturally afterwards.
- Delete buttons render `Deleting…` / `:disabled` from `isDeleting(run_id)`; Pause/Immediate/Resume
  on that row are disabled too. The `DELETING` badge is plain text inside the existing badge span.

### 4. `web/src/views/RunDetailView.vue`

- `deleting` ref disables the Delete buttons and labels them `Deleting…`; on acknowledgement the
  local run status is patched to `DELETING` (or `emit('deleted')` when `deleted === true`);
  failure/warning lands in the existing `errorMessage` banner.

### 5. Badge styling — `web/src/style.css`

- `.badge.status-DELETING` (and `DELETED`) use the danger/amber palette so a pending cleanup is
  unmistakable.

## Tests (Red → Green → Refactor)

1. `web/src/api/client.spec.ts`: `deleteRun` hits `?no_wait=true` and returns the payload.
2. `web/src/views/RunsView.spec.ts` (new):
   - click Delete → button immediately disabled + `Deleting…` while the deferred request is
     unresolved (no row refresh needed);
   - resolve acknowledgement → row badge is `DELETING` and no `listRuns` round trip is required;
   - `deleted: true` → row removed;
   - rejection → error banner shows the message and the buttons re-enable.
3. Regression: existing `RunDetailView` / `node-inspector` specs keep passing.

## Verification

`cd web && npm run typecheck && npx vitest run && npm run build`.
