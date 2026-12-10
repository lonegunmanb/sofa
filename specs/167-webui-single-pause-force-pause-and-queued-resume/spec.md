# Spec — Slice 167: Web UI Pause / Pause Immediate and queued resume notice

Binding blueprint: `docs/stage10/167-webui-single-pause-force-pause-and-queued-resume.md`
Parent design: `docs/stage10/cooperative-pause-design.md` (D1, D12, §7)
Prerequisite: slice `166` (REST has removed `mode` and accepts `grace_seconds` / `immediate`;
resume responses carry `queued`).

## 1. Goal

Align the Vue dashboard with the single cooperative pause contract:

- `pauseRun(runId, options?)` posts `{}`, `{"grace_seconds":n}`, or `{"immediate":true}` to
  `POST /api/v1/runs/{run_id}/pause` (no query string, no `mode`).
- `resumeRun(runId)` maps the REST `{queued?}` body to `{queued: boolean}`.
- `RunsView.vue` and `RunDetailView.vue` replace the legacy `Pause (Planned)` /
  `Pause (Immediate)` / `Immediate` buttons with exactly **Pause** and **Pause Immediate**.
- A queued resume (requested while `PAUSING`) shows
  `Resume queued: the run will resume automatically once it is paused` in a non-error notice that
  survives list/detail reloads.
- The embedded `internal/webui/dist` bundle is regenerated from the build, never hand-edited.

## 2. Functional requirements

- **FR-1 client**: `pauseRun` never sends `mode` or a query string; an omitted option sends `'{}'`,
  `graceSeconds` sends `grace_seconds`, and `immediate` sends `immediate`. `resumeRun` returns
  `{queued:true}` only when the response field is exactly `true`, otherwise `{queued:false}`.
- **FR-2 Runs list**: a row shows `Pause` for `PENDING` / `RUNNING` / `WAITING_HUMAN` and
  `Pause Immediate` for those plus `PAUSING`; `PAUSED` / `SUCCEEDED` show neither. Both inline and
  overflow-menu actions follow the same predicates and labels. Resume / Delete stay unchanged.
- **FR-3 Run detail**: the desktop and narrow button groups show the same two buttons under the same
  status predicates and are guarded when `run` is still `null`.
- **FR-4 Queued resume notice**: `Resume` stores the response before reloading; after the reload it
  sets a dedicated `noticeMessage` when `res?.queued` is true. The notice must not use the red
  `error-banner` and must survive `loadRuns()` / `loadRun()` re-execution. A `Resume` response of
  `undefined` must not throw.
- **FR-5 Notice reset**: starting Pause, Pause Immediate, or Resume clears the previous notice.
- **FR-6 Forbidden areas**: no backend Go production edits, no new npm dependencies, no manual
  edits under `internal/webui/dist/**`, and no changes to `DagCanvas.vue` node-status styling.

## 3. Acceptance

- `web/src/api/client.spec.ts`, `web/src/views/RunsView.spec.ts`, and
  `web/src/views/RunDetailView.spec.ts` cover every blueprint §3.4 case.
- `npm run typecheck`, `npx vitest run`, and `npm run build` pass in `web/`.
- The residual scan for `Pause (Planned)`, `Pause (Immediate)`, `'planned'`, and `?mode=` in
  `web/src` is empty.
- `internal/webui/dist/**` changes come only from `go run ./scripts/build-webui.go`.
