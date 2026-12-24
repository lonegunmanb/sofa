<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import {
  getNode,
  getNodeLogs,
  listDecisions,
  postBoardMessage,
  rerunNode,
  respondDecision
} from '../api/client'
import type {
  AfterStepView,
  ConversationEntry,
  DecisionCard,
  InterjectTarget,
  LogEvent,
  LogUsage,
  NodeDetailResponse,
  PublishedArtifact,
  QCRoundVerdictSummary,
  RespondDecisionPayload
} from '../api/types'
import { buildLogLines } from '../lib/logStream'
import { isHtmlArtifact, isTextPreviewableArtifact } from '../lib/artifactKind'
import ArtifactSandboxPreview from './ArtifactSandboxPreview.vue'
import ArtifactTextPreview from './ArtifactTextPreview.vue'
import ArtifactLinkActions from './ArtifactLinkActions.vue'
import DecisionCardItem from './DecisionCardItem.vue'
import WritablePathsPanel from './WritablePathsPanel.vue'

const props = defineProps<{
  runId: string
  nodeAddr: string
  liveLogs: LogEvent[]
  /** Monotonic counter bumped by the parent when server-side board state may have changed. */
  refreshSeq?: number
  /** Monotonic revision bumped once per flushed live-log batch, even when bucket identity is stable. */
  liveLogsSeq?: number
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'mutated'): void
}>()

const detail = ref<NodeDetailResponse | null>(null)
const historicalLogs = ref<LogEvent[]>([])
const loading = ref(false)
const errorMessage = ref('')
const actionStatus = ref('')

// Pure conversation/log projections live below as free functions so they stay testable and free of
// Vue state: the drawer only owns refs and fenced loads.

/** Order the board conversation by its authoritative `timeline_seq`, falling back to creation. */
function sortConversationEntries(entries: ConversationEntry[]): ConversationEntry[] {
  return [...entries].sort((a, b) => {
    if (a.timeline_seq !== b.timeline_seq) return a.timeline_seq - b.timeline_seq
    const at = Date.parse(a.created_at)
    const bt = Date.parse(b.created_at)
    if (Number.isFinite(at) && Number.isFinite(bt) && at !== bt) return at - bt
    return a.id.localeCompare(b.id)
  })
}

function logEventKey(ev: LogEvent): string {
  if (ev.event_id) return `${ev.epoch}|${ev.event_id}`
  return `${ev.epoch}|${ev.timestamp}|${ev.kind}|${ev.text ?? ''}|${ev.error ?? ''}`
}

/**
 * Last merge, memoized on the *inputs themselves* rather than on a hand-rolled summary of them:
 * the archived array is replaced by every load, live buckets are appended in place so their
 * identity is stable, and `liveBatch` changes once per flush. `selection` pins the memo to the node
 * on screen, so two nodes can never share a projection.
 */
let mergeMemo: {
  selection: string
  historical: LogEvent[]
  live: LogEvent[]
  liveBatch: number
  events: LogEvent[]
} | null = null

/**
 * Merge archived and live events: dedupe by `(epoch, event_id)` then order by `(epoch, timestamp)`.
 */
function mergeLogEvents(
  historical: LogEvent[],
  live: LogEvent[],
  liveBatch = 0,
  selection = ''
): LogEvent[] {
  if (
    mergeMemo &&
    mergeMemo.selection === selection &&
    mergeMemo.historical === historical &&
    mergeMemo.live === live &&
    mergeMemo.liveBatch === liveBatch
  ) {
    return mergeMemo.events
  }
  const seen = new Set<string>()
  const merged: LogEvent[] = []
  for (const ev of [...historical, ...live]) {
    const key = logEventKey(ev)
    if (seen.has(key)) continue
    seen.add(key)
    merged.push(ev)
  }
  merged.sort((a, b) => {
    if (a.epoch !== b.epoch) return a.epoch - b.epoch
    if (a.timestamp === b.timestamp) return 0
    return a.timestamp < b.timestamp ? -1 : 1
  })
  mergeMemo = { selection, historical, live, liveBatch, events: merged }
  return merged
}

/** Keep the newest `size` lines so a multi-epoch stream never renders tens of thousands of nodes. */
function tailWindow<T>(items: T[], size: number): T[] {
  if (size <= 0 || items.length <= size) return items
  return items.slice(items.length - size)
}

const LOG_TAIL_LINES = 500
const LOG_RENDER_WINDOW = 300
const logRenderWindow = ref(LOG_RENDER_WINDOW)

const conversation = ref<ConversationEntry[]>([])
const showArchivedConversation = ref(false)
const clearConversationOnRerun = ref(false)
const interjectMessage = ref('')
const interjectTarget = ref<InterjectTarget>('worker')
const waitForConfirmation = ref(false)
const rerunReason = ref('')
const previewArtifact = ref<PublishedArtifact | null>(null)
const textPreviewArtifact = ref<PublishedArtifact | null>(null)
const linkArtifact = ref<PublishedArtifact | null>(null)

function formatTokenCount(value?: number): string {
  if (typeof value !== 'number' || !Number.isFinite(value)) return '0'
  return Math.trunc(value)
    .toString()
    .replace(/\B(?=(\d{3})+(?!\d))/g, ',')
}

function usageLine(usage?: LogUsage): string {
  if (!usage) return ''
  return [
    `input ${formatTokenCount(usage.input_tokens)}`,
    `output ${formatTokenCount(usage.output_tokens)}`,
    `reasoning ${formatTokenCount(usage.reasoning_tokens)}`,
    `cache read ${formatTokenCount(usage.cache_read_tokens)}`
  ].join(' · ')
}

const pendingDecisions = ref<DecisionCard[]>([])
const decisionError = ref('')
const submittingDecision = ref(false)

