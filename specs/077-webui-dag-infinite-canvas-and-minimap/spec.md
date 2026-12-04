# Feature Specification: `DagCanvas.vue` Infinite Canvas, Semantic LOD & Minimap

**Feature Directory**: `specs/077-webui-dag-infinite-canvas-and-minimap/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/077-webui-dag-infinite-canvas-and-minimap.md` (verbatim authority)

**Design reference**: `docs/stage6/run-ui-dag-and-vars-design.md` §3.1–§3.3

**Depends on**: `076` (`web/src/lib/dagLayout.ts` geometry engine + `web/src/router.ts` deep links,
both already landed — this slice imports them and MUST NOT edit them)

## Goal

Deliver the single canvas component that renders the whole run as one pannable / zoomable hybrid
layer (HTML cards + two SVG bezier edge layers) and never re-runs topology layout for a pure
status/epoch refresh.

The component owns **only** canvas rendering and camera interaction. Card-expanded terminal
content arrives through a named scoped slot (`expanded`), implemented by `078a`.

## Boundaries

- Exactly two new source files: `web/src/components/DagCanvas.vue` and
  `web/src/components/DagCanvas.spec.ts` (colocated, as `077` mandates).
- `web/src/components/DagGraph.vue`, `web/src/views/RunDetailView.vue`, `web/src/router.ts`,
  `web/src/api/**`, `web/src/lib/**`, `web/src/App.vue` and every Go file are untouched; `078b`
  performs the view switch. The existing suite (`run-dag-ws.spec.ts`, `dagLayout.spec.ts`,
  `decisions-and-secrets.spec.ts`, …) MUST stay green.
- No external UI library and no new npm dependency.
- Geometry reuse only: `buildDagLayout`, `buildDagGeometryKey`, `computeCausalSubgraph` and every
  constant come from `web/src/lib/dagLayout.ts`. No layout logic is duplicated here.

## User Scenarios & Testing

### User Story 1 — Read a 100-node fan-out graph at a glance (Priority: P1)

An operator opens a run whose `dynamic_worker` fanned out to 10 slices. The canvas shows real
bezier edges, a single compound summary card for the anomaly-free completed slices, and a live
inflow animation into every running target instead of a static card wall.

**Acceptance Scenarios**:

1. **Given** `source -> dynamic_worker.fanout -> {8 SUCCEEDED, 1 RUNNING, 1 FAILED} -> merge.main`,
   **Then** `.dag-edges-static path` has at least one path and `.dag-edges-active path` has at least
   one path (the edge whose target is `RUNNING`), and the active path carries
   `.edge-running-flow`.
2. **Then** one card text contains `+ 8 个已完成并行切片` and activating its expand button emits
   `toggle-unfold-groups`.
3. **Then** every real node card exposes `data-node-addr` plus `data-testid="dag-node-card"` and its
   text contains the live `kind`, `status` and `e{current_epoch}` (including `e0`).
4. **Then** the static layer is a separate absolutely positioned `<svg class="dag-edges-static">` from
   the active `<svg class="dag-edges-active">`, both sized to `worldWidth × worldHeight`.

### User Story 2 — Zoom where the pointer is, never hijack an inner scroller (Priority: P1)

The pointer-anchored wheel zoom keeps the world point under the cursor fixed, clamps at 18 %–185 %,
switches to semantic LOD below 46 %, and leaves the log scroller inside an expanded card alone.

**Acceptance Scenarios**:

1. **Given** repeated `wheel` events with `deltaY: 120` at viewport point `(480, 300)`, **Then**
   `zoom` decreases monotonically across rAF coalescing windows.
2. **Then** after 6 coalesced events `zoom < 0.46` and the world container carries `.lod-far`, and
   its inline `style.transform` is exactly `translate(Ppx, Qpx) scale(zoom)`.
3. **Then** continued wheel-down clamps `zoom` at exactly `0.18`; wheel-up clamps at exactly `1.85`.
4. **Given** a wheel event over `.custom-scroll` inside the expanded slot without `ctrlKey`,
   **Then** `zoom` is unchanged and `defaultPrevented` is `false`; **and Given** `ctrlKey: true`,
   **Then** `zoom` changes.
5. **Then** the world point under the cursor is preserved: for a wheel at cursor `(x, y)`,
   `(x - panX) / zoom` is unchanged before and after the zoom.

### User Story 3 — Causal spotlight that never hides live work (Priority: P1)

