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
import type {
  ForceSucceedNodeResponse,
  LogEvent,
  NodeRunSummary,
  NodeStatus,
  RespondDecisionResponse,
  RunDetailResponse,
  RunStatus,
  WSEvent
} from '../api/types'
import { logEventFromWSEvent } from '../lib/liveLog'
import { buildRunNodeShareUrl, currentRoute, navigateTo, replaceRunNodeQuery } from '../router'
import DagCanvas from '../components/DagCanvas.vue'
import NodeDivergeModal from '../components/NodeDivergeModal.vue'
import NodeInlinePanel from '../components/NodeInlinePanel.vue'
import RunSideDrawer from '../components/RunSideDrawer.vue'

const props = defineProps<{
  runId: string
}>()

const emit = defineEmits<{
  (e: 'deleted'): void
  /** The server accepted the delete request (including the normal async DELETING reply). */
  (e: 'delete-accepted'): void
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
const noticeMessage = ref('')
/** Async delete acknowledgement in flight: the Delete buttons are disabled and show `Deleting…`. */
const deleting = ref(false)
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

/** Per-node panel refresh revisions, bumped when the server projection changed under a panel. */
const nodeRefreshSeqByAddr = shallowRef<Record<string, number>>({})

const isNarrow = ref(false)
const sheetNodeAddr = ref('')
const sheetExpanded = ref(false)
const mobileMenuOpen = ref(false)
const sideDrawerRef = ref<InstanceType<typeof RunSideDrawer> | null>(null)

const deepLinkInput = ref('')
const deepLinkCopied = ref(false)
const runIdCopied = ref(false)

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

/**
 * Memo key for the open cards only: a live frame or a projection refresh bumps the revision of that
 * single expanded card, so streaming never invalidates the geometry of the collapsed ones.
 */
const expandedRevisions = computed<Record<string, number>>(() => {
  const revisions: Record<string, number> = {}
  for (const addr of expandedNodeAddrs.value) {
    revisions[addr] = (liveLogSeqByNode.value[addr] ?? 0) + (nodeRefreshSeqByAddr.value[addr] ?? 0)
  }
  return revisions
})

const RUN_REFRESH_DEBOUNCE_MS = 150
const TERMINAL_NODE_STATUSES: ReadonlySet<string> = new Set([
  'SUCCEEDED',
  'FAILED',
  'FALLBACK_TRIGGERED'
])
const FAN_OUT_NODE_KINDS: ReadonlySet<string> = new Set(['dynamic_worker', 'serialized_worker'])

let wsHandle: WSConnectionHandle | null = null
let runRefreshTimer: ReturnType<typeof setTimeout> | null = null
let narrowQuery: MediaQueryList | null = null
let logFlushScheduled = false
let disposed = false
let wsSawDisconnect = false
let snapshotInFlight = 0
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
      if (expanded.has(key) || key === sheetNodeAddr.value) {
        nextSeq[key] = (nextSeq[key] ?? 0) + 1
        changed = true
      }
    }
    dirtyLogNodes.clear()
    if (changed) {
      liveLogSeqByNode.value = nextSeq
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
  if (!props.runId || disposed) return
  clearRunRefreshTimer()
  const seq = ++runLoadSeq
  const runId = props.runId
  const isCurrent = () => !disposed && seq === runLoadSeq && runId === props.runId
  snapshotInFlight += 1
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
    snapshotInFlight -= 1
    if (isCurrent()) loading.value = false
  }
}

// Board messages and human interjections are persisted in the node conversation, so an open
// inspector must re-read the server projection; a WS frame alone cannot reconstruct them.
const BOARD_REFRESH_KINDS = new Set(['board_message', 'human_interjection'])

function nodeRefreshFor(nodeAddr: string): number {
  return nodeRefreshSeqByAddr.value[nodeAddr] ?? 0
}