// `summary.after_steps` carries the rich per-step record (trap type, trap card id,
// deadline, poll cadence); the top-level `after_steps` is the sanitized REST view.
// Both are ordered by step index already, but we sort defensively before rendering.
const afterSteps = computed<AfterStepView[]>(() => {
  const current = currentDetail.value
  if (!current) return []
  const rich = current.summary?.after_steps
  const raw = rich?.length ? rich : current.after_steps
  if (!raw?.length) return []
  return [...raw]
    .sort((a, b) => a.index - b.index)
    .map((step) => ({ ...step, address: step.address || `after[${step.index}]` }))
})

function formatDurationNs(ns?: number): string {
  if (typeof ns !== 'number' || !Number.isFinite(ns) || ns <= 0) return ''
  const seconds = Math.round(ns / 1e9)
  if (seconds < 60) return `${seconds}s`
  const minutes = Math.round(seconds / 60)
  if (minutes < 60) return `${minutes}m`
  const hours = Math.round(minutes / 60)
  return `${hours}h`
}

function formatTimestamp(value?: string): string {
  if (!value) return ''
  const parsed = Date.parse(value)
  if (Number.isNaN(parsed)) return value
  return new Date(parsed).toLocaleString()
}

function formatRemainingDuration(totalSeconds: number): string {
  if (totalSeconds < 60) return `${totalSeconds}s`
  const minutes = Math.floor(totalSeconds / 60)
  const seconds = totalSeconds % 60
  if (minutes < 60) return seconds ? `${minutes}m ${seconds}s` : `${minutes}m`
  const hours = Math.floor(minutes / 60)
  const restMinutes = minutes % 60
  return restMinutes ? `${hours}h ${restMinutes}m` : `${hours}h`
}

// The absolute deadline is locale-dependent, so the actionable part of a parked timer step is how
// much longer the run will wait. `nowMs` is injectable to keep the rendering deterministic.
function formatRemaining(deadline?: string, nowMs = Date.now()): string {
  if (!deadline) return ''
  const parsed = Date.parse(deadline)
  if (Number.isNaN(parsed)) return ''
  const deltaSeconds = Math.round((parsed - nowMs) / 1000)
  if (deltaSeconds === 0) return 'expired'
  const duration = formatRemainingDuration(Math.abs(deltaSeconds))
  return deltaSeconds > 0 ? `in ${duration}` : `expired ${duration} ago`
}

function deadlineSummary(deadline?: string): string {
  const absolute = formatTimestamp(deadline)
  if (!absolute) return ''
  const remaining = formatRemaining(deadline)
  return remaining ? `Deadline ${absolute} (${remaining})` : `Deadline ${absolute}`
}

// Human-readable polling / waiting summary for one after chain step. Poll bookkeeping wins over
// the trap type because a polling trap is both "armed" and "waiting on a remote condition".
function afterStepSummary(step: AfterStepView): string {
  const parts: string[] = []
  const polling =
    Boolean(step.poll_interval || step.poll_in_flight || step.last_observed) ||
    step.kind === 'poll' ||
    step.trap_type === 'poll'
  const timer = step.kind === 'timer' || step.trap_type === 'timer'

  if (polling) {
    const cadence = formatDurationNs(step.poll_interval)
    parts.push(cadence ? `Polling every ${cadence}` : 'Polling')
    if (step.poll_in_flight) parts.push('request in flight')
    if (step.last_observed) parts.push(`last observed: ${step.last_observed}`)
  } else if (timer) {
    parts.push(deadlineSummary(step.deadline_at) || 'Waiting for the timer deadline')
  } else if (step.kind === 'action') {
    parts.push(step.output ? String(step.output) : 'Awaiting action completion')
  } else if (step.trap_type === 'human' || step.kind === 'trap' || step.trap_card_id) {
    parts.push(
      step.trap_name ? `Awaiting human decision on ${step.trap_name}` : 'Awaiting human decision'
    )
    if (step.trap_card_id) parts.push(`card ${step.trap_card_id}`)
  }

  if (!timer && step.deadline_at) parts.push(deadlineSummary(step.deadline_at))
  if (step.outcome) parts.push(`outcome: ${step.outcome}`)
  if (step.rework_name) parts.push(`rework: ${step.rework_name}`)
  if (step.error_message) parts.push(step.error_message)
  if (!parts.length) parts.push(step.status)
  return parts.join(' · ')
}

// Every inspector/decision load is fenced to the selection that started it so a
// slow response for node A can never be rendered or submitted under node B.
let selectionGeneration = 0
// A board refresh must never fence off the load that is still fetching history: it bumps only the
// projection order, so the in-flight log result lands and its `loading` finalizer still runs.
let loadGeneration = 0
let projectionSeq = 0
let appliedProjectionSeq = 0
const detailSelectionKey = ref('')

function currentSelectionKey() {
  return `${props.runId}::${props.nodeAddr}`
}

// A detail payload is only renderable while it still belongs to the selection on
// screen. This makes the previous node's artifacts, previews and prepared links
// structurally unreachable after a switch, even if a new load fails or returns
// no artifacts at all.
const currentDetail = computed(() =>
  detail.value && detailSelectionKey.value === currentSelectionKey() ? detail.value : null
)

const showQCVerdicts = ref(false)

const latestQCVerdict = computed<QCRoundVerdictSummary | null>(() => {
  // The REST projection orders entries ascending by (epoch, round), so the tail is the
  // newest verdict even across a round reset in a later epoch.
  const verdicts = currentDetail.value?.qc_verdicts ?? []
  if (!verdicts.length) return null
  return verdicts[verdicts.length - 1] ?? null
})

// Only addresses belonging to the current selection are considered; a stale
// detail payload must never widen the decision filter.
const selectedAddresses = computed(() => {
  const addresses = new Set<string>()
  if (props.nodeAddr) addresses.add(props.nodeAddr)
  const current = currentDetail.value
  if (current) {
    if (current.node_addr) addresses.add(current.node_addr)
    if (current.summary?.canonical_address) addresses.add(current.summary.canonical_address)
  }
  return addresses
})

// Worker nodes always carry their own pending decision cards, so the drawer must never issue a
// run-wide pending-decision query for them. Only a non-worker trap host that has no inline cards may
// fall back to the bounded run-wide query.
const WORKER_NODE_KINDS = new Set(['worker', 'dynamic_worker', 'serialized_worker'])

