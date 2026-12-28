<script setup lang="ts">
import { computed, getCurrentInstance, onMounted, onUnmounted, ref, watch } from 'vue'
import type { ExecutorSchema, TaskStageEntry, TopologyEdge, TopologyNode } from '../api/types'
import { layoutDag, type PositionedEdge, type PositionedNode } from '../lib/dagLayout'
import { collapseLatestStages, parseStageSnapshot, resolveNodeSchema, safeHexColor } from '../lib/schemaLookup'

const props = defineProps<{
  runId: string
  nodes: readonly TopologyNode[]
  edges: readonly TopologyEdge[]
  runService?: string
  catalogIndex?: ReadonlyMap<string, ExecutorSchema>
  selectedTaskId?: string
}>()
const emit = defineEmits<{ 'select-task': [taskId: string] }>()

const MIN_SCALE = 0.25
const MAX_SCALE = 2.5
const ZOOM_STEP = 1.1
const EMPTY_CATALOG: ReadonlyMap<string, ExecutorSchema> = new Map()

interface StageDotView {
  id: string
  label: string
  status: string
  className: string
  style?: Record<string, string>
}

interface NodeCardView {
  positioned: PositionedNode
  service: string
  kindName: string
  stages: StageDotView[]
  readyLabel: string
  isWaitingHuman: boolean
}

interface DragState {
  startX: number
  startY: number
  panX: number
  panY: number
}

const instance = getCurrentInstance()
const arrowMarkerId = `dag-arrow-${instance?.uid ?? 0}`
const viewportEl = ref<HTMLElement | null>(null)
const scale = ref(1)
const panX = ref(0)
const panY = ref(0)
let hasAutoFitted = false
let dragState: DragState | null = null

const layout = computed(() => layoutDag(props.nodes, props.edges))
const transformStyle = computed(() => `translate(${panX.value}px, ${panY.value}px) scale(${scale.value})`)
const zoomPercent = computed(() => Math.round(scale.value * 100))

function stageClassName(status: string): string {
  switch (status.toUpperCase()) {
    case 'SUCCEEDED': return 'succeeded'
    case 'FAILED': return 'failed'
    case 'RUNNING': return 'running'
    case 'PENDING': return 'pending'
    default: return 'neutral'
  }
}

function serviceOf(node: TopologyNode): string {
  const runService = props.runService?.trim()
  if (runService) return runService
  const schemaRef = node.schema_ref?.trim()
  if (schemaRef && schemaRef.includes('/')) return schemaRef.slice(0, schemaRef.indexOf('/'))
  return ''
}

function buildStages(
  snapshot: TopologyNode['stage_snapshot'],
  taskKind: ReturnType<typeof resolveNodeSchema>['taskKind'],
): StageDotView[] {
  const parsed = parseStageSnapshot(snapshot)
  const collapsed = parsed ? collapseLatestStages(parsed) : []
  const latestByStage = new Map<string, TaskStageEntry>()
  for (const entry of collapsed) latestByStage.set(entry.stage_id, entry)
  const declared = Array.isArray(taskKind?.stages) ? taskKind.stages : []
  const seen = new Set<string>()
  const dots: StageDotView[] = []
  for (const definition of declared) {
    if (definition === null || typeof definition !== 'object') continue
    if (typeof definition.id !== 'string' || definition.id === '') continue
    seen.add(definition.id)
    const entry = latestByStage.get(definition.id)
    const status = entry?.status ?? 'PENDING'
    const color = entry !== undefined ? safeHexColor(definition.color) : undefined
    dots.push({
      id: definition.id,
      label: definition.label || definition.id,
      status,
      className: stageClassName(status),
      ...(color !== undefined ? { style: { backgroundColor: color } } : {}),
    })
  }
  for (const entry of collapsed) {
    if (seen.has(entry.stage_id)) continue
    seen.add(entry.stage_id)
    dots.push({
      id: entry.stage_id,
      label: entry.stage_id,
      status: entry.status,
      className: stageClassName(entry.status),
    })
  }
  return dots
}

