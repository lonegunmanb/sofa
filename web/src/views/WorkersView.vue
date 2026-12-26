<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { listWorkers, patchWorkerTaints, putWorkerTaints } from '../api/client'
import type {
  DeviceView,
  LeaseView,
  PendingClaimView,
  PlacementRejectionsView,
  WorkerTaintsResponse,
  WorkerView,
  WorkersResponse
} from '../api/types'
import { navigateTo } from '../router'

const POLL_INTERVAL_MS = 5000

const fleet = ref<WorkersResponse>({ workers: [], pending_queue_depth: 0, pending_claims: [] })
const includeDead = ref(false)
const keyword = ref('')
const runtimeFilter = ref('')
const nestedVirtOnly = ref(false)
const errorMessage = ref('')
const loading = ref(true)
const funnelCollapsed = ref(false)

/** Taint filter state: '' | 'tainted' | 'untainted' | 'drained'. */
const taintFilter = ref('')
const addingTaintFor = ref('')
const addTaintInput = ref('')
const addTaintError = ref('')
const taintActionInFlight = ref<Record<string, boolean>>({})
const taintActionErrors = ref<Record<string, string>>({})

const inFlight = ref(false)
/** Raised when a write lands while a poll is running; consumed by that poll's `finally`. */
let pendingReload = false
const copiedIPWorkerId = ref('')
let disposed = false
let timer: number | undefined
let copyResetTimer: number | undefined
let copyRequestSeq = 0

/** `hover: hover` distinguishes a precise pointer from a touch surface without probing events. */
const isHoverDevice = ref(
  typeof window !== 'undefined' && typeof window.matchMedia === 'function'
    ? window.matchMedia('(hover: hover)').matches
    : true
)

/** Desktop hover highlight, shared across every card: all leases of the hovered run light up. */
const activeRunId = ref('')

/** Touch selection: the first tap pins a lease and reveals its ownership strip instead of leaving. */
const selectedLease = ref<{ processId: string; lease: LeaseView } | null>(null)

const expandedLeases = ref<Record<string, boolean>>({})

async function load(): Promise<void> {
  if (inFlight.value) {
    return
  }
  inFlight.value = true
  try {
    const resp = await listWorkers(includeDead.value)
    if (disposed) {
      return
    }
    fleet.value = resp
    errorMessage.value = ''
  } catch (err) {
    if (!disposed) {
      errorMessage.value = err instanceof Error ? err.message : 'failed to load workers'
    }
  } finally {
    inFlight.value = false
    if (!disposed) {
      loading.value = false
    }
    if (pendingReload && !disposed) {
      pendingReload = false
      void load()
    }
  }
}

function poll(): void {
  // A hidden tab has nobody looking at it: skip the tick entirely rather than queueing work.
  if (document.hidden) {
    return
  }
  void load()
}

function onVisibilityChange(): void {
  if (document.hidden) {
    return
  }
  // Coming back deserves fresh numbers immediately, not up to 5s of stale capacity.
  void load()
}

onMounted(() => {
  void load()
  timer = window.setInterval(poll, POLL_INTERVAL_MS)
  document.addEventListener('visibilitychange', onVisibilityChange)
})

onUnmounted(() => {
  disposed = true
  if (timer !== undefined) {
    window.clearInterval(timer)
    timer = undefined
  }
  if (copyResetTimer !== undefined) {
    window.clearTimeout(copyResetTimer)
    copyResetTimer = undefined
  }
  document.removeEventListener('visibilitychange', onVisibilityChange)
})

watch(includeDead, () => {
  loading.value = true
  void load()
})

function stringAttr(worker: WorkerView, key: string): string {
  return worker.attributes?.[key] ?? ''
}

function workerHostname(worker: WorkerView): string {
  return stringAttr(worker, 'hostname').trim()
}

function workerIP(worker: WorkerView): string {
  return stringAttr(worker, 'ip').trim()
}

/** Copying is a convenience: an insecure context or unsupported browser must stay silent. */
async function copyWorkerIP(worker: WorkerView): Promise<void> {
  const ip = workerIP(worker)
  const writeText = navigator.clipboard?.writeText
  if (!ip || typeof writeText !== 'function') {
    return
  }
  // C5: the previous reset is cancelled before the new write starts, so a slow or
  // rejected second copy can never let the stale deadline revert the label.
  if (copyResetTimer !== undefined) {
    window.clearTimeout(copyResetTimer)
    copyResetTimer = undefined
  }
  // Overlapping writes: only the newest request may publish. A superseded write can
  // settle at any time and would otherwise overwrite the single timer handle, leaving
  // an orphan reset that reverts the label early and outlives unmount.
  const request = ++copyRequestSeq
  try {
    await writeText.call(navigator.clipboard, ip)
  } catch {
    return
  }
  // A copy that settles after unmount must not touch disposed state or schedule a
  // timer the cleanup already ran past; a superseded copy must stay inert as well.
  // Only the newest request reaches this point, and every new request clears the
  // handle before its write starts, so at most one reset is ever live.
  if (disposed || request !== copyRequestSeq) {
    return
  }
  copiedIPWorkerId.value = worker.process_id
  copyResetTimer = window.setTimeout(() => {
    copiedIPWorkerId.value = ''
    copyResetTimer = undefined
  }, 1500)
}

