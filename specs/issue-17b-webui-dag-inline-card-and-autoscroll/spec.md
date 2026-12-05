# Feature Specification: DAG inline 640×460 compact terminal, 2000-frame live stream and follow-to-bottom

**Feature Directory**: `specs/issue-17b-webui-dag-inline-card-and-autoscroll/`

**Created**: 2026-12-05

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/issue-17b-webui-dag-inline-card-and-autoscroll.md` (verbatim authority)

## Problem

Six defects remain after Issue #17 in the run DAG page:

1. `NodeInlinePanel.vue` forces `.inline-panel-logs-body :deep(.log-table) { display: flex }`,
   destroying the native table grid: `<colgroup>`/resizer widths are ignored, `<thead>` overlaps
   the first row, and `nowrap` prefix/tool cells squeeze `Message` into a few pixels.
2. The expanded card is `456 × 336 px` and embeds the desktop three-column table, leaving the
   message column with no horizontal room. The approved layout is a `640 × 460 px` in-card terminal
   with a two-row compact block (weak `[e1 · event]` + `tool` badge on top, full-width monospace
   message below); the `Fullscreen` modal keeps the resizable three-column table.
3. A redundant `.logs-toolbar` repeats the long `nodeAddr` and pushes a global-sized `Fullscreen`
   button onto its own row, wasting roughly 95 px of the card.
4. `dagLayout.ts` splits addresses on the last `.`, producing fake `modulePrefix` badges on
   top-level nodes (`worker.foo`, `dynamic_worker.implement_slices[...]`) and truncating dynamic
   keys that contain a dot (`["cmd/sofa/main.go"]` -> `main.go`).
5. The live log stream freezes permanently once the parent `LIVE_LOG_LIMIT = 2000` bucket starts
   splicing: `NodeInlinePanel` uses an index cursor (`liveCursor = items.length`) and
   `items.slice(2000)` stays empty forever. `DagCanvas` `v-memo` also blocks the expanded slot's
   `:live-logs-revision` / `:refresh-seq` passthrough.
6. Follow-to-bottom is broken: the fullscreen modal hard-codes `:active="false"`; `LogTable` has no
   mount-at-bottom, uses `flush: 'pre'` watchers, and a burst that grows `scrollHeight` before the
   queued rAF triggers a passive `scroll` event that wrongly turns `follow` off.

## Scope

In scope — exactly nine web files plus the generated bundle and this spec directory:

- `web/src/lib/dagLayout.ts`, `web/src/lib/dagLayout.spec.ts`
- `web/src/components/LogTable.vue`, `web/src/components/LogTable.spec.ts`
- `web/src/components/NodeInlinePanel.vue`, `web/src/components/NodeInlinePanel.spec.ts`
- `web/src/components/DagCanvas.vue`, `web/src/components/DagCanvas.spec.ts`
- `web/src/views/RunDetailView.vue`
- `internal/webui/dist/**` regenerated only by `go run ./scripts/build-webui.go`

Out of scope: every backend Go package (`internal/actor/`, `internal/worker/`, `internal/server/`),
`web/src/views/DecisionsView.vue`, `web/src/router.ts`, `web/package.json`, lockfiles, `go.mod`,
`go.sum`, and slice `issue-17c` (worker live-log flush / tool summaries). No new dependency, no
routing or API change.

## User Scenarios & Testing

### User Story 1 — a usable 640×460 in-card terminal (Priority: P0)

As an operator inspecting a node, I need the expanded DAG card to read like a compact terminal, so I
can read streaming output without a horizontal scrollbar or a one-word-per-line message column.

**Acceptance**

1. Expanding any node lays it out at exactly `640 × 460` (`CARD_EXPANDED_W/H`); the other eight
   layout constants are unchanged.
2. The inline log table keeps the semantic `<table class="log-table">` DOM but `.log-viewer.is-compact`
   renders each row as a two-row block: muted prefix + cyan tool chip above a full-width monospace
   message.
3. No `.log-table` display override exists outside `.log-viewer.is-compact` or a media query.
4. `.logs-toolbar` is gone; `Load full archive` / `Fullscreen` live in the tab bar and the card has
   no oversized inherited buttons.

### User Story 2 — a >2000-frame live stream never freezes (Priority: P0)

As an operator watching a long-running node, I need new frames to keep appearing after the parent
bucket reaches `LIVE_LOG_LIMIT = 2000`, because the current index cursor freezes the panel after
about one minute.

**Acceptance**

1. Feeding 2100 frames through a fresh-array bucket capped at 2000 delivers frames `2001..2100` to
   the panel's rendered tail; the panel never stops consuming.
2. The `DagCanvas` `v-memo` releases only the expanded card whose revision changed; collapsed cards
   have revision `0` and are not repainted by `expandedRevisions`.

### User Story 3 — follow-to-bottom with manual-scroll pause and one-click resume (Priority: P0)

As an operator, I want the inline and fullscreen terminal to open at the newest line, keep following
while I am at the bottom, pause when I scroll up, and resume with one click.

**Acceptance**

1. Mounting an active `LogTable` with existing lines scrolls to `scrollHeight`.
2. A tail growth that increases `scrollHeight` while `scrollTop` stays put does not disconnect
   following; the next frame still reaches the bottom.
3. A manual scroll up beyond 32 px pauses following and shows `data-testid="log-jump-latest"`;
   further tail changes do not move the viewport.
4. Pulling back within 32 px, or clicking `log-jump-latest`, resumes following and hides the button.
5. The fullscreen modal `LogTable` receives `active === true` and `compact === false`.

### User Story 4 — correct module badges and labels (Priority: P1)

As an operator, I need the card header to badge only real submodule parents, and dynamic keys that
contain dots to stay intact.

**Acceptance**

1. `worker.a`, `dynamic_worker.implement_slices[108-node-actor]`, `serialized_worker.chain[0]`,
   `trap.human.gate`, `action.github_pr.publish`, `merge.target`, `source.origin` have
   `modulePrefix === ''` and render no `.mod-badge`.
2. `module.webui.worker.dag_canvas_view` has `modulePrefix === 'module.webui'` and label
   `dag_canvas_view`.
3. `module.a["x.y"].module.b.worker.c` has `modulePrefix === 'module.a["x.y"].module.b'`.
4. `dynamic_worker.files["cmd/sofa/main.go"]` has label `files["cmd/sofa/main.go"]` and
   `modulePrefix === ''`.

### User Story 5 — zero regression of existing contracts (Priority: P0)

As a maintainer, I need every existing `data-testid`, the `v-show` tab contract and the QC-006
camera test to stay green.

**Acceptance**

1. `log-prefix`, `log-tool`, `log-message`, `node-log-viewer`, `log-fullscreen`, `log-load-all`,
   `log-load-older` and all panel test ids keep their meaning; `log-fullscreen` is always mounted
   while the Logs tab is active (`v-show`, never `v-if`) and all three sections stay `v-show`.
2. `DagCanvas` never reads `panX`, `panY`, `zoom`, `lodFar`, `isInteracting` or `animatingCamera` in
   `<template>`, so QC-006 `assertSameTree` passes unchanged.
3. `npm run typecheck`, `npx vitest run`, `go run ./scripts/build-webui.go`,
   `go test ./internal/webui/... ./internal/server/... -count=1`, `gofmt -l .`, `go vet ./...` and
   `go test ./... -count=1` all pass.

## Measurable Outcomes

- Targeted vitest suite green with new compact/follow/ring-buffer/badge/revision assertions.
- Exactly two numeric layout constants changed; eight are byte-identical.
- Generated `internal/webui/dist` rebuilt by script only.
