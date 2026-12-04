# Feature Specification: `LogTable.vue` + `NodeInlinePanel.vue` + `O(1)` Log Accumulator

**Feature Directory**: `specs/078a-webui-log-table-and-node-inline-panel/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/078a-webui-log-table-and-node-inline-panel.md` (verbatim authority)

**Design reference**: `docs/stage6/run-ui-dag-and-vars-design.md` §3.4

**Depends on**: `060d` (node board conversation projection), `076b` (self-contained node projection),
`077` (`DagCanvas` expanded-node slot). This slice only exposes the panel components; `078b`
performs the canvas / mobile-drawer integration.

## Goal

1. A bounded, resizable, semantic log table (`LogTable.vue`) that never mounts more than a fixed
   number of `<tr>` nodes no matter how many log lines a run produced.
2. An in-DAG tri-tab terminal (`NodeInlinePanel.vue`) that reads a node's board conversation,
   checkpoints and artifacts from a single `getNode` projection plus one tail-log fetch, and
   **never** issues a run-wide `/api/v1/decisions` scan.
3. An incremental log accumulator (`createLogStreamAccumulator`) that appends streamed deltas
   without reprocessing the already-materialized history baseline.
4. A streaming `200 KiB` cutoff for `ArtifactTextPreview.vue` so a multi-megabyte JSON artifact can
   never freeze the main thread before truncation.

## Boundaries

- Source files touched (5): `web/src/lib/logStream.ts`, `web/src/components/ArtifactTextPreview.vue`,
  `web/src/components/LogTable.vue` (new), `web/src/components/NodeInlinePanel.vue` (new),
  `specs/078a-webui-log-table-and-node-inline-panel/**`.
- **Never** touched: `App.vue`, `RunDetailView.vue`, `router.ts`, `DagCanvas.vue`,
  `NodeInspectorDrawer.vue`, `web/src/api/client.ts`, `package.json`, `package-lock.json`.
- Tests (3): `web/src/components/LogTable.spec.ts`, `web/src/components/NodeInlinePanel.spec.ts`,
  `web/src/lib/logStream.spec.ts`, plus
  `web/src/__tests__/artifact-text-preview-streaming.spec.ts`.
- No new dependencies.

## User Scenarios & Testing

### User Story 1 — Read a huge log without freezing the browser (P1)

An operator expands a node card whose multi-epoch log archive holds 200 000 lines. The panel opens
instantly: the table mounts at most `windowSize` (300) tail rows plus a "Show older logs" banner,
and clicking the banner grows the window by 500 rows at a time.

**Acceptance Scenarios**

1. **Given** 2 000 `FormattedLogLine`s, **Then** the initial `tbody tr` count is `<= 301`, and
   clicking `[data-testid="log-load-older"]` mounts more rows.
2. **Given** a line with `toolName = sofa_checkpoint`, **Then** the `.log-tool` cell text is exactly
   `sofa_checkpoint` and the cell never wraps (`white-space: nowrap`).
3. **Given** the table is hidden (`active === false`), **Then** no scroll measurement / mutation
   runs when lines arrive.

### User Story 2 — Resize the Source and Tool columns (P2)

An operator drags `[data-testid="log-col-resizer-tool"]` by +60 px and the `Tool` `<col>` grows by
60 px; dragging far left clamps at the 80 px minimum.

### User Story 3 — Inspect a node without an Actor storm (P1)

An operator opens the in-node panel for a `WAITING_HUMAN` worker. Only `getNode` and the node's tail
log endpoint are requested; the conversation renders in `timeline_seq` order with inline decision
cards joined from `detail.decision_cards`; the interject form and rerun form operate on the single
node.

**Acceptance Scenarios**

1. **Given** the panel mounts, **Then** `listDecisions` is never called and no `/api/v1/decisions`
   URL is fetched.
2. **Given** a `decision_request` entry whose `card_id` matches a card in `detail.decision_cards`,
   **Then** an inline `DecisionCardItem` renders; an unmatched entry renders as a read-only bubble.
3. **Given** the panel unmounts while `getNode` is in flight, **Then** the late response is discarded
   and no state is written.
4. **Given** 100 consecutive `assistant_message_delta` frames, **Then** the accumulator extends only
   the tail line object and leaves the history baseline untouched.

### User Story 4 — Stream artifact previews with a hard cap (P2)

An operator previews a 40 MB `.json` artifact. The preview reads at most 200 KiB, cancels the
reader once, and renders plain text because a truncated JSON document is never `JSON.parse`d.

## Functional Requirements

- FR-001 `logStream.ts` MUST keep `buildLogLines`, `formatLogPrefix` and `LogLine` exports
  backwards compatible and add `FormattedLogLine = LogLine` plus `createLogStreamAccumulator`.
- FR-002 The accumulator MUST default to `maxLines = 5000`, drop oldest lines in place beyond that
  bound, and preserve `key` uniqueness.
- FR-003 `LogTable` MUST keep root `data-testid="node-log-viewer"` and `.custom-scroll`.
- FR-004 `NodeInlinePanel` MUST use `v-show` for its three tabs so scroll position and drafts
  survive tab switches.
- FR-005 Every modal (fullscreen terminal, artifact preview) MUST live inside `<Teleport to="body">`
  because the canvas world container is CSS-transformed.
- FR-006 `NodeInlinePanel` root MUST be `width: 100%` with no hard-coded pixel width.
- FR-007 `ArtifactTextPreview` MUST `reader.cancel()` exactly once on the 200 KiB cutoff and MUST run
  `JSON.parse` only when `!truncated && isJson`.

## Out of Scope

- Canvas / mobile drawer wiring (`078b`), `client.ts` changes, new npm packages.
