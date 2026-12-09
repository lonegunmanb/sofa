<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, onUpdated, ref, shallowRef, watch } from 'vue'
import type { NodeRunSummary, NodeStatus, ReusedNodeOrigin } from '../api/types'
import {
  buildDagGeometryKey,
  buildDagLayout,
  computeCausalSubgraph,
  type DagEdgePaint,
  type DagLayoutEdge,
  type DagLayoutNode,
  type DagLayoutResult,
  inferEdgeStates
} from '../lib/dagLayout'

const props = withDefaults(
  defineProps<{
    nodes: NodeRunSummary[]
    focusedNodeAddr?: string
    expandedNodeAddrs?: ReadonlySet<string>
    unfoldSucceededGroups?: boolean
    pathSpotlight?: boolean
    searchQuery?: string
    /** Per-node live revision of the expanded body, so a streaming card repaints without a new summary. */
    expandedRevisions?: Record<string, number>
  }>(),
  {
    focusedNodeAddr: '',
    expandedNodeAddrs: () => new Set<string>(),
    unfoldSucceededGroups: false,
    pathSpotlight: true,
    searchQuery: '',
    expandedRevisions: () => ({})
  }
)

const emit = defineEmits<{
  (e: 'focus-node', nodeAddr: string): void
  (e: 'toggle-expand', nodeAddr: string): void
  (e: 'share-node-url', nodeAddr: string): void
  (e: 'toggle-unfold-groups'): void
  (e: 'open-reused-node', payload: { runId: string; nodeAddr: string }): void
}>()

const MIN_ZOOM = 0.18
const MAX_ZOOM = 1.85
const LOD_THRESHOLD = 0.46
const FOCUS_MIN_ZOOM = 0.78
const WHEEL_ZOOM_STEP = 0.0015
const CAMERA_ANIM_MS = 380
const TAP_SLOP_PX = 6
const FIT_PADDING = 48
const ZOOM_BUTTON_FACTOR = 1.2
const INTERACTION_IDLE_MS = 180
const FALLBACK_VIEWPORT_WIDTH = 960
const FALLBACK_VIEWPORT_HEIGHT = 600
const MINIMAP_W = 228
const MINIMAP_H = 116
const MINIMAP_HEADER_H = 28
const MINIMAP_PANEL_H = MINIMAP_H + MINIMAP_HEADER_H
const MINIMAP_EDGE_PAD = 8
const MINIMAP_DOCK_GAP = 16
const MOBILE_MINIMAP_BREAKPOINT = 768
const PAN_GUARD_SELECTOR =
  '[data-stop-pan], button, input, textarea, select, a, [data-testid="dag-minimap"]'
const HOT_STATUSES: ReadonlySet<NodeStatus> = new Set<NodeStatus>([
  'RUNNING',
  'WAITING_HUMAN',
  'FAILED'
])

const MINIMAP_COLORS: Record<string, string> = {
  RUNNING: '#22d3ee',
  WAITING_HUMAN: '#f59e0b',
  FAILED: '#f87171',
  SUCCEEDED: '#34d399',
  QUEUED_SLOT: '#818cf8',
  PENDING: '#475569',
  ARMED: '#a78bfa',
  PAUSED: '#94a3b8',
  FALLBACK_TRIGGERED: '#fb923c'
}

interface Camera {
  panX: number
  panY: number
  zoom: number
}

function clamp(value: number, min: number, max: number): number {
  return Math.min(max, Math.max(min, value))
}

function hasRaf(): boolean {
  return typeof window !== 'undefined' && typeof window.requestAnimationFrame === 'function'
}

function now(): number {
  return typeof performance !== 'undefined' && typeof performance.now === 'function'
    ? performance.now()
    : Date.now()
}

const viewportRef = ref<HTMLElement | null>(null)
const worldRef = ref<HTMLElement | null>(null)
const zoomValueRef = ref<HTMLElement | null>(null)
const minimapRef = ref<SVGSVGElement | null>(null)
const minimapViewportRef = ref<SVGRectElement | null>(null)

const panX = ref(0)
const panY = ref(0)
const zoom = ref(1)
const isInteracting = ref(false)
// The 180 ms pointer-idle timer is far shorter than the 380 ms camera ease, so a programmatic
// animation keeps its own promotion until it either completes or is cancelled by manual input.
const animatingCamera = ref(false)
const pageHidden = ref(false)

// Viewport-derived state is kept in refs so panels/minimap can react to resizes.
const viewportWidth = ref(FALLBACK_VIEWPORT_WIDTH)
const viewportHeight = ref(FALLBACK_VIEWPORT_HEIGHT)

const lodFar = computed(() => zoom.value < LOD_THRESHOLD)
const zoomPercent = computed(() => `${Math.round(zoom.value * 100)}%`)

const emptyAddrs: ReadonlySet<string> = new Set<string>()
const expandedAddrs = computed<ReadonlySet<string>>(
  () => props.expandedNodeAddrs ?? emptyAddrs
)

// The geometry key is the ONLY layout trigger: it ignores status/epoch/commit churn for static
// nodes, so a live refresh never pays for a re-layout.
const geometryKey = computed(() =>
  buildDagGeometryKey(props.nodes ?? [], expandedAddrs.value, props.unfoldSucceededGroups)
)
const layout = shallowRef<DagLayoutResult>(
  buildDagLayout(props.nodes ?? [], expandedAddrs.value, props.unfoldSucceededGroups)
)
/**
 * Monotonic counter bumped on every accepted geometry rebuild. It participates in every render
 * cache key so a rebuild can never leave a card or edge patched with stale `x/y/w/h` or `d`.
 */
const geometryVersion = ref(0)
watch(geometryKey, () => {
  layout.value = buildDagLayout(
    props.nodes ?? [],
    expandedAddrs.value,
    props.unfoldSucceededGroups
  )
  geometryVersion.value += 1
})

const liveNodes = computed(() => {
  const map = new Map<string, NodeRunSummary>()
  for (const n of props.nodes ?? []) {
    map.set(n.canonical_address || n.address, n)
  }
  return map
})

function liveNode(item: DagLayoutNode): NodeRunSummary | undefined {
  if (!item.node) return undefined
  return liveNodes.value.get(item.id) ?? item.node
}

/** Diverge provenance carried by the live node summary, if any. */
function provenanceOf(
  item: DagLayoutNode
): { reusedFrom?: ReusedNodeOrigin; overridden: boolean } | null {
  const node = liveNode(item)
  if (!node) return null
  const reusedFrom = node.reused_from
  const overridden = node.overridden === true
  return reusedFrom || overridden ? { reusedFrom, overridden } : null
}

function statusOf(item: DagLayoutNode): NodeStatus {
  return liveNode(item)?.status ?? item.status
}

function epochOf(item: DagLayoutNode): number {
  return liveNode(item)?.current_epoch ?? item.epoch
}

function isExpanded(nodeAddr: string): boolean {
  return expandedAddrs.value.has(nodeAddr)
}

// Collapsed cards stay at revision 0, so the memo entry costs nothing until the card is opened.
function expandedRevisionOf(nodeAddr: string): number {
  if (!isExpanded(nodeAddr)) return 0
  return props.expandedRevisions?.[nodeAddr] ?? 0
}