function bumpExpandedNodeRefresh(nodeAddr: string) {
  const keys = logBucketKeys(nodeAddr)
  const next = { ...nodeRefreshSeqByAddr.value }
  let hit = false
  for (const key of keys) {
    if (expandedNodeAddrs.value.has(key) || key === sheetNodeAddr.value) {
      next[key] = (next[key] ?? 0) + 1
      hit = true
    }
  }
  if (hit) nodeRefreshSeqByAddr.value = next
}

/**
 * Same-epoch lifecycle ordering used to keep a delayed HTTP answer response from regressing a
 * node status that already advanced (e.g. a WebSocket `RUNNING` frame landing before the reply).
 */
const NODE_STATUS_RANK: Record<NodeStatus, number> = {
  PENDING: 0,
  QUEUED_SLOT: 1,
  RUNNING: 2,
  WAITING_HUMAN: 3,
  ARMED: 3,
  PAUSED: 3,
  SUCCEEDED: 4,
  FAILED: 4,
  FALLBACK_TRIGGERED: 4
}

function nodeStatusRank(status: string | undefined): number | null {
  if (!status) return null
  const rank = (NODE_STATUS_RANK as Record<string, number>)[status]
  return typeof rank === 'number' ? rank : null
}

/**
 * The answer POST reply describes the transition observed when the server handled the request; a
 * live WebSocket status may already be newer by the time the HTTP response reaches the browser.
 * Treat the reply as a fallback: only apply it when the displayed node is still at the same epoch
 * (or older) and has not moved past the status the reply describes.
 */
function shouldApplyDecisionResponse(
  node: NodeRunSummary,
  confirmedStatus: NodeStatus,
  confirmedEpoch: number | null
): boolean {
  const currentEpoch =
    typeof node.current_epoch === 'number' && Number.isFinite(node.current_epoch)
      ? node.current_epoch
      : null
  if (confirmedEpoch !== null && currentEpoch !== null) {
    if (currentEpoch > confirmedEpoch) return false
    if (currentEpoch < confirmedEpoch) return true
  }
  if (node.status === confirmedStatus) return true
  // Answering the pending card is the one same-epoch backwards rank move the panel can cause.
  if (node.status === 'WAITING_HUMAN' && confirmedStatus === 'QUEUED_SLOT') return true
  const currentRank = nodeStatusRank(node.status)
  const confirmedRank = nodeStatusRank(confirmedStatus)
  if (currentRank !== null && confirmedRank !== null && currentRank > confirmedRank) {
    return false
  }
  return true
}

/**
 * An inline panel answered a decision card. Apply the server-confirmed status/epoch when the
 * response carries one and the displayed node has not already moved on; an accepted-without-resume
 * reply leaves the node untouched and only refreshes the panel and run snapshot.
 */
function handleDecisionAnswered(
  payload: { nodeAddr?: string; response?: RespondDecisionResponse } | string
) {
  const nodeAddr = typeof payload === 'string' ? payload : payload?.nodeAddr
  if (!nodeAddr) return
  const response = typeof payload === 'string' ? undefined : payload?.response
  if (run.value) {
    const confirmedStatus =
      response?.accepted === true && typeof response.status === 'string' && response.status.trim()
        ? (response.status as NodeStatus)
        : null
    if (confirmedStatus) {
      const confirmedEpoch =
        typeof response?.epoch === 'number' && Number.isFinite(response.epoch)
          ? response.epoch
          : null
      const nodes = (run.value.nodes ?? []).map((n) => {
        if (nodeId(n) !== nodeAddr && n.address !== nodeAddr) return n
        if (!shouldApplyDecisionResponse(n, confirmedStatus, confirmedEpoch)) return n
        return {
          ...n,
          status: confirmedStatus,
          current_epoch: confirmedEpoch !== null ? confirmedEpoch : n.current_epoch
        }
      })
      run.value = { ...run.value, nodes }
    }
  }
  bumpExpandedNodeRefresh(nodeAddr)
  scheduleRunRefresh()
}

