# Tasks — Slice 167: Web UI Pause / Pause Immediate and queued resume notice

Red → Green → Refactor order. Tasks are ticked as they complete.

## Phase 1 — Red (failing tests first)

- [x] T1 Add `pauseRun` body/URL and `resumeRun` queued-mapping cases to
      `web/src/api/client.spec.ts`.
- [x] T2 Add the seven blueprint §3.4 pause/resume cases to `web/src/views/RunsView.spec.ts` and
      migrate its delete-test button label from `Immediate` to `Pause Immediate`.
- [x] T3 Append the RunDetailView status-gating, immediate-RPC, and queued-notice-survives-reload
      cases to `web/src/views/RunDetailView.spec.ts`.
- [x] T4 Confirm Red: targeted Vitest files fail for the expected old `mode`/missing-button reasons.

## Phase 2 — Green (implementation)

- [x] T5 `web/src/api/client.ts`: replace the `mode` pause call with `options` body mapping and map
      the resume `queued` field.
- [x] T6 `web/src/views/RunsView.vue`: `noticeMessage`, `quickAction` actions, status-gated inline
      and overflow buttons, queued notice after the list reload, `.notice-banner` styling.
- [x] T7 `web/src/views/RunDetailView.vue`: `handlePause` / `handlePauseImmediate`, `run &&`
      status-gated desktop/mobile buttons, queued notice after `loadRun()`, `.notice-banner`.

## Phase 3 — Refactor / verification

- [x] T8 Remove residual `planned` / `Pause (Planned)` / `Pause (Immediate)` / `?mode=` strings in
      `web/src`; rerun targeted suites.
- [x] T9 Run `npm run typecheck`, `npx vitest run`, and `npm run build` in `web/`.
- [x] T10 Regenerate `internal/webui/dist` with `go run ./scripts/build-webui.go` and verify
      `go test ./internal/webui/... -count=1`.
- [x] T11 Audit forbidden paths and write `/.sofa/artifacts/summary.md`.