const nodeViews = computed<NodeCardView[]>(() => {
  const catalog = props.catalogIndex ?? EMPTY_CATALOG
  return layout.value.nodes.map((positioned) => {
    const node = positioned.node
    const resolved = resolveNodeSchema(node, catalog, props.runService)
    let readyLabel = ''
    if (node.ready === true) readyLabel = 'Ready'
    else if (resolved.taskKind?.capabilities?.readiness === true && !node.planned) readyLabel = 'Not Ready'
    return {
      positioned,
      service: serviceOf(node),
      kindName: resolved.taskKind?.display_name || node.task_kind || node.executor || '',
      stages: buildStages(node.stage_snapshot, resolved.taskKind),
      readyLabel,
      isWaitingHuman: node.status === 'WAITING_HUMAN',
    }
  })
})

function cardStyle(view: NodeCardView): Record<string, string> {
  const node = view.positioned.node
  const style: Record<string, string> = {
    left: `${view.positioned.x}px`,
    top: `${view.positioned.y}px`,
    width: `${view.positioned.width}px`,
    height: `${view.positioned.height}px`,
    borderStyle: node.planned === true ? 'dashed' : 'solid',
  }
  if (view.isWaitingHuman) {
    style.boxShadow = '0 0 0 3px var(--accent)'
    style.outlineStyle = 'solid'
    style.outlineColor = 'var(--accent)'
  }
  return style
}

function isEdgeHighlighted(edge: PositionedEdge): boolean {
  const selected = props.selectedTaskId
  if (selected === undefined || selected === '') return false
  return edge.from === selected || edge.to === selected
}

function clampScale(value: number): number {
  if (!Number.isFinite(value)) return 1
  return Math.min(MAX_SCALE, Math.max(MIN_SCALE, value))
}

function fitToView(): void {
  const current = layout.value
  const element = viewportEl.value
  const width = element?.clientWidth ?? 0
  const height = element?.clientHeight ?? 0
  if (current.nodes.length === 0 || current.width <= 0 || current.height <= 0 || width <= 0 || height <= 0) {
    scale.value = 1
    panX.value = 0
    panY.value = 0
    return
  }
  const fitted = clampScale(Math.min(width / current.width, height / current.height))
  scale.value = fitted
  panX.value = (width - current.width * fitted) / 2
  panY.value = (height - current.height * fitted) / 2
}

function maybeAutoFit(): void {
  if (hasAutoFitted) return
  if (layout.value.nodes.length === 0) return
  fitToView()
  hasAutoFitted = true
}

function resetView(): void {
  scale.value = 1
  panX.value = 0
  panY.value = 0
}

function zoomAt(targetScale: number, anchorX: number, anchorY: number): void {
  const current = scale.value
  const next = clampScale(targetScale)
  if (!Number.isFinite(next) || next === current) return
  if (Number.isFinite(anchorX) && Number.isFinite(anchorY) && current > 0) {
    const worldX = (anchorX - panX.value) / current
    const worldY = (anchorY - panY.value) / current
    panX.value = anchorX - worldX * next
    panY.value = anchorY - worldY * next
  }
  scale.value = next
}

function zoomBy(factor: number): void {
  const element = viewportEl.value
  zoomAt(scale.value * factor, (element?.clientWidth ?? 0) / 2, (element?.clientHeight ?? 0) / 2)
}

function onWheel(event: WheelEvent): void {
  event.preventDefault()
  const element = viewportEl.value
  const bounds = element?.getBoundingClientRect()
  const anchorX = event.clientX - (bounds?.left ?? 0)
  const anchorY = event.clientY - (bounds?.top ?? 0)
  const factor = event.deltaY < 0 ? ZOOM_STEP : event.deltaY > 0 ? 1 / ZOOM_STEP : 1
  zoomAt(scale.value * factor, anchorX, anchorY)
}

function onWindowPointerMove(event: PointerEvent): void {
  if (dragState === null) return
  const nextX = dragState.panX + (event.clientX - dragState.startX)
  const nextY = dragState.panY + (event.clientY - dragState.startY)
  if (!Number.isFinite(nextX) || !Number.isFinite(nextY)) return
  panX.value = nextX
  panY.value = nextY
}

