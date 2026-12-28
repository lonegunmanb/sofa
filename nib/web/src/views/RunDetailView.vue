<script setup lang="ts">
import { computed, getCurrentInstance, onBeforeMount, onMounted, onUnmounted, ref, watch } from 'vue'
import { ApiError, getCatalog, getRunTopology } from '../api/client'
import type {
  ExecutorSchema, RunSummary, RunTopologyResponse, TopologyEdge, TopologyNode, WSEvent,
} from '../api/types'
import { connectEventStream } from '../api/ws'
import RunDagCanvas from '../components/RunDagCanvas.vue'
import { indexCatalog } from '../lib/schemaLookup'
import { navigate, replaceQuery } from '../router'

const props = defineProps<{ runId: string; selectedTaskId?: string; authVersion: number }>()

if (import.meta.env.MODE === 'test') {
  const componentInstance = getCurrentInstance()
  onBeforeMount(() => {
    if (componentInstance !== null) {
      Reflect.deleteProperty(componentInstance, 'devtoolsRawSetupState')
      componentInstance.exposed = null
    }
  })
}

const EVENT_TOPIC = 'nib.task.events'
const LOG_TOPIC = 'nib.task.logs'
const REFRESH_DEBOUNCE_MS = 300

const topology = ref<RunTopologyResponse | null>(null)
const catalogIndex = ref<ReadonlyMap<string, ExecutorSchema>>(new Map())
const loading = ref(true)
const errorMessage = ref('')
const refreshWarning = ref('')

let fetchSeq = 0
let contextGeneration = 0
let lastCommittedSuccessSeq = 0
let catalogSeq = 0
let disposed = false
let refreshTimer: ReturnType<typeof setTimeout> | null = null
let stream: { close(): void } | undefined
let streamGeneration = 0

const nodes = computed<readonly TopologyNode[]>(() => topology.value?.nodes ?? [])
const edges = computed<readonly TopologyEdge[]>(() => topology.value?.edges ?? [])
const run = computed<RunSummary | null>(() => topology.value?.run ?? null)
const runTitle = computed(() => run.value?.display_name || run.value?.run_id || props.runId)
const knownTaskIds = computed<Set<string>>(() => {
  const ids = new Set<string>()
  for (const node of topology.value?.nodes ?? []) {
    if (node !== null && typeof node === 'object' && typeof node.task_id === 'string' && node.task_id !== '') {
      ids.add(node.task_id)
    }
  }
  return ids
})
const selectedNode = computed<TopologyNode | null>(() => {
  const selected = props.selectedTaskId
  if (selected === undefined || selected === '') return null
  return (topology.value?.nodes ?? []).find((node) => node?.task_id === selected) ?? null
})
const taskCountEntries = computed<Array<[string, number]>>(() => {
  const counts = topology.value?.run.task_counts
  if (counts === null || counts === undefined || typeof counts !== 'object') return []
  return Object.entries(counts).filter((entry): entry is [string, number] =>
    typeof entry[1] === 'number' && Number.isFinite(entry[1]))
})
const aggregateStatus = computed(() => {
  const summary = run.value
  if (summary !== null && typeof summary.status === 'string' && summary.status !== '') return summary.status
  const counts = summary?.task_counts ?? {}
  for (const candidate of ['WAITING_HUMAN', 'FAILED', 'RUNNING', 'PAUSED', 'QUEUED', 'PLANNED', 'SUCCEEDED', 'CANCELED']) {
    if ((counts[candidate] ?? 0) > 0) return candidate
  }
  return 'UNKNOWN'
})

function statusTone(status: string): string {
  if (status === 'WAITING_HUMAN') return 'warning'
  if (status === 'FAILED') return 'danger'
  if (status === 'SUCCEEDED') return 'success'
  return 'info'
}