function runtimeTokens(worker: WorkerView): string[] {
  // An explicit empty array is the backend's answer, so only a missing field falls back to
  // the pre-141 legacy attribute.
  const source = Array.isArray(worker.supported_runtimes)
    ? worker.supported_runtimes
    : stringAttr(worker, 'runtime').split(/[,;]/)
  const tokens = source
    .map((token) => token.trim())
    .filter((token) => Boolean(token) && !(worker.allow_host_sandbox && token === 'host'))
  return Array.from(new Set(tokens)).sort()
}

function runtimePills(worker: WorkerView): string[] {
  const pills = runtimeTokens(worker)
  if (worker.allow_host_sandbox && !pills.includes('host-sandbox')) {
    pills.push('host-sandbox')
  }
  return pills
}

function supportsNestedVirt(worker: WorkerView): boolean {
  if (typeof worker.nested_virt === 'boolean') {
    return worker.nested_virt
  }
  return stringAttr(worker, 'cpu.nested_virt').trim().toLowerCase() === 'true'
}

function metaPills(worker: WorkerView): { key: string; value: string }[] {
  const attrs = worker.attributes ?? {}
  return Object.keys(attrs)
    .filter((key) => key.startsWith('meta.'))
    .sort()
    .map((key) => ({ key: key.slice('meta.'.length), value: attrs[key] }))
}

const TAINT_TOKEN_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$/

const TAINT_FILTER_OPTIONS = [
  { value: '', label: 'All Taint States' },
  { value: 'tainted', label: 'Tainted Only' },
  { value: 'untainted', label: 'Untainted Only' },
  { value: 'drained', label: 'Drained (Tainted & Idle)' }
]

/** Normalized ascending view of the server set; absent/duplicate/unsorted payloads stay safe. */
function workerTaints(worker: WorkerView): string[] {
  const raw = Array.isArray(worker.taints) ? worker.taints : []
  return Array.from(new Set(raw.filter((token) => typeof token === 'string'))).sort()
}

function isDeadWorker(worker: WorkerView): boolean {
  return worker.status === 'DEAD'
}

/** Live, tainted and already idle: safe to take offline. */
function isDrainedWorker(worker: WorkerView): boolean {
  return !isDeadWorker(worker) && worker.resources.active_slots === 0 && workerTaints(worker).length > 0
}

function isDrainingWorker(worker: WorkerView): boolean {
  return !isDeadWorker(worker) && worker.resources.active_slots > 0 && workerTaints(worker).length > 0
}

const SHUTTING_DOWN_TAINT = 'nib.system/shutting-down'

/** Graceful shutdown status comes only from the exact system taint, never a prefix match. */
function isShuttingDownWorker(worker: WorkerView): boolean {
  return !isDeadWorker(worker) && workerTaints(worker).includes(SHUTTING_DOWN_TAINT)
}

function isTaintBusy(worker: WorkerView): boolean {
  return taintActionInFlight.value[worker.process_id] === true
}

function taintActionError(worker: WorkerView): string {
  return taintActionErrors.value[worker.process_id] ?? ''
}

function parseTaintTokens(raw: string): { tokens: string[]; error: string } {
  const parts = raw.split(',')
  if (parts.some((part) => part.trim() === '')) {
    return { tokens: [], error: 'Taint names cannot contain empty segments.' }
  }
  const tokens = parts.map((part) => part.trim())
  const invalid = tokens.find((token) => !TAINT_TOKEN_PATTERN.test(token))
  if (invalid !== undefined) {
    return {
      tokens: [],
      error: `Invalid taint name "${invalid}". Use letters, digits, ".", "_", ":", "/" or "-".`
    }
  }
  return { tokens: Array.from(new Set(tokens)).sort(), error: '' }
}

/** Refresh the fleet now, or queue exactly one refresh behind the poll already in flight. */
function requestReload(): void {
  if (disposed) {
    return
  }
  if (inFlight.value) {
    pendingReload = true
    return
  }
  void load()
}

async function mutateTaints(
  worker: WorkerView,
  write: () => Promise<WorkerTaintsResponse>,
  onSuccess?: () => void
): Promise<void> {
  const processId = worker.process_id
  if (isDeadWorker(worker) || taintActionInFlight.value[processId]) {
    return
  }
  taintActionInFlight.value = { ...taintActionInFlight.value, [processId]: true }
  taintActionErrors.value = { ...taintActionErrors.value, [processId]: '' }
  try {
    const resp = await write()
    if (disposed) {
      return
    }
    // Publish the authoritative response before any refresh: a poll that started earlier may
    // still deliver the pre-write snapshot, so the card must never visibly roll back.
    const target = fleet.value.workers.find((entry) => entry.process_id === processId)
    if (target) {
      target.taints = Array.isArray(resp.taints) ? [...resp.taints] : []
    }
    onSuccess?.()
    requestReload()
  } catch (err) {
    if (!disposed) {
      taintActionErrors.value = {
        ...taintActionErrors.value,
        [processId]: err instanceof Error ? err.message : 'failed to update taints'
      }
    }
  } finally {
    if (!disposed) {
      taintActionInFlight.value = { ...taintActionInFlight.value, [processId]: false }
    }
  }
}

function openAddTaint(worker: WorkerView): void {
  if (isDeadWorker(worker)) {
    return
  }
  addingTaintFor.value = worker.process_id
  addTaintInput.value = ''
  addTaintError.value = ''
}

