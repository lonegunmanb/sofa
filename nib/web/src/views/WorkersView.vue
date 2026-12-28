<script setup lang="ts">
import { computed, getCurrentInstance, onBeforeMount, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { ApiError, listWorkers, updateWorkerTaints } from '../api/client'
import type {
  DeviceInstance, NodeDeviceGroup, WorkerActiveDrainView, WorkerLeaseView,
  WorkerPendingClaimView, WorkerTaintsResponse, WorkerView, WorkersResponse,
} from '../api/types'
import { connectEventStream } from '../api/ws'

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

const WORKER_EVENT_TOPIC = 'nib.worker.events'
const REFRESH_DEBOUNCE_MS = 300
const TAINT_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$/
const MAX_TAINTS = 64
const SPECIAL_ATTRIBUTE_KEYS = new Set(['runtime', 'cpu.nested_virt'])

interface NormalizedDeviceGroup {
  vendor: string
  type: string
  model: string
  attributes: Record<string, string>
  instances: DeviceInstance[]
}

interface NormalizedWorkerView extends Omit<WorkerView, 'attributes' | 'supported_executors' | 'taints' | 'devices' | 'active_leases'> {
  attributes: Record<string, string>
  supported_executors: string[]
  taints: string[]
  devices: NormalizedDeviceGroup[]
  active_leases: WorkerLeaseView[]
}

type TaintMode = 'add' | 'remove' | 'set'

const workers = ref<NormalizedWorkerView[]>([])
const pendingQueueDepth = ref(0)
const pendingClaims = ref<WorkerPendingClaimView[]>([])
const activeDrain = ref<WorkerActiveDrainView | undefined>(undefined)
const includeDead = ref(false)
const executorFilter = ref('')
const taintFilter = ref('')
const keywordQuery = ref('')
const loading = ref(true)
const errorMessage = ref('')

const expandedEditors = reactive(new Map<string, boolean>())
const taintDrafts = reactive(new Map<string, string>())
const taintErrors = reactive(new Map<string, string>())
const pendingTaintRequests = reactive(new Map<string, number>())

let fetchSeq = 0
let authEpoch = 0
let mutationRequestSeq = 0
let disposed = false
let refreshTimer: ReturnType<typeof setTimeout> | null = null
let stream: { close(): void } | undefined
let streamGeneration = 0

function numberOrZero(value: unknown): number {
  return typeof value === 'number' && Number.isFinite(value) ? value : 0
}

function asStringArray(value: unknown): string[] {
  return Array.isArray(value) ? value.filter((item): item is string => typeof item === 'string') : []
}

function normalizeDeviceGroup(group: NodeDeviceGroup): NormalizedDeviceGroup {
  const attributes = group.attributes !== null && typeof group.attributes === 'object'
    ? { ...group.attributes }
    : {}
  const instances = Array.isArray(group.instances)
    ? group.instances.map((instance) => ({
        id: typeof instance.id === 'string' ? instance.id : '',
        healthy: instance.healthy === true,
        health_desc: typeof instance.health_desc === 'string' ? instance.health_desc : undefined,
      }))
    : []
  return {
    vendor: typeof group.vendor === 'string' ? group.vendor : '',
    type: typeof group.type === 'string' ? group.type : '',
    model: typeof group.model === 'string' ? group.model : '',
    attributes,
    instances,
  }
}

function normalizeWorker(worker: WorkerView): NormalizedWorkerView {
  const attributes = worker.attributes !== null && typeof worker.attributes === 'object'
    ? { ...worker.attributes }
    : {}
  const devices = Array.isArray(worker.devices) ? worker.devices : []
  const activeLeases = Array.isArray(worker.active_leases) ? worker.active_leases : []
  return {
    ...worker,
    attributes,
    supported_executors: asStringArray(worker.supported_executors),
    taints: asStringArray(worker.taints),
    devices: devices.map(normalizeDeviceGroup),
    active_leases: activeLeases.map((lease) => ({
      ...lease,
      device_ids: asStringArray(lease.device_ids),
    })),
  }
}

function applyWorkersResponse(response: WorkersResponse | null | undefined): void {
  const rawWorkers = Array.isArray(response?.workers) ? response.workers : []
  workers.value = rawWorkers.map(normalizeWorker)
  pendingQueueDepth.value = Math.max(0, numberOrZero(response?.pending_queue_depth))
  pendingClaims.value = Array.isArray(response?.pending_claims) ? response.pending_claims : []
  activeDrain.value = response?.active_drain
}

function clearWorkersData(): void {
  workers.value = []
  pendingQueueDepth.value = 0
  pendingClaims.value = []
  activeDrain.value = undefined
}

function formatListError(error: unknown): string {
  if (error instanceof ApiError) {
    if (error.status === 403) return `Forbidden namespace access: ${error.message}`
    return `${error.code}: ${error.message}`
  }
  if (error instanceof Error && error.message !== '') return error.message
  return 'Failed to load workers.'
}

function mapTaintError(error: unknown): string {
  if (error instanceof ApiError) {
    if (error.status === 403 || error.code === 'FORBIDDEN_ROLE') {
      return 'Only a cluster admin can modify worker taints.'
    }
    if (error.status === 400 || error.code === 'INVALID_TAINT') {
      return 'Invalid taint value was rejected by the server.'
    }
    if (error.status === 409 || error.code === 'WORKER_DEAD') {
      return 'Worker is dead and cannot be modified.'
    }
    if (error.status === 404 || error.code === 'WORKER_NOT_FOUND') {
      return 'Worker not found; it no longer exists.'
    }
    return `${error.code}: ${error.message}`
  }
  if (error instanceof Error && error.message !== '') return error.message
  return 'Failed to update worker taints.'
}

function resourcePercent(used: unknown, allocatable: unknown): number {
  const usedValue = numberOrZero(used)
  const capacity = numberOrZero(allocatable)
  if (capacity <= 0) return 0
  const raw = (usedValue / capacity) * 100
  if (!Number.isFinite(raw)) return 0
  return Math.max(0, Math.min(100, Math.round(raw)))
}

function cpuPercent(worker: NormalizedWorkerView): number {
  return resourcePercent(worker.used_milli_cpu, worker.allocatable_milli_cpu)
}

function memoryPercent(worker: NormalizedWorkerView): number {
  return resourcePercent(worker.used_memory_bytes, worker.allocatable_memory_bytes)
}

function formatCores(milliCpu: unknown): string {
  const milli = numberOrZero(milliCpu)
  if (milli <= 0) return '0'
  const cores = milli / 1000
  if (Number.isInteger(cores)) return String(cores)
  return cores.toFixed(3).replace(/0+$/, '').replace(/\.$/, '')
}

function formatBytes(bytes: unknown): string {
  const value = numberOrZero(bytes)
  if (value <= 0) return '0 B'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let scaled = value
  let unitIndex = 0
  while (scaled >= 1024 && unitIndex < units.length - 1) {
    scaled /= 1024
    unitIndex += 1
  }
  return `${Number(scaled.toFixed(2))} ${units[unitIndex]}`
}

function runtimePills(worker: NormalizedWorkerView): string[] {
  const raw = worker.attributes.runtime
  if (typeof raw !== 'string') return []
  const seen = new Set<string>()
  const pills: string[] = []
  for (const part of raw.split(',')) {
    const token = part.trim()
    if (token === '' || seen.has(token)) continue
    seen.add(token)
    pills.push(token)
  }
  return pills
}

function hasNestedVirt(worker: NormalizedWorkerView): boolean {
  const raw = worker.attributes['cpu.nested_virt']
  return typeof raw === 'string' && raw.trim().toLowerCase() === 'true'
}

function otherAttributes(worker: NormalizedWorkerView): Array<[string, string]> {
  return Object.entries(worker.attributes)
    .filter(([key]) => !SPECIAL_ATTRIBUTE_KEYS.has(key))
    .sort(([left], [right]) => left.localeCompare(right))
    .map(([key, value]) => [key, String(value ?? '')])
}

function leaseDeviceIds(lease: WorkerLeaseView): string[] {
  return Array.isArray(lease.device_ids) ? lease.device_ids : []
}

function isDead(worker: NormalizedWorkerView): boolean {
  return String(worker.status ?? '').toUpperCase() === 'DEAD'
}

const healthCounts = computed(() => {
  let healthy = 0
  let suspect = 0
  let dead = 0
  for (const worker of workers.value) {
    const status = String(worker.status ?? '').toUpperCase()
    if (status === 'HEALTHY') healthy += 1
    else if (status === 'SUSPECT') suspect += 1
    else if (status === 'DEAD') dead += 1
  }
  return { healthy, suspect, dead }
})

const clusterTotals = computed(() => {
  let totalMilliCpu = 0
  let usedMilliCpu = 0
  let totalMemory = 0
  let usedMemory = 0
  for (const worker of workers.value) {
    totalMilliCpu += numberOrZero(worker.total_milli_cpu)
    usedMilliCpu += numberOrZero(worker.used_milli_cpu)
    totalMemory += numberOrZero(worker.total_memory_bytes)
    usedMemory += numberOrZero(worker.used_memory_bytes)
  }
  return { totalMilliCpu, usedMilliCpu, totalMemory, usedMemory }
})

const executorOptions = computed(() => {
  const names = new Set<string>()
  for (const worker of workers.value) {
    for (const executor of worker.supported_executors) {
      if (executor !== '') names.add(executor)
    }
  }
  return [...names].sort()
})

const filteredWorkers = computed(() => workers.value.filter((worker) => {
  if (executorFilter.value !== '' && !worker.supported_executors.includes(executorFilter.value)) return false
  const taintTerm = taintFilter.value.trim().toLowerCase()
  if (taintTerm !== '' && !worker.taints.some((taint) => taint.toLowerCase().includes(taintTerm))) return false
  const keyword = keywordQuery.value.trim().toLowerCase()
  if (keyword !== '') {
    const values = [worker.process_id, worker.app_id, worker.arch ?? '']
    for (const [key, value] of Object.entries(worker.attributes)) values.push(key, String(value ?? ''))
    if (!values.some((value) => value.toLowerCase().includes(keyword))) return false
  }
  return true
}))

async function fetchWorkersWithSeq(seq: number, silent: boolean): Promise<void> {
  if (!silent) loading.value = true
  try {
    const response = await listWorkers({ include_dead: includeDead.value })
    if (disposed || seq !== fetchSeq) return
    applyWorkersResponse(response)
    errorMessage.value = ''
    loading.value = false
  } catch (error) {
    if (disposed || seq !== fetchSeq) return
    clearWorkersData()
    errorMessage.value = formatListError(error)
    loading.value = false
  }
}

function loadWorkers(silent: boolean): void {
  const seq = ++fetchSeq
  void fetchWorkersWithSeq(seq, silent)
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
    loadWorkers(true)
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
    topics: [WORKER_EVENT_TOPIC],
    onEvent: () => {
      if (disposed || generation !== streamGeneration) return
      scheduleStreamRefresh()
    },
  })
}