// Keyed only on (geometry identity, focus, spotlight toggle) — never on status churn.
const causal = computed(() => {
  if (!props.pathSpotlight || !props.focusedNodeAddr) {
    return { connectedNodeIds: new Set<string>(), connectedEdgeKeys: new Set<string>() }
  }
  return computeCausalSubgraph(layout.value.nodes, props.focusedNodeAddr)
})

const normalizedQuery = computed(() => props.searchQuery.trim().toLowerCase())

function isHot(item: DagLayoutNode): boolean {
  return HOT_STATUSES.has(statusOf(item))
}

function matchesSearch(item: DagLayoutNode): boolean {
  const query = normalizedQuery.value
  if (!query) return true
  return [item.id, item.label, item.kind, item.modulePrefix].some((value) =>
    value.toLowerCase().includes(query)
  )
}

function dimClassOf(item: DagLayoutNode): string {
  if (normalizedQuery.value) {
    // A human gate is a blocking release gate: it must stay at 100% brightness as a live alert even
    // while the operator searches. Deliberately NOT `isHot(item)` — RUNNING/FAILED must stay dimmed.
    if (statusOf(item) === 'WAITING_HUMAN') return 'is-hot-live'
    return matchesSearch(item) ? '' : 'is-dimmed-search'
  }
  if (!props.pathSpotlight || !props.focusedNodeAddr) {
    return ''
  }
  if (causal.value.connectedNodeIds.has(item.id)) {
    return ''
  }
  return isHot(item) ? 'is-hot-live' : 'is-dimmed-spotlight'
}

function edgeDimClass(edge: DagLayoutEdge): string {
  if (!props.pathSpotlight || !props.focusedNodeAddr || normalizedQuery.value) {
    return ''
  }
  return causal.value.connectedEdgeKeys.has(edge.key) ? 'edge-causal' : 'edge-dimmed'
}

function edgeSourceStatus(edge: DagLayoutEdge): NodeStatus {
  return liveNodes.value.get(edge.sourceId)?.status ?? edge.sourceStatus
}

function edgeTargetStatus(edge: DagLayoutEdge): NodeStatus {
  return liveNodes.value.get(edge.targetId)?.status ?? edge.targetStatus
}

/**
 * Every edge is painted by the shared `dagLayout` classifier, so the canvas can never drift from the
 * unit-tested rules. Live node statuses are resolved here and only here.
 */
const edgePaints = computed(() =>
  inferEdgeStates(
    layout.value.edges.map((edge) => ({
      key: edge.key,
      sourceStatus: edgeSourceStatus(edge),
      targetStatus: edgeTargetStatus(edge)
    }))
  )
)

function edgePaintOf(edge: DagLayoutEdge): DagEdgePaint {
  return edgePaints.value.get(edge.key) ?? { state: 'pending', running: false }
}

function isRunningFlowEdge(edge: DagLayoutEdge): boolean {
  return edgePaintOf(edge).running
}

function edgeStateClass(edge: DagLayoutEdge): string {
  return `edge-${edgePaintOf(edge).state}`
}

function edgeMarkerUrl(edge: DagLayoutEdge): string {
  if (edgeDimClass(edge) === 'edge-causal') return 'url(#dag-arrow-focus)'
  switch (edgePaintOf(edge).state) {
    case 'done':
      return 'url(#dag-arrow-done)'
    case 'failed':
      return 'url(#dag-arrow-failed)'
    case 'waiting':
      return 'url(#dag-arrow-waiting)'
    default:
      return 'url(#dag-arrow-pending)'
  }
}

const staticEdges = computed(() => layout.value.edges.filter((edge) => !isRunningFlowEdge(edge)))
const activeEdges = computed(() => layout.value.edges.filter((edge) => isRunningFlowEdge(edge)))

function shortMetaTagOf(item: DagLayoutNode): string {
  if (item.isCompoundGroup) return `${item.groupedNodes?.length ?? 0} 切片`
  const n = liveNode(item)
  if (n?.dynamic_keys?.length) return `${n.dynamic_keys.length} 路扇出`
  if (n?.commit_sha) return n.commit_sha.slice(0, 7)
  return item.modulePrefix || ''
}

interface CardSummary {
  text: string
  tone: 'error' | 'warn' | 'muted'
}

