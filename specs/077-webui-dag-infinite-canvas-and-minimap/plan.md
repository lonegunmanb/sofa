# Implementation Plan: 077 `DagCanvas.vue`

**Blueprint**: `docs/stage6/077-webui-dag-infinite-canvas-and-minimap.md`

## Technical Context

- **Frontend stack**: Vue 3.5 `<script setup lang="ts">` + TypeScript 5.7 + Vite 6 + Vitest 3
  (jsdom, `globals: true`, `setupFiles: ./src/__tests__/setup.ts`).
- **Touched files**: exactly two code files plus this spec directory.
  - `web/src/components/DagCanvas.vue` (new)
  - `web/src/components/DagCanvas.spec.ts` (new, colocated — the blueprint's file list)
- **New dependencies**: none. No UI library; wheel/pointer handling is hand-written.
- **Test tier**: Tier 1 (`npm test -- --run`), no backend gate change. The Go gates stay green
  because no Go file is touched.

## Constitution Check

| Principle | Check |
|---|---|
| I. Spec-first delivery | `spec.md`, `plan.md`, `data-model.md`, `contracts/dag-canvas.md`, `quickstart.md`, `tasks.md` are authored before the component. |
| II. Strict TDD | `DagCanvas.spec.ts` is written first and observed failing per story before each GREEN step; `tasks.md` lists RED before GREEN and records the failing assertion. |
| III. Pure core / real boundaries | The component is presentation-only: geometry stays in the pure `dagLayout.ts`; the component owns no network, storage, or Go coupling. |
| IV. Runtime enforcement over prompts | N/A — no safety gate, branch ownership, or QC verdict is rendered here. |
| V. Single-node/distributed parity | N/A — presentation-only slice. |
| VI. Research-first / surgical sizing | One component, one concern (canvas camera + drawing). `dagLayout` capabilities are consumed verbatim; nothing is re-implemented. |
| Frontend sandbox rule | The `expanded` slot is owned by the parent; this component renders no untrusted HTML and adds no iframe. |
| Anti-monolith | Geometry caching, camera math, and minimap are cohesive parts of the same single visual surface — a single component is the smallest independently testable unit; splitting would require cross-component reactive plumbing for the same camera. |
| No golden re-implementation | N/A (no HCL/Go edit). |

## Performance design

1. **Geometry key vs live status projection.** `geometryKey = computed(() => buildDagGeometryKey(
   props.nodes, expandedAddrs, props.unfoldSucceededGroups))` is the only layout trigger:
   `layout` is a `shallowRef` written exclusively inside `watch(geometryKey, …)`. `buildDagGeometryKey`
   deliberately excludes `status` for non-dynamic nodes, `current_epoch`, `work_branch`, `commit_sha`
   and `error_message`, so a status/epoch refresh costs one `O(N)` projection
   (`liveNodes = computed(() => Map<id, NodeRunSummary>)`) and zero layout work. Spot checks
   (`statusOf`, `epochOf`, `liveNode`) read that map.
2. **Causal spotlight cache.** `causal = computed(...)` calls
   `computeCausalSubgraph(layout.value.nodes, focusedNodeAddr)` and therefore recomputes only when
   the geometry ref, `focusedNodeAddr` or `pathSpotlight` change — never on status churn.
3. **`v-memo` card/edge short-circuit, keyed on the geometry it renders.** Every card binds
   `v-memo="[geometryVersion, item.id, item.x, item.y, item.w, item.h, statusOf(item), epochOf(item),
   liveNode(item), isExpanded(item.id), item.id === focusedNodeAddr, dimClassOf(item)]"` and every
   edge binds `v-memo="[geometryVersion, edge.key, edge.path, edgeDimClass(edge)]"`. `geometryVersion`
   is bumped inside `watch(geometryKey)` on every layout rebuild, so a rebuild that moves a surviving
   card or reroutes a surviving bezier repaints it (QC-001); `liveNode(item)` keeps the `expanded`
   slot bound to the newest summary at constant status/epoch.
4. **One logical camera per frame.** Wheel/pan/pinch/minimap input writes an absolute target into
   `pendingCamera`; a single `requestAnimationFrame` publishes it once and increments
   `cameraCommitCount`. N inputs inside one frame therefore produce exactly ONE camera commit and
   one compositor write (QC-003). Fallback to a synchronous commit when `requestAnimationFrame` is
   absent. Every manual input calls `cancelCameraAnimation()` so an in-flight 380 ms ease cannot
   overwrite user input.
4a. **Single frame-publisher owner, easing adopts instead of racing.** `cameraRaf` is the only
   publisher. `animateCameraTo()` begins with `takePendingCamera()`, which cancels the queued
   `cameraRaf`, clears `pendingCamera` and returns the merged target; the ease starts from that
   logical camera (or the committed refs when nothing was queued) and every step goes through
   `commitCamera()`. So a pointermove followed immediately by `focusNode(addr, true)` inside one
   frame produces exactly one commit and the first ease frame interpolates from the newest
   user-intended camera rather than snapping to a stale origin (QC-009).
4b. **Camera publication off the render path.** The render function never reads `panX/panY/zoom`;
   `publishCamera()` writes `.dag-world`'s transform, the `lod-far`/`interacting` classes, the zoom
   label and the minimap viewport rect imperatively (from the rAF commit, `watch`, `onUpdated` and
   `onMounted`). A camera-only frame is O(1): zero `v-for` traversal, zero memo-expression
   evaluation, zero minimap rect diffing (QC-006).
5. **`will-change` only while interacting.** `.dag-world.interacting` is published as
   `isInteracting || animatingCamera` — the pointer flag (cleared by the 180 ms idle timer) plus a
   dedicated flag held for the whole 380 ms programmatic ease and cleared on completion or on
   `cancelCameraAnimation()` — and is the sole place
   `will-change: transform` appears — the multi-thousand-pixel world layer never holds a permanent
   compositor texture. During an ease `animatingCamera` is the *exclusive* owner: `animateCameraTo()`
   must not arm the 180 ms idle timer, otherwise an ease cancelled in its first 180 ms (e.g. by a
   minimap title-bar drag that moves no camera) would keep the promotion alive while nothing moves
   (QC-008).
6. **Static / active SVG layering.** Edges whose live target status is `RUNNING` go to
   `<svg class="dag-edges-active">` (dash-flow animation); all others go to
   `<svg class="dag-edges-static">`, shrinking the animated dirty rectangle to a handful of paths.
7. **Compositor-only breathing glow.** `.node-running-glow::after` holds a fixed `box-shadow` and
   animates `opacity` only (`will-change: opacity`); `box-shadow` radius is never animated.
8. **Idle suspension.** `animation-play-state: paused` under `.lod-far`, `.is-page-hidden`
   (`document.visibilitychange`) and `@media (prefers-reduced-motion: reduce)`.
9. **Bounded minimap.** The thumbnail draws one `<rect>` per node plus one viewport `<rect>` and no
   `<line>`/`<path>`; collapsing uses `v-if`, so the collapsed state costs zero SVG nodes. The docked
   panel position is derived from `panelHeight()` (28 collapsed / 144 expanded), so collapsing
   re-docks the header flush at the bottom-right inset instead of leaving the removed thumbnail's
   116 px gap, on desktop and on narrow viewports that mount collapsed (QC-010).

## Complexity tracking

| Decision | Rationale | Rejected alternative |
|---|---|---|
| Hybrid HTML cards + SVG edges | Text selection, DOM contract reuse (`data-node-addr`), and bezier edges in one transform layer | Full SVG graph — worse text layout and a11y; canvas 2D — no DOM contract |
| Single `panX/panY/zoom` triple in one world transform | One composited layer, exact cursor anchoring math | Per-node transforms (O(N) style writes per frame) |
| Exposed `panX/panY/zoom` refs (+ `cameraCommitCount`) | Additive testing surface so camera assertions are deterministic instead of parsing CSS matrices, and per-frame commit counts are observable | Reading `style.transform` strings only |
| Imperative camera publication instead of template bindings | Keeps a pan/zoom frame out of the render effect entirely (O(1) camera path on large graphs) | `:style="{ transform }"` on `.dag-world` — re-renders the whole graph per frame |
| `geometryVersion` in every render memo | Guarantees stale `v-memo` entries can never outlive a layout rebuild | Relying on item identity alone — misses moved cards and rerouted paths |
| Local status→color map for the minimap | Avoids a shared design-token dependency and keeps the thumbnail legible | Importing a global palette (not present in this repo) |
| Ease adopts the pending camera (`takePendingCamera()`) | One publisher keeps the one-commit-per-frame invariant and starts the ease from the newest user intent | Letting the ease and `flushCamera()` both commit — two writes per frame and a snap-back to the stale origin |
| `panelHeight()` for dock and drag-clamp geometry | The dock and the clamp origin stay correct across collapse, which is the default mobile state | A constant 144 px — the collapsed header floats 116 px above its inset |

## Work breakdown

1. Author spec artifacts (this directory).
2. RED: write all five story groups in `DagCanvas.spec.ts`; run against a stub component and record
   the exact failing assertion per story.
3. GREEN: implement `DagCanvas.vue` — geometry cache, camera math (wheel/pinch/focus/fit), card and
   edge rendering, spotlight/search dimming, minimap (collapse/drag/navigate), scoped CSS.
4. REFACTOR: single rAF scheduler, listener teardown, `v-memo` verification.
5. Gates: new spec → whole suite → typecheck → build → `gofmt`/`go vet`/`go test`.

## Risk notes

| Risk | Mitigation |
|---|---|
| JSDOM reports `clientWidth/clientHeight = 0` | `getViewportSize()` falls back to `960 × 600`; never divide by zero |
| JSDOM lacks `PointerEvent` | Spec builds `MouseEvent` and defines `pointerId`; the component only reads `pointerId/clientX/clientY` |
| JSDOM lacks `requestAnimationFrame` | Every rAF commit degrades to a synchronous commit; specs await a frame when rAF exists |
| Wheel listener passive by default in some browsers | Listener is registered with `{ passive: false }` in `onMounted` and removed in `onBeforeUnmount` |
| `vi.spyOn` on an ESM namespace | Spec uses `vi.mock('../lib/dagLayout', { spy: true })`, which preserves implementations |
