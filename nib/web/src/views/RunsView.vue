<script setup lang="ts">
import { computed, getCurrentInstance, onBeforeMount, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { ApiError, getCatalog, listRuns } from '../api/client'
import type { RunSummary } from '../api/types'
import { connectEventStream } from '../api/ws'
import { navigate } from '../router'

const props = defineProps<{ authVersion?: number }>()

if (import.meta.env.MODE === 'test') {
  const componentInstance = getCurrentInstance()
  onBeforeMount(() => {
    if (componentInstance !== null) {
      Reflect.deleteProperty(componentInstance, 'devtoolsRawSetupState')
      componentInstance.exposed = null
    }
  })
}

const RUN_STATUSES = ['PLANNED', 'RUNNING', 'WAITING_HUMAN', 'PAUSED', 'SUCCEEDED', 'FAILED', 'CANCELED'] as const
const REFRESH_DEBOUNCE_MS = 300
const RUN_LIMIT = 100
const TASK_EVENT_TOPIC = 'nib.task.events'

interface ServiceSuggestion {
  value: string
  label: string
}

const filters = reactive({ namespace: '', service: '', runKind: '', status: '' })
const runs = ref<RunSummary[]>([])
const catalogServices = ref<ServiceSuggestion[]>([])
const loading = ref(true)
const errorMessage = ref('')

let fetchSeq = 0
let catalogSeq = 0
let disposed = false
let refreshTimer: ReturnType<typeof setTimeout> | null = null
let stream: { close(): void } | undefined
let streamGeneration = 0
let suppressFilterWatch = false

const serviceOptions = computed<ServiceSuggestion[]>(() => {
  const labels = new Map<string, string>()
  for (const suggestion of catalogServices.value) {
    if (suggestion.value !== '') labels.set(suggestion.value, suggestion.label || suggestion.value)
  }
  for (const run of runs.value) {
    if (typeof run.service === 'string' && run.service !== '' && !labels.has(run.service)) {
      labels.set(run.service, run.service)
    }
  }
  return [...labels.entries()]
    .map(([value, label]) => ({ value, label }))
    .sort((left, right) => left.value.localeCompare(right.value))
})

function normalizeRuns(input: unknown): RunSummary[] {
  return Array.isArray(input) ? input as RunSummary[] : []
}

function catalogSuggestionsFrom(schemas: unknown): ServiceSuggestion[] {
  if (!Array.isArray(schemas)) return []
  const byService = new Map<string, { count: number; displayName: string }>()
  for (const schema of schemas) {
    if (schema === null || typeof schema !== 'object') continue
    const record = schema as { service?: unknown; display_name?: unknown }
    if (typeof record.service !== 'string' || record.service === '') continue
    const displayName = typeof record.display_name === 'string' ? record.display_name.trim() : ''
    const entry = byService.get(record.service)
    if (entry === undefined) {
      byService.set(record.service, { count: 1, displayName })
    } else {
      entry.count += 1
      if (entry.displayName === '') entry.displayName = displayName
    }
  }
  return [...byService.entries()].map(([value, entry]) => ({
    value,
    label: entry.count === 1 && entry.displayName !== '' ? entry.displayName : value,
  }))
}

function formatError(error: unknown): string {
  if (error instanceof ApiError) {
    if (error.status === 403) return `Forbidden namespace access: ${error.message}`
    return `${error.code}: ${error.message}`
  }
  if (error instanceof Error && error.message !== '') return error.message
  return 'Request failed'
}

function taskCountEntries(counts: RunSummary['task_counts']): Array<[string, number]> {
  if (counts === null || typeof counts !== 'object') return []
  return Object.entries(counts).filter((entry): entry is [string, number] =>
    typeof entry[1] === 'number' && Number.isFinite(entry[1]))
}

function statusTone(status: string): string {
  if (status === 'WAITING_HUMAN') return 'warning'
  if (status === 'FAILED') return 'danger'
  if (status === 'SUCCEEDED') return 'success'
  if (status === 'RUNNING' || status === 'PLANNED' || status === 'PAUSED') return 'info'
  return 'neutral'
}

function runHref(runId: string): string {
  return `/runs/${encodeURIComponent(runId)}`
}

function openRun(runId: string): void {
  navigate({ name: 'run-detail', runId })
}

async function fetchRunsWithSeq(seq: number, silent: boolean): Promise<void> {
  if (!silent) loading.value = true
  try {
    const response = await listRuns({
      namespace: filters.namespace.trim() || undefined,
      service: filters.service.trim() || undefined,
      run_kind: filters.runKind.trim() || undefined,
      status: filters.status || undefined,
      limit: RUN_LIMIT,
    })
    if (disposed || seq !== fetchSeq) return
    runs.value = normalizeRuns(response?.runs)
    errorMessage.value = ''
    loading.value = false
  } catch (error) {
    if (disposed || seq !== fetchSeq) return
    runs.value = []
    errorMessage.value = formatError(error)
    loading.value = false
  }
}

async function fetchCatalogWithSeq(seq: number): Promise<void> {
  try {
    const response = await getCatalog()
    if (disposed || seq !== catalogSeq) return
    catalogServices.value = catalogSuggestionsFrom(response?.schemas)
  } catch {
    // Catalog suggestions are non-fatal for the run list.
  }
}

function loadRuns(silent: boolean): void {
  const seq = ++fetchSeq
  void fetchRunsWithSeq(seq, silent)
}

function loadCatalog(): void {
  const seq = ++catalogSeq
  void fetchCatalogWithSeq(seq)
}

function loadAll(silent: boolean): void {
  loadRuns(silent)
  loadCatalog()
}

function clearRefreshTimer(): void {
  if (refreshTimer !== null) {
    clearTimeout(refreshTimer)
    refreshTimer = null
  }
}

function scheduleStreamRefresh(): void {
  if (disposed) return
  clearRefreshTimer()
  refreshTimer = setTimeout(() => {
    refreshTimer = null
    if (disposed) return
    loadRuns(true)
  }, REFRESH_DEBOUNCE_MS)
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
    topics: [TASK_EVENT_TOPIC],
    onEvent: () => {
      if (disposed || generation !== streamGeneration) return
      scheduleStreamRefresh()
    },
  })
}

