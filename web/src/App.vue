<script setup lang="ts">
import { computed, defineAsyncComponent, onMounted, onUnmounted, ref } from 'vue'
import * as api from './api/client'
import type { WSConnectionHandle } from './api/client'
import type { SystemPauseState } from './api/types'
import { currentRoute, navigateTo } from './router'
import RunsView from './views/RunsView.vue'
import DecisionsView from './views/DecisionsView.vue'
import SettingsView from './views/SettingsView.vue'

// The run workspace (DAG canvas + inline panels + log tables) is by far the heaviest surface, so it
// stays in its own chunk and is only fetched when an operator opens a run: the shell paints and the
// list views stay interactive while that chunk downloads.
const RunDetailView = defineAsyncComponent(() => import('./views/RunDetailView.vue'))
// Fleet observability is an occasional inspection surface (poll-only, no websocket), so it also
// stays out of the shell chunk and is fetched on first navigation to `/workers`.
const WorkersView = defineAsyncComponent(() => import('./views/WorkersView.vue'))
// The three list/form views are deliberately part of the shell chunk. Navigation to them is
// expected to paint within the same tick (009/QC-007 asserts the Decisions surface right after a
// single flush), and a lazily fetched chunk can never resolve that fast.

const RUN_EVENT_TOPICS = ['sofa.run.events', 'sofa.system.events']
// A burst of run events (a fan-out of node transitions) refreshes the badge once, not once per frame.
const PENDING_COUNT_COALESCE_MS = 300

const tokenInput = ref(api.getApiToken())
const tokenSaved = ref(Boolean(api.getApiToken()))
const showTokenDialog = ref(false)
const pendingDecisionCount = ref(0)
const isNarrow = ref(false)
const EMPTY_SYSTEM_PAUSE: SystemPauseState = {
  paused: false,
  estop: false,
  global_paused_count: 0,
  manual_paused_count: 0,
  worker_acks: [],
  unreachable_workers: []
}
const systemPause = ref<SystemPauseState>({ ...EMPTY_SYSTEM_PAUSE })
const systemPauseBusy = ref(false)
const systemPauseError = ref('')
const estopModalOpen = ref(false)
const estopReason = ref('')
const systemPauseFailedEntries = computed<Array<[string, string]>>(() => {
  const raw = systemPause.value.failed_runs as unknown
  if (Array.isArray(raw)) {
    return raw.map((runId) => [String(runId), ''] as [string, string])
  }
  if (raw && typeof raw === 'object') {
    return Object.entries(raw as Record<string, unknown>).map(([runId, reason]) => [
      runId,
      String(reason ?? '')
    ])
  }
  return []
})

let wsHandle: WSConnectionHandle | null = null
let countTimer: ReturnType<typeof setTimeout> | null = null
// Set when a frame arrives inside an open coalesce window: the timer guarantees a trailing
// refresh, so a delete transition inside the window can never be dropped forever.
let countTrailing = false
let narrowQuery: MediaQueryList | null = null
// Only the newest pending-count request may publish its result, so a slow
// response can never resurrect an obsolete badge count.
let countGeneration = 0
// Monotonic request sequence for GET /api/v1/system/pause; only the newest load may publish.
let systemPauseLoadSeq = 0

async function fetchPendingDecisionCount(): Promise<number> {
  // A truncated test double (or an older client bundle) may not expose the count endpoint at all;
  // reading the property itself can throw on a mocked module namespace, so guard the access.
  let countEndpoint: (() => Promise<number>) | undefined
  try {
    const candidate = (api as unknown as Record<string, unknown>).getPendingDecisionCount
    if (typeof candidate === 'function') {
      countEndpoint = candidate as () => Promise<number>
    }
  } catch {
    countEndpoint = undefined
  }
  if (countEndpoint) {
    return countEndpoint()
  }
  const cards = await api.listDecisions({ status: 'PENDING' })
  return cards.length
}

async function loadPendingDecisionCount() {
  const startedAt = ++countGeneration
  try {
    const count = await fetchPendingDecisionCount()
    if (startedAt !== countGeneration) return
    pendingDecisionCount.value = count
  } catch {
    if (startedAt !== countGeneration) return
    pendingDecisionCount.value = 0
  }
}