function toggleEditor(worker: NormalizedWorkerView): void {
  if (isDead(worker)) return
  const id = worker.process_id
  if (expandedEditors.get(id) === true) {
    expandedEditors.delete(id)
  } else {
    expandedEditors.set(id, true)
    if (!taintDrafts.has(id)) taintDrafts.set(id, '')
  }
  taintErrors.delete(id)
}

function isEditorOpen(id: string): boolean {
  return expandedEditors.get(id) === true
}

function taintDraft(id: string): string {
  return taintDrafts.get(id) ?? ''
}

function setTaintDraft(id: string, event: Event): void {
  const target = event.target as HTMLInputElement | null
  taintDrafts.set(id, target?.value ?? '')
}

function taintError(id: string): string {
  return taintErrors.get(id) ?? ''
}

function isTaintPending(id: string): boolean {
  return pendingTaintRequests.has(id)
}

function resetTaintEditorState(): void {
  expandedEditors.clear()
  taintDrafts.clear()
  taintErrors.clear()
  pendingTaintRequests.clear()
}

function parseTaintTokens(raw: string): string[] {
  const tokens: string[] = []
  const seen = new Set<string>()
  for (const part of raw.split(',')) {
    const token = part.trim()
    if (token === '' || seen.has(token)) continue
    seen.add(token)
    tokens.push(token)
  }
  return tokens
}