function stopDrag(): void {
  if (dragState === null) return
  dragState = null
  window.removeEventListener('pointermove', onWindowPointerMove)
  window.removeEventListener('pointerup', stopDrag)
  window.removeEventListener('pointercancel', stopDrag)
}

function onPointerDown(event: PointerEvent): void {
  if (event.button !== undefined && event.button !== 0) return
  const target = event.target
  if (target instanceof Element && target.closest('[data-node-card]') !== null) return
  stopDrag()
  dragState = { startX: event.clientX, startY: event.clientY, panX: panX.value, panY: panY.value }
  window.addEventListener('pointermove', onWindowPointerMove)
  window.addEventListener('pointerup', stopDrag)
  window.addEventListener('pointercancel', stopDrag)
}

function emitSelect(taskId: string): void {
  emit('select-task', taskId)
}

function onCardKeydown(event: KeyboardEvent, taskId: string): void {
  if (event.key === 'Enter' || event.key === ' ' || event.key === 'Spacebar' || event.code === 'Space' || event.code === 'Enter') {
    event.preventDefault()
    emitSelect(taskId)
  }
}

onMounted(() => {
  maybeAutoFit()
})

watch(() => props.runId, () => {
  hasAutoFitted = false
  stopDrag()
  resetView()
  maybeAutoFit()
})

watch(layout, () => {
  maybeAutoFit()
})

onUnmounted(() => {
  stopDrag()
})
</script>

<template>
  <div class="run-dag-canvas">
    <div class="dag-toolbar" role="toolbar" aria-label="DAG viewport controls">
      <button type="button" aria-label="Zoom In" @click="zoomBy(ZOOM_STEP)">+</button>
      <button type="button" aria-label="Zoom Out" @click="zoomBy(1 / ZOOM_STEP)">-</button>
      <button type="button" aria-label="Fit to view" @click="fitToView">Fit to View</button>
      <button type="button" aria-label="Reset (100%)" @click="resetView">Reset</button>
      <span class="zoom-percent" data-testid="dag-zoom-percent">{{ zoomPercent }}%</span>
    </div>

    <div ref="viewportEl" class="dag-viewport" @pointerdown="onPointerDown" @wheel="onWheel">
      <div class="dag-layer" :style="{ transform: transformStyle }">
        <svg
          class="dag-svg"
          :width="layout.width"
          :height="layout.height"
          role="img"
          aria-label="Task dependency graph"
        >
          <defs>
            <marker
              :id="arrowMarkerId"
              viewBox="0 0 10 10"
              refX="9"
              refY="5"
              markerWidth="7"
              markerHeight="7"
              orient="auto-start-reverse"
            >
              <path class="dag-arrow-head" d="M 0 0 L 10 5 L 0 10 z" />
            </marker>
          </defs>
          <template v-for="edge in layout.edges" :key="edge.id">
            <path
              class="dag-edge"
              :class="{
                scheduling: edge.edgeKind === 'scheduling',
                logical: edge.edgeKind === 'logical',
                'back-edge': edge.isBackEdge,
                highlighted: isEdgeHighlighted(edge),
              }"
              :d="edge.path"
              fill="none"
              :stroke-dasharray="edge.edgeKind === 'logical' ? '6 4' : undefined"
              :marker-end="edge.edgeKind === 'scheduling' ? `url(#${arrowMarkerId})` : undefined"
            />
            <text
              v-if="edge.condition"
              class="dag-edge-label"
              :x="edge.labelX"
              :y="edge.labelY"
              text-anchor="middle"
            >
              {{ edge.condition }}
            </text>
          </template>
        </svg>

        <div
          v-for="view in nodeViews"
          :key="view.positioned.node.task_id"
          class="dag-node-card"
          :class="{
            planned: view.positioned.node.planned === true,
            'waiting-human': view.isWaitingHuman,
            selected: selectedTaskId === view.positioned.node.task_id,
          }"
          data-node-card
          :data-task-id="view.positioned.node.task_id"
          role="button"
          tabindex="0"
          :aria-label="`Select task ${view.positioned.node.display_name || view.positioned.node.task_id}`"
          :aria-pressed="selectedTaskId === view.positioned.node.task_id"
          :style="cardStyle(view)"
          @click="emitSelect(view.positioned.node.task_id)"
          @keydown="onCardKeydown($event, view.positioned.node.task_id)"
        >
          <div class="node-card-header">
            <span v-if="view.service" class="node-service badge">{{ view.service }}</span>
            <span v-if="view.kindName" class="node-kind badge">{{ view.kindName }}</span>
            <span v-if="view.positioned.node.planned === true" class="node-planned badge">PLANNED</span>
          </div>
          <div class="node-card-title">
            {{ view.positioned.node.display_name || view.positioned.node.task_id }}
          </div>
          <div class="node-card-meta">
            <span class="node-status badge" :data-status="view.positioned.node.status">
              {{ view.positioned.node.status }}
            </span>
            <span v-if="view.readyLabel !== ''" class="node-ready badge" :data-ready="view.readyLabel === 'Ready'">
              {{ view.readyLabel }}
            </span>
          </div>
          <div v-if="view.stages.length > 0" class="node-stages" aria-label="Task stages">
            <span
              v-for="stage in view.stages"
              :key="stage.id"
              class="stage-dot"
              :class="stage.className"
              :style="stage.style"
              :title="`${stage.label}: ${stage.status}`"
            />
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.run-dag-canvas {
  display: grid;
  gap: 0.5rem;
}