/**
 * Trailing-guaranteed coalescer: the first frame refreshes immediately and every frame inside the
 * window folds into a trailing refresh, so a 10-event burst costs two requests at most and the
 * latest transition (for example DELETING -> DELETED) is never dropped.
 */
function schedulePendingDecisionCount() {
  if (countTimer !== null) {
    countTrailing = true
    return
  }
  countTimer = setTimeout(() => {
    countTimer = null
    if (countTrailing) {
      countTrailing = false
      schedulePendingDecisionCount()
    }
  }, PENDING_COUNT_COALESCE_MS)
  void loadPendingDecisionCount()
}

/** A direct UI mutation (delete) refreshes now and preserves an open window's trailing pass. */
function refreshPendingDecisionCountAfterDelete() {
  if (countTimer !== null) {
    countTrailing = true
  }
  void loadPendingDecisionCount()
}

function clearCountTimer() {
  countTrailing = false
  if (countTimer === null) return
  clearTimeout(countTimer)
  countTimer = null
}

function handleRunDeleted() {
  refreshPendingDecisionCountAfterDelete()
}

function handleRunDetailDeleteAccepted() {
  refreshPendingDecisionCountAfterDelete()
}

function handleRunDetailDeleted() {
  navigateTo('/runs')
}

function isStaleSystemPauseState(
  incoming: Partial<SystemPauseState>,
  current: SystemPauseState
): boolean {
  const incomingGeneration = Number(incoming.generation ?? 0)
  const currentGeneration = Number(current.generation ?? 0)
  if (incomingGeneration !== currentGeneration) {
    return incomingGeneration < currentGeneration
  }
  const incomingRevision = Number(incoming.revision ?? 0)
  const currentRevision = Number(current.revision ?? 0)
  if (incomingRevision !== currentRevision) {
    return incomingRevision < currentRevision
  }
  const incomingUpdated = Date.parse(incoming.updated_at ?? '')
  const currentUpdated = Date.parse(current.updated_at ?? '')
  if (Number.isNaN(incomingUpdated) || Number.isNaN(currentUpdated)) return false
  return incomingUpdated < currentUpdated
}

function applySystemPauseState(resp: Partial<SystemPauseState> | null | undefined) {
  if (!resp) return
  // A GET snapshot that started before a newer broadcast must never roll the banner backwards.
  if (isStaleSystemPauseState(resp, systemPause.value)) return
  systemPause.value = {
    paused: resp.paused === true,
    estop: resp.estop === true,
    pause_source: resp.pause_source,
    killed_leases: resp.killed_leases,
    worker_acks: resp.worker_acks,
    unreachable_workers: resp.unreachable_workers,
    worker_estop_status: resp.worker_estop_status,
    worker_discovery_error: resp.worker_discovery_error,
    registry_latch_error: resp.registry_latch_error,
    reason: resp.reason,
    grace_seconds: resp.grace_seconds,
    immediate: resp.immediate,
    paused_at: resp.paused_at,
    updated_at: resp.updated_at,
    global_paused_count: Number(resp.global_paused_count ?? 0),
    manual_paused_count: Number(resp.manual_paused_count ?? 0),
    affected_run_ids: resp.affected_run_ids,
    resumed_run_ids: resp.resumed_run_ids,
    failed_runs: resp.failed_runs,
    generation: resp.generation,
    revision: resp.revision,
    pending_run_ids: resp.pending_run_ids,
    pending_count: resp.pending_count,
    applied_run_ids: resp.applied_run_ids,
    error_code: resp.error_code,
    error_message: resp.error_message
  }
  systemPausePollFailures = 0
  scheduleSystemPausePoll()
}

const SYSTEM_PAUSE_POLL_MS = 1000
const SYSTEM_PAUSE_POLL_MAX_MS = 10000
let systemPausePollTimer: ReturnType<typeof setTimeout> | null = null
let systemPausePollFailures = 0

function clearSystemPausePoll() {
  if (systemPausePollTimer === null) return
  clearTimeout(systemPausePollTimer)
  systemPausePollTimer = null
}

