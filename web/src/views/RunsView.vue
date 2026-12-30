<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue'
import {
  connectWS,
  deleteRun,
  listRuns,
  pauseRun,
  resumeRun,
  type WSConnectionHandle
} from '../api/client'
import type { DeleteRunResponse, RunStatus, RunSummary, WSEvent } from '../api/types'
import { navigateTo } from '../router'

const RUN_EVENT_TOPICS = ['sofa.run.events']
// A plan fan-out emits a burst of run transitions; one list refresh per burst keeps the table live
// without issuing an HTTP request per frame.
const REFRESH_DEBOUNCE_MS = 300

const emit = defineEmits<{
  (e: 'deleted', runId: string): void
}>()

const runs = ref<RunSummary[]>([])
const loading = ref(false)
const errorMessage = ref('')
const noticeMessage = ref('')
const statusFilter = ref<RunStatus | ''>('')
const namespaceFilter = ref('')
const openActionMenu = ref('')
// A run stays here from click until the async acknowledgement lands, so the row's buttons are
// disabled and labelled `Deleting…` without waiting for any server round trip.
const deletingRunIds = ref<Set<string>>(new Set())

let wsHandle: WSConnectionHandle | null = null
let refreshTimer: ReturnType<typeof setTimeout> | null = null
let loadSeq = 0
let snapshotInFlight = 0
let disposed = false
let wsSawDisconnect = false

function isDeleting(runId: string): boolean {
  return deletingRunIds.value.has(runId)
}

function setDeleting(runId: string, deleting: boolean) {
  // A fresh Set keeps the ref reactive; Vue cannot observe `Set.add` on the same instance.
  const next = new Set(deletingRunIds.value)
  if (deleting) {
    next.add(runId)
  } else {
    next.delete(runId)
  }
  deletingRunIds.value = next
}

/** A run is not actionable while its delete is in flight or already acknowledged as `DELETING`. */
function isRunLocked(run: RunSummary): boolean {
  return isDeleting(run.run_id) || run.status === 'DELETING'
}

function clearRefreshTimer() {
  if (refreshTimer === null) return
  clearTimeout(refreshTimer)
  refreshTimer = null
}

async function loadRuns() {
  clearRefreshTimer()
  const seq = ++loadSeq
  const isCurrent = () => !disposed && seq === loadSeq
  snapshotInFlight += 1
  loading.value = true
  errorMessage.value = ''
  try {
    const loaded = await listRuns({
      namespace: namespaceFilter.value,
      status: statusFilter.value
    })
    if (!isCurrent()) return
    runs.value = Array.isArray(loaded) ? loaded : []
  } catch (err) {
    if (!isCurrent()) return
    errorMessage.value = err instanceof Error ? err.message : 'Failed to list runs'
  } finally {
    snapshotInFlight -= 1
    if (isCurrent()) loading.value = false
  }
}

const RUN_STATUSES: ReadonlySet<string> = new Set<RunStatus>([
  'PENDING',
  'RUNNING',
  'WAITING_HUMAN',
  'PAUSING',
  'PAUSED',
  'SUCCEEDED',
  'FAILED',
  'DELETING',
  'DELETED'
])

function asRunStatus(value: unknown): RunStatus | null {
  return typeof value === 'string' && RUN_STATUSES.has(value) ? (value as RunStatus) : null
}

/** Reports whether a run-level frame predates the row it would overwrite. */
function isStaleRunFrame(frameUpdatedAt: string | undefined, rowUpdatedAt: string | undefined): boolean {
  if (!frameUpdatedAt || !rowUpdatedAt) return false
  const frameMs = Date.parse(frameUpdatedAt)
  const rowMs = Date.parse(rowUpdatedAt)
  if (Number.isNaN(frameMs) || Number.isNaN(rowMs)) return false
  return frameMs < rowMs
}