function handleForceSucceeded(payload: {
  nodeAddr?: string
  response?: ForceSucceedNodeResponse
}) {
  const nodeAddr = payload?.nodeAddr
  const response = payload?.response
  if (!nodeAddr || !run.value) return
  if (response?.pending) {
    bumpExpandedNodeRefresh(nodeAddr)
    scheduleRunRefresh()
    return
  }
  const nodes = (run.value.nodes ?? []).map((n) => {
    if (nodeId(n) !== nodeAddr && n.address !== nodeAddr) return n
    return {
      ...n,
      status: (response?.status || 'SUCCEEDED') as NodeStatus,
      error_message: '',
      work_branch: response?.work_branch || n.work_branch,
      commit_sha: response?.commit_sha || n.commit_sha
    }
  })
  run.value = {
    ...run.value,
    status: (response?.run_status || run.value.status) as RunStatus,
    nodes
  }
  bumpExpandedNodeRefresh(nodeAddr)
  scheduleRunRefresh()
}

function clearRunRefreshTimer() {
  if (runRefreshTimer === null) return
  clearTimeout(runRefreshTimer)
  runRefreshTimer = null
}

/**
 * Trailing debounce for the full snapshot: a topology or status burst re-reads the run once, a
 * whole window after the last frame, instead of once per frame.
 */
function scheduleRunRefresh() {
  if (runRefreshTimer !== null) clearTimeout(runRefreshTimer)
  runRefreshTimer = setTimeout(() => {
    runRefreshTimer = null
    void loadRun()
  }, RUN_REFRESH_DEBOUNCE_MS)
}

function handleWSEvent(ev: WSEvent) {
  const payload = (ev.payload ?? {}) as Record<string, unknown>
  if (ev.topic === 'sofa-events') {
    const logEv = logEventFromWSEvent(ev, props.runId)
    if (!logEv) return
    appendLiveLog(logEv)
    if (
      BOARD_REFRESH_KINDS.has(logEv.kind) ||
      BOARD_REFRESH_KINDS.has(String(ev.type ?? ''))
    ) {
      bumpExpandedNodeRefresh(logEv.node_addr)
    }
    const local = findNode(logEv.node_addr)
    if (!local) {
      // A slice that just fanned out logs before its summary reached this page: re-read the run.
      scheduleRunRefresh()
      return
    }
    if (local.status === 'PENDING' || local.status === 'QUEUED_SLOT') {
      // Proof of life: the node is emitting, so it is running whatever the cached summary said.
      run.value = {
        ...run.value!,
        nodes: (run.value?.nodes ?? []).map((n) =>
          nodeId(n) === nodeId(local) ? { ...n, status: 'RUNNING' as NodeStatus } : n
        )
      }
    }
    return
  }

  if (ev.topic !== 'sofa.run.events' || !run.value) return

  const kind = String(payload.kind || ev.type || '')
  const nodeAddr = String(ev.node_addr || payload.node_addr || '')
  const nextStatus = payload.status ? String(payload.status) : ''
  const nextRunStatus = payload.run_status ? String(payload.run_status) : ''
  // Keep "no epoch supplied" distinct from the meaningful explicit value 0: `e0` is a real epoch
  // the dashboard must be able to render, so only absence or a non-numeric value falls back.
  const rawEpoch = payload.epoch ?? ev.epoch
  const nextEpoch =
    typeof rawEpoch === 'number' && Number.isFinite(rawEpoch) ? rawEpoch : undefined

  if (kind === 'topology_changed') {
    if (nextStatus) run.value = { ...run.value, status: nextStatus as RunStatus }
    scheduleRunRefresh()
    return
  }

  if (!nodeAddr) {
    if (kind === 'node_status') return
    if (nextStatus) run.value = { ...run.value, status: nextStatus as RunStatus }
    // A run-level status event also changes downstream cards and outputs, not just the badge.
    scheduleRunRefresh()
    return
  }

  // Contract frames are complete: `error` is omitted precisely when the node has no failure, so an
  // absent `error` must clear the cached text. Legacy partial frames carry neither `prior_status`
  // nor a numeric `epoch`, and there an absent `error` still means "unchanged".
  const isContractFrame =
    typeof payload.prior_status === 'string' || typeof payload.epoch === 'number'

  const current = run.value
  let updated = false
  let changed = false
  let fanOut = false
  const nodes = (current.nodes ?? []).map((n) => {
    if (nodeId(n) !== nodeAddr && n.address !== nodeAddr) return n
    updated = true
    const status = (nextStatus || n.status) as NodeStatus
    const epoch = nextEpoch ?? n.current_epoch
    if (status !== n.status || epoch !== n.current_epoch) changed = true
    if (FAN_OUT_NODE_KINDS.has(n.kind)) fanOut = true
    return {
      ...n,
      status,
      current_epoch: epoch,
      work_branch: typeof payload.work_branch === 'string' ? payload.work_branch : n.work_branch,
      commit_sha: typeof payload.commit_sha === 'string' ? payload.commit_sha : n.commit_sha,
      // The node_status contract carries failure text in `error`; `error_message` is the legacy
      // field kept for older publishers. An omitted `error` on a contract frame means "clean".
      error_message:
        typeof payload.error === 'string'
          ? payload.error
          : typeof payload.error_message === 'string'
            ? payload.error_message
            : isContractFrame
              ? ''
              : n.error_message
    }
  })
  run.value = {
    ...current,
    status: nextRunStatus ? (nextRunStatus as RunStatus) : current.status,
    nodes
  }

  if (!updated) {
    // A newly expanded dynamic slice: the local list cannot infer it, so re-read the topology.
    scheduleRunRefresh()
    return
  }
  if (changed) bumpExpandedNodeRefresh(nodeAddr)
  if (fanOut || TERMINAL_NODE_STATUSES.has(nextStatus) || nextStatus === 'QUEUED_SLOT') {
    scheduleRunRefresh()
  }
}