function refreshNow(): void {
  clearRefreshTimer()
  loadRuns(false)
}

function resetFilters(): void {
  suppressFilterWatch = true
  filters.namespace = ''
  filters.service = ''
  filters.runKind = ''
  filters.status = ''
  suppressFilterWatch = false
  refreshNow()
}

watch(
  () => [filters.namespace, filters.service, filters.runKind, filters.status],
  () => {
    if (suppressFilterWatch || disposed) return
    loadRuns(true)
  },
  { flush: 'sync' },
)

watch(
  () => props.authVersion,
  () => {
    if (disposed) return
    clearRefreshTimer()
    runs.value = []
    catalogServices.value = []
    errorMessage.value = ''
    loading.value = true
    openStream()
    loadAll(false)
  },
  { flush: 'sync' },
)

onMounted(() => {
  openStream()
  loadAll(false)
})

onUnmounted(() => {
  disposed = true
  fetchSeq += 1
  catalogSeq += 1
  clearRefreshTimer()
  closeStream()
})
</script>

<template>
  <section class="runs-view" data-testid="runs-view">
    <header class="view-header">
      <h1>Runs</h1>
      <button type="button" @click="refreshNow">Refresh</button>
    </header>

    <div class="runs-filters" aria-label="Run filters">
      <label>
        <span>Namespace</span>
        <input v-model="filters.namespace" data-testid="runs-namespace" type="text" placeholder="Any namespace" />
      </label>
      <label>
        <span>Service</span>
        <input
          v-model="filters.service"
          data-testid="runs-service"
          list="runs-service-options"
          type="text"
          placeholder="Any service"
        />
        <datalist id="runs-service-options">
          <option
            v-for="option in serviceOptions"
            :key="option.value"
            :value="option.value"
            :label="option.label"
          >
            {{ option.label }}
          </option>
        </datalist>
      </label>
      <label>
        <span>Run kind</span>
        <input v-model="filters.runKind" data-testid="runs-run-kind" type="text" placeholder="Any run kind" />
      </label>
      <label>
        <span>Status</span>
        <select v-model="filters.status" data-testid="runs-status">
          <option value="">All statuses</option>
          <option v-for="status in RUN_STATUSES" :key="status" :value="status">{{ status }}</option>
        </select>
      </label>
    </div>

    <div v-if="errorMessage !== ''" class="state-banner error-banner" role="alert">
      <span>{{ errorMessage }}</span>
      <button type="button" @click="resetFilters">Reset Filters</button>
      <button type="button" @click="refreshNow">Retry</button>
    </div>
    <div v-else-if="loading" class="state-banner" data-testid="runs-loading">Loading runs…</div>
    <div v-else-if="runs.length === 0" class="state-banner" data-testid="runs-empty">No runs found.</div>
    <div v-else class="run-list">
      <article
        v-for="item in runs"
        :key="item.run_id"
        class="run-row"
        data-testid="run-row"
        tabindex="0"
        @click="openRun(item.run_id)"
        @keydown.enter="openRun(item.run_id)"
      >
        <div class="run-identity">
          <a :href="runHref(item.run_id)" @click.stop.prevent="openRun(item.run_id)">
            {{ item.display_name || item.run_id }}
          </a>
        </div>
        <div class="run-badges">
          <span v-if="item.service" class="badge" data-testid="run-service">{{ item.service }}</span>
          <span v-if="item.run_kind" class="badge" data-testid="run-kind">{{ item.run_kind }}</span>
          <span class="badge" data-testid="run-namespace">{{ item.namespace }}</span>
          <span class="badge status-badge" data-testid="run-status" :data-tone="statusTone(item.status)">
            {{ item.status }}
          </span>
        </div>
        <div v-if="taskCountEntries(item.task_counts).length > 0" class="task-counts" data-testid="run-task-counts">
          <span v-for="[status, count] in taskCountEntries(item.task_counts)" :key="status" class="task-count">
            {{ status }}: {{ count }}
          </span>
        </div>
        <time class="run-updated" :datetime="item.updated_at">{{ item.updated_at }}</time>
      </article>
    </div>
  </section>