function validateTaintTokens(tokens: string[]): string {
  if (tokens.length > MAX_TAINTS) return `At most ${MAX_TAINTS} taints are allowed.`
  for (const token of tokens) {
    if (!TAINT_PATTERN.test(token)) return `Invalid taint token: ${token}`
  }
  return ''
}

function applyAuthoritativeTaints(processId: string, taints: string[] | null | undefined): void {
  const next = Array.isArray(taints) ? [...taints] : []
  workers.value = workers.value.map((worker) =>
    worker.process_id === processId ? { ...worker, taints: next } : worker)
}

async function submitTaints(worker: NormalizedWorkerView, mode: TaintMode): Promise<void> {
  const id = worker.process_id
  if (disposed || isDead(worker) || pendingTaintRequests.has(id)) return
  const tokens = parseTaintTokens(taintDrafts.get(id) ?? '')
  if ((mode === 'add' || mode === 'remove') && tokens.length === 0) {
    taintErrors.set(id, `At least one taint is required for ${mode}.`)
    return
  }
  const validation = validateTaintTokens(tokens)
  if (validation !== '') {
    taintErrors.set(id, validation)
    return
  }
  taintErrors.delete(id)
  const generation = authEpoch
  const requestId = ++mutationRequestSeq
  pendingTaintRequests.set(id, requestId)
  try {
    let response: WorkerTaintsResponse
    if (mode === 'add') {
      response = await updateWorkerTaints(id, { mode: 'add', add: tokens }, 'PATCH')
    } else if (mode === 'remove') {
      response = await updateWorkerTaints(id, { mode: 'remove', remove: tokens }, 'PATCH')
    } else {
      response = await updateWorkerTaints(id, { mode: 'set', taints: tokens }, 'PUT')
    }
    if (disposed || generation !== authEpoch) return
    const nextSeq = ++fetchSeq
    applyAuthoritativeTaints(id, response?.taints)
    void fetchWorkersWithSeq(nextSeq, true)
  } catch (error) {
    if (disposed || generation !== authEpoch) return
    taintErrors.set(id, mapTaintError(error))
  } finally {
    if (!disposed && pendingTaintRequests.get(id) === requestId) {
      pendingTaintRequests.delete(id)
    }
  }
}