function needsRunWideDecisionFallback(detailNode: NodeDetailResponse | null): boolean {
  if (!detailNode) return false
  if (detailNode.status !== 'WAITING_HUMAN') return false
  if ((detailNode.decision_cards ?? []).some((card) => card.status === 'PENDING')) return false
  // An older projection without a kind cannot be proven to be a worker host, so it keeps the
  // bounded fallback instead of silently hiding a trap card.
  return !WORKER_NODE_KINDS.has(detailNode.summary?.kind ?? '')
}

function inlinePendingDecisions(): DecisionCard[] {
  const addresses = selectedAddresses.value
  return (currentDetail.value?.decision_cards ?? []).filter(
    (card) => card.status === 'PENDING' && addresses.has(card.node_addr)
  )
}

async function loadPendingDecisions(startedAt: number) {
  decisionError.value = ''
  if (!needsRunWideDecisionFallback(currentDetail.value)) {
    // Workers (and any node that already inlined its pending cards) are served straight from the
    // node projection: enumerating every pending decision of the run would be a run-wide scan.
    pendingDecisions.value = inlinePendingDecisions()
    return
  }
  try {
    const cards = await listDecisions({ run_id: props.runId, status: 'PENDING' })
    if (startedAt !== selectionGeneration) return
    // The node projection inlines its own pending cards; the run-wide list is the fallback for
    // older servers. Union them by card id so neither source can shadow the other.
    const union = new Map<string, DecisionCard>()
    for (const card of currentDetail.value?.decision_cards ?? []) {
      if (card.status === 'PENDING') union.set(card.card_id, card)
    }
    for (const card of cards) {
      if (card.status === 'PENDING') union.set(card.card_id, card)
    }
    const addresses = selectedAddresses.value
    pendingDecisions.value = [...union.values()].filter((card) => addresses.has(card.node_addr))
  } catch (err) {
    if (startedAt !== selectionGeneration) return
    pendingDecisions.value = [...(currentDetail.value?.decision_cards ?? [])].filter(
      (card) => card.status === 'PENDING' && selectedAddresses.value.has(card.node_addr)
    )
    decisionError.value = err instanceof Error ? err.message : 'Failed to load pending decisions'
  }
}

const archivedConversationCount = computed(
  () => conversation.value.filter((entry) => entry.archived).length
)

const boardConversation = computed<ConversationEntry[]>(() =>
  showArchivedConversation.value
    ? conversation.value
    : conversation.value.filter((entry) => !entry.archived)
)

// A `decision_request` conversation entry renders as a live DecisionCardItem while its card is
// still pending, and as a plain transcript row once it has been answered.
const pendingCardById = computed(() => {
  const map = new Map<string, DecisionCard>()
  for (const card of pendingDecisions.value) map.set(card.card_id, card)
  return map
})

const pendingTrapCard = computed(() =>
  pendingDecisions.value.find(
    (card) => card.kind === 'trap_human' || card.kind === 'trap_pr_closed'
  )
)

// An arbitration card is a hard release gate: free board chat is answered with 409 by the actor,
// so the input is disabled until the operator picks one of the structured rulings.
const pendingArbitrationCard = computed(() =>
  pendingDecisions.value.find((card) => card.kind === 'arbitration')
)

// Cards that already have an inline `decision_request` transcript row must not be rendered twice.
const orphanPendingDecisions = computed(() => {
  const inlineCardIds = new Set<string>()
  for (const entry of conversation.value) {
    if (entry.kind === 'decision_request' && entry.card_id) inlineCardIds.add(entry.card_id)
  }
  return pendingDecisions.value.filter((card) => !inlineCardIds.has(card.card_id))
})

const boardPostDisabledReason = computed(() => {
  const status = currentDetail.value?.status
  if (status === 'SUCCEEDED' || status === 'FALLBACK_TRIGGERED') {
    return 'This node is finished; direct board messages are disabled.'
  }
  if (pendingTrapCard.value) {
    return 'Answer the pending trap decision before posting a board message.'
  }
  if (pendingArbitrationCard.value) {
    return 'Answer the pending arbitration decision before posting a board message.'
  }
  return ''
})

const canPostBoardMessage = computed(() => !boardPostDisabledReason.value)

// A Worker-only (default) interjection keeps the pre-target rendering, so only a QC / both
// delivery is called out on the board.
function interjectBadge(target?: string): string {
  const normalized = (target ?? '').trim().toLowerCase()
  return normalized && normalized !== 'worker' ? `${normalized} only` : ''
}

async function loadInspector() {
  if (!props.runId || !props.nodeAddr) return
  const selectionAt = selectionGeneration
  const loadAt = ++loadGeneration
  const projectionAt = ++projectionSeq
  loading.value = true
  errorMessage.value = ''
  try {
    const [nodeResp, logsResp] = await Promise.all([
      getNode(props.runId, props.nodeAddr),
      getNodeLogs(props.runId, props.nodeAddr, { tailLines: LOG_TAIL_LINES })
    ])
    if (selectionAt !== selectionGeneration || loadAt !== loadGeneration) return
    // History belongs to this load and to the selection it was started for; a newer board refresh
    // cannot have produced it, so it is applied independently of the projection ordering.
    historicalLogs.value = logsResp
    if (projectionAt < appliedProjectionSeq) return
    appliedProjectionSeq = projectionAt
    detail.value = nodeResp
    detailSelectionKey.value = currentSelectionKey()
    conversation.value = sortConversationEntries(nodeResp.conversation ?? [])
    await loadPendingDecisions(selectionAt)
  } catch (err) {
    if (selectionAt !== selectionGeneration || loadAt !== loadGeneration) return
    errorMessage.value = err instanceof Error ? err.message : 'Failed to load node details'
  } finally {
    if (selectionAt === selectionGeneration && loadAt === loadGeneration) loading.value = false
  }
}

