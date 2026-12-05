<script setup lang="ts">
import {
  computed,
  nextTick,
  onMounted,
  onUnmounted,
  ref,
  shallowReactive,
  shallowRef,
  watch
} from 'vue'
import {
  connectWS,
  deleteRun,
  getRun,
  pauseRun,
  resumeRun,
  type WSConnectionHandle
} from '../api/client'
import type { LogEvent, NodeRunSummary, NodeStatus, RunDetailResponse, RunStatus, WSEvent } from '../api/types'
import { logEventFromWSEvent } from '../lib/liveLog'
import { buildRunNodeShareUrl, currentRoute, navigateTo, replaceRunNodeQuery } from '../router'
import DagCanvas from '../components/DagCanvas.vue'
import NodeDivergeModal from '../components/NodeDivergeModal.vue'
import NodeInlinePanel from '../components/NodeInlinePanel.vue'
import NodeInspectorDrawer from '../components/NodeInspectorDrawer.vue'

const props = defineProps<{
  runId: string
}>()

const emit = defineEmits<{
  (e: 'deleted'): void
  (e: 'back'): void
}>()

/** Live buckets keep at most this many frames per node; the server copy stays the full history. */
const LIVE_LOG_LIMIT = 2000
const NARROW_QUERY = '(max-width: 767px)'
const HOT_STATUSES: readonly NodeStatus[] = ['RUNNING', 'WAITING_HUMAN', 'FAILED']
const EMPTY_LOGS: LogEvent[] = []

const run = shallowRef<RunDetailResponse | null>(null)
const loading = ref(false)
const errorMessage = ref('')
const revealSensitive = ref(false)
const wsStatus = ref<'connecting' | 'open' | 'closed' | 'error'>('closed')

/** Node whose diverge modal is open. Local view state; there is no global store for this. */
const divergeNodeAddr = ref('')
const divergeOpen = ref(false)

const lineage = computed(() => run.value?.lineage)
const hasLineage = computed(() => Boolean(lineage.value))
const parentRunHref = computed(() =>
  lineage.value ? `/runs/${encodeURIComponent(lineage.value.parent_run_id)}` : ''
)

const lineageText = computed(() => {
  const current = lineage.value
  if (!current) return ''
  const base = `diverged from ${current.diverged_from_node}`
  return current.base_mode ? `${base} (${current.base_mode})` : base
})

function openParentRun(): void {
  if (lineage.value) navigateTo(parentRunHref.value)
}

/** Follow a Reused badge back to the node that produced this result in the parent run. */
function openReusedNode(payload: { runId: string; nodeAddr: string }): void {
  if (!payload?.runId) return
  const node = encodeURIComponent(payload.nodeAddr)
  navigateTo(`/runs/${encodeURIComponent(payload.runId)}?node=${node}`)
}

/** True only while the rendered payload belongs to the run the route currently names. */
const payloadOwnsRoute = computed(
  () => Boolean(run.value) && run.value!.run_id === props.runId
)

function openDivergeModal(nodeAddr: string): void {
  // While `getRun` for the destination route is in flight the previous run's payload is still
  // rendered, so its cards are clickable. Admitting one would pair the destination run id with a
  // source-run node and could launch a diverge the operator never asked for.
  if (!payloadOwnsRoute.value) return
  if (!findNode(nodeAddr)) return
  divergeNodeAddr.value = nodeAddr
  divergeOpen.value = true
}

function closeDivergeModal(): void {
  divergeOpen.value = false
}

const focusedNodeAddr = ref('')
const expandedNodeAddrs = shallowRef<Set<string>>(new Set<string>())
const searchQuery = ref('')
const unfoldSucceededGroups = ref(false)
const dagCanvasRef = ref<InstanceType<typeof DagCanvas> | null>(null)

const drawerNodeAddr = ref('')
const drawerLogs = shallowRef<LogEvent[]>(EMPTY_LOGS)
const drawerLogsSeq = ref(0)
const drawerRefreshSeq = ref(0)

const isNarrow = ref(false)
const sheetNodeAddr = ref('')
const sheetExpanded = ref(false)
const mobileMenuOpen = ref(false)
const outputsOpen = ref(true)