function systemPausePollDelay() {
  if (systemPausePollFailures <= 0) return SYSTEM_PAUSE_POLL_MS
  const delay = SYSTEM_PAUSE_POLL_MS * 2 ** Math.min(systemPausePollFailures - 1, 8)
  return Math.min(delay, SYSTEM_PAUSE_POLL_MAX_MS)
}

/** Bounded authoritative refresh while a global transition still has pending targets. */
function scheduleSystemPausePoll() {
  clearSystemPausePoll()
  const pending = Number(
    systemPause.value.pending_count ?? systemPause.value.pending_run_ids?.length ?? 0
  )
  if (pending <= 0) return
  systemPausePollTimer = setTimeout(() => {
    systemPausePollTimer = null
    void loadSystemPause()
  }, systemPausePollDelay())
}

const systemPausePendingCount = computed(() =>
  Number(systemPause.value.pending_count ?? systemPause.value.pending_run_ids?.length ?? 0)
)

async function loadSystemPause() {
  const requestSeq = ++systemPauseLoadSeq
  try {
    const resp = await api.getSystemPause()
    if (requestSeq !== systemPauseLoadSeq) return
    systemPausePollFailures = 0
    applySystemPauseState(resp)
  } catch {
    // The status endpoint may be unavailable on older servers; keep the default unpaused state.
    // If a transition is still pending, keep polling with bounded backoff instead of disarming
    // the fallback after a single transient failure.
    if (systemPausePendingCount.value > 0) {
      systemPausePollFailures++
      scheduleSystemPausePoll()
    }
  }
}

async function toggleSystemPause() {
  if (systemPauseBusy.value) return
  systemPauseBusy.value = true
  systemPauseError.value = ''
  try {
    const resp = systemPause.value.paused ? await api.systemResume() : await api.systemPause()
    applySystemPauseState(resp)
  } catch (err) {
    systemPauseError.value = err instanceof Error ? err.message : 'System pause request failed'
  } finally {
    systemPauseBusy.value = false
  }
}

function openEstopModal() {
  estopReason.value = ''
  estopModalOpen.value = true
}

function closeEstopModal() {
  estopModalOpen.value = false
}

async function confirmEmergencyStop() {
  if (systemPauseBusy.value) return
  systemPauseBusy.value = true
  systemPauseError.value = ''
  try {
    const resp = await api.systemEmergencyStop(estopReason.value)
    estopModalOpen.value = false
    applySystemPauseState(resp)
  } catch (err) {
    systemPauseError.value = err instanceof Error ? err.message : 'Emergency stop request failed'
  } finally {
    systemPauseBusy.value = false
  }
}

function startDecisionFeed() {
  wsHandle?.close()
  wsHandle = api.connectWS(
    undefined,
    {
      onEvent: (ev) => {
        if (ev.topic === 'sofa.run.events') {
          schedulePendingDecisionCount()
        }
        if (ev.topic === 'sofa.system.events' && ev.type === 'system_pause_changed') {
          applySystemPauseState(ev.payload as Partial<SystemPauseState>)
        }
      },
      onStatusChange: (status) => {
        // Every connect/reconnect reconciles any pause/resume broadcast missed while offline.
        if (status === 'open') {
          void loadSystemPause()
        }
      }
    },
    { topics: RUN_EVENT_TOPICS }
  )
}

// Credentials changed: invalidate in-flight counts bound to the old token,
// reset the badge and reconnect the event feed with the current credentials.
function refreshDecisionFeed() {
  countGeneration += 1
  clearCountTimer()
  pendingDecisionCount.value = 0
  startDecisionFeed()
  void loadPendingDecisionCount()
  void loadSystemPause()
}

function syncNarrow() {
  isNarrow.value = Boolean(narrowQuery?.matches)
}

onMounted(() => {
  if (typeof window.matchMedia === 'function') {
    narrowQuery = window.matchMedia('(max-width: 767px)')
    syncNarrow()
    narrowQuery.addEventListener?.('change', syncNarrow)
  }
  void loadPendingDecisionCount()
  void loadSystemPause()
  startDecisionFeed()
})

onUnmounted(() => {
  countGeneration += 1
  clearCountTimer()
  clearSystemPausePoll()
  narrowQuery?.removeEventListener?.('change', syncNarrow)
  narrowQuery = null
  wsHandle?.close()
  wsHandle = null
})