// Board frames only signal that the projection changed; they must not re-download the log history or
// re-open the full loading state. The `projection=board` read resolves conversation and cards
// without opening the current epoch's log archive.
async function refreshBoardProjection() {
  if (!props.runId || !props.nodeAddr) return
  const selectionAt = selectionGeneration
  const projectionAt = ++projectionSeq
  try {
    const nodeResp = await getNode(props.runId, props.nodeAddr, { projection: 'board' })
    if (selectionAt !== selectionGeneration) return
    if (projectionAt < appliedProjectionSeq) return
    appliedProjectionSeq = projectionAt
    // The board projection intentionally omits the log-derived session summary, so anything it did
    // not populate is preserved from the full payload already on screen.
    detail.value = { ...(detail.value ?? nodeResp), ...nodeResp }
    detailSelectionKey.value = currentSelectionKey()
    conversation.value = sortConversationEntries(nodeResp.conversation ?? [])
    await loadPendingDecisions(selectionAt)
  } catch (err) {
    if (selectionAt !== selectionGeneration) return
    errorMessage.value = err instanceof Error ? err.message : 'Failed to load node details'
  }
}

function onWritablePathsGranted() {
  void refreshBoardProjection()
}

watch(() => [props.runId, props.nodeAddr], () => {
  // The only place the selection fence advances: a refresh must never fence off the load that is
  // still fetching this node's log history.
  selectionGeneration += 1
  // Drop every piece of review state inherited from the previous selection: a
  // failed load for the new node must not keep showing the old node's pending
  // artifacts, previews or prepared download links.
  detail.value = null
  historicalLogs.value = []
  errorMessage.value = ''
  previewArtifact.value = null
  textPreviewArtifact.value = null
  linkArtifact.value = null
  pendingDecisions.value = []
  decisionError.value = ''
  actionStatus.value = ''
  conversation.value = []
  showArchivedConversation.value = false
  clearConversationOnRerun.value = false
  logRenderWindow.value = LOG_RENDER_WINDOW
  detailSelectionKey.value = ''
  loadInspector()
}, { immediate: true })

// WS frames only announce *that* the board changed; the refreshed server projection is the single
// source of truth. The debounce collapses bursts (agent reply + witness deltas) into one read.
let refreshTimer: ReturnType<typeof setTimeout> | null = null
watch(
  () => props.refreshSeq ?? 0,
  (next, prev) => {
    if (!next || next === prev) return
    if (refreshTimer) clearTimeout(refreshTimer)
    refreshTimer = setTimeout(() => {
      refreshTimer = null
      void refreshBoardProjection()
    }, 150)
  }
)

onUnmounted(() => {
  if (refreshTimer) {
    clearTimeout(refreshTimer)
    refreshTimer = null
  }
})

const combinedLogs = computed(() =>
  mergeLogEvents(historicalLogs.value, props.liveLogs, props.liveLogsSeq ?? 0, currentSelectionKey())
)

const logLines = computed(() => buildLogLines(combinedLogs.value))
const visibleLogLines = computed(() => tailWindow(logLines.value, logRenderWindow.value))
const hasEarlierLogLines = computed(() => logLines.value.length > visibleLogLines.value.length)

function loadEarlierLogLines() {
  logRenderWindow.value += LOG_RENDER_WINDOW
}

const logViewer = ref<HTMLElement | null>(null)
const followLogs = ref(true)
const LOG_STICKY_THRESHOLD_PX = 24
let attachedLogViewer: HTMLElement | null = null

function handleLogScroll() {
  const el = attachedLogViewer
  if (!el) return
  const distance = el.scrollHeight - el.scrollTop - el.clientHeight
  followLogs.value = distance <= LOG_STICKY_THRESHOLD_PX
}

function attachLogScroll() {
  detachLogScroll()
  const el = logViewer.value
  if (!el) return
  el.addEventListener('scroll', handleLogScroll, { passive: true })
  attachedLogViewer = el
}

function detachLogScroll() {
  if (!attachedLogViewer) return
  attachedLogViewer.removeEventListener('scroll', handleLogScroll)
  attachedLogViewer = null
}

function scrollLogsToBottom() {
  const el = logViewer.value
  if (el) el.scrollTop = el.scrollHeight
}

onMounted(() => {
  attachLogScroll()
})

onUnmounted(() => {
  detachLogScroll()
})

watch(logViewer, () => {
  attachLogScroll()
  if (followLogs.value) scrollLogsToBottom()
})

watch(logLines, async () => {
  if (!followLogs.value) return
  await nextTick()
  scrollLogsToBottom()
})

const effectiveBranch = computed(
  () =>
    currentDetail.value?.summary?.work_branch || currentDetail.value?.outcome?.work_branch || ''
)

const effectiveCommitSHA = computed(
  () =>
    currentDetail.value?.summary?.commit_sha || currentDetail.value?.outcome?.commit_sha || ''
)

function openArtifactPreview(art: PublishedArtifact) {
  if (isHtmlArtifact(art)) {
    previewArtifact.value = art
    textPreviewArtifact.value = null
    return
  }
  if (isTextPreviewableArtifact(art)) {
    textPreviewArtifact.value = art
    previewArtifact.value = null
  }
}

function openArtifactDownload(art: PublishedArtifact) {
  linkArtifact.value = art
}

async function handleRespondDecision(cardId: string, payload: RespondDecisionPayload) {
  // Only cards rendered for the current selection may be submitted.
  if (!pendingDecisions.value.some((card) => card.card_id === cardId)) return
  const startedAt = selectionGeneration
  submittingDecision.value = true
  decisionError.value = ''
  try {
    await respondDecision(cardId, payload)
    emit('mutated')
    if (startedAt === selectionGeneration) await loadInspector()
  } catch (err) {
    if (startedAt !== selectionGeneration) return
    decisionError.value = err instanceof Error ? err.message : 'Failed to submit decision'
  } finally {
    submittingDecision.value = false
  }
}