function summaryLineOf(item: DagLayoutNode): CardSummary {
  if (item.isCompoundGroup) {
    return { text: `已收拢 ${item.groupedNodes?.length ?? 0} 个已完成切片`, tone: 'muted' }
  }
  const n = liveNode(item)
  if (n?.error_message) return { text: n.error_message, tone: 'error' }
  const activeStep = n?.after_steps?.find(
    (step) => step.status === 'WAITING_HUMAN' || step.status === 'ARMED' || step.status === 'RUNNING'
  )
  if (activeStep) {
    const label = activeStep.trap_name || activeStep.address || activeStep.kind || 'after'
    return { text: `门禁: ${label} (${activeStep.status})`, tone: 'warn' }
  }
  if (n?.work_branch) {
    return { text: n.work_branch.replace(/^sofa\/work\/[^/]+\//, '⎇ '), tone: 'muted' }
  }
  if (n?.dynamic_keys?.length) {
    const label = n.kind === 'serialized_worker' ? '串行实例' : '并行实例'
    return { text: `${label}: ${n.dynamic_keys.length}`, tone: 'muted' }
  }
  if (item.deps.length > 0) return { text: `← ${item.deps.join(', ')}`, tone: 'muted' }
  return { text: item.modulePrefix || item.id, tone: 'muted' }
}

function measureViewport(): void {
  const el = viewportRef.value
  const width = el && el.clientWidth > 0 ? el.clientWidth : FALLBACK_VIEWPORT_WIDTH
  const height = el && el.clientHeight > 0 ? el.clientHeight : FALLBACK_VIEWPORT_HEIGHT
  viewportWidth.value = width
  viewportHeight.value = height
}

function getViewportSize(): { width: number; height: number } {
  return { width: viewportWidth.value, height: viewportHeight.value }
}

/** Client coordinates → viewport-local coordinates (the world is transformed inside the root). */
function toLocal(clientX: number, clientY: number): { x: number; y: number } {
  const rect = viewportRef.value?.getBoundingClientRect()
  return { x: clientX - (rect?.left ?? 0), y: clientY - (rect?.top ?? 0) }
}

/* ---------------------------------------------------------------------------------------------
 * Camera pipeline
 *
 * Every input writes an absolute target into `pendingCamera`; at most one `requestAnimationFrame`
 * publishes it. Inputs that arrive while a commit is pending merge into the same target, so a
 * burst of N pointermoves performs exactly ONE camera commit and one compositor write per frame.
 * ------------------------------------------------------------------------------------------- */

let pendingCamera: Camera | null = null
let cameraRaf: number | null = null

/** The newest camera the user has asked for, committed or still queued. */
function logicalCamera(): Camera {
  return pendingCamera ?? { panX: panX.value, panY: panY.value, zoom: zoom.value }
}

function queueCamera(target: Camera): void {
  pendingCamera = target
  if (cameraRaf !== null) return
  if (!hasRaf()) {
    flushCamera()
    return
  }
  cameraRaf = window.requestAnimationFrame(flushCamera)
}

function flushCamera(): void {
  cameraRaf = null
  const target = pendingCamera
  if (!target) return
  pendingCamera = null
  commitCamera(target)
}

/**
 * Adopt a still-queued logical camera without committing it. A programmatic ease uses this so the
 * pending (unflushed) user move becomes the ease's start instead of being dropped, and so only the
 * ease's own step publishes a frame — exactly one camera commit for that frame (QC-009).
 */
function takePendingCamera(): Camera | null {
  if (cameraRaf !== null && typeof window !== 'undefined') {
    window.cancelAnimationFrame(cameraRaf)
    cameraRaf = null
  }
  const pending = pendingCamera
  pendingCamera = null
  return pending
}

/** Commit counter exposed for tests (additive testing surface). */
const cameraCommitCount = ref(0)

function commitCamera(target: Camera): void {
  panX.value = target.panX
  panY.value = target.panY
  zoom.value = target.zoom
  cameraCommitCount.value += 1
  publishCamera()
}

/**
 * Camera state is published straight to the DOM instead of through the render function: a
 * pan/zoom frame must never traverse `layout.nodes`/`layout.edges` (O(1) camera path).
 */
function interactsNow(): boolean {
  return isInteracting.value || animatingCamera.value
}

function publishCamera(): void {
  const world = worldRef.value
  if (world) {
    world.style.transform = `translate(${panX.value}px, ${panY.value}px) scale(${zoom.value})`
    world.classList.toggle('lod-far', lodFar.value)
    world.classList.toggle('interacting', interactsNow())
  }
  if (zoomValueRef.value) {
    zoomValueRef.value.textContent = zoomPercent.value
  }
  publishMinimapViewport()
}

function computeMinimapViewport(): { x: number; y: number; w: number; h: number } | null {
  const { width, height } = getViewportSize()
  const worldWidth = Math.max(1, layout.value.worldWidth)
  const worldHeight = Math.max(1, layout.value.worldHeight)
  const currentZoom = zoom.value > 0 ? zoom.value : 1
  // The camera window in world coordinates, intersected with the world rectangle: while the world
  // shows empty margins the visible area is smaller than the viewport.
  const left = -panX.value / currentZoom
  const right = (-panX.value + width) / currentZoom
  const top = -panY.value / currentZoom
  const bottom = (-panY.value + height) / currentZoom
  const x = clamp(left, 0, worldWidth)
  const y = clamp(top, 0, worldHeight)
  const w = clamp(right, 0, worldWidth) - x
  const h = clamp(bottom, 0, worldHeight) - y
  if (w <= 0 || h <= 0) return null
  return { x, y, w, h }
}

function publishMinimapViewport(): void {
  const el = minimapViewportRef.value
  if (!el) return
  const rect = computeMinimapViewport()
  if (!rect) {
    el.style.display = 'none'
    return
  }
  el.style.display = ''
  el.setAttribute('x', String(rect.x))
  el.setAttribute('y', String(rect.y))
  el.setAttribute('width', String(rect.w))
  el.setAttribute('height', String(rect.h))
}

let interactionTimer: ReturnType<typeof setTimeout> | null = null

function markInteracting(): void {
  isInteracting.value = true
  if (interactionTimer !== null) {
    clearTimeout(interactionTimer)
  }
  interactionTimer = setTimeout(() => {
    interactionTimer = null
    isInteracting.value = false
  }, INTERACTION_IDLE_MS)
}

let cameraAnimHandle: number | null = null

function cancelCameraAnimation(): void {
  if (cameraAnimHandle !== null && typeof window !== 'undefined') {
    window.cancelAnimationFrame(cameraAnimHandle)
    cameraAnimHandle = null
  }
  // Manual input demotes the compositor promotion immediately, even mid-ease.
  animatingCamera.value = false
}

function animateCameraTo(targetPanX: number, targetPanY: number, targetZoom: number): void {
  cancelCameraAnimation()
  // The ease is the frame publisher for its own frames: adopt any queued user move as its start so
  // the pending camera is not lost and no second commit lands in the same frame (QC-009).
  const adopted = takePendingCamera()
  const startPanX = adopted ? adopted.panX : panX.value
  const startPanY = adopted ? adopted.panY : panY.value
  const startZoom = adopted ? adopted.zoom : zoom.value
  const startedAt = now()
  // `animatingCamera` alone owns the promotion while the ease runs, so cancelling it demotes
  // immediately instead of waiting out the pointer idle timer (QC-008).
  animatingCamera.value = true
  const step = (): void => {
    // Use the same clock that produced `startedAt`; rAF timestamps are not guaranteed to share
    // its epoch (jsdom in particular), which would stall the ease.
    const elapsed = Math.max(0, now() - startedAt)
    const progress = Math.min(1, elapsed / CAMERA_ANIM_MS)
    const eased = 1 - Math.pow(1 - progress, 3)
    const done = progress >= 1
    commitCamera({
      panX: done ? targetPanX : startPanX + (targetPanX - startPanX) * eased,
      panY: done ? targetPanY : startPanY + (targetPanY - startPanY) * eased,
      zoom: done ? targetZoom : startZoom + (targetZoom - startZoom) * eased
    })
    if (!done) {
      cameraAnimHandle = window.requestAnimationFrame(step)
      return
    }
    cameraAnimHandle = null
    animatingCamera.value = false
  }
  cameraAnimHandle = window.requestAnimationFrame(step)
}

/* ---------------------------------------------------------------------------------------------
 * Wheel zoom
 * ------------------------------------------------------------------------------------------- */

const wheelAccum = { active: false, deltaY: 0, x: 0, y: 0 }
let wheelRaf: number | null = null

function onWheel(event: WheelEvent): void {
  const target = event.target as Element | null
  const inScroller =
    !!target && typeof target.closest === 'function' && target.closest('.custom-scroll') !== null
  if (inScroller && !event.ctrlKey && !event.metaKey) {
    return
  }
  event.preventDefault()
  cancelCameraAnimation()
  const local = toLocal(event.clientX, event.clientY)
  wheelAccum.active = true
  wheelAccum.deltaY += event.deltaY
  wheelAccum.x = local.x
  wheelAccum.y = local.y
  if (wheelRaf !== null) return
  if (!hasRaf()) {
    flushWheel()
    return
  }
  wheelRaf = window.requestAnimationFrame(flushWheel)
}

function flushWheel(): void {
  wheelRaf = null
  if (!wheelAccum.active) return
  wheelAccum.active = false
  const deltaY = wheelAccum.deltaY
  const x = wheelAccum.x
  const y = wheelAccum.y
  wheelAccum.deltaY = 0
  if (!deltaY) return
  const base = logicalCamera()
  const nextZoom = clamp(
    base.zoom * Math.exp(-deltaY * WHEEL_ZOOM_STEP),
    MIN_ZOOM,
    MAX_ZOOM
  )
  // Keep the world point under the cursor pinned.
  const worldX = (x - base.panX) / base.zoom
  const worldY = (y - base.panY) / base.zoom
  queueCamera({
    panX: x - worldX * nextZoom,
    panY: y - worldY * nextZoom,
    zoom: nextZoom
  })
  markInteracting()
}

/* ---------------------------------------------------------------------------------------------
 * Pointer gestures
 * ------------------------------------------------------------------------------------------- */

const activePointers = new Map<number, { x: number; y: number }>()
let panAnchor:
  | {
      pointerId: number
      startX: number
      startY: number
      basePanX: number
      basePanY: number
      baseZoom: number
    }
  | null = null
let pinchAnchor:
  | { startDist: number; startZoom: number; worldX: number; worldY: number }
  | null = null
let dragMoved = false

function shouldIgnorePan(target: EventTarget | null): boolean {
  const el = target as Element | null
  if (!el || typeof el.closest !== 'function') return true
  return el.closest(PAN_GUARD_SELECTOR) !== null
}

function beginPinch(): void {
  const points = [...activePointers.values()]
  if (points.length < 2) {
    pinchAnchor = null
    return
  }
  const [a, b] = points
  const startDist = Math.hypot(a.x - b.x, a.y - b.y)
  if (startDist <= 0) {
    pinchAnchor = null
    return
  }
  // Midpoint is converted to viewport-local space, otherwise an inset viewport shifts the anchor.
  const mid = toLocal((a.x + b.x) / 2, (a.y + b.y) / 2)
  const base = logicalCamera()
  pinchAnchor = {
    startDist,
    startZoom: base.zoom,
    worldX: (mid.x - base.panX) / base.zoom,
    worldY: (mid.y - base.panY) / base.zoom
  }
  panAnchor = null
}

function onViewportPointerDown(event: PointerEvent): void {
  if (event.button > 0) return
  if (shouldIgnorePan(event.target)) return
  cancelCameraAnimation()
  dragMoved = false
  activePointers.set(event.pointerId, { x: event.clientX, y: event.clientY })
  if (activePointers.size === 1) {
    pinchAnchor = null
    const base = logicalCamera()
    panAnchor = {
      pointerId: event.pointerId,
      startX: event.clientX,
      startY: event.clientY,
      basePanX: base.panX,
      basePanY: base.panY,
      baseZoom: base.zoom
    }
    markInteracting()
  } else if (activePointers.size === 2) {
    // A two-finger gesture is never a tap.
    dragMoved = true
    beginPinch()
    markInteracting()
  }
  event.preventDefault()
}

function onWindowPointerMove(event: PointerEvent): void {
  if (minimapDragPointerId !== null && event.pointerId === minimapDragPointerId) {
    moveMinimapPanel(event)
    return
  }
  if (minimapNavPointerId !== null && event.pointerId === minimapNavPointerId) {
    navigateFromMinimap(event.clientX, event.clientY)
    return
  }
  const tracked = activePointers.get(event.pointerId)
  if (!tracked) return
  tracked.x = event.clientX
  tracked.y = event.clientY

  if (activePointers.size >= 2 && pinchAnchor) {
    const points = [...activePointers.values()]
    const [a, b] = points
    const dist = Math.hypot(a.x - b.x, a.y - b.y)
    const mid = toLocal((a.x + b.x) / 2, (a.y + b.y) / 2)
    const nextZoom = clamp(
      pinchAnchor.startZoom * (dist / pinchAnchor.startDist),
      MIN_ZOOM,
      MAX_ZOOM
    )
    queueCamera({
      panX: mid.x - pinchAnchor.worldX * nextZoom,
      panY: mid.y - pinchAnchor.worldY * nextZoom,
      zoom: nextZoom
    })
    markInteracting()
    return
  }

  if (panAnchor && panAnchor.pointerId === event.pointerId) {
    const dx = event.clientX - panAnchor.startX
    const dy = event.clientY - panAnchor.startY
    // Latch: once the gesture leaves the tap slop it can never be promoted back to a tap.
    if (Math.hypot(dx, dy) >= TAP_SLOP_PX) {
      dragMoved = true
    }
    queueCamera({
      panX: panAnchor.basePanX + dx,
      panY: panAnchor.basePanY + dy,
      zoom: panAnchor.baseZoom
    })
    markInteracting()
  }
}

function onWindowPointerUp(event: PointerEvent): void {
  if (minimapDragPointerId !== null && event.pointerId === minimapDragPointerId) {
    endMinimapDrag()
    return
  }
  if (minimapNavPointerId !== null && event.pointerId === minimapNavPointerId) {
    minimapNavPointerId = null
    return
  }
  if (!activePointers.has(event.pointerId)) return
  activePointers.delete(event.pointerId)
  if (activePointers.size === 0) {
    panAnchor = null
    pinchAnchor = null
    return
  }
  if (activePointers.size === 1) {
    // Rebase the remaining finger on the newest logical camera (including any pinch move that is
    // still queued), so the handoff cannot drop a delta or jump.
    const [pointerId, point] = [...activePointers.entries()][0]
    const base = logicalCamera()
    pinchAnchor = null
    panAnchor = {
      pointerId,
      startX: point.x,
      startY: point.y,
      basePanX: base.panX,
      basePanY: base.panY,
      baseZoom: base.zoom
    }
  }
}

function onCardClick(item: DagLayoutNode): void {
  if (dragMoved) {
    dragMoved = false
    return
  }
  if (item.isCompoundGroup) return
  emit('focus-node', item.id)
  if (!isExpanded(item.id)) {
    emit('toggle-expand', item.id)
  }
}

function onToggleExpand(item: DagLayoutNode): void {
  if (item.isCompoundGroup) return
  emit('toggle-expand', item.id)
}

/* ---------------------------------------------------------------------------------------------
 * Programmatic camera
 * ------------------------------------------------------------------------------------------- */

function focusNode(nodeAddr: string, animate = true): void {
  const box = layout.value.boxes.get(nodeAddr)
  if (!box) return
  const { width, height } = getViewportSize()
  const targetZoom = Math.max(zoom.value, FOCUS_MIN_ZOOM)
  const targetPanX = width / 2 - (box.x + box.w / 2) * targetZoom
  const targetPanY = height / 2 - (box.y + box.h / 2) * targetZoom
  if (!animate || !hasRaf()) {
    cancelCameraAnimation()
    commitCamera({ panX: targetPanX, panY: targetPanY, zoom: targetZoom })
    markInteracting()
    return
  }
  animateCameraTo(targetPanX, targetPanY, targetZoom)
}

function fitGraph(animate = true): void {
  const { width, height } = getViewportSize()
  const worldWidth = Math.max(1, layout.value.worldWidth)
  const worldHeight = Math.max(1, layout.value.worldHeight)
  const scaleX = (width - FIT_PADDING * 2) / worldWidth
  const scaleY = (height - FIT_PADDING * 2) / worldHeight
  const targetZoom = clamp(Math.min(scaleX, scaleY), MIN_ZOOM, MAX_ZOOM)
  const targetPanX = width / 2 - (worldWidth / 2) * targetZoom
  const targetPanY = height / 2 - (worldHeight / 2) * targetZoom
  if (!animate || !hasRaf()) {
    cancelCameraAnimation()
    commitCamera({ panX: targetPanX, panY: targetPanY, zoom: targetZoom })
    markInteracting()
    return
  }
  animateCameraTo(targetPanX, targetPanY, targetZoom)
}

function zoomBy(factor: number): void {
  cancelCameraAnimation()
  const { width, height } = getViewportSize()
  const base = logicalCamera()
  const nextZoom = clamp(base.zoom * factor, MIN_ZOOM, MAX_ZOOM)
  const worldX = (width / 2 - base.panX) / base.zoom
  const worldY = (height / 2 - base.panY) / base.zoom
  queueCamera({
    panX: width / 2 - worldX * nextZoom,
    panY: height / 2 - worldY * nextZoom,
    zoom: nextZoom
  })
  markInteracting()
}

function resetZoom(): void {
  cancelCameraAnimation()
  const { width, height } = getViewportSize()
  const base = logicalCamera()
  const worldX = (width / 2 - base.panX) / base.zoom
  const worldY = (height / 2 - base.panY) / base.zoom
  queueCamera({ panX: width / 2 - worldX, panY: height / 2 - worldY, zoom: 1 })
  markInteracting()
}

/* ---------------------------------------------------------------------------------------------
 * Minimap
 * ------------------------------------------------------------------------------------------- */

const minimapCollapsed = ref(
  typeof window !== 'undefined' && window.innerWidth < MOBILE_MINIMAP_BREAKPOINT
)
const minimapLeft = ref<number | null>(null)
const minimapTop = ref<number | null>(null)
const minimapDragging = ref(false)
let minimapDragPointerId: number | null = null
let minimapDragOrigin:
  | { pointerX: number; pointerY: number; left: number; top: number }
  | null = null
let minimapNavPointerId: number | null = null

/** Collapsing removes the thumbnail, so the docked panel is shorter by exactly that height. */
function panelHeight(): number {
  return minimapCollapsed.value ? MINIMAP_HEADER_H : MINIMAP_PANEL_H
}

function panelPosition(): { left: number; top: number } {
  const { width, height } = getViewportSize()
  if (minimapLeft.value === null || minimapTop.value === null) {
    return {
      left: width - MINIMAP_W - MINIMAP_DOCK_GAP,
      top: height - panelHeight() - MINIMAP_DOCK_GAP
    }
  }
  return { left: minimapLeft.value, top: minimapTop.value }
}

function clampPanel(left: number, top: number): { left: number; top: number } {
  const { width, height } = getViewportSize()
  const maxLeft = Math.max(MINIMAP_EDGE_PAD, width - MINIMAP_W - MINIMAP_EDGE_PAD)
  const maxTop = Math.max(MINIMAP_EDGE_PAD, height - panelHeight() - MINIMAP_EDGE_PAD)
  return {
    left: clamp(left, MINIMAP_EDGE_PAD, maxLeft),
    top: clamp(top, MINIMAP_EDGE_PAD, maxTop)
  }
}

/** Keep an already-positioned panel inside the (possibly shrunken) viewport. */
function reclampPanel(): void {
  if (minimapLeft.value === null || minimapTop.value === null) return
  const next = clampPanel(minimapLeft.value, minimapTop.value)
  if (next.left !== minimapLeft.value || next.top !== minimapTop.value) {
    minimapLeft.value = next.left
    minimapTop.value = next.top
  }
}

const minimapStyle = computed<Record<string, string>>(() => {
  const style: Record<string, string> = { width: `${MINIMAP_W}px` }
  if (minimapLeft.value === null || minimapTop.value === null) {
    const { width, height } = getViewportSize()
    style.left = `${width - MINIMAP_W - MINIMAP_DOCK_GAP}px`
    style.top = `${height - panelHeight() - MINIMAP_DOCK_GAP}px`
    return style
  }
  style.left = `${minimapLeft.value}px`
  style.top = `${minimapTop.value}px`
  return style
})

function onMinimapHandleDown(event: PointerEvent): void {
  event.stopPropagation()
  event.preventDefault()
  cancelCameraAnimation()
  const start = panelPosition()
  minimapDragPointerId = event.pointerId
  minimapDragOrigin = {
    pointerX: event.clientX,
    pointerY: event.clientY,
    left: start.left,
    top: start.top
  }
  minimapDragging.value = true
}

function moveMinimapPanel(event: PointerEvent): void {
  if (!minimapDragOrigin) return
  event.preventDefault()
  const next = clampPanel(
    minimapDragOrigin.left + (event.clientX - minimapDragOrigin.pointerX),
    minimapDragOrigin.top + (event.clientY - minimapDragOrigin.pointerY)
  )
  minimapLeft.value = next.left
  minimapTop.value = next.top
}

function endMinimapDrag(): void {
  minimapDragPointerId = null
  minimapDragOrigin = null
  minimapDragging.value = false
}

function minimapRect(): { left: number; top: number; width: number; height: number } {
  const rect = minimapRef.value?.getBoundingClientRect()
  if (!rect || rect.width <= 0 || rect.height <= 0) {
    return { left: 0, top: 0, width: MINIMAP_W, height: MINIMAP_H }
  }
  return { left: rect.left, top: rect.top, width: rect.width, height: rect.height }
}

function navigateFromMinimap(clientX: number, clientY: number): void {
  const rect = minimapRect()
  const { width, height } = getViewportSize()
  const worldWidth = Math.max(1, layout.value.worldWidth)
  const worldHeight = Math.max(1, layout.value.worldHeight)
  const ratioX = clamp((clientX - rect.left) / rect.width, 0, 1)
  const ratioY = clamp((clientY - rect.top) / rect.height, 0, 1)
  const worldX = ratioX * worldWidth
  const worldY = ratioY * worldHeight
  const base = logicalCamera()
  queueCamera({
    panX: width / 2 - worldX * base.zoom,
    panY: height / 2 - worldY * base.zoom,
    zoom: base.zoom
  })
}

function onMinimapPointerDown(event: PointerEvent): void {
  event.stopPropagation()
  event.preventDefault()
  cancelCameraAnimation()
  minimapNavPointerId = event.pointerId
  navigateFromMinimap(event.clientX, event.clientY)
  markInteracting()
}

function minimapColor(item: DagLayoutNode): string {
  return MINIMAP_COLORS[statusOf(item)] ?? MINIMAP_COLORS.PENDING
}

function syncPageVisibility(): void {
  pageHidden.value = typeof document !== 'undefined' && document.visibilityState === 'hidden'
}

/* ---------------------------------------------------------------------------------------------
 * Lifecycle
 * ------------------------------------------------------------------------------------------- */

function onViewportResize(): void {
  measureViewport()
  reclampPanel()
  publishMinimapViewport()
}

let resizeObserver: ResizeObserver | null = null

// Camera state is intentionally NOT read by the render function (see `publishCamera`); these
// watchers keep the imperative projection in sync without touching the graph layer.
watch([panX, panY, zoom, isInteracting, animatingCamera, lodFar], publishCamera)
watch(layout, () => publishCamera())
watch(minimapCollapsed, () => {
  reclampPanel()
  nextTick(publishCamera)
})
onUpdated(publishCamera)

onMounted(() => {
  measureViewport()
  viewportRef.value?.addEventListener('wheel', onWheel, { passive: false })
  window.addEventListener('pointermove', onWindowPointerMove as EventListener, {
    passive: false
  })
  window.addEventListener('pointerup', onWindowPointerUp as EventListener)
  window.addEventListener('pointercancel', onWindowPointerUp as EventListener)
  window.addEventListener('resize', onViewportResize)
  if (typeof ResizeObserver !== 'undefined') {
    resizeObserver = new ResizeObserver(onViewportResize)
    if (viewportRef.value) resizeObserver.observe(viewportRef.value)
  }
  document.addEventListener('visibilitychange', syncPageVisibility)
  syncPageVisibility()
  publishCamera()
})

onBeforeUnmount(() => {
  viewportRef.value?.removeEventListener('wheel', onWheel)
  window.removeEventListener('pointermove', onWindowPointerMove as EventListener)
  window.removeEventListener('pointerup', onWindowPointerUp as EventListener)
  window.removeEventListener('pointercancel', onWindowPointerUp as EventListener)
  window.removeEventListener('resize', onViewportResize)
  resizeObserver?.disconnect()
  resizeObserver = null
  document.removeEventListener('visibilitychange', syncPageVisibility)
  cancelCameraAnimation()
  if (cameraRaf !== null && typeof window !== 'undefined') {
    window.cancelAnimationFrame(cameraRaf)
    cameraRaf = null
  }
  if (wheelRaf !== null && typeof window !== 'undefined') {
    window.cancelAnimationFrame(wheelRaf)
    wheelRaf = null
  }
  pendingCamera = null
  if (interactionTimer !== null) {
    clearTimeout(interactionTimer)
    interactionTimer = null
  }
  activePointers.clear()
  panAnchor = null
  pinchAnchor = null
  endMinimapDrag()
  minimapNavPointerId = null
})

defineExpose({ focusNode, fitGraph, panX, panY, zoom, cameraCommitCount })
</script>

<template>
  <div
    ref="viewportRef"
    class="dag-viewport"
    :class="{ 'is-page-hidden': pageHidden }"
    @pointerdown="onViewportPointerDown"
  >
    <div ref="worldRef" class="dag-world">
      <svg
        class="dag-edges-static"
        :width="layout.worldWidth"
        :height="layout.worldHeight"
        :viewBox="`0 0 ${layout.worldWidth} ${layout.worldHeight}`"
        aria-hidden="true"
      >
        <defs>
          <!-- Arrowheads are polygons on purpose: QC-001 counts `.dag-edges-static path`. -->
          <marker
            id="dag-arrow-done"
            viewBox="0 0 10 10"
            refX="8"
            refY="5"
            markerWidth="6"
            markerHeight="6"
            orient="auto"
          >
            <polygon points="1,1.5 8.5,5 1,8.5" fill="#10b981" fill-opacity="0.85" />
          </marker>
          <marker
            id="dag-arrow-focus"
            viewBox="0 0 10 10"
            refX="8"
            refY="5"
            markerWidth="6.5"
            markerHeight="6.5"
            orient="auto"
          >
            <polygon points="1,1.5 8.5,5 1,8.5" fill="#facc15" />
          </marker>
          <marker
            id="dag-arrow-failed"
            viewBox="0 0 10 10"
            refX="8"
            refY="5"
            markerWidth="6"
            markerHeight="6"
            orient="auto"
          >
            <polygon points="1,1.5 8.5,5 1,8.5" fill="#f43f5e" />
          </marker>
          <marker
            id="dag-arrow-waiting"
            viewBox="0 0 10 10"
            refX="8"
            refY="5"
            markerWidth="6"
            markerHeight="6"
            orient="auto"
          >
            <polygon points="1,1.5 8.5,5 1,8.5" fill="#f59e0b" />
          </marker>
          <marker
            id="dag-arrow-pending"
            viewBox="0 0 10 10"
            refX="8"
            refY="5"
            markerWidth="6"
            markerHeight="6"
            orient="auto"
          >
            <polygon points="1,1.5 8.5,5 1,8.5" fill="#64748b" />
          </marker>
        </defs>
        <path
          v-for="edge in staticEdges"
          :key="edge.key"
          v-memo="[edge.key, edge.path, geometryVersion, edgeStateClass(edge), edgeDimClass(edge)]"
          class="dag-edge"
          :class="[edgeStateClass(edge), edgeDimClass(edge)]"
          :marker-end="edgeMarkerUrl(edge)"
          :d="edge.path"
        />
      </svg>
      <svg
        class="dag-edges-active"
        :width="layout.worldWidth"
        :height="layout.worldHeight"
        :viewBox="`0 0 ${layout.worldWidth} ${layout.worldHeight}`"
        aria-hidden="true"
      >
        <defs>
          <marker
            id="dag-arrow-running"
            viewBox="0 0 10 10"
            refX="8"
            refY="5"
            markerWidth="6.5"
            markerHeight="6.5"
            orient="auto"
          >
            <polygon points="1,1.5 8.5,5 1,8.5" fill="#38bdf8" />
          </marker>
        </defs>
        <path
          v-for="edge in activeEdges"
          :key="edge.key"
          v-memo="[edge.key, edge.path, geometryVersion, edgeDimClass(edge)]"
          class="dag-edge edge-running-flow"
          :class="edgeDimClass(edge)"
          marker-end="url(#dag-arrow-running)"
          :d="edge.path"
        />
      </svg>

      <div
        v-for="item in layout.nodes"
        :key="item.id"
        v-memo="[
          geometryVersion,
          item.id,
          item.x,
          item.y,
          item.w,
          item.h,
          statusOf(item),
          epochOf(item),
          liveNode(item),
          isExpanded(item.id),
          item.id === focusedNodeAddr,
          dimClassOf(item),
          expandedRevisionOf(item.id)
        ]"
        class="dag-node-card"
        :class="[
          dimClassOf(item),
          `card-status-${statusOf(item)}`,
          {
            'is-focused': item.id === focusedNodeAddr,
            'is-expanded': isExpanded(item.id),
            'is-compound': item.isCompoundGroup,
            'node-running-glow': statusOf(item) === 'RUNNING'
          }
        ]"
        :data-node-addr="item.id"
        data-testid="dag-node-card"
        :style="{
          left: `${item.x}px`,
          top: `${item.y}px`,
          width: `${item.w}px`,
          height: `${item.h}px`
        }"
        @click="onCardClick(item)"
      >
        <div class="dag-card-head">
          <span class="dag-card-badges">
            <span class="status-dot" :class="`dot-${statusOf(item)}`" />
            <span class="card-pill kind-badge mono">{{ item.kind }}</span>
            <span class="card-pill epoch-badge mono">e{{ epochOf(item) }}</span>
            <span v-if="item.modulePrefix" class="card-pill mod-badge mono">{{
              item.modulePrefix
            }}</span>
            <button
              v-if="provenanceOf(item)?.reusedFrom"
              type="button"
              class="card-pill provenance-pill reused"
              data-testid="dag-node-reused"
              :title="`source run ${provenanceOf(item)!.reusedFrom!.source_run_id}`"
              @click.stop="
                emit('open-reused-node', {
                  runId: provenanceOf(item)!.reusedFrom!.source_run_id,
                  nodeAddr: item.id
                })
              "
            >
              Reused
            </button>
            <span
              v-if="provenanceOf(item)?.overridden"
              class="card-pill provenance-pill overridden"
              data-testid="dag-node-overridden"
            >
              Overridden
            </span>
          </span>
          <span class="dag-card-actions">
            <button
              v-if="item.isCompoundGroup"
              type="button"
              class="dag-card-action"
              data-testid="dag-compound-expand"
              @click.stop="emit('toggle-unfold-groups')"
            >
              展开 {{ item.groupedNodes?.length ?? 0 }} 节点
            </button>
            <template v-else>
              <button
                type="button"
                class="dag-card-action"
                data-testid="dag-node-share"
                @click.stop="emit('share-node-url', item.id)"
              >
                #URL
              </button>
              <button
                type="button"
                class="dag-card-action"
                data-testid="dag-node-expand-toggle"
                @click.stop="onToggleExpand(item)"
              >
                {{ isExpanded(item.id) ? '收起 ▲' : '展开 ▼' }}
              </button>
            </template>
          </span>
        </div>
        <div class="dag-card-title-row">
          <div class="node-title mono" :title="item.id">{{ item.label }}</div>
          <span v-if="shortMetaTagOf(item)" class="node-meta-tag mono">{{
            shortMetaTagOf(item)
          }}</span>
        </div>
        <div class="dag-card-foot">
          <span
            class="node-sub mono"
            :class="`tone-${summaryLineOf(item).tone}`"
            :title="summaryLineOf(item).text"
            data-testid="dag-node-summary"
          >
            {{ summaryLineOf(item).text }}
          </span>
          <span class="status-badge mono" :class="`status-${statusOf(item)}`">{{
            statusOf(item)
          }}</span>
        </div>
        <div
          v-if="!item.isCompoundGroup && item.node && isExpanded(item.id)"
          class="dag-card-expanded-body"
          data-stop-pan="1"
          @click.stop
        >
          <slot name="expanded" :node="liveNode(item)" />
        </div>
      </div>
    </div>

    <div v-if="layout.nodes.length === 0" class="dag-empty muted">No DAG nodes reported yet.</div>

    <div class="dag-zoom-bar" @pointerdown.stop>
      <button
        type="button"
        class="dag-zoom-btn"
        data-testid="dag-zoom-out"
        @click.stop="zoomBy(1 / ZOOM_BUTTON_FACTOR)"
      >
        -
      </button>
      <span ref="zoomValueRef" class="dag-zoom-value mono" data-testid="dag-zoom-value"></span>
      <button
        type="button"
        class="dag-zoom-btn"
        data-testid="dag-zoom-in"
        @click.stop="zoomBy(ZOOM_BUTTON_FACTOR)"
      >
        +
      </button>
      <button
        type="button"
        class="dag-zoom-btn dag-zoom-wide"
        data-testid="dag-zoom-fit"
        @click.stop="fitGraph()"
      >
        全图鸟瞰
      </button>
      <button
        type="button"
        class="dag-zoom-btn"
        data-testid="dag-zoom-reset"
        @click.stop="resetZoom"
      >
        1:1
      </button>
    </div>

    <div
      class="dag-minimap-panel"
      :class="{ 'is-collapsed': minimapCollapsed }"
      :style="minimapStyle"
      @pointerdown.stop
    >
      <div
        class="dag-minimap-header"
        data-testid="dag-minimap-drag-handle"
        @pointerdown="onMinimapHandleDown"
      >
        <span class="dag-minimap-title mono">全景鹰眼 · {{ layout.nodes.length }} 节点</span>
        <button
          type="button"
          class="dag-minimap-toggle"
          data-testid="dag-minimap-toggle"
          @pointerdown.stop
          @click.stop="minimapCollapsed = !minimapCollapsed"
        >
          {{ minimapCollapsed ? '▸' : '▾' }}
        </button>
      </div>
      <svg
        v-if="!minimapCollapsed"
        ref="minimapRef"
        class="dag-minimap-svg"
        data-testid="dag-minimap"
        :viewBox="`0 0 ${layout.worldWidth} ${layout.worldHeight}`"
        preserveAspectRatio="none"
        @pointerdown="onMinimapPointerDown"
      >
        <rect
          v-for="box in layout.nodes"
          :key="box.id"
          v-memo="[
            geometryVersion,
            box.id,
            box.x,
            box.y,
            box.w,
            box.h,
            statusOf(box),
            dimClassOf(box)
          ]"
          :x="box.x"
          :y="box.y"
          :width="box.w"
          :height="box.h"
          :fill="minimapColor(box)"
          rx="2"
        />
        <rect ref="minimapViewportRef" class="dag-minimap-viewport-rect" />
      </svg>
    </div>
  </div>
