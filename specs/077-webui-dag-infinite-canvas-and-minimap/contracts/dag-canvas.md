# Contract: `web/src/components/DagCanvas.vue`

Single presentation component. Imports geometry **only** from `../lib/dagLayout` and types from
`../api/types`. No network, storage, router, or Go coupling. No external UI library.

## 1. Props / emits / expose

```ts
withDefaults(defineProps<{
  nodes: NodeRunSummary[]
  focusedNodeAddr?: string              // ''
  expandedNodeAddrs?: ReadonlySet<string> // new Set()
  unfoldSucceededGroups?: boolean       // false
  pathSpotlight?: boolean               // true
  searchQuery?: string                  // ''
}>(), { /* defaults above */ })

defineEmits<{
  (e: 'focus-node', nodeAddr: string): void
  (e: 'toggle-expand', nodeAddr: string): void
  (e: 'share-node-url', nodeAddr: string): void
  (e: 'toggle-unfold-groups'): void
}>()

defineExpose({ focusNode, fitGraph, panX, panY, zoom, cameraCommitCount })
// focusNode(nodeAddr: string, animate = true): void
// fitGraph(animate = true): void
// panX / panY / zoom: numbers on the vm (unwrapped refs) — additive testing surface only
// cameraCommitCount: monotonic counter of camera commits — additive testing surface only
```

Slot: `#expanded="{ node }"` — receives the live `NodeRunSummary` (`undefined` for compound nodes,
which never render the body).

## 2. Required DOM

```
div.dag-viewport                       touch-action: none; user-select: none
  div.dag-world                        style="transform: translate(Ppx, Qpx) scale(Z)"
    class "lod-far" iff zoom < 0.46
    class "interacting" iff isInteracting (only then: will-change: transform)
    svg.dag-edges-static               width/height = worldWidth/worldHeight, absolute
      path                             one per edge whose target is not RUNNING
    svg.dag-edges-active               width/height = worldWidth/worldHeight, absolute
      path.edge-running-flow           one per edge whose live target status is RUNNING
    div.dag-node-card                  one per layout node
      data-node-addr="{item.id}"
      data-testid="dag-node-card"
      class "is-dimmed-spotlight" | "is-hot-live" | "is-dimmed-search"
      class "is-focused" iff item.id === focusedNodeAddr
      class "is-expanded" iff expanded
      class "node-running-glow" iff live status is RUNNING
      text always contains kind, live status, "e{live epoch}" (epoch 0 renders "e0")
      button.dag-node-expand-toggle    data-testid="dag-node-expand-toggle" (non-compound only)
      button.dag-node-share            data-testid="dag-node-share"
      button.dag-compound-expand       data-testid="dag-compound-expand" (compound only)
      div.dag-card-expanded-body       data-stop-pan="1" @click.stop
        slot[name=expanded]            rendered iff !isCompoundGroup && node && expanded
  div.dag-zoom-bar
    button data-testid="dag-zoom-out"   "-"
    span   data-testid="dag-zoom-value" "NN%"
    button data-testid="dag-zoom-in"    "+"
    button data-testid="dag-zoom-fit"   "全图鸟瞰"
    button data-testid="dag-zoom-reset" "1:1"
  div.dag-minimap-panel                docked right/bottom, or left/top after drag
    div.dag-minimap-header
      button data-testid="dag-minimap-toggle"
      div    data-testid="dag-minimap-drag-handle"
    svg[data-testid="dag-minimap"]     v-if="!minimapCollapsed"
      viewBox="0 0 {worldWidth} {worldHeight}", no <line>, no <path>
      rect per layout node + exactly one viewport rect
```

`e{epoch}` is rendered as the literal string `e` immediately followed by the live number, so
`run-dag-ws.spec.ts`-style assertions (`text().includes('e2')`) hold.

## 3. CSS classes

| Class | Effect |
|---|---|
| `.dag-viewport` | `position: relative; overflow: hidden; touch-action: none; user-select: none` |
| `.dag-world` | `position: absolute; top: 0; left: 0; transform-origin: 0 0` |
| `.dag-world.interacting` | `will-change: transform` (only during interaction) |
| `.dag-world.lod-far` | hides `.node-sub`, `.node-deps`, buttons and `.dag-card-expanded-body`; enlarges/bolds the title; keeps status borders and the running glow |
| `.dag-edges-static` / `.dag-edges-active` | `position: absolute; inset: 0; pointer-events: none` |
| `.edge-running-flow` | `stroke-dasharray` + `animation: edge-flow ...` (paused in `.lod-far`) |
| `.edge-causal` / `.edge-dimmed` | gold highlight / `opacity: .18` |
| `.dag-node-card` | absolutely positioned at `item.x/item.y`, `item.w/item.h` |
| `.is-dimmed-spotlight` | `opacity: 0.35` |
| `.is-dimmed-search` | `opacity: 0.2` |
| `.is-hot-live` | `opacity: 1` (never dimmed) |
| `.node-running-glow::after` | static `box-shadow`, animates **only** `opacity`, `will-change: opacity` |
| `.custom-scroll` (inside the slot) | `touch-action: pan-y`, `overflow: auto` |
| `.is-page-hidden` | all animations paused |
| `@media (prefers-reduced-motion: reduce)` | all animations paused |
| `@media (max-width: 640px)` | zoom bar compacts, `min-height: 36px` |