function cancelAddTaint(): void {
  addingTaintFor.value = ''
  addTaintInput.value = ''
  addTaintError.value = ''
}

async function submitAddTaint(worker: WorkerView): Promise<void> {
  if (isDeadWorker(worker) || isTaintBusy(worker)) {
    return
  }
  const parsed = parseTaintTokens(addTaintInput.value)
  if (parsed.error) {
    addTaintError.value = parsed.error
    return
  }
  addTaintError.value = ''
  await mutateTaints(
    worker,
    () => patchWorkerTaints(worker.process_id, { add: parsed.tokens }),
    () => cancelAddTaint()
  )
}

async function removeTaint(worker: WorkerView, token: string): Promise<void> {
  await mutateTaints(worker, () => patchWorkerTaints(worker.process_id, { remove: [token] }))
}

async function clearTaints(worker: WorkerView): Promise<void> {
  await mutateTaints(worker, () => putWorkerTaints(worker.process_id, []))
}

const runtimeOptions = computed(() => {
  const seen = new Set<string>()
  for (const worker of fleet.value.workers) {
    for (const token of runtimeTokens(worker)) {
      seen.add(token)
    }
    if (worker.allow_host_sandbox) {
      seen.add('host-sandbox')
    }
  }
  return Array.from(seen).sort()
})

const visibleWorkers = computed(() => {
  const needle = keyword.value.trim().toLowerCase()
  const runtime = runtimeFilter.value
  const taintState = taintFilter.value
  return fleet.value.workers.filter((worker) => {
    if (runtime && !runtimePills(worker).includes(runtime)) {
      return false
    }
    if (nestedVirtOnly.value && !supportsNestedVirt(worker)) {
      return false
    }
    const taints = workerTaints(worker)
    if (taintState === 'tainted' && taints.length === 0) {
      return false
    }
    if (taintState === 'untainted' && taints.length > 0) {
      return false
    }
    if (taintState === 'drained' && !isDrainedWorker(worker)) {
      return false
    }
    if (!needle) {
      return true
    }
    const haystack = [
      worker.process_id,
      worker.app_id ?? '',
      worker.status,
      stringAttr(worker, 'os'),
      stringAttr(worker, 'arch'),
      stringAttr(worker, 'hostname'),
      stringAttr(worker, 'ip'),
      stringAttr(worker, 'runtime'),
      ...runtimePills(worker),
      supportsNestedVirt(worker) ? 'nested-virt nested_virt cpu.nested_virt' : '',
      ...taints,
      ...metaPills(worker).map((pill) => `${pill.key} ${pill.value}`)
    ]
      .join(' ')
      .toLowerCase()
    return haystack.includes(needle)
  })
})

const healthyCount = computed(
  () => fleet.value.workers.filter((worker) => worker.status === 'HEALTHY').length
)

const reservedGPUCount = computed(() => fleet.value.active_drain?.requested_gpu_count ?? 0)

function formatPercent(value: number): string {
  if (!Number.isFinite(value) || value <= 0) {
    return '0%'
  }
  return `${Number(value.toFixed(4))}%`
}

function leasePercent(part: number, total: number): string {
  if (!total || total <= 0) {
    return '0%'
  }
  return formatPercent(Math.min(100, (part / total) * 100))
}

/**
 * Ghost segment: never wider than what is still free, so a reservation that does not fit today is
 * visually clipped instead of painting over live leases.
 */
function drainGhostPercent(reserved: number, used: number, total: number): string {
  if (!total || total <= 0 || reserved <= 0) {
    return '0%'
  }
  const usedPct = Math.min(100, (used / total) * 100)
  const reservedPct = (reserved / total) * 100
  return formatPercent(Math.min(Math.max(0, 100 - usedPct), reservedPct))
}

function isRunActive(lease: LeaseView): boolean {
  return activeRunId.value !== '' && lease.run_id === activeRunId.value
}

function onSegmentEnter(lease: LeaseView): void {
  if (lease.run_id) {
    activeRunId.value = lease.run_id
  }
}

function onSegmentLeave(): void {
  activeRunId.value = ''
}

function runNodeHref(runId?: string, nodeAddr?: string): string {
  const id = (runId ?? '').trim()
  if (!id) {
    return '/runs'
  }
  const node = (nodeAddr ?? '').trim()
  const base = `/runs/${encodeURIComponent(id)}`
  return node ? `${base}?node=${encodeURIComponent(node)}` : base
}

function leaseTitle(lease: LeaseView): string {
  return [
    lease.run_id ? `run ${lease.run_id}` : 'run —',
    lease.node_addr ? `node ${lease.node_addr}` : 'node —',
    `cpu ${lease.milli_cpu}m`,
    `mem ${formatMiB(lease.memory_bytes)}`
  ].join(' · ')
}

function activateLease(worker: WorkerView, lease: LeaseView): void {
  if (isHoverDevice.value) {
    navigateTo(runNodeHref(lease.run_id, lease.node_addr))
    return
  }
  selectedLease.value = { processId: worker.process_id, lease }
}

function goLease(lease: LeaseView): void {
  navigateTo(runNodeHref(lease.run_id, lease.node_addr))
}

function selectedLeaseFor(worker: WorkerView): LeaseView | null {
  const selected = selectedLease.value
  if (!selected || selected.processId !== worker.process_id) {
    return null
  }
  return selected.lease
}