function formatError(error: unknown): string {
  if (error instanceof ApiError) {
    if (error.status === 403) return `Forbidden namespace access: ${error.message}`
    return `${error.code}: ${error.message}`
  }
  if (error instanceof Error && error.message !== '') return error.message
  return 'Request failed'
}

function isClearingError(error: unknown): boolean {
  return error instanceof ApiError && (error.status === 401 || error.status === 403 || error.status === 404)
}

function normalizeTopology(response: unknown, fallbackRunId: string): RunTopologyResponse {
  const record = response !== null && typeof response === 'object' && !Array.isArray(response)
    ? response as Record<string, unknown>
    : {}
  const rawRun = record.run !== null && typeof record.run === 'object' && !Array.isArray(record.run)
    ? record.run as Record<string, unknown>
    : {}
  const counts: Record<string, number> = {}
  const rawCounts = rawRun.task_counts
  if (rawCounts !== null && typeof rawCounts === 'object' && !Array.isArray(rawCounts)) {
    for (const [key, value] of Object.entries(rawCounts as Record<string, unknown>)) {
      if (typeof value === 'number' && Number.isFinite(value)) counts[key] = value
    }
  }
  const runSummary: RunSummary = {
    ...(rawRun as Partial<RunSummary>),
    run_id: typeof rawRun.run_id === 'string' && rawRun.run_id !== '' ? rawRun.run_id : fallbackRunId,
    namespace: typeof rawRun.namespace === 'string' ? rawRun.namespace : '',
    status: typeof rawRun.status === 'string' ? rawRun.status : '',
    task_counts: counts,
    created_at: typeof rawRun.created_at === 'string' ? rawRun.created_at : '',
    updated_at: typeof rawRun.updated_at === 'string' ? rawRun.updated_at : '',
  }
  return {
    run: runSummary,
    nodes: Array.isArray(record.nodes) ? record.nodes as TopologyNode[] : [],
    edges: Array.isArray(record.edges) ? record.edges as TopologyEdge[] : [],
  }
}

function clearRefreshTimer(): void {
  if (refreshTimer !== null) {
    clearTimeout(refreshTimer)
    refreshTimer = null
  }
}

function payloadTaskId(payload: unknown): string | undefined {
  if (payload === null || typeof payload !== 'object' || Array.isArray(payload)) return undefined
  const candidate = (payload as { task_id?: unknown }).task_id
  return typeof candidate === 'string' && candidate !== '' ? candidate : undefined
}

function shouldRefresh(event: WSEvent): boolean {
  if (event === null || typeof event !== 'object' || typeof event.topic !== 'string') return false
  const taskId = payloadTaskId(event.payload)
  if (event.topic === LOG_TOPIC) {
    if (event.type !== 'nib.task.stage' && event.type !== 'task_started') return false
    if (event.run_id === props.runId) return true
    return taskId !== undefined && knownTaskIds.value.has(taskId)
  }
  if (event.topic === EVENT_TOPIC) {
    if (event.run_id === props.runId) return true
    if (taskId !== undefined && knownTaskIds.value.has(taskId)) return true
    const runNamespace = topology.value?.run?.namespace
    if (!event.run_id && runNamespace !== undefined && runNamespace !== '' && event.namespace === runNamespace) {
      return taskId === undefined || event.type === 'task_submitted'
    }
    return false
  }
  return false
}

function scheduleRefresh(): void {
  if (disposed) return
  clearRefreshTimer()
  refreshTimer = setTimeout(() => {
    refreshTimer = null
    if (disposed) return
    void loadTopology(true)
  }, REFRESH_DEBOUNCE_MS)
}