const deepLinkInput = ref('')
const deepLinkCopied = ref(false)

const sheetLogsSeq = ref(0)

/**
 * Non-reactive log store. `run` stays a `shallowRef` and the buckets live in a plain `Map`, so a
 * streamed frame is a single in-place `push` — never an O(n) array copy and never a deep proxy.
 * Each bucket is `shallowReactive` only so a mounted panel sees its own bucket grow: the DAG card
 * that hosts the panel is `v-memo`-ized by the canvas, so a parent re-render cannot be relied on to
 * deliver new frames. `liveLogSeqByNode` additionally exposes a monotonic per-node revision for
 * consumers that key off it.
 */
const rawLogsByNode = new Map<string, LogEvent[]>()
const liveLogSeqByNode = shallowRef<Record<string, number>>({})

let wsHandle: WSConnectionHandle | null = null
let narrowQuery: MediaQueryList | null = null
let logFlushScheduled = false
const dirtyLogNodes = new Set<string>()
/** Set while a card click is in flight: DagCanvas emits `focus-node` then `toggle-expand`. */
let cardClickPending = false
/** Address whose `?node=` we wrote ourselves, so the deep-link watcher does not re-expand it. */
let urlOwnedNodeAddr = ''

const nodes = computed<NodeRunSummary[]>(() => run.value?.nodes ?? [])
const outputEntries = computed(() => Object.values(run.value?.outputs ?? {}))
const hotNodes = computed(() => nodes.value.filter((n) => HOT_STATUSES.includes(n.status)))
const runningNodes = computed(() => nodes.value.filter((n) => n.status === 'RUNNING'))
const sheetNode = computed(() => findNode(sheetNodeAddr.value))

function nodeId(node: NodeRunSummary): string {
  return node.canonical_address || node.address
}

function findNode(addr: string): NodeRunSummary | undefined {
  if (!addr) return undefined
  return nodes.value.find((n) => nodeId(n) === addr || n.address === addr)
}

/** Every bucket key that must receive a frame for `nodeAddr` (address and canonical address). */
function logBucketKeys(nodeAddr: string): string[] {
  const keys = new Set<string>()
  if (nodeAddr) keys.add(nodeAddr)
  for (const n of nodes.value) {
    if (n.address === nodeAddr || n.canonical_address === nodeAddr) {
      if (n.address) keys.add(n.address)
      if (n.canonical_address) keys.add(n.canonical_address)
    }
  }
  return [...keys]
}

/**
 * Bucket accessor. A panel binds the bucket object itself, so the bucket must exist (and keep its
 * identity) before the first frame lands; creating it on read keeps every consumer on one array.
 */
function logsFor(nodeAddr: string): LogEvent[] {
  const existing = rawLogsByNode.get(nodeAddr)
  if (existing) return existing
  const bucket = shallowReactive<LogEvent[]>([])
  rawLogsByNode.set(nodeAddr, bucket)
  return bucket
}

function logRevisionFor(nodeAddr: string): number {
  return liveLogSeqByNode.value[nodeAddr] ?? 0
}

function appendLiveLog(ev: LogEvent) {
  const keys = logBucketKeys(ev.node_addr)
  if (!keys.length) return
  for (const key of keys) {
    const bucket = rawLogsByNode.get(key) ?? shallowReactive<LogEvent[]>([])
    bucket.push(ev)
    if (bucket.length > LIVE_LOG_LIMIT) {
      bucket.splice(0, bucket.length - LIVE_LOG_LIMIT)
    }
    rawLogsByNode.set(key, bucket)
    dirtyLogNodes.add(key)
  }
  scheduleLogFlush()
}

/**
 * One microtask flush per burst. Only mounted consumers are invalidated, so a collapsed node pays
 * nothing for its retained frames.
 */