function leaseTotal(worker: WorkerView): number {
  return worker.active_leases?.length ?? 0
}

function toggleLeases(processId: string): void {
  expandedLeases.value = {
    ...expandedLeases.value,
    [processId]: !expandedLeases.value[processId]
  }
}

interface DeviceGroup {
  key: string
  vendor: string
  type: string
  devices: DeviceView[]
}

function deviceGroups(worker: WorkerView): DeviceGroup[] {
  const groups = new Map<string, DeviceGroup>()
  for (const device of worker.devices ?? []) {
    const key = `${device.vendor}/${device.type}`
    const existing = groups.get(key)
    if (existing) {
      existing.devices.push(device)
      continue
    }
    groups.set(key, {
      key,
      vendor: device.vendor ?? '',
      type: device.type ?? '',
      devices: [device]
    })
  }
  return Array.from(groups.values())
}

function leasedCount(group: DeviceGroup): number {
  return group.devices.filter((device) => Boolean(device.leased_by_key)).length
}

function healthyCountOf(group: DeviceGroup): number {
  return group.devices.filter((device) => device.healthy).length
}

/**
 * Queue #1 demand and borrowable headroom: a reservation for the head of the queue can be met by
 * healthy cards that are not already leased, so the headroom is what is left after both.
 */
function gpuHeaderText(worker: WorkerView, group: DeviceGroup): string {
  const leased = leasedCount(group)
  const healthy = healthyCountOf(group)
  const demand = worker.reserved_for_drain?.requested_gpu_count ?? 0
  const borrowable = Math.max(0, healthy - leased - demand)
  return `已占 ${leased} / 健康 ${healthy} · 队首预留需 ${demand} 卡（顺风车可借余量: ${borrowable} 卡）`
}

function deviceClasses(device: DeviceView, worker: WorkerView): Record<string, boolean> {
  return {
    'is-leased': Boolean(device.leased_by_key),
    'is-unhealthy': !device.healthy,
    'is-run-hot': Boolean(device.run_id) && device.run_id === activeRunId.value,
    'is-mig': Boolean(device.is_mig),
    'is-reserved': Boolean(worker.reserved_for_drain?.requested_gpu_count)
  }
}

const REJECTION_LABELS: { key: keyof PlacementRejectionsView; label: string }[] = [
  { key: 'unhealthy_or_dead', label: '无健康节点' },
  { key: 'host_disabled', label: '宿主机未启用' },
  { key: 'constraint', label: '节点约束不匹配' },
  { key: 'cpu_memory', label: 'CPU/内存不足' },
  { key: 'device', label: '节点空闲显卡不足' },
  { key: 'active_drain', label: '队首预留跳过' },
  { key: 'tainted', label: '污点不匹配' }
]

function rejectionBadges(rejections: PlacementRejectionsView | undefined) {
  if (!rejections) {
    return []
  }
  return REJECTION_LABELS.filter((entry) => (rejections[entry.key] ?? 0) > 0).map((entry) => ({
    label: entry.label,
    count: rejections[entry.key]
  }))
}

/** Aggregate of every queued claim's latest rejection funnel, tainted included. */
const funnelSummary = computed(() => {
  const totals: Record<string, number> = {}
  for (const entry of REJECTION_LABELS) {
    totals[entry.key] = 0
  }
  for (const claim of fleet.value.pending_claims ?? []) {
    for (const entry of REJECTION_LABELS) {
      totals[entry.key] += claim.last_rejections?.[entry.key] ?? 0
    }
  }
  return REJECTION_LABELS.filter((entry) => totals[entry.key] > 0).map((entry) => ({
    label: entry.label,
    count: totals[entry.key]
  }))
})

function goClaim(claim: PendingClaimView): void {
  navigateTo(runNodeHref(claim.run_id, claim.node_addr))
}

function formatMilliCPU(milli: number): string {
  return (milli / 1000).toFixed(1)
}

function formatMiB(bytes: number): string {
  const gib = bytes / (1024 * 1024 * 1024)
  return `${gib.toFixed(1)} GiB`
}

function formatDeviceMemory(bytes: number | undefined): string {
  if (!bytes) {
    return '—'
  }
  return formatMiB(bytes)
}
</script>