function saveToken() {
  api.setApiToken(tokenInput.value)
  tokenSaved.value = Boolean(api.getApiToken())
  showTokenDialog.value = false
  refreshDecisionFeed()
}

function removeToken() {
  api.clearApiToken()
  tokenInput.value = ''
  tokenSaved.value = false
  showTokenDialog.value = false
  refreshDecisionFeed()
}
</script>

<template>
  <div class="shell">
    <header class="topbar" :class="{ 'is-narrow': isNarrow }">
      <div class="row topbar-nav">
        <strong class="brand mono">sofa</strong>
        <nav class="row nav-links">
          <button
            type="button"
            :class="{ primary: currentRoute.name === 'runs' || currentRoute.name === 'run-detail' }"
            @click="navigateTo('/runs')"
          >
            Runs
          </button>
          <button
            type="button"
            :class="{ primary: currentRoute.name === 'decisions' }"
            @click="navigateTo('/decisions')"
          >
            Decisions
            <span
              v-if="pendingDecisionCount > 0"
              class="badge pending-decisions-badge"
              data-testid="pending-decisions-badge"
              >{{ pendingDecisionCount }}</span
            >
          </button>
          <button
            type="button"
            :class="{ primary: currentRoute.name === 'workers' }"
            @click="navigateTo('/workers')"
          >
            Workers
          </button>
          <button
            type="button"
            :class="{ primary: currentRoute.name === 'settings' }"
            @click="navigateTo('/settings')"
          >
            Settings
          </button>
        </nav>
      </div>

      <div class="row topbar-auth">
        <button
          type="button"
          class="system-estop-toggle"
          data-testid="system-estop-button"
          :disabled="systemPauseBusy || systemPause.estop === true"
          title="Emergency Stop: immediately hard-kill all worker workloads harness-first without checkpointing"
          @click="openEstopModal"
        >
          Emergency Stop
        </button>
        <button
          type="button"
          class="system-pause-toggle"
          :class="{ danger: systemPause.paused }"
          data-testid="system-pause-button"
          :disabled="systemPauseBusy"
          :title="
            systemPause.paused
              ? 'Resume all globally paused runs (manually paused runs stay paused)'
              : 'Pause all active runs and freeze new scheduling'
          "
          @click="toggleSystemPause"
        >
          {{ systemPause.paused ? 'Resume All' : 'Pause All' }}
        </button>
        <span
          class="auth-dot"
          :class="{ 'is-on': tokenSaved }"
          data-testid="auth-status-dot"
          :title="tokenSaved ? 'Session token loaded' : 'No session token'"
        />
        <span v-if="!isNarrow" class="badge">{{
          tokenSaved ? '****** (sessionStorage)' : 'Dev / No Token'
        }}</span>
        <button type="button" @click="showTokenDialog = !showTokenDialog">
          <template v-if="isNarrow">Auth</template>
          <template v-else>{{ showTokenDialog ? 'Close Auth' : 'API Token' }}</template>
        </button>
      </div>
    </header>

    <div
      v-if="systemPause.estop === true"
      class="system-estop-banner"
      role="alert"
      data-testid="system-estop-banner"
    >
      <div class="row system-estop-banner-text">
        <strong>EMERGENCY STOP ACTIVE</strong>
        <span class="muted">All worker workloads were hard-killed harness-first (no checkpoint).</span>
        <span v-if="systemPause.reason" class="muted">— {{ systemPause.reason }}</span>
        <span class="badge" data-testid="system-estop-killed-leases"
          >Killed leases: {{ systemPause.killed_leases ?? 0 }}</span
        >
        <span
          v-for="ack in systemPause.worker_acks ?? []"
          :key="ack.worker_app_id"
          class="badge"
          >{{ ack.worker_app_id }}: {{ ack.error ? ack.error : `${ack.killed_leases} killed` }}</span
        >
        <span
          v-if="systemPause.worker_estop_status === 'discovery_failed'"
          class="badge"
          data-testid="system-estop-discovery-failed"
          >Worker slots UNCONFIRMED — discovery failed{{
            systemPause.worker_discovery_error ? `: ${systemPause.worker_discovery_error}` : ''
          }}</span
        >
        <span
          v-else-if="systemPause.worker_estop_status === 'pending'"
          class="badge"
          data-testid="system-estop-pending"
          >Worker slot state unconfirmed (fan-out pending)</span
        >
        <span
          v-for="worker in systemPause.unreachable_workers ?? []"
          :key="worker"
          class="badge"
          data-testid="system-estop-unreachable"
          >Unreachable: {{ worker }}</span
        >
        <span
          v-if="systemPause.registry_latch_error"
          class="badge"
          data-testid="system-estop-registry-latch-error"
          >Registry latch pending: {{ systemPause.registry_latch_error }}</span
        >
      </div>
      <button
        type="button"
        class="primary"
        data-testid="system-estop-resume-button"
        :disabled="systemPauseBusy"
        @click="toggleSystemPause"
      >
        Resume All
      </button>
    </div>

    <div
      v-else-if="systemPause.paused"
      class="system-pause-banner"
      role="status"
      data-testid="system-pause-banner"
    >
      <div class="row system-pause-banner-text">
        <strong>System paused</strong>
        <span v-if="systemPause.reason" class="muted">— {{ systemPause.reason }}</span>
        <span class="badge" data-testid="system-global-paused-count"
          >Global paused: {{ systemPause.global_paused_count }}</span
        >
        <span class="badge" data-testid="system-manual-paused-count"
          >Manual paused: {{ systemPause.manual_paused_count }}</span
        >
        <span
          v-if="systemPausePendingCount > 0"
          class="badge"
          data-testid="system-pending-count"
          >Pending: {{ systemPausePendingCount }}</span
        >
      </div>
      <button
        type="button"
        class="primary"
        data-testid="system-resume-banner-button"
        :disabled="systemPauseBusy"
        @click="toggleSystemPause"
      >
        Resume All
      </button>
    </div>

    <div
      v-if="systemPauseFailedEntries.length"
      class="card system-pause-error"
      role="alert"
      data-testid="system-pause-failed-runs"
    >
      <strong>Pause/resume target failures</strong>
      <ul class="system-pause-failed">
        <li v-for="[runId, reason] in systemPauseFailedEntries" :key="runId">
          {{ runId }}<template v-if="reason">: {{ reason }}</template>
        </li>
      </ul>
    </div>

    <div v-if="systemPauseError" class="card system-pause-error" role="alert">
      {{ systemPauseError }}
    </div>

    <div
      v-if="estopModalOpen"
      class="modal-backdrop"
      data-testid="system-estop-modal"
      role="dialog"
      aria-modal="true"
    >
      <div class="card estop-modal">
        <strong>Confirm Emergency Stop</strong>
        <p class="muted">
          This immediately force-kills every active worker harness and sandbox container
          <strong>without checkpointing</strong>. Scheduling stays locked until Resume All.
        </p>
        <input
          v-model="estopReason"
          type="text"
          placeholder="Optional reason"
          data-testid="system-estop-reason"
        />
        <div class="row" style="justify-content: flex-end">
          <button type="button" data-testid="system-estop-cancel" @click="closeEstopModal">
            Cancel
          </button>
          <button
            type="button"
            class="danger"
            data-testid="system-estop-confirm"
            :disabled="systemPauseBusy"
            @click="confirmEmergencyStop"
          >
            Confirm Emergency Stop
          </button>
        </div>
      </div>
    </div>

    <div v-if="showTokenDialog" class="card token-dialog">
      <div class="row" style="justify-content: space-between">
        <div>
          <strong>Session ****** (<code>SOFA_API_TOKEN</code>)</strong>
          <div class="muted">Stored strictly in <code>window.sessionStorage</code> for this browser tab.</div>
        </div>
        <form class="row" @submit.prevent="saveToken">
          <input
            v-model="tokenInput"
            type="password"
            placeholder="Enter SOFA_API_TOKEN"
            autocomplete="off"
          />
          <button type="submit" class="primary">Save Token</button>
          <button type="button" class="danger" @click="removeToken">Clear</button>
        </form>
      </div>
    </div>

    <main class="content" :class="{ 'content-fullbleed': currentRoute.name === 'run-detail' }">
      <RunDetailView
        v-if="currentRoute.name === 'run-detail' && currentRoute.runId"
        :run-id="currentRoute.runId"
        @back="navigateTo('/runs')"
        @delete-accepted="handleRunDetailDeleteAccepted"
        @deleted="handleRunDetailDeleted"
      />
      <DecisionsView v-else-if="currentRoute.name === 'decisions'" />
      <WorkersView v-else-if="currentRoute.name === 'workers'" />
      <SettingsView v-else-if="currentRoute.name === 'settings'" />
      <RunsView v-else @deleted="handleRunDeleted" />
    </main>
  </div>
