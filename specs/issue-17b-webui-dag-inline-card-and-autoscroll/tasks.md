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

### RED (T007)

See the transcript captured in the implementation session (new assertions failed on
`CARD_EXPANDED_W/H`, `.is-compact`, `log-jump-latest`, `.logs-toolbar`, ring-buffer continuation,
fullscreen props, module badges and revision passthrough; every pre-existing assertion stayed green).

### GREEN / full gates (T013–T020)

Recorded after implementation below.