watch(
  () => props.authVersion,
  () => {
    if (disposed) return
    authEpoch += 1
    clearRefreshTimer()
    clearWorkersData()
    resetTaintEditorState()
    errorMessage.value = ''
    loading.value = true
    openStream()
    loadWorkers(false)
  },
  { flush: 'sync' },
)

watch(
  includeDead,
  () => {
    if (disposed) return
    loadWorkers(true)
  },
  { flush: 'sync' },
)

onMounted(() => {
  openStream()
  loadWorkers(false)
})

onUnmounted(() => {
  disposed = true
  authEpoch += 1
  fetchSeq += 1
  clearRefreshTimer()
  closeStream()
})
</script>

<template>
  <section class="workers-view" data-testid="workers-view">
    <header class="view-header">
      <h1>Workers</h1>
    </header>

    <div class="workers-summary" data-testid="workers-summary">
      <div class="summary-counts">
        <span>Healthy: <strong data-testid="workers-count-healthy">{{ healthCounts.healthy }}</strong></span>
        <span>Suspect: <strong data-testid="workers-count-suspect">{{ healthCounts.suspect }}</strong></span>
        <span>Dead: <strong data-testid="workers-count-dead">{{ healthCounts.dead }}</strong></span>
      </div>
      <div data-testid="workers-cpu-summary">
        {{ workers.length }} {{ workers.length === 1 ? 'node' : 'nodes' }} ·
        CPU {{ formatCores(clusterTotals.usedMilliCpu) }} / {{ formatCores(clusterTotals.totalMilliCpu) }} cores
      </div>
      <div data-testid="workers-memory-summary">
        Memory {{ formatBytes(clusterTotals.usedMemory) }} / {{ formatBytes(clusterTotals.totalMemory) }}
      </div>
      <div data-testid="workers-queue-depth">Pending queue depth: {{ pendingQueueDepth }}</div>
      <div
        v-if="pendingQueueDepth > pendingClaims.length"
        class="redaction-notice"
        data-testid="workers-queue-redaction"
      >
        {{ pendingQueueDepth - pendingClaims.length }} queued items belong to other namespaces and are redacted.
      </div>
    </div>

    <div v-if="activeDrain" class="active-drain" data-testid="workers-active-drain">
      Active drain: target {{ activeDrain.target_process_id }} · lease {{ activeDrain.lease_key }}
      <span v-if="activeDrain.owner_namespace">· namespace {{ activeDrain.owner_namespace }}</span>
    </div>

    <div class="workers-filters" aria-label="Worker filters">
      <label class="checkbox-label">
        <input v-model="includeDead" data-testid="workers-include-dead" type="checkbox" />
        Include Dead
      </label>
      <label>
        <span>Executor</span>
        <select v-model="executorFilter" data-testid="workers-executor">
          <option value="">All executors</option>
          <option v-for="executor in executorOptions" :key="executor" :value="executor">{{ executor }}</option>
        </select>
      </label>
      <label>
        <span>Taint</span>
        <input v-model="taintFilter" data-testid="workers-taint" type="text" placeholder="Filter by taint" />
      </label>
      <label>
        <span>Search</span>
        <input v-model="keywordQuery" data-testid="workers-search" type="text" placeholder="Search workers" />
      </label>
    </div>

    <div v-if="errorMessage !== ''" class="error-banner" role="alert">
      <span>{{ errorMessage }}</span>
    </div>
    <div v-else-if="loading" class="state-banner" data-testid="workers-loading">Loading workers…</div>
    <div v-else-if="filteredWorkers.length === 0" class="state-banner" data-testid="workers-empty">
      No workers found.
    </div>
    <div v-else class="workers-grid">
      <article
        v-for="worker in filteredWorkers"
        :key="worker.process_id"
        class="worker-card"
        data-testid="worker-card"
      >
        <header class="worker-card-header">
          <div class="worker-identity">
            <strong data-testid="worker-process-id">{{ worker.process_id }}</strong>
            <span data-testid="worker-app-id">{{ worker.app_id }}</span>
            <span v-if="worker.arch" class="badge" data-testid="worker-arch">{{ worker.arch }}</span>
          </div>
          <span class="badge status-badge" data-testid="worker-status">{{ worker.status }}</span>
        </header>

        <div v-if="worker.allow_host_sandbox" class="badge" data-testid="worker-host-sandbox">
          Host sandbox enabled
        </div>

        <div class="meters">
          <div class="meter-row">
            <span>CPU</span>
            <div
              class="meter"
              role="progressbar"
              data-testid="worker-cpu-usage"
              aria-valuemin="0"
              aria-valuemax="100"
              :aria-valuenow="cpuPercent(worker)"
            >
              <span class="meter-fill" :style="{ width: `${cpuPercent(worker)}%` }" />
            </div>
            <span>{{ formatCores(worker.used_milli_cpu) }} / {{ formatCores(worker.allocatable_milli_cpu) }} cores</span>
          </div>
          <div class="meter-row">
            <span>Memory</span>
            <div
              class="meter"
              role="progressbar"
              data-testid="worker-memory-usage"
              aria-valuemin="0"
              aria-valuemax="100"
              :aria-valuenow="memoryPercent(worker)"
            >
              <span class="meter-fill" :style="{ width: `${memoryPercent(worker)}%` }" />
            </div>
            <span>{{ formatBytes(worker.used_memory_bytes) }} / {{ formatBytes(worker.allocatable_memory_bytes) }}</span>
          </div>
        </div>

        <div v-if="worker.supported_executors.length > 0" class="pill-row">
          <span
            v-for="executor in worker.supported_executors"
            :key="executor"
            class="badge"
            data-testid="worker-executor"
          >
            {{ executor }}
          </span>
        </div>

        <div v-if="runtimePills(worker).length > 0 || hasNestedVirt(worker)" class="pill-row">
          <span v-if="hasNestedVirt(worker)" class="badge accent-badge" data-testid="worker-nested-virt">Nested Virt</span>
          <span
            v-for="runtime in runtimePills(worker)"
            :key="runtime"
            class="badge"
            data-testid="worker-runtime"
          >
            {{ runtime }}
          </span>
        </div>

        <dl v-if="otherAttributes(worker).length > 0" class="worker-attributes">
          <div v-for="[key, value] in otherAttributes(worker)" :key="key" class="attribute-row">
            <dt>{{ key }}</dt>
            <dd>{{ value }}</dd>
          </div>
        </dl>

        <div v-if="worker.devices.length > 0" class="device-list">
          <div
            v-for="(device, index) in worker.devices"
            :key="`${device.vendor}/${device.type}/${device.model}/${index}`"
            class="device-row"
            data-testid="worker-device"
          >
            <div class="device-header">
              <strong>{{ device.vendor }}</strong>
              <span>{{ device.type }}</span>
              <span>{{ device.model }}</span>
              <span class="badge">
                {{ device.instances.filter((instance) => instance.healthy).length }} / {{ device.instances.length }} healthy
              </span>
            </div>
            <div v-if="device.instances.some((instance) => instance.health_desc)" class="device-health-notes">
              <span
                v-for="instance in device.instances.filter((item) => typeof item.health_desc === 'string' && item.health_desc !== '')"
                :key="instance.id"
                class="health-note"
              >
                {{ instance.id }}: {{ instance.health_desc }}
              </span>
            </div>
          </div>
        </div>

        <div v-if="worker.taints.length > 0" class="pill-row">
          <span v-for="taint in worker.taints" :key="taint" class="badge" data-testid="worker-taint">
            {{ taint }}
          </span>
        </div>

        <div v-if="worker.reserved_for_drain" class="drain-reservation" data-testid="worker-drain-reservation">
          Reserved for drain: {{ worker.reserved_for_drain.lease_key }}
        </div>

        <div class="taint-controls">
          <button
            type="button"
            data-testid="worker-edit-taints"
            :disabled="isDead(worker)"
            :aria-disabled="isDead(worker) ? 'true' : undefined"
            @click="toggleEditor(worker)"
          >
            Edit taints
          </button>
          <div v-if="isEditorOpen(worker.process_id) && !isDead(worker)" class="taint-editor">
            <input
              :value="taintDraft(worker.process_id)"
              data-testid="worker-taint-input"
              type="text"
              placeholder="comma-separated taints"
              @input="setTaintDraft(worker.process_id, $event)"
            />
            <button
              type="button"
              data-testid="worker-taint-add"
              :disabled="isTaintPending(worker.process_id)"
              @click="submitTaints(worker, 'add')"
            >
              Add
            </button>
            <button
              type="button"
              data-testid="worker-taint-remove"
              :disabled="isTaintPending(worker.process_id)"
              @click="submitTaints(worker, 'remove')"
            >
              Remove
            </button>
            <button
              type="button"
              data-testid="worker-taint-set"
              :disabled="isTaintPending(worker.process_id)"
              @click="submitTaints(worker, 'set')"
            >
              Replace / Clear
            </button>
          </div>
          <div v-if="taintError(worker.process_id) !== ''" class="taint-error" role="alert">
            {{ taintError(worker.process_id) }}
          </div>
        </div>

        <div v-if="numberOrZero(worker.active_slots) > worker.active_leases.length" class="redaction-notice" data-testid="worker-slots-redaction">
          {{ numberOrZero(worker.active_slots) - worker.active_leases.length }} active slots belong to other namespaces and are redacted.
        </div>

        <div v-if="worker.active_leases.length > 0" class="lease-list">
          <div v-for="lease in worker.active_leases" :key="lease.lease_key" class="lease-row" data-testid="worker-lease">
            <span v-if="lease.owner_namespace" class="badge" data-testid="worker-lease-namespace">
              {{ lease.owner_namespace }}
            </span>
            <span aria-hidden="true" class="lease-separator">·</span>
            <code>{{ lease.lease_key }}</code>
            <span aria-hidden="true" class="lease-separator">·</span>
            <span>{{ formatCores(lease.milli_cpu) }} cores</span>
            <span aria-hidden="true" class="lease-separator">·</span>
            <span>{{ formatBytes(lease.memory_bytes) }}</span>
            <span v-if="leaseDeviceIds(lease).length > 0" aria-hidden="true" class="lease-separator">·</span>
            <span v-if="leaseDeviceIds(lease).length > 0">Devices: {{ leaseDeviceIds(lease).join(', ') }}</span>
          </div>
        </div>
      </article>
    </div>
  </section>