function scheduleLogFlush() {
  if (logFlushScheduled) return
  logFlushScheduled = true
  queueMicrotask(() => {
    logFlushScheduled = false
    if (!dirtyLogNodes.size) return
    const nextSeq: Record<string, number> = { ...liveLogSeqByNode.value }
    let changed = false
    const expanded = expandedNodeAddrs.value
    for (const key of dirtyLogNodes) {
      if (expanded.has(key) || key === sheetNodeAddr.value || key === drawerNodeAddr.value) {
        nextSeq[key] = (nextSeq[key] ?? 0) + 1
        changed = true
      }
    }
    dirtyLogNodes.clear()
    if (changed) {
      liveLogSeqByNode.value = nextSeq
      if (drawerNodeAddr.value && nextSeq[drawerNodeAddr.value]) {
        drawerLogs.value = logsFor(drawerNodeAddr.value)
        drawerLogsSeq.value += 1
      }
      if (sheetNodeAddr.value && nextSeq[sheetNodeAddr.value]) {
        sheetLogsSeq.value += 1
      }
    }
  })
}

/** A panel mounts with whatever the bucket already holds; bumping the revision ingests that tail. */
async function primePanelLogs(nodeAddr: string) {
  await nextTick()
  if (!rawLogsByNode.get(nodeAddr)?.length) return
  liveLogSeqByNode.value = {
    ...liveLogSeqByNode.value,
    [nodeAddr]: (liveLogSeqByNode.value[nodeAddr] ?? 0) + 1
  }
}

/** Monotonic revision so a response for a run the route already left can never be installed. */
let runLoadSeq = 0

async function loadRun() {
  if (!props.runId) return
  const seq = ++runLoadSeq
  const runId = props.runId
  const isCurrent = () => seq === runLoadSeq && runId === props.runId
  loading.value = true
  errorMessage.value = ''
  try {
    const payload = await getRun(runId, revealSensitive.value)
    if (!isCurrent()) return
    run.value = payload
    deepLinkInput.value = buildRunNodeShareUrl(props.runId, currentRoute.value.nodeAddr)
  } catch (err) {
    if (!isCurrent()) return
    errorMessage.value = err instanceof Error ? err.message : 'Failed to load run'
  } finally {
    if (isCurrent()) loading.value = false
  }
}

// Board messages and human interjections are persisted in the node conversation, so an open
// inspector must re-read the server projection; a WS frame alone cannot reconstruct them.
const BOARD_REFRESH_KINDS = new Set(['board_message', 'human_interjection'])

function isDrawerNode(nodeAddr: string): boolean {
  const current = drawerNodeAddr.value
  if (!current || !nodeAddr) return false
  if (nodeAddr === current) return true
  return logBucketKeys(current).includes(nodeAddr)
}