</template>

<style scoped>
.dag-viewport {
  position: relative;
  width: 100%;
  height: 100%;
  overflow: hidden;
  background: #0b1220;
  touch-action: none;
  user-select: none;
}

.dag-world {
  position: absolute;
  top: 0;
  left: 0;
  transform-origin: 0 0;
}

/* The world layer can span tens of thousands of device pixels: only promote it while the user is
   actively panning/zooming, never permanently. */
.dag-world.interacting {
  will-change: transform;
}

.dag-edges-static,
.dag-edges-active {
  position: absolute;
  top: 0;
  left: 0;
  overflow: visible;
  pointer-events: none;
}

.dag-edge {
  fill: none;
  stroke: #475569;
  stroke-width: 1.75;
}

/* Finished edge: emerald solid. */
.dag-edge.edge-done {
  stroke: #10b981;
  stroke-width: 2;
  stroke-dasharray: none;
  stroke-opacity: 0.88;
}

/* Queued / not started: slate dashes. */
.dag-edge.edge-pending {
  stroke: #475569;
  stroke-dasharray: 6 5;
  stroke-opacity: 0.78;
}

/* Waiting on a human or a timer: amber dashes. */
.dag-edge.edge-waiting {
  stroke: #f59e0b;
  stroke-width: 1.9;
  stroke-dasharray: 6 5;
  stroke-opacity: 0.88;
}