</template>

<style scoped>
.runs-view {
  display: grid;
  gap: 1rem;
}

.view-header,
.run-row,
.runs-filters {
  display: flex;
  flex-wrap: wrap;
  gap: 0.75rem;
  align-items: center;
}

.view-header {
  justify-content: space-between;
}

.view-header h1 {
  margin: 0;
}

.runs-filters label {
  display: grid;
  gap: 0.2rem;
  font-size: 0.85rem;
}

.runs-filters input,
.runs-filters select {
  padding: 0.35rem 0.5rem;
  border: 1px solid var(--input-border);
  border-radius: 6px;
  background-color: var(--input-bg);
  color: var(--input-fg);
}

.state-banner {
  display: flex;
  flex-wrap: wrap;
  gap: 0.5rem;
  align-items: center;
  padding: 0.75rem;
  border: 1px solid var(--border);
  border-radius: 8px;
  background-color: var(--surface);
}

.error-banner {
  border-color: var(--accent);
}

.run-list {
  display: grid;
  gap: 0.65rem;
}

.run-row {
  padding: 0.75rem;
  border: 1px solid var(--border);
  border-radius: 8px;
  background-color: var(--surface);
  cursor: pointer;
}

.run-identity a {
  color: var(--accent);
  font-weight: 600;
}

.run-badges,
.task-counts {
  display: flex;
  flex-wrap: wrap;
  gap: 0.35rem;
  align-items: center;
}

.badge,
.task-count {
  display: inline-block;
  padding: 0.05rem 0.4rem;
  border: 1px solid var(--border);
  border-radius: 999px;
  font-size: 0.8rem;
}

.status-badge[data-tone='warning'] {
  border-color: var(--accent);
  color: var(--accent);
  font-weight: 700;
}

.run-updated {
  color: var(--foreground);
  font-size: 0.8rem;
}

button {
  cursor: pointer;
  border: 1px solid var(--border);
  border-radius: 6px;
  padding: 0.35rem 0.7rem;
  background-color: var(--button-bg);
  color: var(--button-fg);
}
</style>