async function handleRerun() {
  actionStatus.value = ''
  errorMessage.value = ''
  const clearConversation = clearConversationOnRerun.value
  try {
    await rerunNode(props.runId, props.nodeAddr, {
      reason: rerunReason.value.trim() || undefined,
      clearConversation
    })
    actionStatus.value = clearConversation
      ? 'Rerun requested; previous conversation archived and downstream nodes invalidated.'
      : 'Rerun requested; downstream nodes invalidated.'
    rerunReason.value = ''
    clearConversationOnRerun.value = false
    emit('mutated')
    await loadInspector()
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Rerun failed'
  }
}

async function handleSendBoardMessage() {
  const msg = interjectMessage.value.trim()
  if (!msg || !canPostBoardMessage.value) return
  actionStatus.value = ''
  errorMessage.value = ''
  const epochBefore = currentDetail.value?.current_epoch ?? 0
  const wait = waitForConfirmation.value
  const target = interjectTarget.value
  try {
    const resp = await postBoardMessage(props.runId, props.nodeAddr, msg, wait, target)
    interjectMessage.value = ''
    await loadInspector()
    const epochAfter = currentDetail.value?.current_epoch ?? epochBefore
    const autoResumed = epochAfter > epochBefore
    const status = currentDetail.value?.status ?? resp.status ?? ''
    actionStatus.value = [
      `Board message queued (${resp.id || 'queued'})`,
      target !== 'worker' ? `target=${target}` : '',
      status ? `status=${status}` : '',
      epochAfter ? `epoch=${epochAfter}` : '',
      autoResumed ? 'auto_resumed=true' : '',
      wait ? 'awaiting human confirmation' : ''
    ]
      .filter(Boolean)
      .join(', ')
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Failed to send board message'
  }
}
</script>