/* Failed / fallback: rose dashes. */
.dag-edge.edge-failed {
  stroke: #f43f5e;
  stroke-width: 1.9;
  stroke-dasharray: 6 5;
  stroke-opacity: 0.9;
}

/* Live inflow into a running node: cyan flow, 8 + 6 = 14 with a 28 offset is a seamless loop. */
.edge-running-flow {
  stroke: #38bdf8;
  stroke-width: 2.4;
  stroke-dasharray: 8 6;
  stroke-opacity: 0.95;
  animation: dag-edge-flow 750ms linear infinite;
}

.dag-edge.edge-causal {
  stroke: #facc15;
  stroke-width: 2.6;
  stroke-opacity: 0.98;
}

.dag-edge.edge-dimmed {
  stroke-opacity: 0.18;
}

@keyframes dag-edge-flow {
  from {
    stroke-dashoffset: 28;
  }
  to {
    stroke-dashoffset: 0;
  }
}

.dag-node-card {
  position: absolute;
  box-sizing: border-box;
  display: flex;
  flex-direction: column;
  gap: 0.22rem;
  padding: 0.5rem 0.65rem;
  border: 1.5px solid #263449;
  border-radius: 10px;
  background: #0f172a;
  overflow: hidden;
  cursor: pointer;
  transition:
    opacity 120ms linear,
    border-color 140ms linear,
    background 140ms linear;
}