<template>
  <section class="workers">
    <header class="workers-head">
      <div>
        <h2>Workers</h2>
        <p class="muted">
          Read-only fleet capacity from the process registry. Polls every {{ POLL_INTERVAL_MS / 1000 }}s
          while this tab is visible.
        </p>
      </div>
      <div class="workers-controls">
        <label class="control">
          <span class="muted">Search</span>
          <input
            v-model="keyword"
            data-testid="keyword-filter"
            type="search"
            placeholder="hostname, ip, runtime, pool…"
          />
        </label>
        <label class="control">
          <span class="muted">Runtime</span>
          <select v-model="runtimeFilter" data-testid="runtime-filter">
            <option value="">All runtimes</option>
            <option v-for="option in runtimeOptions" :key="option" :value="option">
              {{ option }}
            </option>
          </select>
        </label>
        <label class="control">
          <span class="muted">Taints</span>
          <select v-model="taintFilter" data-testid="taint-filter">
            <option v-for="option in TAINT_FILTER_OPTIONS" :key="option.value" :value="option.value">
              {{ option.label }}
            </option>
          </select>
        </label>
        <label class="control toggle">
          <input v-model="nestedVirtOnly" type="checkbox" data-testid="nested-virt-filter" />
          <span>Nested Virt Only</span>
        </label>
        <label class="control toggle">
          <input v-model="includeDead" type="checkbox" data-testid="include-dead" />
          <span>Include Dead</span>
        </label>
      </div>
    </header>

    <section class="kpi-grid">
      <article class="card kpi">
        <div class="kpi-value">{{ visibleWorkers.length }}</div>
        <div class="muted">Visible workers</div>
      </article>
      <article class="card kpi">
        <div class="kpi-value">{{ healthyCount }}</div>
        <div class="muted">Healthy</div>
      </article>
      <article class="card kpi">
        <div class="kpi-value">{{ fleet.pending_queue_depth }}</div>
        <div class="muted">Pending queue depth</div>
      </article>
      <article class="card kpi">
        <div class="kpi-value">{{ reservedGPUCount }}</div>
        <div class="muted">Reserved for Queue #1</div>
      </article>
    </section>

    <section v-if="fleet.pending_claims?.length" class="card funnel" data-testid="placement-funnel">
      <header class="funnel-head">
        <h3>Placement Failures Funnel</h3>
        <button type="button" class="link" @click="funnelCollapsed = !funnelCollapsed">
          {{ funnelCollapsed ? 'Expand' : 'Collapse' }}
        </button>
      </header>
      <div v-if="funnelSummary.length" class="badges" data-testid="funnel-summary">
        <span
          v-for="badge in funnelSummary"
          :key="badge.label"
          data-testid="funnel-summary-badge"
          class="badge warn"
          >{{ badge.count }} {{ badge.label }}</span
        >
      </div>
      <div v-if="!funnelCollapsed" class="funnel-grid">
        <article v-for="claim in fleet.pending_claims" :key="claim.lease_key" class="funnel-item">
          <button type="button" class="link funnel-run" data-testid="funnel-run" @click="goClaim(claim)">
            {{ claim.run_id || claim.lease_key }}
          </button>
          <div class="funnel-node mono muted">{{ claim.node_addr || '—' }}</div>
          <div class="funnel-meta muted">
            attempts {{ claim.attempts }} · cpu {{ formatMilliCPU(claim.milli_cpu) }} ·
            mem {{ formatMiB(claim.memory_bytes) }}
            <template v-if="claim.requested_gpu_count"> · gpu {{ claim.requested_gpu_count }}</template>
            <template v-if="claim.required_arch"> · arch {{ claim.required_arch }}</template>
          </div>
          <div class="badges">
            <span
              v-for="badge in rejectionBadges(claim.last_rejections)"
              :key="badge.label"
              data-testid="rejection-badge"
              class="badge warn"
              >{{ badge.count }} {{ badge.label }}</span
            >
          </div>
        </article>
      </div>
    </section>

    <div v-if="errorMessage" class="card error" role="alert">
      Failed to load workers: {{ errorMessage }}
    </div>
    <div v-else-if="loading" class="muted">Loading workers…</div>
    <div v-else-if="visibleWorkers.length === 0" class="card empty">
      No workers matched this filter.
    </div>

    <div class="card-grid">
      <article
        v-for="worker in visibleWorkers"
        :key="worker.process_id"
        class="card worker-card"
        :data-testid="`worker-card-${worker.process_id}`"
      >
        <header class="worker-head">
          <div class="worker-head-main">
            <div class="mono worker-id">{{ worker.process_id }}</div>
            <div class="muted worker-app">{{ worker.app_id || '—' }}</div>
            <div v-if="workerHostname(worker) || workerIP(worker)" class="worker-host-meta" data-testid="worker-host-meta">
              <span v-if="workerHostname(worker)" class="mono worker-hostname" data-testid="worker-hostname">{{
                workerHostname(worker)
              }}</span>
              <span v-if="workerHostname(worker) && workerIP(worker)" class="worker-host-sep">·</span>
              <button
                v-if="workerIP(worker)"
                type="button"
                class="mono worker-ip-copy link"
                data-testid="worker-ip"
                :title="`Copy IP ${workerIP(worker)}`"
                @click="copyWorkerIP(worker)"
              >
                {{ copiedIPWorkerId === worker.process_id ? 'Copied' : workerIP(worker) }}
              </button>
            </div>
          </div>
          <span class="status" :class="`status-${worker.status.toLowerCase()}`">{{ worker.status }}</span>
        </header>

        <div class="capabilities">
          <div class="pill-row" data-testid="runtime-pills">
            <span v-for="pill in runtimePills(worker)" :key="pill" class="pill runtime-pill">{{
              pill
            }}</span>
            <span
              data-testid="nested-virt-badge"
              class="pill virt-pill"
              :class="supportsNestedVirt(worker) ? 'is-enabled' : 'is-disabled'"
            >
              {{ supportsNestedVirt(worker) ? 'Nested Virt: On' : 'Nested Virt: Off' }}
            </span>
          </div>
          <div v-if="metaPills(worker).length" class="pill-row" data-testid="meta-pills">
            <span v-for="pill in metaPills(worker)" :key="pill.key" class="pill meta-pill"
              >{{ pill.key }}: {{ pill.value }}</span
            >
          </div>
        </div>

        <div class="taints" data-testid="worker-taints">
          <div class="taint-row">
            <span
              v-if="workerTaints(worker).length === 0"
              class="taint-empty muted"
              data-testid="worker-untainted"
              >Untainted</span
            >
            <span v-for="token in workerTaints(worker)" :key="token" class="pill taint-pill">
              <span class="taint-token">{{ token }}</span>
              <button
                v-if="!isDeadWorker(worker)"
                type="button"
                class="taint-remove"
                :data-testid="`remove-taint-${token}`"
                :disabled="isTaintBusy(worker)"
                :title="`Remove taint ${token}`"
                @click="removeTaint(worker, token)"
              >
                ×
              </button>
            </span>
            <span
              v-if="isDrainedWorker(worker)"
              class="pill taint-drained"
              data-testid="worker-drained-badge"
              >Drained</span
            >
            <span
              v-else-if="isDrainingWorker(worker)"
              class="pill taint-draining"
              data-testid="worker-draining-badge"
              >Draining ({{ worker.resources.active_slots }} active)</span
            >
            <span
              v-if="isShuttingDownWorker(worker)"
              class="pill taint-shutdown"
              data-testid="worker-shutting-down-badge"
              >Shutting Down</span
            >
          </div>
          <div v-if="!isDeadWorker(worker)" class="taint-actions">
            <button
              v-if="workerTaints(worker).length > 0"
              type="button"
              class="link taint-action"
              data-testid="clear-worker-taints"
              :disabled="isTaintBusy(worker)"
              @click="clearTaints(worker)"
            >
              Clear Taints
            </button>
            <template v-if="addingTaintFor === worker.process_id">
              <input
                v-model="addTaintInput"
                data-testid="add-taint-input"
                class="taint-input"
                type="text"
                placeholder="upgrading, canary"
                @keydown.enter.prevent="submitAddTaint(worker)"
                @keydown.esc.prevent="cancelAddTaint"
              />
              <button
                type="button"
                class="link taint-action"
                data-testid="submit-add-taint"
                :disabled="isTaintBusy(worker)"
                @click="submitAddTaint(worker)"
              >
                Add
              </button>
              <button
                type="button"
                class="link taint-action"
                data-testid="cancel-add-taint"
                @click="cancelAddTaint"
              >
                Cancel
              </button>
            </template>
            <button
              v-else
              type="button"
              class="link taint-action"
              data-testid="open-add-taint"
              :disabled="isTaintBusy(worker)"
              @click="openAddTaint(worker)"
            >
              + Taint
            </button>
            <span
              v-if="addTaintError && addingTaintFor === worker.process_id"
              class="taint-error"
              data-testid="taint-validation-error"
              role="alert"
              >{{ addTaintError }}</span
            >
            <span
              v-if="taintActionError(worker)"
              class="taint-error"
              data-testid="taint-write-error"
              role="alert"
              >{{ taintActionError(worker) }}</span
            >
          </div>
        </div>

        <div v-if="worker.reserved_for_drain" class="reserved" data-testid="reserved-for-drain">
          Reserved for Queue #1
        </div>

        <div class="bar-block">
          <div class="bar-label muted">
            <span>CPU</span>
            <span class="mono"
              >{{ formatMilliCPU(worker.resources.used_milli_cpu) }} /
              {{ formatMilliCPU(worker.resources.allocatable_milli_cpu) }} cores</span
            >
          </div>
          <div class="bar">
            <span
              v-for="lease in worker.active_leases"
              :key="`cpu-${lease.lease_key}`"
              class="bar-seg cpu"
              :data-lease-key="lease.lease_key"
              :class="{ 'is-run-active': isRunActive(lease) }"
              :style="{ width: leasePercent(lease.milli_cpu, worker.resources.allocatable_milli_cpu) }"
              :title="leaseTitle(lease)"
              @mouseenter="onSegmentEnter(lease)"
              @mouseleave="onSegmentLeave"
              @click="activateLease(worker, lease)"
            />
            <span
              v-if="worker.reserved_for_drain"
              class="bar-seg drain-ghost"
              data-testid="drain-ghost-cpu"
              :style="{
                width: drainGhostPercent(
                  worker.reserved_for_drain!.milli_cpu,
                  worker.resources.used_milli_cpu,
                  worker.resources.allocatable_milli_cpu
                )
              }"
            />
          </div>
        </div>

        <div class="bar-block">
          <div class="bar-label muted">
            <span>Memory</span>
            <span class="mono"
              >{{ formatMiB(worker.resources.used_memory_bytes) }} /
              {{ formatMiB(worker.resources.allocatable_memory_bytes) }}</span
            >
          </div>
          <div class="bar">
            <span
              v-for="lease in worker.active_leases"
              :key="`mem-${lease.lease_key}`"
              class="bar-seg memory"
              :data-lease-key="lease.lease_key"
              :class="{ 'is-run-active': isRunActive(lease) }"
              :style="{ width: leasePercent(lease.memory_bytes, worker.resources.allocatable_memory_bytes) }"
              :title="leaseTitle(lease)"
              @mouseenter="onSegmentEnter(lease)"
              @mouseleave="onSegmentLeave"
              @click="activateLease(worker, lease)"
            />
            <span
              v-if="worker.reserved_for_drain"
              class="bar-seg drain-ghost"
              data-testid="drain-ghost-memory"
              :style="{
                width: drainGhostPercent(
                  worker.reserved_for_drain!.memory_bytes,
                  worker.resources.used_memory_bytes,
                  worker.resources.allocatable_memory_bytes
                )
              }"
            />
          </div>
        </div>

        <div class="slots muted">
          slots {{ worker.resources.active_slots }} / {{ worker.resources.max_concurrency }}
        </div>

        <section v-for="group in deviceGroups(worker)" :key="group.key" class="gpu-group">
          <div class="gpu-head" data-testid="gpu-header">
            <span class="mono">{{ group.vendor }}/{{ group.type }}</span>
            <span class="muted">{{ gpuHeaderText(worker, group) }}</span>
          </div>
          <div class="gpu-tiles">
            <article
              v-for="device in group.devices"
              :key="device.id"
              class="gpu-tile"
              :class="deviceClasses(device, worker)"
              :data-device-id="device.id"
            >
              <div class="mono gpu-id">{{ device.id }}</div>
              <div class="muted gpu-model">
                {{ device.model || group.type }} · {{ formatDeviceMemory(device.memory_bytes) }}
                <template v-if="device.is_mig"> · MIG</template>
              </div>
              <div v-if="!device.healthy" class="gpu-bad">
                Unhealthy<template v-if="device.health_desc"> · {{ device.health_desc }}</template>
              </div>
              <div v-else-if="device.leased_by_key" class="gpu-lease mono">
                {{ device.run_id || '—' }} · {{ device.node_addr || '—' }}
              </div>
              <div v-else class="gpu-free muted">Free</div>
            </article>
          </div>
        </section>

        <div class="leases">
          <button type="button" class="link" data-testid="lease-toggle" @click="toggleLeases(worker.process_id)">
            Active Leases ({{ leaseTotal(worker) }})
          </button>
          <ul v-if="expandedLeases[worker.process_id]" class="lease-list" data-testid="lease-list">
            <li
              v-for="lease in worker.active_leases"
              :key="lease.lease_key"
              class="lease-row"
              data-testid="lease-row"
              @click="activateLease(worker, lease)"
            >
              <span class="mono">{{ lease.run_id || lease.lease_key }}</span>
              <span class="mono muted">{{ lease.node_addr || '—' }}</span>
              <span class="mono muted"
                >cpu {{ formatMilliCPU(lease.milli_cpu) }} · mem {{ formatMiB(lease.memory_bytes) }}</span
              >
            </li>
          </ul>
        </div>

        <div v-if="selectedLeaseFor(worker)" class="touch-strip" data-testid="touch-lease-strip">
          <div class="touch-meta">
            <span class="mono">{{ selectedLeaseFor(worker)!.run_id || '—' }}</span>
            <span class="mono muted">{{ selectedLeaseFor(worker)!.node_addr || '—' }}</span>
          </div>
          <button type="button" class="primary" @click="goLease(selectedLeaseFor(worker)!)">
            跳转节点 ↗
          </button>
        </div>
      </article>
    </div>
  </section>