## 4. Interaction rules

1. **Wheel** — one non-passive listener on `.dag-viewport`, registered in `onMounted`, removed in
   `onBeforeUnmount`.
   - `target.closest('.custom-scroll')` and `!(ctrlKey || metaKey)` ⇒ return, do **not** call
     `preventDefault`.
   - Otherwise `preventDefault()`, accumulate `deltaY`, and on the next frame apply
     `zoom' = clamp(zoom * exp(-deltaY * 0.0015), 0.18, 1.85)` keeping the cursor world point
     `((cursorX - panX) / zoom, (cursorY - panY) / zoom)` fixed via
     `panX' = cursorX - worldX * zoom'`.
   - When `requestAnimationFrame` is unavailable the same math commits synchronously.
2. **Pointer pan / pinch** — pointerdown ignores events whose target matches
   `[data-stop-pan], button, input, textarea, select, a, [data-testid="dag-minimap"]`.
   Single pointer pans; two pointers pinch around their midpoint with zero drift; `pointerup` /
   `pointercancel` always recycle the `pointerId`. Movement `>= 6 px` suppresses the trailing click.
3. **Card click** — `dragMoved` false and non-compound ⇒ `focus-node`, plus `toggle-expand` when the
   card is not yet expanded. Compound cards only expose the unfold button.
4. **Zoom bar** — `-`/`+` zoom by `1/1.2` / `1.2` around the viewport centre; `全图鸟瞰` calls
   `fitGraph()`; `1:1` resets `zoom` to `1` around the viewport centre.
5. **Minimap** — thumbnail `pointerdown` maps ratio → world → `panX/panY` (zoom untouched) and keeps
   tracking on window `pointermove`; the header handle drags the panel with
   `stopPropagation()`, clamped to `[8, vw - 228 - 8] × [8, vh - 144 - 8]`, never touching the camera.
   Thumbnail `pointerdown` also calls `stopPropagation()`.
6. **Visibility** — `document.visibilitychange` toggles `.is-page-hidden`.

## 5. Emit semantics

- `focus-node` fires once per tap/click on a non-compound card, **before** any `toggle-expand` from
  the same click.
- `toggle-expand` fires from the card's expand/collapse button, or from the first click that expands
  an unexpanded card.
- `share-node-url` fires from the `#URL` button only (never from a card body click).
- `toggle-unfold-groups` fires from the compound card button only.

## 6. Additive testing surface

`panX`, `panY`, `zoom` are exposed purely so specs can assert the camera numerically. They are not
part of the parent-facing API and must not be written by callers; use `focusNode` / `fitGraph`
instead.

`cameraCommitCount` is a monotonic counter incremented exactly once per committed camera frame. It
exists so specs can prove the "one camera commit per frame" contract (a burst of N pointermoves or
wheel events inside a single animation frame must yield exactly one increment). It is read-only for
callers and carries no parent-facing semantics.

## 7. Non-render camera publication (QC round 1)

The render function must never read `panX` / `panY` / `zoom`. A single `publishCamera()` pass —
invoked from the rAF commit, from `watch([panX, panY, zoom, isInteracting, lodFar])`, from
`watch(layout)`, from `onUpdated` and from `onMounted` — owns every camera-derived DOM write:

- `.dag-world` `style.transform` (`translate(...) scale(...)`),
- the `.lod-far` / `interacting` classes on `.dag-world` (see §10 for the interaction window),
- the zoom percentage `textContent` of `[data-testid="dag-zoom-value"]`,
- the minimap viewport `<rect>` `x`/`y`/`width`/`height` (hidden when the camera shows no world).

Consequence: a camera-only frame is O(1) — no `v-for` traversal, no per-item `v-memo` evaluation,
no vnode diff. Regressions in `DagCanvas.spec.ts` (`QC-006`) assert the component's `subTree`
identity is unchanged across a wheel burst, a pan and `fitGraph()` while the imperative outputs
still update.

## 8. Cache invalidation (QC round 1)

`geometryVersion` is a counter bumped inside `watch(geometryKey)` on every layout rebuild and is
part of the card and edge memo keys, together with the geometry each item renders:

- cards: `[geometryVersion, id, x, y, w, h, statusOf, epochOf, liveNode(item), isExpanded, focused, dimClass]`
- static/active edges: `[geometryVersion, edge.key, edge.path, edgeDimClass(edge)]`
- minimap node rects: `[geometryVersion, id, x, y, w, h, status]`