.card-status-RUNNING {
  border-color: #38bdf8;
  background: #0d1829;
}

.card-status-WAITING_HUMAN,
.card-status-ARMED {
  border-color: rgba(251, 191, 36, 0.9);
  background: #19150d;
  box-shadow: 0 0 18px rgba(245, 158, 11, 0.22);
}

.card-status-FAILED,
.card-status-FALLBACK_TRIGGERED {
  border-color: rgba(244, 63, 94, 0.9);
  background: #1c0f14;
  box-shadow: 0 0 18px rgba(244, 63, 94, 0.24);
}

.card-status-QUEUED_SLOT {
  border-color: rgba(192, 132, 252, 0.8);
  background: #141024;
}

.card-status-SUCCEEDED {
  border-color: rgba(16, 185, 129, 0.48);
  background: #0c1622;
}

.card-status-PENDING,
.card-status-PAUSED {
  border-color: rgba(51, 65, 85, 0.85);
  background: #0b111d;
}

.dag-node-card:hover {
  border-color: #3b82f6;
}

.dag-node-card.is-focused {
  border-color: #fbbf24;
  box-shadow: 0 0 0 2px rgba(251, 191, 36, 0.55);
}

.dag-node-card.is-compound {
  border-style: dashed;
  background: #101c30;
}