</template>

<style scoped>
.workers {
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 12px;
}

.workers-head {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  align-items: flex-end;
  justify-content: space-between;
}

.workers-head h2 {
  margin: 0;
  font-size: 18px;
}

.workers-head p {
  margin: 4px 0 0;
  font-size: 12px;
}

.workers-controls {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  align-items: flex-end;
}

.control {
  display: flex;
  flex-direction: column;
  gap: 2px;
  font-size: 11px;
}

.control.toggle {
  flex-direction: row;
  align-items: center;
  gap: 6px;
  min-height: 36px;
}

.control input[type='search'],
.control select {
  min-height: 32px;
  padding: 4px 8px;
  border: 1px solid var(--border);
  border-radius: 6px;
  background: var(--bg-1);
  color: var(--text-0);
}

.kpi-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 8px;
}

@media (min-width: 720px) {
  .kpi-grid {
    grid-template-columns: repeat(4, minmax(0, 1fr));
  }
}

.kpi {
  padding: 10px 12px;
}

.kpi-value {
  font-size: 20px;
  font-weight: 600;
}

.funnel {
  padding: 12px;
}

.funnel-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.funnel-head h3 {
  margin: 0;
  font-size: 14px;
}

.funnel-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 8px;
  margin-top: 8px;
}

@media (min-width: 900px) {
  .funnel-grid {
    grid-template-columns: repeat(auto-fill, minmax(280px, 1fr));
  }
}