.dag-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.4rem;
}

.dag-toolbar button {
  cursor: pointer;
  border: 1px solid var(--border);
  border-radius: 6px;
  padding: 0.3rem 0.6rem;
  background-color: var(--button-bg);
  color: var(--button-fg);
}

.dag-toolbar button:hover {
  background-color: var(--button-hover-bg);
}

.zoom-percent {
  font-variant-numeric: tabular-nums;
  color: var(--foreground);
}

.dag-viewport {
  position: relative;
  overflow: hidden;
  min-height: 480px;
  border: 1px solid var(--border);
  border-radius: 8px;
  background-color: var(--surface);
  cursor: grab;
  touch-action: none;
}

.dag-layer {
  position: absolute;
  top: 0;
  left: 0;
  transform-origin: 0 0;
  will-change: transform;
}

.dag-svg {
  position: absolute;
  top: 0;
  left: 0;
  overflow: visible;
  pointer-events: none;
}

.dag-edge {
  stroke: var(--border);
  stroke-width: 1.5;
}

.dag-edge.scheduling {
  stroke: var(--foreground);
}

.dag-edge.back-edge {
  stroke: var(--accent);
}

.dag-edge.highlighted {
  stroke: var(--accent);
  stroke-width: 2.5;
}

.dag-arrow-head {
  fill: var(--foreground);
}

.dag-edge-label {
  fill: var(--foreground);
  font-size: 11px;
}

.dag-node-card {
  position: absolute;
  box-sizing: border-box;
  display: flex;
  flex-direction: column;
  gap: 0.3rem;
  padding: 0.55rem 0.65rem;
  border-width: 1px;
  border-color: var(--border);
  border-radius: 8px;
  background-color: var(--surface);
  color: var(--foreground);
  cursor: pointer;
  overflow: hidden;
}

.dag-node-card.selected {
  border-color: var(--accent);
}

.dag-node-card.waiting-human {
  border-color: var(--accent);
}

.node-card-header,
.node-card-meta,
.node-stages {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.3rem;
}

.node-card-title {
  font-weight: 600;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.badge {
  display: inline-flex;
  align-items: center;
  padding: 0.02rem 0.35rem;
  border: 1px solid var(--border);
  border-radius: 999px;
  font-size: 0.7rem;
}

.node-ready[data-ready='true'] {
  border-color: var(--accent);
  color: var(--accent);
}

.node-stages {
  gap: 0.25rem;
}

.stage-dot {
  display: inline-block;
  width: 9px;
  height: 9px;
  border-radius: 50%;
  border: 1px solid var(--border);
  background-color: var(--border);
}

.stage-dot.pending {
  background-color: transparent;
  opacity: 0.5;
}

.stage-dot.running {
  background-color: var(--accent);
}

.stage-dot.succeeded {
  background-color: var(--foreground);
}

.stage-dot.failed {
  background-color: var(--accent);
}
</style>