</template>

<style scoped>
.workers-view {
  display: grid;
  gap: 1rem;
}

.view-header h1 {
  margin: 0;
}

.workers-summary,
.workers-filters,
.pill-row,
.device-header,
.worker-card-header,
.lease-row,
.state-banner,
.error-banner {
  display: flex;
  flex-wrap: wrap;
  gap: 0.6rem;
  align-items: center;
}

.workers-summary,
.state-banner,
.error-banner,
.active-drain {
  padding: 0.75rem;
  border: 1px solid var(--border);
  border-radius: 8px;
  background-color: var(--surface);
}

.error-banner {
  border-color: var(--accent);
}

.active-drain {
  border-color: var(--accent);
}

.redaction-notice {
  color: var(--foreground);
  font-size: 0.85rem;
}

.workers-filters label {
  display: grid;
  gap: 0.2rem;
  font-size: 0.85rem;
}

.workers-filters .checkbox-label {
  display: flex;
  gap: 0.35rem;
  align-items: center;
}

.workers-filters input,
.workers-filters select,
.taint-editor input {
  padding: 0.3rem 0.45rem;
  border: 1px solid var(--input-border);
  border-radius: 6px;
  background-color: var(--input-bg);
  color: var(--input-fg);
}

.workers-grid {
  display: grid;
  gap: 0.85rem;
}