function reconnectWS() {
  wsHandle?.close()
  wsSawDisconnect = false
  // The run feed deliberately keeps the legacy `?run_id=` URL: the run page needs both the run and
  // the node log topics, and the byte-exact URL is part of the published WS contract.
  wsHandle = connectWS(props.runId, {
    onEvent: handleWSEvent,
    onStatusChange: (st) => {
      if (disposed) return
      wsStatus.value = st
      if (st === 'closed' || st === 'error') {
        wsSawDisconnect = true
        return
      }
      if (st === 'open' && wsSawDisconnect) {
        wsSawDisconnect = false
        void loadRun()
      }
    }
  })
}

function handleVisibilityChange() {
  if (disposed) return
  if (document.visibilityState !== 'visible') return
  if (snapshotInFlight > 0) return
  void loadRun()
}

function resetLiveLogs() {
  rawLogsByNode.clear()
  dirtyLogNodes.clear()
  liveLogSeqByNode.value = {}
  sheetLogsSeq.value = 0
  nodeRefreshSeqByAddr.value = {}
}

watch(
  () => props.runId,
  () => {
    focusedNodeAddr.value = ''
    expandedNodeAddrs.value = new Set<string>()
    sheetNodeAddr.value = ''
    clearRunRefreshTimer()
    nodeRefreshSeqByAddr.value = {}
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
  disposed = false
  if (typeof window.matchMedia === 'function') {
    narrowQuery = window.matchMedia(NARROW_QUERY)
    syncNarrow()
    narrowQuery.addEventListener?.('change', syncNarrow)
  }
  document.addEventListener('visibilitychange', handleVisibilityChange)
  void loadRun()
  reconnectWS()
})