<template>
  <aside class="inspector-drawer card" data-testid="node-inspector-drawer">
    <div class="drawer-header row">
      <div>
        <div class="muted">Node Inspector</div>
        <h3 class="mono drawer-title">{{ nodeAddr }}</h3>
      </div>
      <div class="row">
        <button type="button" @click="loadInspector" :disabled="loading">Refresh</button>
        <button type="button" @click="emit('close')">Close</button>
      </div>
    </div>

    <p v-if="errorMessage" class="error-text">{{ errorMessage }}</p>
    <p v-if="actionStatus" class="ok-text">{{ actionStatus }}</p>
    <p v-if="loading && !currentDetail" class="muted">Loading node state...</p>

    <template v-if="currentDetail">
      <section class="meta-grid">
        <div>
          <div class="muted">Status</div>
          <span class="badge" :class="`status-${currentDetail.status}`">{{ currentDetail.status }}</span>
        </div>
        <div>
          <div class="muted">Epoch</div>
          <span class="badge mono">e{{ currentDetail.current_epoch }}</span>
        </div>
        <div v-if="effectiveBranch">
          <div class="muted">Work Branch</div>
          <code class="mono">{{ effectiveBranch }}</code>
        </div>
        <div v-if="effectiveCommitSHA">
          <div class="muted">Commit SHA</div>
          <code class="mono">{{ effectiveCommitSHA }}</code>
        </div>
        <div v-if="currentDetail.worker_process_id">
          <div class="muted">Worker Process</div>
          <code class="mono">{{ currentDetail.worker_process_id }}</code>
        </div>
      </section>

      <section
        v-if="latestQCVerdict"
        class="section-block qc-verdicts-bar"
        data-testid="qc-verdicts"
      >
        <div class="qc-verdicts-head row">
          <h4>QC Verdicts</h4>
          <span
            class="badge mono"
            :class="latestQCVerdict.decision === 'pass' ? 'verdict-pass' : 'verdict-revise'"
            data-testid="qc-verdict-badge"
          >
            {{ latestQCVerdict.decision === 'pass' ? 'PASS' : 'REVISE' }}
          </span>
          <span class="muted mono">round {{ latestQCVerdict.round }}</span>
          <span class="badge mono" data-testid="qc-verdict-blockers">
            {{ latestQCVerdict.blocker_count }} blocker
          </span>
          <span class="badge mono" data-testid="qc-verdict-nits">
            {{ latestQCVerdict.nit_count }} nit
          </span>
          <span
            v-if="(latestQCVerdict.triaged_downgrades ?? 0) > 0"
            class="badge mono"
            data-testid="qc-verdict-triage"
          >
            triaged -{{ latestQCVerdict.triaged_downgrades }}<template v-if="latestQCVerdict.original_decision && latestQCVerdict.original_decision !== latestQCVerdict.decision"> · {{ latestQCVerdict.original_decision }}→{{ latestQCVerdict.decision }}</template>
          </span>
          <span
            v-if="latestQCVerdict.qc_circuit_broken || (latestQCVerdict.consecutive_pedantic_rounds ?? 0) > 0"
            class="badge mono"
            data-testid="qc-verdict-breaker"
          >
            {{ latestQCVerdict.qc_circuit_broken ? 'breaker tripped' : 'pedantic streak' }} · {{ latestQCVerdict.consecutive_pedantic_rounds ?? 0 }} round
          </span>
          <button
            type="button"
            data-testid="qc-verdict-toggle"
            @click="showQCVerdicts = !showQCVerdicts"
          >
            {{ showQCVerdicts ? 'Hide' : 'Details' }}
          </button>
        </div>
        <p v-if="latestQCVerdict.summary" class="qc-verdict-summary">
          {{ latestQCVerdict.summary }}
        </p>
        <ul v-if="showQCVerdicts && latestQCVerdict.issues?.length" class="qc-verdict-issues">
          <li
            v-for="(issue, issueIndex) in latestQCVerdict.issues ?? []"
            :key="issue.id || issueIndex"
            class="qc-verdict-issue mono"
          >
            <span class="badge">{{ issue.severity || 'blocker' }}</span>
            <span v-if="issue.criterion">{{ issue.criterion }}</span>
            <span v-if="issue.code">[{{ issue.code }}]</span>
            <span v-if="issue.path">{{ issue.path }}: </span>
            <span>{{ issue.message }}</span>
          </li>
        </ul>
      </section>

      <section
        v-if="currentDetail.worker_session"
        class="section-block session-card"
        data-testid="worker-session-card"
      >
        <h4>Worker Session</h4>
        <div class="meta-grid session-grid">
          <div>
            <div class="muted">Model</div>
            <code class="mono">{{ currentDetail.worker_session.model || '—' }}</code>
          </div>
          <div>
            <div class="muted">Profile</div>
            <code class="mono">{{ currentDetail.worker_session.profile || '—' }}</code>
          </div>
          <div>
            <div class="muted">Reasoning Effort</div>
            <code class="mono">{{ currentDetail.worker_session.reasoning_effort || '—' }}</code>
          </div>
          <div>
            <div class="muted">Model Provider</div>
            <code class="mono">{{ currentDetail.worker_session.model_provider || '—' }}</code>
          </div>
          <div>
            <div class="muted">Harness</div>
            <code class="mono">{{ currentDetail.worker_session.harness || '—' }}</code>
          </div>
          <div>
            <div class="muted">Sandbox</div>
            <code class="mono">{{ currentDetail.worker_session.sandbox || '—' }}</code>
          </div>
          <div v-if="currentDetail.active_phase">
            <div class="muted">Active Phase</div>
            <span class="badge mono" data-testid="session-phase">{{ currentDetail.active_phase }}</span>
          </div>
          <div v-if="currentDetail.worker_session.runtime?.session_id">
            <div class="muted">Session ID</div>
            <code class="mono">{{ currentDetail.worker_session.runtime?.session_id }}</code>
          </div>
          <div v-if="currentDetail.worker_session.runtime?.round">
            <div class="muted">Round</div>
            <span class="badge mono">#{{ currentDetail.worker_session.runtime?.round }}</span>
          </div>
        </div>
        <div
          v-if="currentDetail.worker_session.runtime?.usage"
          class="session-usage mono"
          data-testid="worker-session-usage"
        >
          {{ usageLine(currentDetail.worker_session.runtime?.usage) }}
        </div>
      </section>

      <section
        v-if="currentDetail.qc_session"
        class="section-block session-card"
        data-testid="qc-session-card"
      >
        <h4>QC Session</h4>
        <div class="meta-grid session-grid">
          <div>
            <div class="muted">Model</div>
            <code class="mono">{{ currentDetail.qc_session.model || '—' }}</code>
          </div>
          <div>
            <div class="muted">Profile</div>
            <code class="mono">{{ currentDetail.qc_session.profile || '—' }}</code>
          </div>
          <div>
            <div class="muted">Reasoning Effort</div>
            <code class="mono">{{ currentDetail.qc_session.reasoning_effort || '—' }}</code>
          </div>
          <div>
            <div class="muted">Model Provider</div>
            <code class="mono">{{ currentDetail.qc_session.model_provider || '—' }}</code>
          </div>
          <div>
            <div class="muted">Harness</div>
            <code class="mono">{{ currentDetail.qc_session.harness || '—' }}</code>
          </div>
          <div>
            <div class="muted">Sandbox</div>
            <code class="mono">{{ currentDetail.qc_session.sandbox || '—' }}</code>
          </div>
          <div v-if="currentDetail.qc_session.max_qc_rounds">
            <div class="muted">Max QC Rounds</div>
            <span class="badge mono">{{ currentDetail.qc_session.max_qc_rounds }}</span>
          </div>
          <div v-if="currentDetail.active_phase">
            <div class="muted">Active Phase</div>
            <span class="badge mono">{{ currentDetail.active_phase }}</span>
          </div>
          <div v-if="currentDetail.qc_session.runtime?.session_id">
            <div class="muted">Session ID</div>
            <code class="mono">{{ currentDetail.qc_session.runtime?.session_id }}</code>
          </div>
          <div v-if="currentDetail.qc_session.runtime?.round">
            <div class="muted">Round</div>
            <span class="badge mono">#{{ currentDetail.qc_session.runtime?.round }}</span>
          </div>
        </div>
        <div
          v-if="currentDetail.qc_session.runtime?.usage"
          class="session-usage mono"
          data-testid="qc-session-usage"
        >
          {{ usageLine(currentDetail.qc_session.runtime?.usage) }}
        </div>
      </section>

      <section class="section-block">
        <WritablePathsPanel
          :run-id="runId"
          :node-addr="nodeAddr"
          :detail="currentDetail"
          @granted="onWritablePathsGranted"
        />
      </section>

      <section class="section-block">
        <h4>Node Controls</h4>
        <div class="row">
          <input
            v-model="rerunReason"
            type="text"
            placeholder="Optional rerun reason"
            style="flex: 1"
          />
          <label class="row">
            <input
              v-model="clearConversationOnRerun"
              type="checkbox"
              data-testid="clear-conversation"
            />
            <span>Clear conversation history</span>
          </label>
          <button type="button" class="warn" @click="handleRerun">Rerun Node</button>
        </div>
      </section>

      <section class="section-block" data-testid="board-conversation">
        <div class="row" style="justify-content: space-between">
          <h4>Board Conversation ({{ boardConversation.length }})</h4>
          <div class="row">
            <span
              v-if="currentDetail.pending_unreplied_human_count"
              class="badge warn"
              data-testid="unreplied-human-count"
            >
              {{ currentDetail.pending_unreplied_human_count }} awaiting agent reply
            </span>
            <label v-if="archivedConversationCount" class="row">
              <input
                v-model="showArchivedConversation"
                type="checkbox"
                data-testid="show-archived-conversation"
              />
              <span>Show archived ({{ archivedConversationCount }})</span>
            </label>
          </div>
        </div>

        <div class="board-stream" data-testid="board-stream">
          <div v-if="boardConversation.length === 0" class="muted">No board conversation yet.</div>
          <template v-for="item in boardConversation" :key="item.id">
            <div v-if="item.kind === 'rerun_divider'" class="board-divider" data-testid="rerun-divider">
              <span class="muted">
                rerun · e{{ item.epoch }}{{ item.text ? ` · ${item.text}` : '' }}
              </span>
            </div>
            <div
              v-else-if="item.kind === 'decision_request'"
              class="board-row"
              :data-testid="`conversation-decision-${item.card_id || item.id}`"
            >
              <DecisionCardItem
                v-if="pendingCardById.get(item.card_id || '')"
                :card="pendingCardById.get(item.card_id || '')!"
                :submitting="submittingDecision"
                @respond="handleRespondDecision"
              />
              <div v-else class="board-bubble board-bubble-decision">
                <span class="badge">decision_request</span>
                <span>{{ item.question || item.text }}</span>
                <span v-if="item.selected_option" class="badge ok">{{ item.selected_option }}</span>
              </div>
            </div>
            <div
              v-else-if="item.kind === 'decision_response'"
              class="board-row"
              :data-testid="`conversation-response-${item.card_id || item.id}`"
            >
              <div class="board-bubble board-bubble-decision">
                <span class="badge">decision_response</span>
                <span v-if="item.selected_option" class="badge ok">{{ item.selected_option }}</span>
                <span v-if="item.text" data-testid="conversation-response-note">{{ item.text }}</span>
                <span class="muted mono">e{{ item.epoch }}</span>
              </div>
            </div>
            <div
              v-else-if="item.kind === 'human_message'"
              class="board-bubble board-bubble-human"
              data-testid="conversation-human"
            >
              <span class="badge board-tag-human">[Human]</span>
              <span>{{ item.text }}</span>
              <span v-if="interjectBadge(item.target)" class="badge board-tag-target">{{
                interjectBadge(item.target)
              }}</span>
              <span v-if="item.wait_for_confirmation" class="badge">wait_for_confirmation</span>
              <span class="muted mono">e{{ item.epoch }}</span>
            </div>
            <div
              v-else-if="item.kind === 'agent_reply'"
              class="board-bubble board-bubble-agent"
              data-testid="conversation-agent"
            >
              <span class="badge board-tag-agent">[Agent]</span>
              <span>{{ item.text }}</span>
              <span class="muted mono">e{{ item.epoch }}</span>
            </div>
            <div v-else class="board-bubble">
              <span class="badge">{{ item.kind }}</span>
              <span>{{ item.text }}</span>
            </div>
          </template>
        </div>

        <form class="interject-form" @submit.prevent="handleSendBoardMessage">
          <textarea
            v-model="interjectMessage"
            rows="2"
            data-testid="board-message-input"
            placeholder="Message this node's board (Ctrl/Cmd+Enter to send)..."
            @keydown.ctrl.enter.prevent="handleSendBoardMessage"
            @keydown.meta.enter.prevent="handleSendBoardMessage"
          />
          <div class="row" style="justify-content: space-between">
            <label class="row">
              <span>Target</span>
              <select v-model="interjectTarget" data-testid="interject-target">
                <option value="worker">Worker</option>
                <option value="qc">QC</option>
                <option value="both">Both</option>
              </select>
            </label>
            <label class="row">
              <input
                v-model="waitForConfirmation"
                type="checkbox"
                data-testid="wait-for-confirmation"
              />
              <span>Wait for confirmation after agent replies</span>
            </label>
            <button
              type="submit"
              class="primary"
              :disabled="!interjectMessage.trim() || !canPostBoardMessage"
              :title="boardPostDisabledReason"
            >
              Send Message
            </button>
          </div>
          <p v-if="boardPostDisabledReason" class="muted" data-testid="board-post-blocked">
            {{ boardPostDisabledReason }}
          </p>
        </form>
      </section>

      <section class="section-block">
        <h4>Checkpoints &amp; Structured Diary ({{ currentDetail.checkpoints?.length ?? 0 }})</h4>
        <div v-if="!currentDetail.checkpoints?.length" class="muted">No checkpoints recorded yet.</div>
        <div v-for="cp in currentDetail.checkpoints ?? []" :key="`${cp.epoch}-${cp.seq}`" class="checkpoint-card">
          <div class="row">
            <span class="badge mono">seq #{{ cp.seq }} · e{{ cp.epoch }}</span>
            <span class="badge">{{ cp.status }}</span>
            <code class="mono muted">{{ cp.final_sha || cp.initial_sha }}</code>
          </div>
          <div v-if="cp.diary?.completed?.length" class="diary-group">
            <strong>Completed:</strong> {{ cp.diary.completed.join('; ') }}
          </div>
          <div v-if="cp.diary?.decisions?.length" class="diary-group">
            <strong>Decisions:</strong> {{ cp.diary.decisions.join('; ') }}
          </div>
          <div v-if="cp.diary?.test_evidence?.length" class="diary-group">
            <strong>Test Evidence:</strong> {{ cp.diary.test_evidence.join('; ') }}
          </div>
          <div v-if="cp.diary?.next_steps?.length" class="diary-group">
            <strong>Next Steps:</strong> {{ cp.diary.next_steps.join('; ') }}
          </div>
        </div>
      </section>

      <section class="section-block">
        <h4>Artifacts ({{ currentDetail.artifacts?.length ?? 0 }})</h4>
        <div v-if="!currentDetail.artifacts?.length" class="muted">No published artifacts.</div>
        <div v-for="art in currentDetail.artifacts ?? []" :key="art.id" class="artifact-row row">
          <span class="mono">{{ art.name }} ({{ art.rel_path }})</span>
          <span class="badge mono">{{ art.id }}</span>
          <button
            v-if="isHtmlArtifact(art)"
            type="button"
            class="primary"
            @click="openArtifactPreview(art)"
          >
            Preview Sandbox HTML
          </button>
          <button
            v-else-if="isTextPreviewableArtifact(art)"
            type="button"
            @click="openArtifactPreview(art)"
          >
            Preview {{ art.rel_path || art.name }}
          </button>
          <button v-else type="button" @click="openArtifactDownload(art)">Open / Download</button>
        </div>

        <ArtifactSandboxPreview
          v-if="previewArtifact"
          :run-id="runId"
          :artifact-id="previewArtifact.id"
          :title="previewArtifact.rel_path || previewArtifact.name"
        />
        <ArtifactTextPreview
          v-if="textPreviewArtifact"
          :run-id="runId"
          :artifact-id="textPreviewArtifact.id"
          :title="textPreviewArtifact.rel_path || textPreviewArtifact.name"
        />
        <ArtifactLinkActions
          v-if="linkArtifact"
          :run-id="runId"
          :artifact-id="linkArtifact.id"
          :title="linkArtifact.rel_path || linkArtifact.name"
        />
      </section>

      <section v-if="afterSteps.length" class="section-block" data-testid="after-steps-panel">
        <h4>After Chain ({{ afterSteps.length }})</h4>
        <div
          v-for="step in afterSteps"
          :key="`after-${step.index}`"
          class="after-step-row"
          :data-testid="`after-step-row-${step.index}`"
        >
          <div class="row after-step-head">
            <span class="mono">{{ step.index }}. {{ step.address }}</span>
            <span class="badge">{{ step.kind }}</span>
            <span class="badge" :class="`status-${step.status}`">{{ step.status }}</span>
            <span v-if="step.trap_type" class="badge mono">trap:{{ step.trap_type }}</span>
          </div>
          <div class="muted after-step-summary" :data-testid="`after-step-summary-${step.index}`">
            {{ afterStepSummary(step) }}
          </div>
        </div>
      </section>

      <section v-if="orphanPendingDecisions.length || decisionError" class="section-block">
        <h4>Pending Decisions ({{ orphanPendingDecisions.length }})</h4>
        <p v-if="decisionError" class="error-text">{{ decisionError }}</p>
        <DecisionCardItem
          v-for="card in orphanPendingDecisions"
          :key="card.card_id"
          :card="card"
          :submitting="submittingDecision"
          @respond="handleRespondDecision"
        />
      </section>

      <section class="section-block">
        <h4>Execution Logs (Live + JSONL)</h4>
        <div ref="logViewer" class="log-viewer mono" data-testid="node-log-viewer">
          <div v-if="hasEarlierLogLines" class="row" style="justify-content: center">
            <button type="button" data-testid="load-earlier-logs" @click="loadEarlierLogLines">
              Load earlier logs ({{ logLines.length - visibleLogLines.length }} hidden)
            </button>
          </div>
          <div v-if="logLines.length === 0" class="muted">No log events yet.</div>
          <div v-for="line in visibleLogLines" :key="line.key" class="log-line">
            <span class="muted log-prefix" :class="line.role ? `log-role-${line.role}` : undefined">
              {{ line.prefix }}
            </span>
            <span v-if="line.toolName" class="tool-tag">{{ line.toolName }}</span>
            <span>{{ line.text }}</span>
          </div>
        </div>
      </section>
    </template>
  </aside>