/** Applies a run-level `sofa.run.events` frame to the visible row before the debounced reload. */
function applyRunEvent(ev: WSEvent) {
  const payload =
    ev.payload && typeof ev.payload === 'object'
      ? (ev.payload as Record<string, unknown>)
      : {}
  // Node-level frames carry their own status and must never overwrite the run row.
  if (
    payload.kind === 'node_status' ||
    typeof payload.node_addr === 'string' ||
    ev.type === 'node_status'
  ) {
    return
  }
  const runId = typeof payload.run_id === 'string' ? payload.run_id : ev.run_id
  const status = asRunStatus(payload.status)
  if (!runId || !status) return
  const updatedAt = typeof payload.updated_at === 'string' ? payload.updated_at : undefined
  runs.value = runs.value.map((r) => {
    if (r.run_id !== runId || isDeleting(runId)) return r
    if (isStaleRunFrame(updatedAt, r.updated_at)) return r
    return {
      ...r,
      status,
      updated_at: updatedAt ?? r.updated_at,
      error_message:
        typeof payload.error_message === 'string' ? payload.error_message : r.error_message
    }
  })
}

function scheduleLoadRuns() {
  // A WS frame that lands mid-delete describes the pre-ack projection; refreshing now would flash
  // the row back to its old status. The next frame after the ack refreshes normally.
  if (deletingRunIds.value.size > 0) return
  if (refreshTimer !== null) return
  refreshTimer = setTimeout(() => {
    refreshTimer = null
    void loadRuns()
  }, REFRESH_DEBOUNCE_MS)
}

function handleVisibilityChange() {
  if (disposed) return
  if (document.visibilityState !== 'visible') return
  if (snapshotInFlight > 0) return
  void loadRuns()
}

onMounted(() => {
  disposed = false
  document.addEventListener('visibilitychange', handleVisibilityChange)
  void loadRuns()
  wsHandle = connectWS(
    undefined,
    (ev) => {
      if (ev.topic === 'sofa.run.events') {
        applyRunEvent(ev)
        scheduleLoadRuns()
      }
    },
    {
      topics: RUN_EVENT_TOPICS,
      onStatusChange: (st) => {
        if (disposed) return
        if (st === 'closed' || st === 'error') {
          wsSawDisconnect = true
          return
        }
        if (st === 'open' && wsSawDisconnect) {
          wsSawDisconnect = false
          void loadRuns()
        }
      }
    }
  )
})

onUnmounted(() => {
  disposed = true
  document.removeEventListener('visibilitychange', handleVisibilityChange)
  clearRefreshTimer()
  wsHandle?.close()
  wsHandle = null
})

async function quickAction(
  runId: string,
  action: 'pause' | 'pause-immediate' | 'resume' | 'delete'
) {
  openActionMenu.value = ''
  errorMessage.value = ''
  noticeMessage.value = ''
  if (action === 'delete') {
    await deleteRunRow(runId)
    return
  }
  try {
    if (action === 'resume') {
      // Keep the raw response: existing tests stub `resumeRun` with `undefined`.
      const res = await resumeRun(runId)
      await loadRuns()
      if (res?.queued) {
        noticeMessage.value =
          'Resume queued: the run will resume automatically once it is paused'
      }
      return
    }
    if (action === 'pause') {
      await pauseRun(runId)
    } else {
      await pauseRun(runId, { immediate: true })
    }
    await loadRuns()
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Action failed'
  }
}

/**
 * Apply the `{ deleted, status }` acknowledgement locally. `deleted === true` means the server
 * finished cleanup inline (the row can go); otherwise the run is `DELETING` and the WebSocket
 * `sofa.run.events` stream will carry the final `DELETED` transition.
 */
function applyDeleteAck(runId: string, ack: DeleteRunResponse | undefined) {
  if (!ack || typeof ack !== 'object') {
    // Defensive: an older server answers 204/void, so fall back to a plain list refresh.
    void loadRuns()
    return
  }
  if (ack.deleted === true) {
    runs.value = runs.value.filter((r) => r.run_id !== runId)
    return
  }
  const nextStatus: RunStatus = ack.status ?? 'DELETING'
  runs.value = runs.value.map((r) => (r.run_id === runId ? { ...r, status: nextStatus } : r))
  if (ack.error_code || ack.error_message) {
    errorMessage.value = ack.error_message || ack.error_code || ''
  } else if (ack.warning) {
    // Degraded but successful acknowledgement: cleanup is running, only the retry reminder failed.
    errorMessage.value = `Warning: ${ack.warning}`
  }
}