.worker-card {
  display: grid;
  gap: 0.55rem;
  padding: 0.85rem;
  border: 1px solid var(--border);
  border-radius: 8px;
  background-color: var(--surface);
}

.worker-card-header {
  justify-content: space-between;
}

.worker-identity {
  display: flex;
  flex-wrap: wrap;
  gap: 0.45rem;
  align-items: center;
}

.badge {
  display: inline-block;
  padding: 0.05rem 0.4rem;
  border: 1px solid var(--border);
  border-radius: 999px;
  font-size: 0.8rem;
}

.accent-badge {
  border-color: var(--accent);
  color: var(--accent);
}

.meters {
  display: grid;
  gap: 0.35rem;
}

.meter-row {
  display: grid;
  grid-template-columns: 4rem 1fr auto;
  gap: 0.5rem;
  align-items: center;
  font-size: 0.85rem;
}

.meter {
  height: 0.55rem;
  border: 1px solid var(--border);
  border-radius: 999px;
  overflow: hidden;
  background-color: var(--background);
}

.meter-fill {
  display: block;
  height: 100%;
  background-color: var(--accent);
}

.worker-attributes,
.device-row,
.lease-row,
.taint-editor,
.taint-controls,
.taint-error,
.device-list,
.lease-list,
.device-health-notes {
  display: grid;
  gap: 0.3rem;
}

.attribute-row {
  display: flex;
  gap: 0.4rem;
  font-size: 0.85rem;
}

.attribute-row dt {
  font-weight: 600;
}

.attribute-row dd {
  margin: 0;
}

.device-row,
.lease-row {
  padding: 0.45rem;
  border: 1px solid var(--border);
  border-radius: 6px;
}

.lease-row {
  display: flex;
  flex-wrap: wrap;
}

.taint-controls {
  align-items: start;
}

.taint-editor {
  display: flex;
  flex-wrap: wrap;
  gap: 0.4rem;
}

.taint-error {
  color: var(--foreground);
  border: 1px solid var(--accent);
  border-radius: 6px;
  padding: 0.35rem 0.5rem;
}

button {
  cursor: pointer;
  border: 1px solid var(--border);
  border-radius: 6px;
  padding: 0.3rem 0.6rem;
  background-color: var(--button-bg);
  color: var(--button-fg);
}

button:disabled {
  opacity: 0.55;
  cursor: not-allowed;
}
</style>