</template>

<style scoped>
.shell {
  height: 100vh;
  height: 100dvh;
  display: flex;
  flex-direction: column;
  min-height: 0;
}

.topbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 1rem;
  flex-wrap: wrap;
  padding: 0.75rem 1.25rem;
  background: var(--bg-1);
  border-bottom: 1px solid var(--border);
}

.brand {
  font-size: 1.15rem;
  color: var(--accent);
  margin-right: 0.5rem;
}

.token-dialog {
  margin: 1rem 1.25rem 0;
  border-color: var(--accent);
}

.system-estop-toggle {
  background: #b91c1c;
  border-color: #ef4444;
  color: #fef2f2;
  font-weight: 700;
}

.system-estop-banner {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 1rem;
  flex-wrap: wrap;
  padding: 0.75rem 1.25rem;
  background: #991b1b;
  color: #fef2f2;
  border-bottom: 2px solid #ef4444;
}

.system-estop-banner-text {
  gap: 0.5rem;
  flex-wrap: wrap;
}

.system-estop-banner .badge {
  background: rgba(0, 0, 0, 0.4);
  color: #fef2f2;
}

.system-estop-banner .muted {
  color: #fecaca;
}

.modal-backdrop {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.55);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 50;
}

.estop-modal {
  max-width: 480px;
  width: 90%;
  display: flex;
  flex-direction: column;
  gap: 0.75rem;
}