.is-dimmed-spotlight {
  opacity: 0.35;
}

.is-dimmed-search {
  opacity: 0.2;
}

.is-hot-live {
  opacity: 1;
}

.dag-card-head {
  display: flex;
  flex-wrap: nowrap;
  align-items: center;
  justify-content: space-between;
  gap: 0.25rem;
  flex-shrink: 0;
  min-width: 0;
}

.dag-card-badges {
  display: flex;
  align-items: center;
  gap: 0.25rem;
  min-width: 0;
  overflow: hidden;
}

.card-pill {
  font-size: 0.64rem;
  padding: 0.05rem 0.35rem;
  border-radius: 4px;
  background: #090e1a;
  border: 1px solid #263449;
  white-space: nowrap;
}

.provenance-pill.reused {
  border-color: var(--purple);
  color: var(--purple);
}

.provenance-pill.overridden {
  border-color: var(--accent);
  color: var(--accent);
}

.status-dot {
  flex: 0 0 auto;
  width: 7px;
  height: 7px;
  border-radius: 999px;
  background: #64748b;
}

.dot-RUNNING {
  background: #38bdf8;
}

.dot-WAITING_HUMAN,
.dot-ARMED {
  background: #f59e0b;
}

.dot-FAILED,
.dot-FALLBACK_TRIGGERED {
  background: #f43f5e;
}