async function loadTopology(silent: boolean): Promise<void> {
  const requestContext = contextGeneration
  const seq = ++fetchSeq
  if (!silent) loading.value = true
  try {
    const response = await getRunTopology(props.runId)
    if (disposed || requestContext !== contextGeneration || seq !== fetchSeq) return
    topology.value = normalizeTopology(response, props.runId)
    lastCommittedSuccessSeq = seq
    errorMessage.value = ''
    refreshWarning.value = ''
    loading.value = false
  } catch (error) {
    if (disposed || requestContext !== contextGeneration) return
    if (isClearingError(error)) {
      if (lastCommittedSuccessSeq > seq) return
      topology.value = null
      refreshWarning.value = ''
      errorMessage.value = formatError(error)
      loading.value = false
      return
    }
    if (seq !== fetchSeq) return
    loading.value = false
    if (topology.value === null) {
      refreshWarning.value = ''
      errorMessage.value = formatError(error)
    } else {
      refreshWarning.value = `Refresh failed: ${formatError(error)}`
    }
  }
}

async function loadCatalog(): Promise<void> {
  const seq = ++catalogSeq
  try {
    const response = await getCatalog()
    if (disposed || seq !== catalogSeq) return
    const schemas = Array.isArray(response?.schemas) ? response.schemas : []
    catalogIndex.value = indexCatalog(schemas)
  } catch {
    // Catalog failures degrade gracefully and keep topology rendering.
  }
}

function closeStream(): void {
  streamGeneration += 1
  if (stream !== undefined) {
    stream.close()
    stream = undefined
  }
}

function openStream(): void {
  closeStream()
  const generation = streamGeneration
  stream = connectEventStream({
    topics: [EVENT_TOPIC, LOG_TOPIC],
    onEvent: (event) => {
      if (disposed || generation !== streamGeneration) return
      if (!shouldRefresh(event)) return
      scheduleRefresh()
    },
  })
}

function resetContext(): void {
  clearRefreshTimer()
  closeStream()
  contextGeneration += 1
  fetchSeq += 1
  lastCommittedSuccessSeq = 0
  topology.value = null
  catalogIndex.value = new Map()
  errorMessage.value = ''
  refreshWarning.value = ''
  loading.value = true
  void loadTopology(false)
  void loadCatalog()
  openStream()
}

function backToRuns(): void {
  navigate({ name: 'runs' })
}

function retry(): void {
  clearRefreshTimer()
  void loadTopology(false)
}

function refreshNow(): void {
  clearRefreshTimer()
  void loadTopology(false)
}

function selectTask(taskId: string): void {
  const next = typeof taskId === 'string' ? taskId : ''
  if ((props.selectedTaskId ?? '') === next) return
  replaceQuery({ task: next === '' ? undefined : next })
}

function closeInspector(): void {
  if (props.selectedTaskId === undefined || props.selectedTaskId === '') return
  replaceQuery({ task: undefined })
}

onMounted(() => {
  void loadTopology(false)
  void loadCatalog()
  openStream()
})

watch(
  () => [props.runId, props.authVersion] as const,
  (next, previous) => {
    if (disposed) return
    if (next[0] === previous[0] && next[1] === previous[1]) return
    resetContext()
  },
)

onUnmounted(() => {
  disposed = true
  clearRefreshTimer()
  closeStream()
})
</script>

