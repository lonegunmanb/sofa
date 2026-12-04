<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, shallowRef, watch } from 'vue'
import {
  connectWS,
  deleteRun,
  getRun,
  pauseRun,
  resumeRun,
  type WSConnectionHandle
} from '../api/client'
import type { LogEvent, NodeStatus, RunDetailResponse, RunStatus, WSEvent } from '../api/types'
import { logEventFromWSEvent } from '../lib/liveLog'
import DagGraph from '../components/DagGraph.vue'
import NodeInspectorDrawer from '../components/NodeInspectorDrawer.vue'

const props = defineProps<{
  runId: string
}>()

const emit = defineEmits<{
  (e: 'deleted'): void
  (e: 'back'): void
}>()

const run = shallowRef<RunDetailResponse | null>(null)
const loading = ref(false)
const errorMessage = ref('')
const revealSensitive = ref(false)
const selectedNodeAddr = ref('')
const wsStatus = ref<'connecting' | 'open' | 'closed' | 'error'>('closed')
// In-place append buckets: streaming deltas must never rebuild an O(n) array per event.
const liveLogsByNode = shallowRef<Record<string, LogEvent[]>>({})
const liveLogBatchSeq = ref(0)
// Monotonic counter the drawer watches to refresh the board conversation on server-side changes.
const drawerRefreshSeq = ref(0)
let logFlushScheduled = false

let wsHandle: WSConnectionHandle | null = null

async function loadRun() {
  if (!props.runId) return
  loading.value = true
  errorMessage.value = ''
  try {
    run.value = await getRun(props.runId, revealSensitive.value)
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Failed to load run'
  } finally {
    loading.value = false
  }
}

// Board messages and human interjections are persisted in the node conversation, so the drawer
// must re-read the server projection; a WS frame alone cannot reconstruct them.
const BOARD_REFRESH_KINDS = new Set(['board_message', 'human_interjection'])

function logBucketKeys(nodeAddr: string): string[] {
  const keys = new Set<string>()
  if (nodeAddr) keys.add(nodeAddr)
  for (const n of run.value?.nodes ?? []) {
    if (n.address === nodeAddr || n.canonical_address === nodeAddr) {
      if (n.address) keys.add(n.address)
      if (n.canonical_address) keys.add(n.canonical_address)
    }
  }
  return [...keys]
}

function appendLiveLog(ev: LogEvent) {
  const keys = logBucketKeys(ev.node_addr)
  if (!keys.length) return
  const buckets = liveLogsByNode.value
  for (const key of keys) {
    const bucket = buckets[key] ?? (buckets[key] = [])
    bucket.push(ev)
  }
  if (logFlushScheduled) return
  logFlushScheduled = true
  // Swap the map reference once per microtask so streamed deltas cost one render per batch
  // instead of one full array copy per event. Microtasks flush before `flushPromises()`.
  queueMicrotask(() => {
    logFlushScheduled = false
    liveLogsByNode.value = { ...liveLogsByNode.value }
    // Bucket arrays are mutated in place for O(1) streaming, so their identity never changes; the
    // batch revision is what tells the drawer that this flush really added records.
    liveLogBatchSeq.value += 1
  })
}

// The inspector drawer stays mounted across selections, so only frames that belong to the node on
// screen may invalidate it; traffic for any other node must not disturb the open drawer.
function isSelectedNodeAddress(nodeAddr: string): boolean {
  const selected = selectedNodeAddr.value
  if (!selected || !nodeAddr) return false
  if (nodeAddr === selected) return true
  return logBucketKeys(selected).includes(nodeAddr)
}

function handleWSEvent(ev: WSEvent) {
  const payload = (ev.payload ?? {}) as Record<string, unknown>
  if (ev.topic === 'sofa-events') {
    const logEv = logEventFromWSEvent(ev, props.runId)
    if (!logEv) return
    appendLiveLog(logEv)
    if (
      isSelectedNodeAddress(logEv.node_addr) &&
      (BOARD_REFRESH_KINDS.has(logEv.kind) || BOARD_REFRESH_KINDS.has(String(ev.type ?? '')))
    ) {
      drawerRefreshSeq.value += 1
    }
    return
  }

  if (ev.topic === 'sofa.run.events' && run.value) {
    const nodeAddr = String(ev.node_addr || payload.node_addr || '')
    const nextStatus = payload.status ? String(payload.status) : ''
    const nextEpoch = Number(payload.epoch ?? ev.epoch ?? 0)
    if (nodeAddr && run.value.nodes) {
      let updated = false
      let changed = false
      run.value = {
        ...run.value,
        nodes: run.value.nodes.map((n) => {
          if (n.canonical_address === nodeAddr || n.address === nodeAddr) {
            updated = true
            const status = (nextStatus || n.status) as NodeStatus
            const epoch = nextEpoch > 0 ? nextEpoch : n.current_epoch
            if (status !== n.status || epoch !== n.current_epoch) changed = true
            return { ...n, status, current_epoch: epoch }
          }
          return n
        })
      }
      if (!updated) {
        void loadRun()
      } else if (changed && isSelectedNodeAddress(nodeAddr)) {
        drawerRefreshSeq.value += 1
      }
    } else if (nextStatus) {
      run.value = {
        ...run.value,
        status: nextStatus as RunStatus
      }
    }
  }
}