function handleWSEvent(ev: WSEvent) {
  const payload = (ev.payload ?? {}) as Record<string, unknown>
  if (ev.topic === 'sofa-events') {
    const logEv = logEventFromWSEvent(ev, props.runId)
    if (!logEv) return
    appendLiveLog(logEv)
    if (
      isDrawerNode(logEv.node_addr) &&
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
      } else if (changed && isDrawerNode(nodeAddr)) {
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
  // The run feed deliberately keeps the legacy `?run_id=` URL: the run page needs both the run and
  // the node log topics, and the byte-exact URL is part of the published WS contract.
  wsHandle = connectWS(props.runId, {
    onEvent: handleWSEvent,
    onStatusChange: (st) => {
      wsStatus.value = st
    }
  })
}

function resetLiveLogs() {
  rawLogsByNode.clear()
  dirtyLogNodes.clear()
  liveLogSeqByNode.value = {}
  drawerLogs.value = EMPTY_LOGS
  drawerLogsSeq.value = 0
  sheetLogsSeq.value = 0
}

watch(
  () => props.runId,
  () => {
    focusedNodeAddr.value = ''
    expandedNodeAddrs.value = new Set<string>()
    drawerNodeAddr.value = ''
    sheetNodeAddr.value = ''
    // The diverge modal belongs to the run it was opened from. Left open across a run change it
    // would rebind to the destination run with the old node address and launch a diverge for a
    // node the operator never selected there.
    divergeNodeAddr.value = ''
    divergeOpen.value = false
    urlOwnedNodeAddr = ''
    resetLiveLogs()
    void loadRun()
    reconnectWS()
  }
)

function syncNarrow() {
  isNarrow.value = Boolean(narrowQuery?.matches)
  if (!isNarrow.value) {
    sheetNodeAddr.value = ''
    sheetExpanded.value = false
  }
}

onMounted(() => {
  if (typeof window.matchMedia === 'function') {
    narrowQuery = window.matchMedia(NARROW_QUERY)
    syncNarrow()
    narrowQuery.addEventListener?.('change', syncNarrow)
  }
  void loadRun()
  reconnectWS()
})

onUnmounted(() => {
  narrowQuery?.removeEventListener?.('change', syncNarrow)
  narrowQuery = null
  wsHandle?.close()
  wsHandle = null
  rawLogsByNode.clear()
  dirtyLogNodes.clear()
})

/* -------------------------------------------------------------------------------------------
 * Navigation, focus, expansion
 * ------------------------------------------------------------------------------------------- */

function setUrlNode(nodeAddr: string) {
  urlOwnedNodeAddr = nodeAddr
  replaceRunNodeQuery(props.runId, nodeAddr || undefined)
  deepLinkInput.value = buildRunNodeShareUrl(props.runId, nodeAddr)
}

function expandNode(nodeAddr: string) {
  if (!nodeAddr || expandedNodeAddrs.value.has(nodeAddr)) return
  const next = new Set(expandedNodeAddrs.value)
  next.add(nodeAddr)
  expandedNodeAddrs.value = next
  void primePanelLogs(nodeAddr)
}

function collapseNode(nodeAddr: string) {
  if (!expandedNodeAddrs.value.has(nodeAddr)) return
  const next = new Set(expandedNodeAddrs.value)
  next.delete(nodeAddr)
  expandedNodeAddrs.value = next
}

function collapseAllCards() {
  expandedNodeAddrs.value = new Set<string>()
}

function openSheet(nodeAddr: string) {
  sheetNodeAddr.value = nodeAddr
  sheetExpanded.value = false
  void primePanelLogs(nodeAddr)
}

function closeSheet() {
  sheetNodeAddr.value = ''
  sheetExpanded.value = false
}

function focusNode(nodeAddr: string, options: { syncUrl?: boolean } = {}) {
  const node = findNode(nodeAddr)
  const id = node ? nodeId(node) : nodeAddr
  focusedNodeAddr.value = id
  if (options.syncUrl) setUrlNode(id)
  void nextTick().then(() => {
    dagCanvasRef.value?.focusNode(id, true)
    if (!isNarrow.value) expandNode(id)
  })
}

function handleFocusNode(nodeAddr: string) {
  // The canvas emits `focus-node` immediately followed by `toggle-expand` for a card click; the
  // click is resolved in the toggle handler so it can open the inspector without also mounting an
  // inline panel (which would double every node query).
  cardClickPending = true
  queueMicrotask(() => {
    cardClickPending = false
  })
  const node = findNode(nodeAddr)
  const id = node ? nodeId(node) : nodeAddr
  focusedNodeAddr.value = id
  void nextTick().then(() => dagCanvasRef.value?.focusNode(id, true))
}

function handleToggleExpand(nodeAddr: string) {
  const node = findNode(nodeAddr)
  const id = node ? nodeId(node) : nodeAddr
  if (cardClickPending) {
    cardClickPending = false
    focusedNodeAddr.value = id
    if (isNarrow.value) {
      openSheet(id)
    } else {
      // Wide viewports keep the legacy inspector drawer on a plain card click.
      drawerNodeAddr.value = id
      drawerLogs.value = logsFor(id)
    }
    return
  }
  if (isNarrow.value) {
    openSheet(id)
    return
  }
  focusedNodeAddr.value = id
  if (expandedNodeAddrs.value.has(id)) {
    collapseNode(id)
  } else {
    expandNode(id)
  }
}

function handleShareNode(nodeAddr: string) {
  setUrlNode(nodeAddr)
  focusedNodeAddr.value = nodeAddr
  void navigator.clipboard?.writeText(buildRunNodeShareUrl(props.runId, nodeAddr)).catch(() => {})
}

function rotateRunningFocus() {
  const running = runningNodes.value
  if (!running.length) return
  const currentIndex = running.findIndex((n) => nodeId(n) === focusedNodeAddr.value)
  const nextNode = running[(currentIndex + 1) % running.length]
  focusedNodeAddr.value = nodeId(nextNode)
  setUrlNode(nodeId(nextNode))
  void nextTick().then(() => dagCanvasRef.value?.focusNode(nodeId(nextNode), true))
}

function focusBeacon(status: NodeStatus) {
  const target = nodes.value.find((n) => n.status === status)
  if (!target) return
  focusNode(nodeId(target), { syncUrl: true })
}

function applyDeepLinkInput() {
  const raw = deepLinkInput.value.trim()
  const queryAt = raw.indexOf('?node=')
  const addr = queryAt >= 0 ? decodeURIComponent(raw.slice(queryAt + '?node='.length)) : ''
  const trimmed = addr.trim()
  if (!trimmed) {
    errorMessage.value = 'Paste a shared node URL containing ?node=<address>'
    return
  }
  errorMessage.value = ''
  urlOwnedNodeAddr = ''
  replaceRunNodeQuery(props.runId, trimmed)
}

async function copyDeepLink() {
  const shareUrl = buildRunNodeShareUrl(props.runId, focusedNodeAddr.value || undefined)
  deepLinkInput.value = shareUrl
  try {
    await navigator.clipboard?.writeText(shareUrl)
    deepLinkCopied.value = true
    setTimeout(() => {
      deepLinkCopied.value = false
    }, 1200)
  } catch {
    deepLinkCopied.value = false
  }
}

// A shared `?node=` link must land on the focused, expanded card as soon as the payload arrives.
watch(
  () => [currentRoute.value.nodeAddr, nodes.value.length] as const,
  async ([routeNodeAddr]) => {
    const addr = routeNodeAddr?.trim() ?? ''
    if (!addr || addr === urlOwnedNodeAddr) return
    const node = findNode(addr)
    if (!node) return
    const id = nodeId(node)
    focusedNodeAddr.value = id
    if (isNarrow.value) {
      openSheet(id)
    } else {
      expandNode(id)
    }
    await nextTick()
    dagCanvasRef.value?.focusNode(id, true)
  },
  { immediate: true }
)

/* -------------------------------------------------------------------------------------------
 * Run actions
 * ------------------------------------------------------------------------------------------- */

async function handlePause(mode: 'planned' | 'immediate') {
  errorMessage.value = ''
  mobileMenuOpen.value = false
  try {
    await pauseRun(props.runId, mode)
    await loadRun()
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Pause failed'
  }
}

async function handleResume() {
  errorMessage.value = ''
  mobileMenuOpen.value = false
  try {
    await resumeRun(props.runId)
    await loadRun()
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Resume failed'
  }
}

async function handleDelete() {
  errorMessage.value = ''
  mobileMenuOpen.value = false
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

const sheetLogs = computed(() => logsFor(sheetNodeAddr.value))
</script>

<template>
  <section class="run-workspace">
    <header class="workspace-bar">
      <div class="row workspace-ident">
        <button type="button" class="ghost" data-testid="back-to-runs" @click="emit('back')">
          ← All Runs
        </button>
        <strong class="mono run-id" :title="runId">{{ runId }}</strong>
        <span v-if="run" class="badge">{{ run.namespace }}</span>
        <span v-if="run" class="badge" :class="`status-${run.status}`">{{ run.status }}</span>
        <a
          v-if="hasLineage"
          class="lineage-badge"
          data-testid="lineage-parent-link"
          :href="parentRunHref"
          :title="lineageText"
          @click.prevent="openParentRun"
        >
          <span data-testid="lineage-badge">{{ lineageText }}</span>
        </a>
        <span v-if="loading" class="badge loading-badge" data-testid="run-loading">Loading…</span>
        <span class="badge mono ws-badge" :title="`WebSocket ${wsStatus}`">WS: {{ wsStatus }}</span>
      </div>

      <div v-if="!isNarrow" class="row workspace-controls">
        <input
          v-model="deepLinkInput"
          class="deep-link-input mono"
          data-testid="deep-link-input"
          placeholder="/runs/{id}?node=..."
          @keyup.enter="applyDeepLinkInput"
        />
        <button type="button" data-testid="deep-link-apply" @click="applyDeepLinkInput">Go</button>
        <button type="button" data-testid="deep-link-copy" @click="copyDeepLink">
          {{ deepLinkCopied ? 'Copied' : 'Copy Link' }}
        </button>
        <input
          v-model="searchQuery"
          class="node-search"
          data-testid="node-search"
          placeholder="Search nodes"
        />
        <button type="button" data-testid="collapse-cards" @click="collapseAllCards">
          Collapse Cards
        </button>
        <button type="button" class="warn" @click="handlePause('planned')">Pause (Planned)</button>
        <button type="button" class="danger" @click="handlePause('immediate')">
          Pause (Immediate)
        </button>
        <button type="button" class="primary" @click="handleResume">Resume</button>
        <button type="button" class="danger" @click="handleDelete">Delete</button>
      </div>

      <div v-else class="row workspace-controls">
        <input
          v-model="searchQuery"
          class="node-search"
          data-testid="node-search"
          placeholder="Search nodes"
        />
        <div class="sheet-menu-anchor">
          <button
            type="button"
            data-testid="workspace-actions-toggle"
            @click="mobileMenuOpen = !mobileMenuOpen"
          >
            操作 ▾
          </button>
          <div v-if="mobileMenuOpen" class="sheet-menu" data-testid="workspace-actions-menu">
            <button type="button" data-testid="collapse-cards" @click="collapseAllCards(); mobileMenuOpen = false">
              Collapse Cards
            </button>
            <button type="button" data-testid="deep-link-copy" @click="copyDeepLink(); mobileMenuOpen = false">
              {{ deepLinkCopied ? 'Copied' : 'Copy Link' }}
            </button>
            <button type="button" class="warn" @click="handlePause('planned')">Pause (Planned)</button>
            <button type="button" class="danger" @click="handlePause('immediate')">
              Pause (Immediate)
            </button>
            <button type="button" class="primary" @click="handleResume">Resume</button>
            <button type="button" class="danger" @click="handleDelete">Delete</button>
          </div>
        </div>
      </div>
    </header>

    <p v-if="errorMessage" class="error-banner">{{ errorMessage }}</p>

    <div v-if="hotNodes.length" class="beacon-rail" data-testid="beacon-rail">
      <button
        v-for="status in HOT_STATUSES"
        :key="status"
        type="button"
        class="beacon"
        :class="[`beacon-${status}`, { 'is-empty': !nodes.some((n) => n.status === status) }]"
        :data-testid="`beacon-${status}`"
        @click="focusBeacon(status)"
      >
        <span class="beacon-dot" />
        {{ status }}
        <span class="beacon-count">{{ nodes.filter((n) => n.status === status).length }}</span>
      </button>
      <button
        v-if="runningNodes.length"
        type="button"
        class="beacon beacon-rotate"
        data-testid="rotate-running-beacon"
        title="Rotate focus through RUNNING nodes"
        @click="rotateRunningFocus"
      >
        ⟳ RUNNING
      </button>
    </div>

    <div class="workspace-body">
      <div class="canvas-host">
        <DagCanvas
          ref="dagCanvasRef"
          :nodes="nodes"
          :focused-node-addr="focusedNodeAddr"
          :expanded-node-addrs="expandedNodeAddrs"
          :unfold-succeeded-groups="unfoldSucceededGroups"
          :search-query="searchQuery"
          @focus-node="handleFocusNode"
          @toggle-expand="handleToggleExpand"
          @share-node-url="handleShareNode"
          @toggle-unfold-groups="unfoldSucceededGroups = !unfoldSucceededGroups"
          @open-reused-node="openReusedNode"
        >
          <template #expanded="{ node }">
            <NodeInlinePanel
              v-if="node"
              :key="node.canonical_address || node.address"
              :run-id="runId"
              :node-addr="node.canonical_address || node.address"
              :live-logs="logsFor(node.canonical_address || node.address)"
              :live-logs-revision="logRevisionFor(node.canonical_address || node.address)"
              :active="true"
              @diverge="openDivergeModal"
              @open-reused-node="openReusedNode"
            />
          </template>
        </DagCanvas>
      </div>

      <aside class="outputs-rail" :class="{ 'is-collapsed': !outputsOpen }">
        <div class="row outputs-head">
          <h3 data-testid="run-outputs" style="margin: 0">Run Outputs</h3>
          <button
            type="button"
            class="ghost"
            data-testid="run-outputs-toggle"
            @click="outputsOpen = !outputsOpen"
          >
            {{ outputsOpen ? '▾' : '▸' }}
          </button>
        </div>
        <template v-if="outputsOpen">
          <button type="button" data-testid="toggle-sensitive" @click="toggleSensitive">
            {{ revealSensitive ? 'Mask Sensitive' : 'Reveal Sensitive' }}
          </button>
          <div v-if="outputEntries.length === 0" class="muted">No outputs evaluated yet.</div>
          <table v-else class="outputs-table">
            <thead>
              <tr>
                <th>Name</th>
                <th>Value</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="out in outputEntries" :key="out.name">
                <td class="mono">
                  {{ out.name }}
                  <span class="badge">{{ out.sensitive ? 'sensitive' : 'plain' }}</span>
                </td>
                <td class="mono">{{ out.unknown ? '(unknown)' : JSON.stringify(out.value) }}</td>
              </tr>
            </tbody>
          </table>
        </template>
      </aside>
    </div>

    <NodeInspectorDrawer
      v-if="drawerNodeAddr"
      :run-id="runId"
      :node-addr="drawerNodeAddr"
      :live-logs="drawerLogs"
      :live-logs-seq="drawerLogsSeq"
      :refresh-seq="drawerRefreshSeq"
      @close="drawerNodeAddr = ''"
      @mutated="loadRun"
    />

    <Teleport to="body">
      <div
        v-if="sheetNodeAddr && isNarrow"
        class="mobile-sheet-backdrop"
        data-testid="mobile-node-sheet-backdrop"
        @click.self="closeSheet"
      >
        <section
          class="mobile-sheet"
          data-testid="mobile-node-sheet"
          :style="{ height: sheetExpanded ? '94dvh' : '78dvh' }"
        >
          <div class="mobile-sheet-head">
            <button
              type="button"
              class="mobile-sheet-handle"
              data-testid="mobile-sheet-handle"
              :aria-label="sheetExpanded ? 'Collapse node panel' : 'Expand node panel'"
              @click="sheetExpanded = !sheetExpanded"
            >
              <span class="handle-grip" />
            </button>
            <strong class="mono mobile-sheet-title">{{ sheetNodeAddr }}</strong>
            <button
              type="button"
              class="ghost"
              data-testid="mobile-sheet-close"
              aria-label="Close node panel"
              @click="closeSheet"
            >
              ✕
            </button>
          </div>
          <div class="mobile-sheet-body">
            <NodeInlinePanel
              :key="`sheet-${sheetNodeAddr}`"
              :run-id="runId"
              :node-addr="sheetNodeAddr"
              :live-logs="sheetLogs"
              :live-logs-revision="sheetLogsSeq"
              :active="true"
              @diverge="openDivergeModal"
              @open-reused-node="openReusedNode"
            />
          </div>
        </section>
      </div>
    </Teleport>

    <NodeDivergeModal
      v-if="divergeNodeAddr"
      :run-id="runId"
      :node-addr="divergeNodeAddr"
      :open="divergeOpen"
      :namespace="run?.namespace ?? 'default'"
      :lineage="lineage"
      @update:open="divergeOpen = $event"
      @created="closeDivergeModal"
    />
  </section>
</template>

<style scoped>
.run-workspace {
  display: flex;
  flex-direction: column;
  gap: 0.5rem;
  width: 100%;
  height: 100%;
  min-height: 0;
  overflow: hidden;
  padding: 0.75rem 1rem calc(0.75rem + var(--safe-bottom));
}

.workspace-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 0.75rem;
  flex-wrap: wrap;
}

.workspace-ident {
  min-width: 0;
}

.run-id {
  max-width: 16rem;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.lineage-badge {
  display: inline-flex;
  padding: 0.1rem 0.5rem;
  border: 1px solid var(--purple);
  border-radius: 999px;
  color: var(--purple);
  font-size: 0.72rem;
  max-width: 22rem;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  text-decoration: none;
  cursor: pointer;
}

.lineage-badge:hover {
  background: color-mix(in srgb, var(--purple) 14%, transparent);
}

.workspace-controls {
  justify-content: flex-end;
}

.deep-link-input {
  min-width: 15rem;
}

.node-search {
  min-width: 9rem;
}

.ghost {
  background: transparent;
}

.error-banner {
  margin: 0;
  padding: 0.5rem 0.75rem;
  border: 1px solid var(--danger);
  border-radius: 8px;
  color: #fca5a5;
}

.beacon-rail {
  display: flex;
  align-items: center;
  gap: 0.5rem;
  overflow-x: auto;
  min-height: 2rem;
}

.beacon {
  display: inline-flex;
  align-items: center;
  gap: 0.35rem;
  font-size: 0.78rem;
  padding: 0.25rem 0.5rem;
  white-space: nowrap;
}

.beacon.is-empty {
  opacity: 0.45;
}

.beacon-dot {
  width: 0.5rem;
  height: 0.5rem;
  border-radius: 999px;
  background: var(--text-2);
}

.beacon-RUNNING .beacon-dot {
  background: #22d3ee;
}

.beacon-WAITING_HUMAN .beacon-dot {
  background: var(--warn);
}

.beacon-FAILED .beacon-dot {
  background: var(--danger);
}

.workspace-body {
  display: flex;
  gap: 0.5rem;
  flex: 1 1 auto;
  min-height: 0;
}

.canvas-host {
  flex: 1 1 auto;
  min-width: 0;
  min-height: 0;
  border: 1px solid var(--border);
  border-radius: 10px;
  overflow: hidden;
  background: var(--bg-1);
}

.outputs-rail {
  flex: 0 0 20rem;
  display: flex;
  flex-direction: column;
  gap: 0.5rem;
  padding: 0.65rem;
  border: 1px solid var(--border);
  border-radius: 10px;
  background: var(--bg-1);
  overflow: auto;
}

.outputs-rail.is-collapsed {
  flex-basis: 5rem;
}

.outputs-head {
  justify-content: space-between;
}

.outputs-table :deep(th),
.outputs-table :deep(td) {
  font-size: 0.8rem;
}

.sheet-menu-anchor {
  position: relative;
}

.sheet-menu {
  position: absolute;
  right: 0;
  top: 100%;
  z-index: 30;
  display: flex;
  flex-direction: column;
  gap: 0.35rem;
  min-width: 11rem;
  padding: 0.5rem;
  background: var(--bg-2);
  border: 1px solid var(--border);
  border-radius: 8px;
}

.mobile-sheet-backdrop {
  position: fixed;
  inset: 0;
  z-index: 60;
  display: flex;
  align-items: flex-end;
  background: rgba(2, 6, 23, 0.55);
}

.mobile-sheet {
  width: 100%;
  display: flex;
  flex-direction: column;
  background: var(--bg-1);
  border-top: 1px solid var(--border);
  border-radius: 14px 14px 0 0;
  padding-bottom: var(--safe-bottom);
  overflow: hidden;
  transition: height 0.18s ease;
}

.mobile-sheet-head {
  display: flex;
  align-items: center;
  gap: 0.5rem;
  padding: 0.1rem 0.75rem 0.35rem;
  border-bottom: 1px solid var(--border);
}

.mobile-sheet-handle {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 3rem;
  height: 1.15rem;
  padding: 0;
  border: none;
  background: transparent;
}

.handle-grip {
  width: 2.25rem;
  height: 0.28rem;
  border-radius: 999px;
  background: var(--border);
}

.mobile-sheet-title {
  flex: 1 1 auto;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 0.85rem;
}

.mobile-sheet-body {
  flex: 1 1 auto;
  min-height: 0;
  overflow: auto;
  padding: 0 0.5rem;
}

@media (max-width: 767px) {
  .run-workspace {
    padding: 0.5rem 0.5rem calc(0.5rem + var(--safe-bottom));
  }

  .workspace-bar {
    flex-wrap: wrap;
    gap: 0.4rem;
  }

  .ws-badge {
    display: none;
  }

  .loading-badge {
    display: none;
  }

  .workspace-body {
    flex-direction: column;
  }

  .outputs-rail,
  .outputs-rail.is-collapsed {
    flex: 0 0 auto;
    max-height: 30dvh;
  }
}
</style>
