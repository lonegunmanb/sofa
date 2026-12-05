# Tasks: DAG inline 640×460 compact terminal, 2000-frame live stream and follow-to-bottom

**Feature**: `specs/issue-17b-webui-dag-inline-card-and-autoscroll/`

Legend: `[P]` = parallelisable with the sibling test task. Every test task precedes the
implementation task that makes it pass (Constitution Principle II).

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/ui-contract.md`,
      `quickstart.md` before any production edit.
- [x] T002 Install web dependencies (`cd web && npm ci`) and record the green baseline
      (`136 passed` across the four targeted spec files).

## Phase 2 — RED tests

- [x] T003 [P] `web/src/lib/dagLayout.spec.ts`: pin `CARD_EXPANDED_W = 640`,
      `CARD_EXPANDED_H = 460`, update the derived `shift` literal to `382`, and add address-parsing
      assertions for non-module top-levels, `module.*` prefixes and dotted dynamic keys.
- [x] T004 [P] `web/src/components/LogTable.spec.ts`: add `compact` DOM contract, SFC CSS guard
      (no unconditional `.log-table` display), mount-at-bottom, burst-growth survival, manual-scroll
      pause/pill and pull-back/click resume assertions.
- [x] T005 [P] `web/src/components/NodeInlinePanel.spec.ts`: add the 2100-frame capped-bucket
      continuation, no `.logs-toolbar` + `compact` propagation, fullscreen `active/compact` props,
      `v-show` tabs, and no `:deep(.log-table) display:flex` assertions.
- [x] T006 [P] `web/src/components/DagCanvas.spec.ts`: add module-badge correctness and
      `expandedRevisions` passthrough assertions; leave QC-006 untouched.
- [x] T007 Run the four targeted spec files and record the RED failure output below.

### RED evidence (T007)

Captured before any implementation edit. See "Command outputs" § RED.

## Phase 3 — GREEN implementation

- [x] T008 `web/src/lib/dagLayout.ts`: `CARD_EXPANDED_W = 640`, `CARD_EXPANDED_H = 460`; replace
      `labelOf`/`prefixOf` with `splitAddressSegments` + segment-based helpers.
- [x] T009 `web/src/components/LogTable.vue`: `compact` prop + `.is-compact` root class; mount-at-
      bottom; growth-aware `onScroll`; `flush: 'post'` watchers; `jumpToLatest`; `↓ Latest` pill;
      compact/non-compact CSS per blueprint (no unconditional `.log-table` display).
- [x] T010 `web/src/components/NodeInlinePanel.vue`: identity cursor `lastLiveItem`; remove
      `.logs-toolbar`; move tools into `.inline-tabs`; inline `:compact="true"`; fullscreen
      `:active="fullscreen"`; delete `:deep(.log-table)` display rule; tighten panel spacing.
- [x] T011 `web/src/components/DagCanvas.vue`: optional `expandedRevisions` prop,
      `expandedRevisionOf(id)` and its `v-memo` entry.
- [x] T012 `web/src/views/RunDetailView.vue`: `expandedRevisions` computed bound via
      `:expanded-revisions`.
- [x] T013 Targeted vitest green; no existing assertion regressed.

## Phase 4 — Build and full verification

- [x] T014 `cd web && npx vitest run` (all specs) green.
- [x] T015 `cd web && npm run typecheck` passes.
- [x] T016 `go run ./scripts/build-webui.go` regenerates `internal/webui/dist/**` (no hand edits).
- [x] T017 `go test ./internal/webui/... ./internal/server/... -count=1` passes.
- [x] T018 `gofmt -l .` prints nothing; `go vet ./...` passes; `go test ./... -count=1` passes.
- [x] T019 Refactor within the allowlisted files only (dedupe CSS, remove dead toolbar/liveCursor
      styles) and re-run every gate.
- [x] T020 Record command outputs and changed-file list below; confirm forbidden paths untouched.

## Command outputs

### Baseline (T002)

```
$ cd web && npx vitest run src/lib/dagLayout.spec.ts src/components/LogTable.spec.ts src/components/NodeInlinePanel.spec.ts src/components/DagCanvas.spec.ts
 Test Files  4 passed (4)
      Tests  136 passed (136)
```

### RED (T007) — before any production edit

```
$ cd web && npx vitest run src/lib/dagLayout.spec.ts src/components/LogTable.spec.ts src/components/NodeInlinePanel.spec.ts src/components/DagCanvas.spec.ts
 Test Files  4 failed (4)
      Tests  18 failed | 138 passed (156)
```

Failing (new) assertions, one per blueprint defect:
`dagLayout` geometry constants + 3 segmentation cases + the derived `shift` literal;
`LogTable` `is-compact` class, compact CSS block, mount-at-bottom, burst-growth, manual pause,
dead-band resume, pill click resume;
`NodeInlinePanel` ring-buffer continuation, `.logs-toolbar` removal/`compact` propagation, fullscreen
`active`/`compact`, legacy deep `.log-table` override;
`DagCanvas` module badges (top-level `worker.*`/`dynamic_worker.*`) and `expandedRevisions` passthrough.
All 138 pre-existing assertions stayed green, and the "no unconditional `.log-table` display" guard
already passed on the old CSS (the old bug was `:deep(.log-table)` in the panel, covered by T005).

### GREEN targeted (T013)

```
$ cd web && npx vitest run src/lib/dagLayout.spec.ts src/components/LogTable.spec.ts src/components/NodeInlinePanel.spec.ts src/components/DagCanvas.spec.ts
 Test Files  4 passed (4)
      Tests  156 passed (156)
```

### Full web suite (T014)

```
$ cd web && npx vitest run
 Test Files  27 passed (27)
      Tests  494 passed (494)
```

### Typecheck (T015)

```
$ cd web && npm run typecheck
> tsc --noEmit
(exit 0, no diagnostics)
```

### Embedded bundle regeneration (T016)

```
$ go run ./scripts/build-webui.go
vite v6.4.6 building for production...
✓ 84 modules transformed.
dist/assets/RunDetailView-D_OKK9bp.js  98.60 kB │ gzip: 31.71 kB
✓ built in 2.83s
Synced /workspace/web/dist -> /workspace/internal/webui/dist
```

### Embedded asset / server tests (T017)

```
$ go test ./internal/webui/... ./internal/server/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/webui	0.025s
ok  	github.com/lonegunmanb/sofa/internal/server	1.199s
```

### Go gates (T018)

```
$ gofmt -l .
(no output)
$ go vet ./...
(exit 0, no diagnostics)
$ go test ./... -count=1
(no failures; every package reported ok / no test files)
```

## Changed files (T020)

Production/test (allowlisted):
- `web/src/lib/dagLayout.ts`, `web/src/lib/dagLayout.spec.ts`
- `web/src/components/LogTable.vue`, `web/src/components/LogTable.spec.ts`
- `web/src/components/NodeInlinePanel.vue`, `web/src/components/NodeInlinePanel.spec.ts`
- `web/src/components/DagCanvas.vue`, `web/src/components/DagCanvas.spec.ts`
- `web/src/views/RunDetailView.vue`

Generated: `internal/webui/dist/**` (only via `go run ./scripts/build-webui.go`).

Spec artifacts: `specs/issue-17b-webui-dag-inline-card-and-autoscroll/**`.

Forbidden paths verified untouched: `internal/actor/`, `internal/worker/`, `internal/server/`,
`web/src/views/DecisionsView.vue`, `web/src/router.ts`, `web/package.json`, lockfiles, `go.mod`,
`go.sum`, `vite.config.*`, `tsconfig*`.

## Refactor notes (T019)

- Deleted the dead `.logs-toolbar` template + CSS, the `liveCursor` cursor and the
  `.inline-panel-logs-body :deep(.log-table)` display override.
- Collapsed the duplicated tab-button rules into one `.inline-tabs button[role='tab']` block plus a
  single `.inline-tab-tools` / `.inline-tool-btn` pair; the fullscreen modal now only restyles
  `.log-viewer`.
- Re-ran every gate above after the refactor.
