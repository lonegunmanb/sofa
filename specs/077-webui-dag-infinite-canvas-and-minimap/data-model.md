# Data Model: 077 `DagCanvas.vue`

## 1. Component props

```ts
const props = withDefaults(defineProps<{
  nodes: NodeRunSummary[]
  focusedNodeAddr?: string
  expandedNodeAddrs?: ReadonlySet<string>
  unfoldSucceededGroups?: boolean
  pathSpotlight?: boolean
  searchQuery?: string
}>(), {
  focusedNodeAddr: '',
  expandedNodeAddrs: () => new Set<string>(),
  unfoldSucceededGroups: false,
  pathSpotlight: true,
  searchQuery: ''
})
```

| Prop | Type | Default | Meaning |
|---|---|---|---|
| `nodes` | `NodeRunSummary[]` | — (required) | Live run node summaries; the only data input |
| `focusedNodeAddr` | `string` | `''` | Deep-link / click focus; drives `focusNode` and causal spotlight |
| `expandedNodeAddrs` | `ReadonlySet<string>` | empty set | Cards whose `expanded` slot body is open; participates in the geometry key |
| `unfoldSucceededGroups` | `boolean` | `false` | Disables the compound fold for completed dynamic children |
| `pathSpotlight` | `boolean` | `true` | Enables causal spotlight dimming |
| `searchQuery` | `string` | `''` | Non-empty dims every non-matching card (`.is-dimmed-search`) |

## 2. Emits

```ts
const emit = defineEmits<{
  (e: 'focus-node', nodeAddr: string): void
  (e: 'toggle-expand', nodeAddr: string): void
  (e: 'share-node-url', nodeAddr: string): void
  (e: 'toggle-unfold-groups'): void
}>()
```