async function deleteRunRow(runId: string) {
  setDeleting(runId, true)
  try {
    const ack = await deleteRun(runId)
    applyDeleteAck(runId, ack)
    // A 200 rejection payload (e.g. the run was already gone) must not count as a delete.
    const rejected = Boolean(ack && (ack.error_code || ack.error_message))
    if (!rejected) {
      // Notify the shell so the Decisions badge refreshes even when no WS frame lands in time.
      emit('deleted', runId)
    }
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Delete failed'
  } finally {
    setDeleting(runId, false)
  }
}

function toggleActionMenu(runId: string) {
  openActionMenu.value = openActionMenu.value === runId ? '' : runId
}

function inspect(runId: string) {
  openActionMenu.value = ''
  navigateTo(`/runs/${encodeURIComponent(runId)}`)
}

function compactTime(value: string | undefined): string {
  if (!value) return ''
  return value.replace('T', ' ').replace(/(\.\d+)?Z?$/, '').slice(0, 16)
}
</script>

<template>
  <section class="runs-view">
    <div class="card row" style="justify-content: space-between">
      <div class="row">
        <h2 style="margin: 0">Workflow Runs</h2>
        <select v-model="statusFilter" @change="loadRuns">
          <option value="">All Statuses</option>
          <option value="RUNNING">RUNNING</option>
          <option value="WAITING_HUMAN">WAITING_HUMAN</option>
          <option value="PAUSING">PAUSING</option>
          <option value="PAUSED">PAUSED</option>
          <option value="SUCCEEDED">SUCCEEDED</option>
          <option value="FAILED">FAILED</option>
        </select>
        <input
          v-model="namespaceFilter"
          type="text"
          placeholder="Namespace filter"
          @keyup.enter="loadRuns"
        />
      </div>
      <button type="button" @click="loadRuns" :disabled="loading">Refresh</button>
    </div>

    <p v-if="errorMessage" class="card error-banner">{{ errorMessage }}</p>
    <p v-if="noticeMessage" class="notice-banner">{{ noticeMessage }}</p>

    <div class="card">
      <div v-if="runs.length === 0 && !loading" class="muted">
        No workflow runs found. Submit one with <code>sofa apply</code>.
      </div>
      <div v-else class="table-scroll-wrap">
        <table class="runs-table">
          <thead>
            <tr>
              <th>Run ID</th>
              <th>Namespace</th>
              <th>Status</th>
              <th>Updated</th>
              <th>Actions</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="r in runs" :key="r.run_id">
              <td class="mono run-id-cell">
                <a
                  :href="`/runs/${encodeURIComponent(r.run_id)}`"
                  @click.prevent="inspect(r.run_id)"
                >
                  {{ r.run_id }}
                </a>
              </td>
              <td class="namespace-cell"><span class="badge">{{ r.namespace }}</span></td>
              <td class="status-cell">
                <span
                  v-if="isDeleting(r.run_id) && r.status !== 'DELETING'"
                  class="badge status-DELETING"
                  data-testid="run-status-deleting"
                >
                  Deleting…
                </span>
                <span v-else class="badge" :class="`status-${r.status}`">{{ r.status }}</span>
              </td>
              <td class="mono muted updated-cell">{{ compactTime(r.updated_at) }}</td>
              <td class="actions-cell">
                <div class="row">
                  <button type="button" class="primary" @click="inspect(r.run_id)">
                    Inspect
                  </button>
                  <button
                    v-if="['PENDING', 'RUNNING', 'WAITING_HUMAN'].includes(r.status)"
                    type="button"
                    class="warn"
                    :disabled="isRunLocked(r)"
                    @click="quickAction(r.run_id, 'pause')"
                  >
                    Pause
                  </button>
                  <button
                    v-if="
                      ['PENDING', 'RUNNING', 'WAITING_HUMAN', 'PAUSING'].includes(r.status)
                    "
                    type="button"
                    class="danger"
                    :disabled="isRunLocked(r)"
                    @click="quickAction(r.run_id, 'pause-immediate')"
                  >
                    Pause Immediate
                  </button>
                  <button
                    type="button"
                    :disabled="isRunLocked(r)"
                    @click="quickAction(r.run_id, 'resume')"
                  >
                    Resume
                  </button>
                  <button
                    type="button"
                    class="danger"
                    data-testid="run-delete"
                    :disabled="isRunLocked(r)"
                    :aria-busy="isDeleting(r.run_id)"
                    @click="quickAction(r.run_id, 'delete')"
                  >
                    {{ isRunLocked(r) ? 'Deleting…' : 'Delete' }}
                  </button>
                </div>
              </td>
              <td class="row-menu-cell">
                <div class="row-menu">
                  <button
                    type="button"
                    class="row-menu-toggle"
                    data-testid="run-row-menu-toggle"
                    @click="toggleActionMenu(r.run_id)"
                  >
                    更多 ▾
                  </button>
                  <div
                    v-if="openActionMenu === r.run_id"
                    class="row-menu-list"
                    data-testid="run-row-menu"
                  >
                    <button
                      v-if="['PENDING', 'RUNNING', 'WAITING_HUMAN'].includes(r.status)"
                      type="button"
                      class="warn"
                      :disabled="isRunLocked(r)"
                      @click="quickAction(r.run_id, 'pause')"
                    >
                      Pause
                    </button>
                    <button
                      v-if="
                        ['PENDING', 'RUNNING', 'WAITING_HUMAN', 'PAUSING'].includes(r.status)
                      "
                      type="button"
                      class="danger"
                      :disabled="isRunLocked(r)"
                      @click="quickAction(r.run_id, 'pause-immediate')"
                    >
                      Pause Immediate
                    </button>
                    <button
                      type="button"
                      :disabled="isRunLocked(r)"
                      @click="quickAction(r.run_id, 'resume')"
                    >
                      Resume
                    </button>
                    <button
                      type="button"
                      class="danger"
                      :disabled="isRunLocked(r)"
                      @click="quickAction(r.run_id, 'delete')"
                    >
                      {{ isRunLocked(r) ? 'Deleting…' : 'Delete' }}
                    </button>
                  </div>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>
  </section>