function reconnectWS() {
  wsHandle?.close()
  wsHandle = connectWS(props.runId, {
    onEvent: handleWSEvent,
    onStatusChange: (st) => {
      wsStatus.value = st
    }
  })
}

watch(
  () => props.runId,
  () => {
    selectedNodeAddr.value = ''
    liveLogsByNode.value = {}
    void loadRun()
    reconnectWS()
  }
)

onMounted(() => {
  void loadRun()
  reconnectWS()
})

onUnmounted(() => {
  wsHandle?.close()
  wsHandle = null
})

async function handlePause(mode: 'planned' | 'immediate') {
  errorMessage.value = ''
  try {
    await pauseRun(props.runId, mode)
    await loadRun()
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Pause failed'
  }
}

async function handleResume() {
  errorMessage.value = ''
  try {
    await resumeRun(props.runId)
    await loadRun()
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Resume failed'
  }
}

async function handleDelete() {
  errorMessage.value = ''
  try {
    await deleteRun(props.runId)
    emit('deleted')
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Delete failed'
  }
}

function toggleSensitive() {
  revealSensitive.value = !revealSensitive.value
  void loadRun()
}

const outputEntries = computed(() => Object.values(run.value?.outputs ?? {}))
const selectedNodeLiveLogs = computed(() => {
  if (!selectedNodeAddr.value) return []
  const buckets = liveLogsByNode.value
  const keys = logBucketKeys(selectedNodeAddr.value)
  if (keys.length <= 1) return buckets[selectedNodeAddr.value] ?? []
  const seen = new Set<string>()
  const out: LogEvent[] = []
  for (const key of keys) {
    for (const ev of buckets[key] ?? []) {
      const id = ev.event_id
        ? `${ev.epoch}|${ev.event_id}`
        : `${ev.timestamp}|${ev.epoch}|${ev.kind}|${ev.text ?? ''}`
      if (seen.has(id)) continue
      seen.add(id)
      out.push(ev)
    }
  }
  return out
})
</script>

<template>
  <section class="run-detail">
    <div class="card row" style="justify-content: space-between">
      <div class="row">
        <button type="button" @click="emit('back')">← All Runs</button>
        <h2 class="mono" style="margin: 0">{{ runId }}</h2>
        <span v-if="run" class="badge">{{ run.namespace }}</span>
        <span v-if="run" class="badge" :class="`status-${run.status}`">{{ run.status }}</span>
        <span class="badge mono">WS: {{ wsStatus }}</span>
      </div>

      <div class="row">
        <button type="button" @click="loadRun" :disabled="loading">Refresh</button>
        <button type="button" class="warn" @click="handlePause('planned')">Pause (Planned)</button>
        <button type="button" class="danger" @click="handlePause('immediate')">Pause (Immediate)</button>
        <button type="button" class="primary" @click="handleResume">Resume</button>
        <button type="button" class="danger" @click="handleDelete">Delete</button>
      </div>
    </div>

    <p v-if="errorMessage" class="error-banner card">{{ errorMessage }}</p>

    <div class="card">
      <div class="row" style="justify-content: space-between; margin-bottom: 0.75rem">
        <h3 style="margin: 0">DAG Topology</h3>
        <span class="muted">Click any node to inspect board conversation, epoch checkpoints, logs, and artifacts</span>
      </div>
      <DagGraph
        :nodes="run?.nodes ?? []"
        :selected-node-addr="selectedNodeAddr"
        @select="(addr) => (selectedNodeAddr = addr)"
      />
    </div>

    <NodeInspectorDrawer
      v-if="selectedNodeAddr"
      :run-id="runId"
      :node-addr="selectedNodeAddr"
      :live-logs="selectedNodeLiveLogs"
      :live-logs-seq="liveLogBatchSeq"
      :refresh-seq="drawerRefreshSeq"
      @close="selectedNodeAddr = ''"
      @mutated="loadRun"
    />

    <div class="card">
      <div class="row" style="justify-content: space-between; margin-bottom: 0.75rem">
        <h3 style="margin: 0">Run Outputs</h3>
        <button type="button" @click="toggleSensitive">
          {{ revealSensitive ? 'Mask Sensitive' : 'Reveal Sensitive' }}
        </button>
      </div>
      <div v-if="outputEntries.length === 0" class="muted">No outputs evaluated yet.</div>
      <table v-else>
        <thead>
          <tr>
            <th>Name</th>
            <th>Sensitive</th>
            <th>Value</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="out in outputEntries" :key="out.name">
            <td class="mono">{{ out.name }}</td>
            <td><span class="badge">{{ out.sensitive ? 'sensitive' : 'plain' }}</span></td>
            <td class="mono">
              {{ out.unknown ? '(unknown)' : JSON.stringify(out.value) }}
            </td>
          </tr>
        </tbody>
      </table>
    </div>
  </section>
</template>

<style scoped>
.run-detail {
  display: flex;
  flex-direction: column;
  gap: 1rem;
}

.error-banner {
  border-color: var(--danger);
  color: #fca5a5;
}
</style>