| Event | Payload | Trigger |
|---|---|---|
| `focus-node` | real node id | Click/tap on a non-compound card (and by the parent's own button click) |
| `toggle-expand` | real node id | First card click when not yet expanded, or the card's 展开/收起 button |
| `share-node-url` | real node id | Card `#URL` button |
| `toggle-unfold-groups` | — | Compound card's "展开 N 节点" button |

## 3. Exposed surface

```ts
defineExpose({ focusNode, fitGraph, panX, panY, zoom, cameraCommitCount })
```

| Member | Type | Notes |
|---|---|---|
| `focusNode(nodeAddr, animate = true)` | `(string, boolean?) => void` | Centres the box; `targetZoom = max(zoom, 0.78)`; unknown id is a no-op |
| `fitGraph(animate = true)` | `(boolean?) => void` | Fits `worldWidth × worldHeight` with 48 px padding, clamped to `[0.18, 1.85]` |
| `panX`, `panY`, `zoom` | `number` (unwrapped refs) | Additive testing surface so camera assertions need no CSS-matrix parsing |
| `animatingCamera` | `false` | `true` while a programmatic `focusNode`/`fitGraph` ease runs; published as part of the `interacting` class and cleared on completion or `cancelCameraAnimation()` |
| `cameraCommitCount` | `number` (unwrapped ref) | Additive testing surface: monotonic count of committed camera frames, so one-commit-per-frame is observable |

## 4. View state

```ts
const panX = ref(0)
const panY = ref(0)
const zoom = ref(1)
const isInteracting = ref(false)   // gate for will-change + animation suspension
const pageHidden = ref(false)      // document.visibilityState === 'hidden'
const lodFar = computed(() => zoom.value < LOD_THRESHOLD) // 0.46
```

Derived:

- `geometryKey: ComputedRef<string>` — `buildDagGeometryKey(nodes, expandedAddrs, unfoldSucceededGroups)`
- `layout: ShallowRef<DagLayoutResult>` — rebuilt only inside `watch(geometryKey, …)`
- `liveNodes: ComputedRef<Map<string, NodeRunSummary>>` — `O(N)` status/epoch projection
- `causal: ComputedRef<{ connectedNodeIds, connectedEdgeKeys }>` — from `computeCausalSubgraph`
- `staticEdges` / `activeEdges` — split by **live** target status (`RUNNING` → active)

## 5. Minimap state

```ts
const MINIMAP_W = 228
const MINIMAP_H = 116
const MINIMAP_HEADER_H = 28
const MINIMAP_PANEL_H = MINIMAP_H + MINIMAP_HEADER_H // 144
const MINIMAP_EDGE_PAD = 8
const MINIMAP_DOCK_GAP = 16

const minimapCollapsed = ref(window.innerWidth < 768)
const minimapLeft = ref<number | null>(null)   // null => docked bottom-right
const minimapTop = ref<number | null>(null)
const minimapDragging = ref(false)
const minimapViewport = computed(() => ({ x, y, w, h })) // world-space view rect
const panelHeight = () => (minimapCollapsed.value ? MINIMAP_HEADER_H : MINIMAP_PANEL_H)
```

`panelHeight()` is the single source of truth for the current panel extent: 28 px collapsed,
144 px expanded. `panelPosition()`, `clampPanel()` and `minimapStyle` all consume it, so collapsing
(a `v-if` that removes the 116 px thumbnail) re-docks the header flush at
`bottom: 16px; right: 16px` instead of leaving it ~116 px too high — including on narrow viewports
where the panel starts collapsed.

| Field | Initial | Meaning |
|---|---|---|
| `minimapCollapsed` | `window.innerWidth < 768` | `true` unmounts the thumbnail `<svg>` |
| `minimapLeft` / `minimapTop` | `null` | `null` = `right: 16px; bottom: 16px`; numbers = free-floating `left/top` |
| `minimapDragging` | `false` | Header-handle drag in progress (canvas camera untouched) |
| `minimapViewport` | derived | Intersection of the camera window with `[0, 0, worldWidth, worldHeight]`; `null` (rect hidden) when the intersection is empty |
| `viewportWidth` / `viewportHeight` | `960` / `600` | Reactive viewport size from `measureViewport()` (`clientWidth/clientHeight`, JSDOM fallback 960x600), refreshed by `resize` and a guarded `ResizeObserver`; drives panel re-clamping and minimap math |

## 6. Pointer state

```ts
const activePointers = new Map<number, { x: number; y: number }>()
let panAnchor: { pointerId, startX, startY, panX, panY } | null = null
let pinchAnchor: { distance, midLocalX, midLocalY, worldX, worldY, baseZoom } | null = null
let pendingCamera: Camera | null = null   // one merged logical target per frame
let cameraRaf: number | null = null       // single scheduled commit (sole frame publisher)
const animatingCamera = ref(false)        // owns the promotion during a 380 ms ease
const geometryVersion = ref(0)            // bumped by watch(geometryKey) on every rebuild
```

`cameraRaf` is the **only** frame publisher. A programmatic ease never schedules a second
publisher: `animateCameraTo()` first calls `takePendingCamera()`, which cancels `cameraRaf`, clears
`pendingCamera` and returns it, and the ease starts from that logical camera (or the committed one
when nothing was queued). Each ease frame goes through `commitCamera()`, so a queued manual move
followed by `focusNode(addr, true)` still produces exactly one commit for that frame and the ease
never snaps back to the stale committed origin.

| Gesture | Condition | Effect |
|---|---|---|
| Pan | `activePointers.size === 1` | `panX = anchor.panX + dx`, `panY = anchor.panY + dy` |
| Tap | single pointer released with no move that ever reached 6 px | Card click runs `focus-node` (+ first `toggle-expand`); `dragMoved` is latched by any move past the slop and only cleared on the next `pointerdown` |
| Pinch | two active pointers | Anchor on the viewport-local midpoint (`clientX - rect.left`); both pointers scale by `distance / baseDistance` around the midpoint with zero drift |
| Handoff | one finger lifts during a pinch | The surviving pointer rebases on the logical camera (`pendingCamera` if queued, else the committed refs), so a still-queued pinch frame is folded into the pan anchor instead of being dropped |
| Pinch | `activePointers.size === 2` | `zoom = clamp(startZoom × curDist / startDist)`, anchored at the moving midpoint |
| Minimap nav | pointerdown inside `[data-testid="dag-minimap"]` | ratio → world → centre that world point |
| Minimap drag | pointerdown on `[data-testid="dag-minimap-drag-handle"]` | moves the panel `left/top`, clamped to the viewport |

All window listeners (`pointermove`, `pointerup`, `pointercancel`) are removed on unmount, and every
`pointerId` is dropped on `pointerup`/`pointercancel`.