</template>

<style scoped>
.inspector-drawer {
  display: flex;
  flex-direction: column;
  gap: 1rem;
  margin-top: 1rem;
  border-color: var(--accent);
}

.drawer-header {
  justify-content: space-between;
}

.drawer-title {
  margin: 0.15rem 0 0;
}

.meta-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(180px, 1fr));
  gap: 0.75rem;
}

.section-block {
  display: flex;
  flex-direction: column;
  gap: 0.5rem;
  border-top: 1px solid var(--border);
  padding-top: 0.75rem;
}

.section-block h4 {
  margin: 0;
  font-size: 0.92rem;
  color: var(--text-1);
}

.interject-form {
  display: flex;
  flex-direction: column;
  gap: 0.5rem;
}

.board-stream {
  display: flex;
  flex-direction: column;
  gap: 0.45rem;
  max-height: 340px;
  overflow-y: auto;
}

.board-row {
  display: flex;
  flex-direction: column;
  gap: 0.35rem;
}

.board-bubble {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 0.45rem;
  background: #020617;
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 0.5rem 0.7rem;
  font-size: 0.85rem;
  white-space: pre-wrap;
  word-break: break-word;
}

.board-bubble-human {
  border-left: 3px solid #38bdf8;
}

.board-bubble-agent {
  border-left: 3px solid #4ade80;
}