onUnmounted(() => {
  disposed = true
  document.removeEventListener('visibilitychange', handleVisibilityChange)
  narrowQuery?.removeEventListener?.('change', syncNarrow)
  narrowQuery = null
  wsHandle?.close()
  wsHandle = null
  clearRunRefreshTimer()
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
  // click is resolved in the toggle handler so one click never mounts two panels.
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
  if (isNarrow.value) {
    cardClickPending = false
    focusedNodeAddr.value = id
    openSheet(id)
    return
  }
  if (cardClickPending) {
    cardClickPending = false
    focusedNodeAddr.value = id
    // A plain card click focuses ONE node: patrolling the graph must not stack panels.
    if (!expandedNodeAddrs.value.has(id) || expandedNodeAddrs.value.size > 1) {
      expandedNodeAddrs.value = new Set([id])
      void primePanelLogs(id)
    }
    return
  }
  // The card's own expand toggle keeps the incremental add/delete semantics (side-by-side panels).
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

/** Clipboard write with a `document.execCommand` fallback: the API is absent on insecure origins. */
async function copyText(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text)
      return true
    }
  } catch {
    // Fall through to the legacy path instead of throwing at the operator.
  }
  try {
    const area = document.createElement('textarea')
    area.value = text
    area.setAttribute('readonly', '')
    area.style.position = 'fixed'
    area.style.opacity = '0'
    document.body.appendChild(area)
    area.select()
    const ok = typeof document.execCommand === 'function' ? document.execCommand('copy') : false
    document.body.removeChild(area)
    return ok
  } catch {
    return false
  }
}