<template>
  <section class="run-detail-view" data-testid="run-detail-view">
    <div v-if="errorMessage !== ''" class="error-panel" role="alert">
      <p class="error-message">{{ errorMessage }}</p>
      <div class="error-actions">
        <button type="button" @click="backToRuns">Back to Runs</button>
        <button type="button" @click="retry">Retry</button>
      </div>
    </div>

    <div v-else-if="topology === null" class="state-banner" data-testid="run-detail-loading">
      {{ loading ? 'Loading run topology…' : 'No topology data.' }}
    </div>

    <template v-else>
      <header class="run-summary">
        <button type="button" @click="backToRuns">Back to Runs</button>
        <h1>{{ runTitle }}</h1>
        <div class="run-badges">
          <span v-if="run?.service" class="badge">{{ run.service }}</span>
          <span v-if="run?.run_kind" class="badge">{{ run.run_kind }}</span>
          <span v-if="run?.namespace" class="badge">{{ run.namespace }}</span>
          <span class="badge status-badge" :data-tone="statusTone(aggregateStatus)">{{ aggregateStatus }}</span>
          <span v-for="[status, count] in taskCountEntries" :key="status" class="badge task-count">
            {{ status }}: {{ count }}
          </span>
        </div>
        <div class="summary-actions">
          <span class="edge-legend"><span class="legend-line solid"></span>Scheduling</span>
          <span class="edge-legend"><span class="legend-line dashed"></span>Logical</span>
          <button type="button" @click="refreshNow">Refresh</button>
        </div>
      </header>

      <div v-if="refreshWarning !== ''" class="refresh-warning" role="status">{{ refreshWarning }}</div>

      <div class="run-detail-body">
        <RunDagCanvas
          :run-id="runId"
          :nodes="nodes"
          :edges="edges"
          :run-service="run?.service || undefined"
          :catalog-index="catalogIndex"
          :selected-task-id="selectedTaskId"
          @select-task="selectTask"
        />

        <aside v-if="selectedTaskId" class="task-inspector-placeholder" data-testid="task-inspector-placeholder">
          <header class="placeholder-header">
            <h2>{{ selectedNode ? 'Task inspector' : 'Unknown task' }}</h2>
            <button type="button" aria-label="Close" @click="closeInspector">Close</button>
          </header>
          <p class="placeholder-task-id">task_id: {{ selectedTaskId }}</p>
          <p class="placeholder-status">status: {{ selectedNode ? selectedNode.status : 'UNKNOWN' }}</p>
          <p v-if="selectedNode" class="placeholder-planned">planned: {{ String(selectedNode.planned) }}</p>
        </aside>
      </div>
    </template>
  </section>
</template>

<style scoped>
.run-detail-view {
  display: grid;
  gap: 0.85rem;
}

.run-summary {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.65rem;
}

.run-summary h1 {
  margin: 0;
  font-size: 1.3rem;
}

.run-badges,
.summary-actions,
.error-actions,
.placeholder-header {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.45rem;
}

.summary-actions {
  margin-left: auto;
}

.badge {
  display: inline-flex;
  align-items: center;
  padding: 0.05rem 0.45rem;
  border: 1px solid var(--border);
  border-radius: 999px;
  font-size: 0.78rem;
}

.status-badge[data-tone='warning'] {
  border-color: var(--accent);
  color: var(--accent);
  font-weight: 700;
}

.edge-legend {
  display: inline-flex;
  align-items: center;
  gap: 0.3rem;
  font-size: 0.8rem;
}

.legend-line {
  display: inline-block;
  width: 1.5rem;
  border-top-width: 2px;
  border-top-color: var(--foreground);
}

.legend-line.solid {
  border-top-style: solid;
}

.legend-line.dashed {
  border-top-style: dashed;
}

.run-detail-body {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(14rem, 20rem);
  gap: 0.85rem;
  align-items: start;
}

.task-inspector-placeholder {
  display: grid;
  gap: 0.4rem;
  padding: 0.8rem;
  border: 1px solid var(--border);
  border-radius: 8px;
  background-color: var(--surface);
}

.task-inspector-placeholder h2 {
  margin: 0;
  font-size: 1rem;
}

.task-inspector-placeholder p {
  margin: 0;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 0.82rem;
}

.placeholder-header {
  justify-content: space-between;
}

.state-banner,
.refresh-warning,
.error-panel {
  padding: 0.75rem;
  border: 1px solid var(--border);
  border-radius: 8px;
  background-color: var(--surface);
}

.refresh-warning,
.error-panel {
  border-color: var(--accent);
}

.error-message {
  margin: 0 0 0.5rem;
}

button {
  cursor: pointer;
  border: 1px solid var(--border);
  border-radius: 6px;
  padding: 0.35rem 0.7rem;
  background-color: var(--button-bg);
  color: var(--button-fg);
}

button:hover {
  background-color: var(--button-hover-bg);
}
</style>