.board-bubble-decision {
  border-left: 3px solid #fbbf24;
}

.board-tag-human {
  color: #38bdf8;
}

.board-tag-agent {
  color: #4ade80;
}

.board-divider {
  display: flex;
  align-items: center;
  gap: 0.5rem;
  border-top: 1px dashed var(--border);
  padding-top: 0.35rem;
  font-size: 0.78rem;
  text-transform: uppercase;
  letter-spacing: 0.04em;
}

.session-grid {
  margin-top: 0.5rem;
}

.session-usage {
  margin-top: 0.5rem;
  color: var(--text-muted, #8a8f98);
  font-size: 0.85rem;
}

.checkpoint-card {
  background: #020617;
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 0.65rem;
  display: flex;
  flex-direction: column;
  gap: 0.3rem;
  font-size: 0.85rem;
}

.artifact-row {
  justify-content: space-between;
  background: #020617;
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 0.5rem 0.75rem;
}

.after-step-row {
  background: #020617;
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 0.5rem 0.75rem;
  display: flex;
  flex-direction: column;
  gap: 0.3rem;
  font-size: 0.85rem;
}

.after-step-head {
  flex-wrap: wrap;
}

.after-step-summary {
  font-size: 0.82rem;
}

.log-viewer {
  background: #020617;
  border: 1px solid var(--border);
  border-radius: 8px;
  padding: 0.75rem;
  max-height: 260px;
  overflow-y: auto;
  font-size: 0.82rem;
}

.log-line {
  display: flex;
  gap: 0.45rem;
  white-space: pre-wrap;
  word-break: break-word;
}

.tool-tag {
  color: #38bdf8;
}

.log-prefix {
  flex: none;
}

.log-role-worker {
  color: #4ade80;
}

.log-role-qc {
  color: #c084fc;
}

.log-role-gatekeeper {
  color: #fbbf24;
}

.error-text {
  color: #fca5a5;
  margin: 0;
}

.ok-text {
  color: #86efac;
  margin: 0;
}
</style>