async function copyRunId() {
  if (!props.runId) return
  const ok = await copyText(props.runId)
  runIdCopied.value = ok
  if (!ok) return
  setTimeout(() => {
    runIdCopied.value = false
  }, 1200)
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

async function handlePause() {
  errorMessage.value = ''
  noticeMessage.value = ''
  mobileMenuOpen.value = false
  try {
    await pauseRun(props.runId)
    await loadRun()
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Pause failed'
  }
}

async function handlePauseImmediate() {
  errorMessage.value = ''
  noticeMessage.value = ''
  mobileMenuOpen.value = false
  try {
    await pauseRun(props.runId, { immediate: true })
    await loadRun()
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Pause failed'
  }
}

async function handleResume() {
  errorMessage.value = ''
  noticeMessage.value = ''
  mobileMenuOpen.value = false
  try {
    // Keep the raw response: existing tests stub `resumeRun` with `undefined`.
    const res = await resumeRun(props.runId)
    await loadRun()
    if (res?.queued) {
      noticeMessage.value = 'Resume queued: the run will resume automatically once it is paused'
    }
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Resume failed'
  }
}

async function handleDelete() {
  errorMessage.value = ''
  mobileMenuOpen.value = false
  if (deleting.value) return
  deleting.value = true
  try {
    const ack = await deleteRun(props.runId)
    if (!ack || typeof ack !== 'object') {
      // Pre-`no_wait` server answered with an empty body: cleanup already finished.
      emit('delete-accepted')
      emit('deleted')
      return
    }
    if (ack.error_code || ack.error_message) {
      errorMessage.value = ack.error_message || ack.error_code || ''
      return
    }
    if (ack.warning) {
      errorMessage.value = `Warning: ${ack.warning}`
    }
    // The normal async reply reports `{deleted:false,status:"DELETING"}`: the run already left
    // the pending-decision population, so refresh the shell badge without waiting for a WS frame.
    emit('delete-accepted')
    if (ack.deleted === true) {
      emit('deleted')
      return
    }
    // Async delete: flip the badge now, the WS stream carries the final DELETED transition.
    if (run.value) {
      run.value = { ...run.value, status: ack.status ?? 'DELETING' }
    }
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Delete failed'
  } finally {
    deleting.value = false
  }
}

function toggleSensitive() {
  revealSensitive.value = !revealSensitive.value
  void loadRun()
}

function toggleSideDrawer() {
  sideDrawerRef.value?.toggle()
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
        <strong class="mono run-id" data-testid="run-id-header" :title="runId">{{ runId }}</strong>
        <button
          type="button"
          class="ghost copy-run-id-btn"
          data-testid="copy-run-id"
          :title="`Copy ${runId}`"
          @click="copyRunId"
        >
          {{ runIdCopied ? 'Copied' : 'Copy ID' }}
        </button>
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
        <button type="button" data-testid="side-drawer-toggle" @click="toggleSideDrawer">
          Variables / Outputs
        </button>
        <button
          v-if="run && ['PENDING', 'RUNNING', 'WAITING_HUMAN'].includes(run.status)"
          type="button"
          class="warn"
          @click="handlePause"
        >
          Pause
        </button>
        <button
          v-if="run && ['PENDING', 'RUNNING', 'WAITING_HUMAN', 'PAUSING'].includes(run.status)"
          type="button"
          class="danger"
          @click="handlePauseImmediate"
        >
          Pause Immediate
        </button>
        <button type="button" class="primary" @click="handleResume">Resume</button>
        <button
          type="button"
          class="danger"
          data-testid="run-delete"
          :disabled="deleting"
          :aria-busy="deleting"
          @click="handleDelete"
        >
          {{ deleting ? 'Deleting…' : 'Delete' }}
        </button>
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
            <button type="button" data-testid="side-drawer-toggle-mobile" @click="toggleSideDrawer(); mobileMenuOpen = false">
              Variables / Outputs
            </button>
            <button
              v-if="run && ['PENDING', 'RUNNING', 'WAITING_HUMAN'].includes(run.status)"
              type="button"
              class="warn"
              @click="handlePause"
            >
              Pause
            </button>
            <button
              v-if="run && ['PENDING', 'RUNNING', 'WAITING_HUMAN', 'PAUSING'].includes(run.status)"
              type="button"
              class="danger"
              @click="handlePauseImmediate"
            >
              Pause Immediate
            </button>
            <button type="button" class="primary" @click="handleResume">Resume</button>
            <button
              type="button"
              class="danger"
              data-testid="run-delete-mobile"
              :disabled="deleting"
              :aria-busy="deleting"
              @click="handleDelete"
            >
              {{ deleting ? 'Deleting…' : 'Delete' }}
            </button>
          </div>
        </div>
      </div>
    </header>

    <p v-if="errorMessage" class="error-banner">{{ errorMessage }}</p>
    <p v-if="noticeMessage" class="notice-banner">{{ noticeMessage }}</p>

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
          :expanded-revisions="expandedRevisions"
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
              :refresh-seq="nodeRefreshFor(node.canonical_address || node.address)"
              :active="true"
              @diverge="openDivergeModal"
              @open-reused-node="openReusedNode"
              @decision-answered="handleDecisionAnswered"
              @force-succeeded="handleForceSucceeded"
            />
          </template>
        </DagCanvas>
      </div>

      <RunSideDrawer
        ref="sideDrawerRef"
        :run-id="runId"
        :namespace="run?.namespace ?? ''"
        :outputs="outputEntries"
        :reveal-sensitive="revealSensitive"
        :narrow="isNarrow"
        @toggle-sensitive="toggleSensitive"
      />
    </div>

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
              :refresh-seq="nodeRefreshFor(sheetNodeAddr)"
              :active="true"
              @diverge="openDivergeModal"
              @open-reused-node="openReusedNode"
              @decision-answered="handleDecisionAnswered"
              @force-succeeded="handleForceSucceeded"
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
  white-space: nowrap;
  user-select: text;
}

.copy-run-id-btn {
  padding: 0.15rem 0.45rem;
  font-size: 0.72rem;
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

.notice-banner {
  margin: 0;
  padding: 0.5rem 0.75rem;
  border: 1px solid var(--accent);
  border-radius: 8px;
  color: var(--accent);
  background: rgba(56, 189, 248, 0.08);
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
  display: flex;
  flex-direction: column;
  flex: 1 1 auto;
  min-height: 0;
  overflow: hidden;
  padding: 0 0.5rem 0.5rem;
}

@media (max-width: 767px) {
  /* Only the narrow bar truncates: on desktop the operator must read (and copy) the whole id. */
  .run-id {
    max-width: 13rem;
    overflow: hidden;
    text-overflow: ellipsis;
  }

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
}
</style>