So a rebuild that moves a surviving card or reroutes a surviving bezier repaints it, and replacing
a node's live summary at constant status/epoch refreshes the `expanded` slot props without any
relayout.

## 9. Frame and gesture semantics (QC round 1)

- Inputs write an absolute target into `pendingCamera`; at most one rAF publishes it, so a burst of
  pan/pinch/minimap moves performs exactly one commit and one compositor write per frame.
- `cameraRaf` is the sole frame publisher. An easing camera adopts, it does not race:
  `animateCameraTo()` first calls `takePendingCamera()`, which cancels the queued `cameraRaf`,
  clears `pendingCamera` and returns the merged target; the ease then starts from that logical
  camera (falling back to the committed refs when nothing was queued) and drives every step through
  the same `commitCamera()` path. A `pointermove` followed by `focusNode(addr, true)` inside one
  frame therefore still yields exactly ONE commit and the ease never interpolates from a stale
  origin (QC-009).
- Every manual input path (`wheel`, `pointerdown`, minimap handle, thumbnail navigation, `zoomBy`,
  `1:1`) calls `cancelCameraAnimation()`, so an in-flight 380 ms ease can never overwrite manual
  input.
- Pinch math converts `clientX/clientY` to viewport-local coordinates by subtracting the viewport
  `getBoundingClientRect()` offset, and the pinch anchor is the local midpoint, so an inset viewport
  does not drift.
- Lifting one finger rebases the surviving pointer on the **logical** camera (`pendingCamera ??
  committed`), so a pinch frame still queued at lift time is folded into the pan anchor instead of
  being dropped.
- `dragMoved` latches once the pointer travels `>= 6 px` from its start and is only cleared on the
  next `pointerdown`, so an out-and-back drag never turns into a tap (`onCardClick` consumes it).
- The minimap panel listens to `window resize` (plus a guarded `ResizeObserver`) and re-clamps its
  stored `left`/`top`; the viewport rect is the intersection of the camera window with
  `[0, 0, worldWidth, worldHeight]` and is hidden when that intersection is empty.

## 10. Interaction promotion window (QC-007)

`.dag-world.interacting` — the only element that ever holds `will-change: transform` — is published
as `isInteracting || animatingCamera`:

- `isInteracting` is the pointer-gesture flag (latched on `pointerdown`/move, cleared by the 180 ms
  `INTERACTION_IDLE_MS` timer).
- `animatingCamera` covers programmatic `focusNode(addr, true)` / `fitGraph(true)` eases: it is set
  when the 380 ms cubic ease starts and cleared only on completion or when
  `cancelCameraAnimation()` runs (every manual input path and the non-animated `focusNode`/
  `fitGraph` branches call it), so an interruption still demotes the promotion immediately.
- `animatingCamera` is the **exclusive** owner of the promotion during an ease: `animateCameraTo()`
  must not call `markInteracting()`. Doing so arms the 180 ms pointer-idle timer, which outlives an
  early cancellation and keeps `will-change: transform` on `.dag-world` while nothing moves — e.g.
  starting a minimap title-bar drag at 120 ms cancels the camera without any camera motion of its
  own, so demotion must be immediate (QC-008).

Because the 180 ms idle window is shorter than the 380 ms ease, relying on `isInteracting` alone
silently dropped the promotion mid-transform. Regressions in `QC-007` assert the class is present
240 ms into an ease and absent once it completes, and that a mid-ease wheel cancels it.

## 11. Minimap dock geometry tracks the current panel height (QC-010)

The docked position is derived from the panel's *current* height, never from the expanded constant:

```ts
const panelHeight = () => (minimapCollapsed.value ? MINIMAP_HEADER_H : MINIMAP_PANEL_H) // 28 | 144
```

`panelPosition()`, `clampPanel()` and `minimapStyle` all consume `panelHeight()`, and the value is
re-evaluated when `minimapCollapsed` toggles and on viewport `resize`. Consequences on the
960 × 600 fallback viewport (`MINIMAP_EDGE_PAD = 8`, `MINIMAP_DOCK_GAP = 16`, width 228):

| State | Docked `left` | Docked `top` |
| --- | --- | --- |
| expanded (144) | 960 − 228 − 16 = 716 | 600 − 144 − 16 = 440 |
| collapsed (28) | 716 | 600 − 28 − 16 = 556 |
| narrow viewport, starts collapsed | 716 (at 600 px width) | 556 |

Collapsing only unmounts the 116 px thumbnail `<svg>`; the header must stay flush at the
bottom-right inset instead of floating 116 px above it. Because the docked geometry also seeds the
drag clamp origin, deriving it from `panelHeight()` keeps drags begun from the dock correct in both
states. Regressions (`QC-010`) assert the expanded default dock (`440`), the post-collapse dock
(`556`), and that a 600 px viewport mounts collapsed and docked at `556`.