Focusing a node dims unrelated completed/pending branches to 35 %, but a running, waiting-for-human
or failed node elsewhere in the graph stays at 100 % opacity so an operator can never lose an
anomaly behind a spotlight.

**Acceptance Scenarios**:

1. **Given** a focus node whose ancestor/descendant closure excludes `worker.other` (`SUCCEEDED`)
   and `worker.idle` (`PENDING`), **Then** both cards carry `.is-dimmed-spotlight`.
2. **Then** the unrelated `RUNNING`, `WAITING_HUMAN` and `FAILED` cards do **not** carry
   `.is-dimmed-spotlight` and instead carry `.is-hot-live`.
3. **Then** the focused node, its ancestors and its descendants carry neither class.
4. **Given** a non-matching `searchQuery`, **Then** non-matching cards carry `.is-dimmed-search`
   (search dimming takes precedence over spotlight dimming).

### User Story 4 — Navigate with the minimap and `focusNode` (Priority: P1)

A deep link (or the active-beacon rotation in `078b`) calls `focusNode(addr)`, and the minimap both
shows the world and lets the operator teleport there, collapse it, or drag it out of the way.

**Acceptance Scenarios**:

1. **Given** `focusNode('merge.main', false)` on a 960×600 fallback viewport, **Then**
   `panX + cx * zoom === 480`, `panY + cy * zoom === 300` for the box centre `(cx, cy)`, and
   `zoom >= 0.78`.
2. **Then** `[data-testid="dag-minimap"]` contains at least one node `<rect>` plus exactly one
   viewport `<rect>`, and zero `<line>` / `<path>` children.
3. **Given** a pointerdown inside the minimap thumbnail, **Then** the main canvas `panX`/`panY`
   change while `zoom` is untouched.
4. **Given** the drag handle is dragged by a huge delta, **Then** the panel's `left`/`top` clamp to
   `[8, 960 - 228 - 8] × [8, 600 - 144 - 8]` and the canvas camera is unchanged.
5. **Given** a click on `[data-testid="dag-minimap-toggle"]`, **Then** the thumbnail SVG is unmounted
   (`find(...).exists() === false`) and a second click restores it.
6. **Given** `window.innerWidth < 768` at mount, **Then** the minimap starts collapsed.

### User Story 5 — Status churn must not re-layout, and pinch must work (Priority: P1)

A `QUEUED_SLOT -> RUNNING` transition with an epoch bump updates the card in place, without any
geometry recomputation, and two-finger pinch zoom grows the camera around the finger midpoint.

**Acceptance Scenarios**:

1. **Given** a mounted canvas and one non-dynamic node changing `QUEUED_SLOT -> RUNNING` with
   `current_epoch 1 -> 2`, **Then** the card text shows `RUNNING` and `e2` while `buildDagLayout`
   has been called exactly once (the geometry key is the only trigger).
2. **Given** `pointerdown(1)` at `(100,100)` then `pointerdown(2)` at `(200,100)`, **When**
   `pointermove(2)` reaches `(300,100)`, **Then** `zoom` grows by the distance ratio (clamped).
3. **Then** `pointercancel` for both pointers leaves the gesture state clean: a subsequent
   single-pointer drag changes `panX` and never `zoom`.

## Measurable requirements

| Requirement | Value |
|---|---|
| Zoom range | `[0.18, 1.85]`, default `1` |
| Semantic LOD threshold | `zoom < 0.46` mounts `.lod-far` |
| Focus minimum zoom | `0.78` |
| Camera animation | `380 ms` cubic ease-out, `requestAnimationFrame`, cancelled on unmount |
| Minimap thumbnail | `228 × 116 px`, `viewBox="0 0 worldWidth worldHeight"` |
| Minimap panel | `228 × 144 px` (116 thumbnail + 28 header) |
| Minimap bounds | `[8, viewportW - 228 - 8] × [8, viewportH - 144 - 8]` |
| Minimap default collapsed | `window.innerWidth < 768` |
| Tap vs pan threshold | `6 px` |
| Viewport fallback (JSDOM) | `960 × 600` when `clientWidth/clientHeight` is `0` |
| Wheel zoom factor | `zoom *= exp(-deltaY * 0.0015)` |
| Commits per frame | at most one `panX`/`panY`/`zoom` commit per `requestAnimationFrame` |

## Non-goals

- The expanded card terminal/diary/decision panel (`078a`).
- Switching `RunDetailView` to this component, active beacons, URL writes (`078b`).
- Any backend or `dagLayout` change.
