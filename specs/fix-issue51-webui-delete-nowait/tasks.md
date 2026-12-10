# Tasks — Fix Issue #51

## Story 1 (P1) — `deleteRun` uses the asynchronous `no_wait` contract

- [x] T001 Write a failing unit test in `web/src/api/client.spec.ts` asserting `deleteRun` issues
  `DELETE /api/v1/runs/<encoded id>?no_wait=true` and resolves the `{ deleted, status }` payload.
- [x] T002 Add `DeleteRunResponse` and `RunStatus = 'DELETING'` to `web/src/api/types.ts`.
- [x] T003 Change `deleteRun` in `web/src/api/client.ts` to append `?no_wait=true` and return
  `DeleteRunResponse`.

## Story 2 (P1) — Immediate per-run DELETING feedback in `RunsView`

- [x] T004 Write failing tests in `web/src/views/RunsView.spec.ts`: immediate disable +
  `Deleting…`, row flips to `DELETING` on acknowledgement without a list refresh, `deleted === true`
  removes the row, rejection surfaces `errorMessage` and re-enables the buttons.
- [x] T005 Implement `deletingRunIds` in-flight tracking, immediate acknowledgement patching,
  warning/error surfacing, and the delete-in-flight guard in `quickAction` / `loadRuns`.
- [x] T006 Bind `:disabled` and `Deleting…` labels on the row Delete buttons and disable the
  sibling row actions while that run is deleting.

## Story 3 (P2) — Consistent `RunDetailView` delete feedback and badge styling

- [x] T007 Track `deleting` in `RunDetailView.vue`, disable/label the Delete buttons, patch the
  local status to `DELETING` (or emit `deleted` when `deleted === true`) and surface warnings.
- [x] T008 Add `.badge.status-DELETING` / `.badge.status-DELETED` styling in `web/src/style.css`.

## Verification

- [x] T009 Run `npm run typecheck` in `web/`.
- [x] T010 Run `npx vitest run` in `web/`.
- [x] T011 Run `npm run build` in `web/`.
- [x] T012 Write `/.sofa/artifacts/summary.md`.