</template>

<style scoped>
.runs-view {
  display: flex;
  flex-direction: column;
  gap: 1rem;
}

.error-banner {
  border-color: var(--danger);
  color: #fca5a5;
}

.notice-banner {
  margin: 0;
  padding: 0.5rem 0.75rem;
  border: 1px solid var(--accent);
  border-radius: 8px;
  color: var(--accent);
  background: rgba(56, 189, 248, 0.08);
}

/* Narrow-viewport-only affordances stay out of the desktop table. */
.row-menu-cell {
  display: none;
}

.row-menu {
  position: relative;
}

.row-menu-list {
  position: absolute;
  right: 0;
  top: 100%;
  z-index: 20;
  display: flex;
  flex-direction: column;
  gap: 0.35rem;
  padding: 0.5rem;
  min-width: 11rem;
  background: var(--bg-2);
  border: 1px solid var(--border);
  border-radius: 8px;
}

@media (max-width: 767px) {
  .runs-table thead {
    display: none;
  }

  .runs-table,
  .runs-table tbody,
  .runs-table tr,
  .runs-table td {
    display: block;
    width: 100%;
  }

  .runs-table tr {
    display: grid;
    grid-template-columns: 1fr auto;
    gap: 0.35rem 0.75rem;
    padding: 0.75rem;
    border: 1px solid var(--border);
    border-radius: 10px;
    background: var(--bg-1);
    margin-bottom: 0.6rem;
  }

  .runs-table td {
    border: none;
    padding: 0;
    min-width: 0;
  }

  .runs-table .run-id-cell {
    grid-column: 1 / 2;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-weight: 600;
  }

  .runs-table .status-cell {
    grid-column: 2 / 3;
    justify-self: end;
  }

  .runs-table .namespace-cell {
    grid-column: 1 / 2;
  }

  .runs-table .updated-cell {
    grid-column: 2 / 3;
    justify-self: end;
    font-size: 0.75rem;
  }

  .runs-table .actions-cell {
    grid-column: 1 / 2;
  }

  /* Only Inspect stays primary on a phone; secondary verbs move into 更多 ▾. */
  .runs-table .actions-cell button:not(.primary) {
    display: none;
  }

  .runs-table .row-menu-cell {
    display: block;
    grid-column: 2 / 3;
    justify-self: end;
  }
}
</style>