.system-pause-banner {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 1rem;
  flex-wrap: wrap;
  padding: 0.65rem 1.25rem;
  background: #7f1d1d;
  color: #fef2f2;
  border-bottom: 1px solid #b91c1c;
}

.system-pause-failed {
  display: flex;
  gap: 0.5rem;
  flex-wrap: wrap;
  margin: 0;
  padding-left: 1rem;
  font-size: 0.85rem;
}

.system-pause-banner .badge {
  background: rgba(0, 0, 0, 0.35);
  color: #fef2f2;
}

.system-pause-banner .muted {
  color: #fecaca;
}

.system-pause-banner-text {
  gap: 0.5rem;
  flex-wrap: wrap;
}

.system-pause-error {
  margin: 1rem 1.25rem 0;
  border-color: #dc2626;
  color: #fca5a5;
}

.pending-decisions-badge {
  margin-left: 0.35rem;
  background: #dc2626;
  color: #ffffff;
}

.auth-dot {
  width: 0.55rem;
  height: 0.55rem;
  border-radius: 999px;
  background: var(--text-2);
  box-shadow: 0 0 0 1px var(--border);
}

.auth-dot.is-on {
  background: var(--ok);
  box-shadow: 0 0 6px rgba(34, 197, 94, 0.65);
}

.content {
  padding: 1.25rem;
  max-width: 1280px;
  width: 100%;
  margin: 0 auto;
  flex: 1 1 auto;
  min-height: 0;
  overflow: auto;
}

/* The run workspace owns the whole viewport: no page gutter, no inner scroll trap. */
.content.content-fullbleed {
  max-width: none;
  padding: 0;
  overflow: hidden;
  display: flex;
}

.content.content-fullbleed > * {
  flex: 1 1 auto;
  min-width: 0;
  min-height: 0;
}

/* Mobile shell: one scrollable row of navigation, short auth label, tighter gutters. */
.topbar.is-narrow {
  flex-wrap: nowrap;
  overflow-x: auto;
  gap: 0.5rem;
  padding: 0.75rem;
}

.topbar.is-narrow .topbar-nav,
.topbar.is-narrow .nav-links {
  flex-wrap: nowrap;
  flex: 0 0 auto;
}

.topbar.is-narrow .topbar-auth {
  margin-left: auto;
  flex: 0 0 auto;
}
</style>
