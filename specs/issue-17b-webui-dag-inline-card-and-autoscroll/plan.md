# Implementation Plan: DAG inline 640×460 compact terminal, 2000-frame live stream and follow-to-bottom

**Feature**: `specs/issue-17b-webui-dag-inline-card-and-autoscroll/`

**Blueprint**: `docs/stage6/issue-17b-webui-dag-inline-card-and-autoscroll.md` §2–§4

## Constitution Check

| Principle | Check | Result |
| --- | --- | --- |
| I. Spec-First Delivery | `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`, `tasks.md` authored before any production edit | PASS |
| II. Strict TDD | Every new assertion is written and observed RED before the implementation edit; RED/GREEN evidence in `tasks.md` | PASS |
| III. Pure Core & Real Boundaries | `dagLayout.ts` stays a pure layout function; no transport, `os/exec` or Dapr coupling added to any web module | PASS |
| IV. Runtime Enforcement | Untrusted artifact HTML stays in the existing `ArtifactSandboxPreview`; this slice adds no trust in prompt text | PASS |
| V. Single-Node/Distributed Parity | Pure presentation change; both modes consume the same run API | PASS |
| VI. Research-First & Surgical Sizing | Nine web files only; `DecisionsView.vue`, `router.ts`, backend packages and `issue-17c` explicitly out of scope | PASS |

No `Complexity Tracking` exceptions: the slice removes code (`.logs-toolbar`, dead
`:deep(.log-table)`) and changes one cursor strategy plus two constants.

## File allowlist

| Layer | Path | Operation |
| --- | --- | --- |
| Layout | `web/src/lib/dagLayout.ts` | two expanded constants + bracket/quote-safe address segmentation |
| Layout test | `web/src/lib/dagLayout.spec.ts` | constant + `modulePrefix`/label assertions |
| Log table | `web/src/components/LogTable.vue` | `compact` prop, mount-at-bottom, growth-aware follow state machine, jump pill |
| Log table test | `web/src/components/LogTable.spec.ts` | compact DOM, CSS guard, follow scenarios |
| Inline panel | `web/src/components/NodeInlinePanel.vue` | identity-cursor ingest, toolbar removal, compact table, fullscreen `active` |
| Inline panel test | `web/src/components/NodeInlinePanel.spec.ts` | ring buffer, no toolbar, compact/fullscreen props, CSS guard |
| Canvas | `web/src/components/DagCanvas.vue` | optional `expandedRevisions` + memo key |
| Canvas test | `web/src/components/DagCanvas.spec.ts` | badge correctness + revision passthrough (QC-006 untouched) |
| View | `web/src/views/RunDetailView.vue` | `expandedRevisions` computed bound to canvas |
| Generated | `internal/webui/dist/**` | rebuilt by `go run ./scripts/build-webui.go` only |

Forbidden: `internal/actor/`, `internal/worker/`, `internal/server/`, `web/src/views/DecisionsView.vue`,
`web/src/router.ts`, `web/package.json`, lockfiles, `go.mod`, `go.sum`.

## Invariants

1. Exactly two numeric layout constants change: `CARD_EXPANDED_W = 640`, `CARD_EXPANDED_H = 460`.
   `CARD_COLLAPSED_W = 258`, `CARD_COLLAPSED_H = 88`, `PORT_OFFSET_Y = 44`, `RANK_GAP_X = 96`,
   `NODE_GAP_Y = 22`, `PADDING_LEFT = 80`, `PADDING_TOP = 76`, `COMPOUND_THRESHOLD = 6` untouched.
2. `.log-table` DOM contract preserved in BOTH modes (plain `<table>`, `<colgroup>`, `<thead>`,
   `<tbody>`, `tr.log-row`, `td.log-prefix[data-testid=log-prefix]`,
   `td.log-tool[data-testid=log-tool]`, `td.log-message[data-testid=log-message]`).
3. `data-testid="log-fullscreen"` is mounted with `v-show="activeTab === 'logs'"`; the three tab
   sections stay `v-show`. No `v-if` unmount of the fullscreen button while Logs is active.
4. No unconditional `.log-table { display: ... }`. Display overrides are scoped under
   `.log-viewer.is-compact` or a media query.
5. `DagCanvas` `<template>` reads no camera reactive value; `expandedRevisionOf` only reads
   `expandedAddrs` and `expandedRevisions`.
6. `expandedRevisions` is `Record<string, number>` containing only currently expanded addresses, so
   collapsed cards memoize with revision `0` and camera frames stay O(1).

## Technical Context

- Vue 3.5 `<script setup>`, Vitest 3 + `@vue/test-utils` + jsdom; TypeScript `strict`.
- jsdom has no layout engine, so follow-to-bottom is asserted with `Object.defineProperty` on
  `scrollHeight`/`clientHeight` and synchronous `scrollTop` assignment; rAF is real (jsdom/vitest).
- The parent bucket (`RunDetailView`) pushes into a `shallowReactive` array and splices at
  `LIVE_LOG_LIMIT`; the panel must therefore locate the previous tail by object identity, not by
  index.
- `LogTable` keeps its bounded 300-row window, so a 2100-frame assertion checks the rendered tail.

## Verification

```
cd web && npx vitest run
cd web && npm run typecheck
go run ./scripts/build-webui.go
go test ./internal/webui/... ./internal/server/... -count=1
gofmt -l .
go vet ./...
go test ./... -count=1
```