.funnel-item {
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 8px;
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
}

.funnel-run {
  text-align: left;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.funnel-node,
.funnel-meta {
  font-size: 11px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.badges {
  display: flex;
  flex-wrap: wrap;
  gap: 4px;
}

.card-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(min(100%, 340px), 1fr));
  gap: 12px;
}

.worker-card {
  padding: 12px;
  display: flex;
  flex-direction: column;
  gap: 8px;
  min-width: 0;
}

.worker-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 8px;
}

.worker-head-main {
  min-width: 0;
}

.worker-host-meta {
  display: flex;
  align-items: baseline;
  gap: 4px;
  font-size: 11px;
  min-width: 0;
}

.worker-hostname {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.worker-host-sep {
  color: var(--text-2);
  font-size: 11px;
}

.worker-ip-copy {
  background: none;
  border: 0;
  padding: 0;
  font-size: 11px;
  cursor: pointer;
  white-space: nowrap;
}

.worker-id {
  font-size: 13px;
  font-weight: 600;
  word-break: break-all;
}

.worker-app {
  font-size: 11px;
}

.status {
  font-size: 11px;
  padding: 2px 8px;
  border-radius: 999px;
  border: 1px solid var(--border);
}

.status-healthy {
  color: var(--ok);
  border-color: var(--ok);
}

.status-suspect {
  color: var(--warn);
  border-color: var(--warn);
}

.status-dead {
  color: var(--danger);
  border-color: var(--danger);
}

.capabilities {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.pill-row {
  display: flex;
  flex-wrap: nowrap;
  gap: 4px;
  overflow-x: auto;
}

.pill {
  font-size: 10px;
  padding: 2px 6px;
  border-radius: 999px;
  border: 1px solid var(--border);
  white-space: nowrap;
}

.runtime-pill {
  background: var(--bg-2);
  color: var(--text-0);
}

.meta-pill {
  color: var(--text-2);
}

.virt-pill.is-enabled {
  border-color: var(--ok, #2ea043);
  color: var(--ok, #2ea043);
  font-weight: 600;
}

.virt-pill.is-disabled {
  opacity: 0.72;
}

.taints {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 6px 8px;
  border: 1px solid var(--border);
  border-left: 3px solid var(--warn);
  border-radius: 6px;
  background: var(--bg-2);
}

.taint-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px;
}

.taint-empty {
  font-size: 11px;
}

.taint-pill {
  display: inline-flex;
  align-items: center;
  gap: 2px;
  border-color: var(--warn);
  color: var(--warn);
  background: transparent;
}

.taint-remove {
  margin: 0;
  padding: 0 0 0 2px;
  border: none;
  background: none;
  color: inherit;
  font-size: 12px;
  line-height: 1;
  cursor: pointer;
  opacity: 0.75;
}

.taint-remove:hover:not(:disabled) {
  color: var(--danger);
  opacity: 1;
}

.taint-remove:disabled {
  cursor: not-allowed;
  opacity: 0.35;
}

.taint-drained {
  border-color: var(--ok);
  color: var(--ok);
  background: transparent;
  font-weight: 600;
}

.taint-draining {
  border-color: var(--warn);
  color: var(--warn);
  background: transparent;
}

.taint-shutdown {
  border-color: var(--warn);
  color: var(--warn);
  background: transparent;
  font-weight: 600;
}

.taint-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}

.taint-action {
  font-size: 11px;
}

.taint-action:disabled {
  cursor: not-allowed;
  opacity: 0.45;
}

.taint-input {
  min-width: 140px;
  padding: 2px 6px;
  font-size: 11px;
}

.taint-error {
  color: var(--danger);
  font-size: 10px;
}

.reserved {
  font-size: 11px;
  padding: 4px 8px;
  border-radius: 6px;
  border: 1px dashed var(--warn);
  color: var(--warn);
}

.bar-block {
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.bar-label {
  display: flex;
  justify-content: space-between;
  font-size: 10px;
}

.bar {
  display: flex;
  align-items: stretch;
  height: 10px;
  border-radius: 4px;
  background: var(--bg-2);
  overflow: hidden;
}

/* A per-lease slice can be a fraction of a percent; keep it visible and tappable. */
.bar-seg {
  min-width: 6px;
  cursor: pointer;
  transition: opacity 120ms ease;
}

.bar-seg.cpu {
  background: var(--accent);
}

.bar-seg.memory {
  background: var(--purple);
}

.bar-seg.is-run-active {
  outline: 1px solid var(--accent-strong);
  opacity: 1;
}

.bar-seg.drain-ghost {
  cursor: default;
  background: repeating-linear-gradient(
    45deg,
    var(--warn) 0,
    var(--warn) 3px,
    transparent 3px,
    transparent 6px
  );
  border-left: 1px dashed var(--warn);
}

.slots {
  font-size: 11px;
}

.gpu-group {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.gpu-head {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  font-size: 11px;
}

.gpu-tiles {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(136px, 1fr));
  gap: 6px;
}

.gpu-tile {
  border: 1px solid var(--border);
  border-radius: 6px;
  padding: 6px;
  font-size: 10px;
  min-width: 0;
}

.gpu-tile.is-leased {
  border-color: var(--accent);
}

.gpu-tile.is-unhealthy {
  border-color: var(--danger);
  color: var(--danger);
}

.gpu-tile.is-run-hot {
  background: var(--bg-2);
}

.gpu-id {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.gpu-model {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.gpu-lease {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.gpu-bad {
  font-weight: 600;
}

.leases {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.lease-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.lease-row {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  align-items: center;
  min-height: 36px;
  padding: 4px 6px;
  border: 1px solid var(--border);
  border-radius: 6px;
  font-size: 10px;
  cursor: pointer;
}

.touch-strip {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  align-items: center;
  justify-content: space-between;
  min-height: 36px;
  padding: 6px 8px;
  border: 1px solid var(--accent);
  border-radius: 6px;
  background: var(--bg-2);
}

.touch-meta {
  display: flex;
  flex-direction: column;
  gap: 2px;
  font-size: 11px;
  min-width: 0;
}

.error {
  padding: 10px 12px;
  border-color: var(--danger);
  color: var(--danger);
}

.empty {
  padding: 16px;
}

.link {
  background: none;
  border: none;
  padding: 0;
  color: var(--accent);
  cursor: pointer;
  font-size: 12px;
}
</style>