.dot-SUCCEEDED {
  background: #10b981;
}

.dot-QUEUED_SLOT {
  background: #c084fc;
}

.dag-card-title-row,
.dag-card-foot {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 0.35rem;
  flex-shrink: 0;
  min-width: 0;
}

.row {
  display: flex;
  align-items: center;
}

.dag-card-actions {
  display: flex;
  flex-shrink: 0;
  gap: 0.25rem;
  margin-left: auto;
}

.dag-card-action {
  font-size: 0.7rem;
  padding: 0.1rem 0.4rem;
  border-radius: 6px;
  background: #16233a;
  color: #cbd5f5;
  border: 1px solid #263449;
  cursor: pointer;
}

.dag-card-action:hover {
  border-color: #3b82f6;
}

.node-title {
  font-weight: 600;
  font-size: 0.86rem;
  min-width: 0;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.node-meta-tag {
  flex: 0 0 auto;
  font-size: 0.64rem;
  opacity: 0.7;
  white-space: nowrap;
}

.node-sub {
  font-size: 0.7rem;
  min-width: 0;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  opacity: 0.78;
}

.tone-error {
  color: #fda4af;
  opacity: 1;
}

.tone-warn {
  color: #fde68a;
  opacity: 1;
}

.status-badge {
  text-transform: uppercase;
  letter-spacing: 0.03em;
}

.status-RUNNING {
  color: #22d3ee;
}

.status-WAITING_HUMAN,
.status-ARMED {
  color: #f59e0b;
}

.status-FAILED,
.status-FALLBACK_TRIGGERED {
  color: #f87171;
}

.status-SUCCEEDED {
  color: #34d399;
}

.status-QUEUED_SLOT {
  color: #818cf8;
}

.status-PAUSED {
  color: #94a3b8;
}

.mod-badge {
  color: #7dd3fc;
}

.node-running-glow::after {
  content: '';
  position: absolute;
  inset: 0;
  border-radius: inherit;
  box-shadow:
    0 0 0 2px rgba(34, 211, 238, 0.55),
    0 0 22px rgba(34, 211, 238, 0.32);
  opacity: 0.3;
  pointer-events: none;
  will-change: opacity;
  animation: dag-node-breathe 2400ms ease-in-out infinite;
}

@keyframes dag-node-breathe {
  0%,
  100% {
    opacity: 0.22;
  }
  50% {
    opacity: 0.9;
  }
}

.dag-card-expanded-body {
  display: flex;
  flex-direction: column;
  flex: 1 1 auto;
  min-height: 0;
  overflow: hidden;
  border-top: 1px solid #263449;
  padding-top: 0.35rem;
  margin-top: 0.15rem;
  user-select: text;
  cursor: default;
}

/* Slotted scroller: only vertical scrolling inside an expanded card, never canvas zoom. */
:deep(.custom-scroll) {
  max-height: 100%;
  overflow-y: auto;
  overflow-x: hidden;
  touch-action: pan-y;
}

.lod-far .node-sub,
.lod-far .node-deps,
.lod-far .node-meta-tag,
.lod-far .dag-card-actions,
.lod-far .dag-card-expanded-body {
  display: none;
}

.lod-far .node-title {
  font-size: 1.05rem;
  font-weight: 700;
}

.lod-far .edge-running-flow,
.lod-far .node-running-glow::after,
.dag-viewport.is-page-hidden .edge-running-flow,
.dag-viewport.is-page-hidden .node-running-glow::after {
  animation-play-state: paused;
}

@media (prefers-reduced-motion: reduce) {
  .edge-running-flow,
  .node-running-glow::after {
    animation: none;
  }
}

.dag-empty {
  position: absolute;
  top: 1rem;
  left: 1rem;
  pointer-events: none;
}

.dag-zoom-bar {
  position: absolute;
  left: 16px;
  bottom: 16px;
  z-index: 4;
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 4px 8px;
  border: 1px solid #263449;
  border-radius: 10px;
  background: rgba(15, 23, 42, 0.88);
  touch-action: none;
}

.dag-zoom-btn {
  min-width: 30px;
  min-height: 28px;
  padding: 0 8px;
  border: 1px solid #263449;
  border-radius: 8px;
  background: #101c30;
  color: #e2e8f0;
  cursor: pointer;
}

.dag-zoom-btn:hover {
  border-color: #3b82f6;
}

.dag-zoom-value {
  min-width: 44px;
  text-align: center;
  font-size: 0.78rem;
  color: #94a3b8;
}

.dag-minimap-panel {
  position: absolute;
  z-index: 5;
  overflow: hidden;
  border: 1px solid #263449;
  border-radius: 10px;
  background: rgba(15, 23, 42, 0.94);
  touch-action: none;
}

.dag-minimap-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 0.35rem;
  height: 28px;
  padding: 0 0.5rem;
  background: rgba(30, 41, 59, 0.9);
  font-size: 0.72rem;
  color: #94a3b8;
  cursor: move;
}

.dag-minimap-toggle {
  border: none;
  background: transparent;
  color: #cbd5f5;
  cursor: pointer;
  font-size: 0.8rem;
  line-height: 1;
}

.dag-minimap-svg {
  display: block;
  width: 228px;
  height: 116px;
  background: #0b1220;
  cursor: crosshair;
  touch-action: none;
}

.dag-minimap-viewport-rect {
  fill: rgba(56, 189, 248, 0.16);
  stroke: #38bdf8;
  stroke-width: 2;
  pointer-events: none;
}

@media (max-width: 640px) {
  .dag-zoom-bar {
    left: 8px;
    bottom: 8px;
    gap: 4px;
    padding: 2px 4px;
    min-height: 36px;
  }

  .dag-zoom-btn {
    min-width: 32px;
    min-height: 32px;
    padding: 0 6px;
  }

  .dag-zoom-value {
    min-width: 36px;
  }
}
</style>
