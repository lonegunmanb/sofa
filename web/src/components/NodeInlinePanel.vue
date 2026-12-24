<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, shallowReactive, shallowRef, toRaw, watch } from 'vue'
import {
  apiRequest,
  getNode,
  parseNDJSON,
  forceSucceedNode,
  postBoardMessage,
  rerunNode,
  resumeNode,
  respondDecision
} from '../api/client'
import type {
  ConversationEntry,
  DecisionCard,
  ForceSucceedNodeResponse,
  InterjectTarget,
  LogEvent,
  NodeDetailResponse,
  PublishedArtifact,
  RespondDecisionPayload,
  RespondDecisionResponse
} from '../api/types'
import { isHtmlArtifact, isTextPreviewableArtifact } from '../lib/artifactKind'
import {
  createLogStreamAccumulator,
  type FormattedLogLine
} from '../lib/logStream'
import ArtifactLinkActions from './ArtifactLinkActions.vue'
import ArtifactSandboxPreview from './ArtifactSandboxPreview.vue'
import ArtifactTextPreview from './ArtifactTextPreview.vue'
import DecisionCardItem from './DecisionCardItem.vue'
import LogTable from './LogTable.vue'
import NodeConfigTab from './NodeConfigTab.vue'

const props = withDefaults(
  defineProps<{
    runId: string
    nodeAddr: string
    /** New live log events (or already-formatted lines) appended by the canvas stream. */
    liveLogs?: Array<LogEvent | FormattedLogLine>
    /**
     * Monotonic revision of `liveLogs`. A parent holding its frames in a `shallowRef` array mutates
     * the bucket in place, which no deep watcher can observe; bumping this counter re-ingests the
     * new suffix without copying the bucket.
     */
    liveLogsRevision?: number
    active?: boolean
    /**
     * Monotonic refresh request from the run stream. A bump re-reads the board projection only (the
     * log tail has its own live channel) and restores the pinned scroll position.
     */
    refreshSeq?: number
  }>(),
  { liveLogs: () => [], liveLogsRevision: 0, active: true, refreshSeq: 0 }
)

const emit = defineEmits<{
  (e: 'diverge', nodeAddr: string): void
  (e: 'open-reused-node', payload: { runId: string; nodeAddr: string }): void
  (e: 'decision-answered', payload: { nodeAddr: string; response?: RespondDecisionResponse }): void
  (e: 'force-succeeded', payload: { nodeAddr: string; response?: ForceSucceedNodeResponse }): void
}>()

/** Diverge provenance of the current node, taken from the node detail summary. */
const provenance = computed(() => {
  const summary = detail.value?.summary
  if (!summary) return null
  const reusedFrom = summary.reused_from
  const overridden = summary.overridden === true
  if (!reusedFrom && !overridden) return null
  return {
    reusedFrom,
    overridden,
    nodeAddr: summary.canonical_address || summary.address || nodeAddr
  }
})

/** Compact always-visible configuration chips; clicking any one opens the Config tab. */
const configChips = computed(() => {
  const current = detail.value
  const entries: Array<{ key: 'model' | 'harness' | 'sandbox'; label: string; value: string }> = [
    {
      key: 'model',
      label: 'Model',
      value: current?.worker_session?.model || current?.worker_config?.model || ''
    },
    {
      key: 'harness',
      label: 'Harness',
      value: current?.worker_session?.harness || current?.worker_config?.harness?.address || ''
    },
    {
      key: 'sandbox',
      label: 'Sandbox',
      value: current?.worker_session?.sandbox || current?.worker_config?.sandbox?.address || ''
    }
  ]
  return entries.filter((entry) => entry.value).slice(0, 3)
})

const TAIL_LINES = 500
const BOARD_REFRESH_DEBOUNCE_MS = 150
/** Distance from the tail that still counts as "following the board". */
const BOARD_PIN_THRESHOLD_PX = 32

type Tab = 'logs' | 'config' | 'diary' | 'actions'

const activeTab = ref<Tab>('logs')
// The waiting-human default is a *default*: once the operator clicks a tab, that choice owns the
// panel for the rest of the mount and no board refresh may pull the view away.
let tabChosenByOperator = false
const boardStreamEl = ref<HTMLElement | null>(null)
const detail = shallowRef<NodeDetailResponse | null>(null)
// Published rows are a stable array mutated in place: only the changed tail identity is written, so
// a live frame never re-copies retained history. `shallowReactive` makes those index writes visible
// to the bounded table without deep-proxying every row.
const logs = shallowReactive<FormattedLogLine[]>([])
const logsTruncated = ref(false)
const loadingDetail = ref(false)
const loadingLogs = ref(false)
// The two concurrent loaders keep independent errors: a log failure must survive a successful
// node-detail response and vice versa.
const detailError = ref('')
const logError = ref('')

const draft = ref('')
const interjectTarget = ref<InterjectTarget>('worker')
const waitForConfirmation = ref(false)
const sending = ref(false)
const sendError = ref('')

const rerunReason = ref('')
const clearConversation = ref(false)
const rerunning = ref(false)
const rerunError = ref('')

const resumeModalOpen = ref(false)
const resumeMessage = ref('')
const resumeExtraQCRounds = ref(0)
const resumeResetQCRounds = ref(true)
const resuming = ref(false)
const resumeError = ref('')

const forceSucceedModalOpen = ref(false)
const forceSucceedReason = ref('')
const forceSucceedAllowUnverified = ref(false)
const forcingSucceed = ref(false)
const forceSucceedError = ref('')

const fullscreen = ref(false)
const copiedBranch = ref(false)

type PreviewKind = 'html' | 'text' | 'link'
const previewArtifact = shallowRef<PublishedArtifact | null>(null)
const previewKind = ref<PreviewKind>('text')

// The tail keeps the bounded default; an explicitly loaded full archive is unbounded so every row
// the server returned stays reachable through the table's "show older" window.
let accumulator = createLogStreamAccumulator()
let archiveMode = false
// One monotonic event array backs the accumulator: `push` only consumes the entries after its own
// cursor, so appending live frames keeps every scrape O(new events) instead of O(history).
const eventLog: LogEvent[] = []
// Identity of the last consumed live item. The parent's ring buffer splices from the front once it is
// full, so a pure length-based cursor would stall forever at exactly `LIVE_LOG_LIMIT`; the length is
// only kept as a fallback for parents that hand over a fresh array with re-created objects.
let lastLiveItem: LogEvent | FormattedLogLine | null = null
let lastLiveCount = 0
const extraLines: FormattedLogLine[] = []
const extraKeys = new Set<string>()
// Occurrences delivered by the last fetch, per event identity. A live frame that is also present in
// the fetched page is consumed here instead of being appended a second time.
const pendingArchive = new Map<string, number>()
let publishedEngine = 0
let publishedExtras = 0
const MAX_EVENT_LOG = 20000
const COMPACT_KEEP = 10000

// Every fetch is fenced by a monotonic generation so a response that lands after a newer load (or
// after unmount) can never write into the reactive state.
let detailGen = 0
let logGen = 0
let unmounted = false
let boardRefreshTimer: ReturnType<typeof setTimeout> | null = null
// Bumped after every full row-buffer replacement (`loadLogs`) so an active `LogTable` follower
// re-pins even when the refreshed rows reuse the same keys/tail signature.
const logRevision = ref(0)

function isFormattedLine(item: LogEvent | FormattedLogLine): item is FormattedLogLine {
  return (
    typeof (item as FormattedLogLine).key === 'string' &&
    typeof (item as FormattedLogLine).streamKey === 'string' &&
    typeof (item as FormattedLogLine).prefix === 'string'
  )
}

function resetPublished() {
  logs.splice(0, logs.length)
  extraLines.length = 0
  extraKeys.clear()
  publishedEngine = 0
  publishedExtras = 0
}

// Publish an incremental diff instead of `accumulator.lines().concat(extraLines)`: trimming the
// front when the engine shed rows, replacing only the identities that changed (normally the single
// streaming tail) and appending genuinely new rows before the already-published extras.
function publishLogs() {
  const engine = accumulator.lines()
  const engineCount = engine.length
  if (engineCount < publishedEngine) {
    logs.splice(0, publishedEngine - engineCount)
    publishedEngine = engineCount
  }
  const shared = Math.min(publishedEngine, engineCount)
  const rawLogs = toRaw(logs)
  for (let i = 0; i < shared; i += 1) {
    if (rawLogs[i] !== engine[i]) logs[i] = engine[i]
  }
  if (engineCount > publishedEngine) {
    const additions = engine.slice(publishedEngine)
    const at = logs.length - publishedExtras
    if (at >= logs.length) logs.push(...additions)
    else logs.splice(at, 0, ...additions)
    publishedEngine = engineCount
  }
  while (publishedExtras < extraLines.length) {
    logs.push(extraLines[publishedExtras])
    publishedExtras += 1
  }
}

function replaceEventLog(events: LogEvent[]) {
  eventLog.length = 0
  for (const ev of events) eventLog.push(ev)
}

function eventKey(ev: LogEvent): string {
  return [
    ev.epoch,
    ev.kind,
    ev.session_id ?? '',
    ev.tool_call_id ?? '',
    ev.event_id ?? '',
    ev.timestamp,
    ev.text ?? ev.error ?? ''
  ].join('|')
}

function rememberArchive(events: LogEvent[]) {
  pendingArchive.clear()
  for (const ev of events) {
    const key = eventKey(ev)
    pendingArchive.set(key, (pendingArchive.get(key) ?? 0) + 1)
  }
}

/** Consumes one archived occurrence of `ev`; true means "already folded into the baseline". */
function consumeArchived(ev: LogEvent): boolean {
  const key = eventKey(ev)
  const pending = pendingArchive.get(key)
  if (!pending) return false
  if (pending <= 1) pendingArchive.delete(key)
  else pendingArchive.set(key, pending - 1)
  return true
}

function appendEvents(events: LogEvent[]) {
  if (!events.length) return
  for (const ev of events) eventLog.push(ev)
  // Compaction is a bounded-tail concern only: replaying a trimmed history over an explicit full
  // archive would delete rows the operator asked for.
  if (!archiveMode && eventLog.length > MAX_EVENT_LOG) {
    const kept = eventLog.slice(eventLog.length - COMPACT_KEEP)
    eventLog.length = 0
    for (const ev of kept) eventLog.push(ev)
    accumulator.reset()
    logs.splice(0, logs.length - publishedExtras)
    publishedEngine = 0
  }
  accumulator.push(eventLog)
  publishLogs()
}

function logsUrl(tail: boolean): string {
  const base = `/api/v1/runs/${encodeURIComponent(props.runId)}/nodes/${encodeURIComponent(
    props.nodeAddr
  )}/logs`
  return tail ? `${base}?tail_lines=${TAIL_LINES}` : base
}

async function loadLogs(tail: boolean) {
  const gen = ++logGen
  loadingLogs.value = true
  logError.value = ''
  try {
    const resp = await apiRequest(logsUrl(tail))
    const raw = await resp.text()
    if (unmounted || gen !== logGen) return
    // A full archive is complete by definition, so it never keeps the tail truncation banner.
    logsTruncated.value =
      tail && resp.headers?.get('X-Sofa-Logs-Truncated') === 'true'
    archiveMode = !tail
    accumulator = createLogStreamAccumulator(tail ? {} : { maxLines: 0 })
    resetPublished()
    lastLiveItem = null
    lastLiveCount = 0
    const fetched = parseNDJSON(raw)
    replaceEventLog(fetched)
    // The live buffer usually still holds the frames the fetch just returned; remember their
    // identities so re-ingesting from the start of the buffer cannot double them.
    rememberArchive(fetched)
    accumulator.push(eventLog)
    publishLogs()
    ingestLive()
    logRevision.value += 1
    logError.value = ''
  } catch (err) {
    if (unmounted || gen !== logGen) return
    logError.value = err instanceof Error ? err.message : 'Failed to load node logs'
  } finally {
    if (!unmounted && gen === logGen) loadingLogs.value = false
  }
}

async function loadDetail(opts: { projection?: 'board' } = {}) {
  const gen = ++detailGen
  loadingDetail.value = true
  detailError.value = ''
  try {
    const data = opts.projection
      ? await getNode(props.runId, props.nodeAddr, { projection: opts.projection })
      : await getNode(props.runId, props.nodeAddr)
    if (unmounted || gen !== detailGen) return
    detail.value = data
    if (!tabChosenByOperator) activeTab.value = shouldDefaultToActions.value ? 'actions' : 'logs'
    detailError.value = ''
  } catch (err) {
    if (unmounted || gen !== detailGen) return
    detailError.value = err instanceof Error ? err.message : 'Failed to load node detail'
  } finally {
    if (!unmounted && gen === detailGen) loadingDetail.value = false
  }
}

// Trailing debounce: every qualifying frame re-arms the timer, so a burst reads the board once, a
// full 150 ms after the last event instead of once per event.
function scheduleBoardRefresh() {
  if (boardRefreshTimer !== null) clearTimeout(boardRefreshTimer)
  const keepPinned = isBoardStreamPinned()
  boardRefreshTimer = setTimeout(() => {
    boardRefreshTimer = null
    if (unmounted) return
    void loadDetail({ projection: 'board' }).finally(() => {
      if (keepPinned && !unmounted) scrollBoardToBottom()
    })
  }, BOARD_REFRESH_DEBOUNCE_MS)
}

/** True when the operator is reading the live tail rather than scrolling back through history. */
function isBoardStreamPinned(): boolean {
  const el = boardStreamEl.value
  if (!el) return false
  return el.scrollHeight - el.scrollTop - el.clientHeight <= BOARD_PIN_THRESHOLD_PX
}

function scrollBoardToBottom() {
  const el = boardStreamEl.value
  if (!el) return
  el.scrollTop = el.scrollHeight
}

function cancelBoardRefresh() {
  if (boardRefreshTimer === null) return
  clearTimeout(boardRefreshTimer)
  boardRefreshTimer = null
}

// Only the tail of the live array is processed: the last consumed item is remembered by identity, so
// replaying a bucket the parent spliced from the front stays O(new frames) instead of stalling.
function ingestLive() {
  const items = props.liveLogs ?? []
  if (!items.length) {
    lastLiveItem = null
    lastLiveCount = 0
    return
  }
  let startIdx = 0
  if (lastLiveItem !== null) {
    let found = -1
    for (let index = items.length - 1; index >= 0; index -= 1) {
      if (items[index] === lastLiveItem) {
        found = index
        break
      }
    }
    if (found >= 0) startIdx = found + 1
    else startIdx = items.length >= lastLiveCount ? lastLiveCount : 0
  }
  lastLiveItem = items[items.length - 1]
  lastLiveCount = items.length
  if (startIdx >= items.length) return
  const fresh = items.slice(startIdx)
  if (!fresh.length) return

  const events: LogEvent[] = []
  for (const item of fresh) {
    if (isFormattedLine(item)) {
      // An already-formatted row is identified by its own key, so a replayed bucket adds it once.
      if (extraKeys.has(item.key)) continue
      extraKeys.add(item.key)
      extraLines.push(item)
      continue
    }
    if (consumeArchived(item)) continue
    events.push(item)
  }
  if (events.length) {
    appendEvents(events)
    if (events.some((e) => e.kind === 'board_message' || e.kind === 'human_interjection')) {
      scheduleBoardRefresh()
    }
    return
  }
  publishLogs()
}

function liveItemKey(item: LogEvent | FormattedLogLine): string {
  return isFormattedLine(item) ? item.key : eventKey(item)
}

// A reference-only watcher misses a parent that pushes in place into a reactive bucket, so the tail
// of the bucket (plus the parent's batch revision) is what drives ingestion.
const liveSignature = computed(() => {
  const items = props.liveLogs ?? []
  const last = items.length ? liveItemKey(items[items.length - 1]) : ''
  return `${props.liveLogsRevision ?? 0}|${items.length}|${last}`
})

watch(liveSignature, () => {
  ingestLive()
})

watch(
  () => props.refreshSeq,
  () => {
    scheduleBoardRefresh()
  }
)

/** Manual refresh: re-read the board and the log tail once, cancelling any armed debounce. */
function refreshNow() {
  cancelBoardRefresh()
  void loadDetail()
  void loadLogs(true)
}

function onWritablePathsGranted() {
  void loadDetail()
}

watch(
  () => [props.runId, props.nodeAddr],
  () => {
    detail.value = null
    decisionSubmitting.value = {}
    decisionErrors.value = {}
    // A different node re-evaluates the waiting-human default from scratch.
    tabChosenByOperator = false
    activeTab.value = 'logs'
    // A timer armed by the previous selection must never read the new node on its behalf.
    cancelBoardRefresh()
    pendingArchive.clear()
    archiveMode = false
    accumulator = createLogStreamAccumulator()
    resetPublished()
    eventLog.length = 0
    lastLiveItem = null
    lastLiveCount = 0
    void loadDetail()
    void loadLogs(true)
  }
)

onMounted(() => {
  void loadDetail()
  void loadLogs(true)
})

onUnmounted(() => {
  unmounted = true
  detailGen += 1
  logGen += 1
  if (boardRefreshTimer !== null) {
    clearTimeout(boardRefreshTimer)
    boardRefreshTimer = null
  }
  fullscreen.value = false
  previewArtifact.value = null
})

const conversation = computed<ConversationEntry[]>(() =>
  [...(detail.value?.conversation ?? [])].sort(
    (a, b) =>
      a.timeline_seq - b.timeline_seq ||
      (a.created_at || '').localeCompare(b.created_at || '') ||
      a.id.localeCompare(b.id)
  )
)

/** Archived entries never enter the live stream; they are a collapsed disclosure of their own. */
const streamConversation = computed<ConversationEntry[]>(() =>
  conversation.value.filter((entry) => !entry.archived)
)

const archivedConversation = computed<ConversationEntry[]>(() =>
  conversation.value.filter((entry) => entry.archived)
)

const cardById = computed(() => {
  const map = new Map<string, DecisionCard>()
  for (const card of detail.value?.decision_cards ?? []) map.set(card.card_id, card)
  return map
})

const checkpoints = computed(() => detail.value?.checkpoints ?? [])
const artifacts = computed<PublishedArtifact[]>(
  () => detail.value?.artifacts ?? detail.value?.outcome?.artifacts ?? []
)
const workBranch = computed(
  () => detail.value?.outcome?.work_branch ?? detail.value?.summary?.work_branch ?? ''
)
const nodeStatus = computed(() => detail.value?.status ?? '')
const canResumeFromCheckpoint = computed(
  () => nodeStatus.value === 'FAILED' && detail.value?.resume_eligible === true
)
const canForceSucceedNode = computed(
  () => nodeStatus.value === 'FAILED' && detail.value?.force_succeed_eligible === true
)
const forceSucceedCheckpointSHA = computed(() => {
  const projected = detail.value?.force_succeed_checkpoint_sha
  if (projected) return projected
  const complete = [...(detail.value?.checkpoints ?? [])]
    .filter((ckpt) => ckpt.status === 'COMPLETE')
    .sort((a, b) => b.seq - a.seq)[0]
  return complete?.final_sha ?? ''
})
const forceSucceedGatekeeperVerified = computed(() => detail.value?.gatekeeper_verified === true)
const forceSucceedNeedsRiskAck = computed(
  () => canForceSucceedNode.value && !forceSucceedGatekeeperVerified.value
)
const forceSucceedSubmitDisabled = computed(
  () =>
    forcingSucceed.value ||
    forceSucceedReason.value.trim() === '' ||
    (forceSucceedNeedsRiskAck.value && !forceSucceedAllowUnverified.value)
)
const pendingArbitrationCard = computed(() =>
  (detail.value?.decision_cards ?? []).find(
    (card) => card.kind === 'arbitration' && card.status === 'PENDING'
  )
)
const boardDisabledReason = computed(() => {
  if (nodeStatus.value === 'SUCCEEDED' || nodeStatus.value === 'FALLBACK_TRIGGERED') {
    return 'This node is finished; board messages are disabled.'
  }
  if (pendingArbitrationCard.value) {
    return 'Answer the pending arbitration decision before posting a board message.'
  }
  return ''
})
const boardDisabled = computed(() => boardDisabledReason.value !== '')

/** Cards still waiting on a human answer; Issue #18 runs project their trap gates in here too. */
const pendingDecisionCount = computed(
  () => (detail.value?.decision_cards ?? []).filter((card) => card.status === 'PENDING').length
)

/**
 * A parked node, or any node carrying a pending card, opens on the Actions/Board tab so the
 * question is visible without a second click.
 */
const shouldDefaultToActions = computed(
  () => nodeStatus.value === 'WAITING_HUMAN' || pendingDecisionCount.value > 0
)

function selectTab(tab: Tab) {
  tabChosenByOperator = true
  activeTab.value = tab
}

function cardFor(entry: ConversationEntry): DecisionCard | undefined {
  // The actor stamps the same `card_id` on the request and on the answer, so joining any entry that
  // carries one would render a second interactive card instead of the read-only answer note.
  if (entry.kind !== 'decision_request' || !entry.card_id) return undefined
  return cardById.value.get(entry.card_id)
}

/** A conversation row plus its joined decision card (if the entry references one). */
interface ConversationRow {
  entry: ConversationEntry
  card?: DecisionCard
}

// Both rendering sites (live stream and the archived disclosure) share this descriptor shape, so
// the bubble markup is written once per site instead of once per entry kind.
function rowsOf(entries: ConversationEntry[]): ConversationRow[] {
  return entries.map((entry) => ({ entry, card: cardFor(entry) }))
}

const streamRows = computed<ConversationRow[]>(() => rowsOf(streamConversation.value))
const archivedRows = computed<ConversationRow[]>(() => rowsOf(archivedConversation.value))

function bubbleClass(entry: ConversationEntry): string {
  return entry.kind === 'human_message' ? 'human' : 'agent'
}

function bubbleTestId(entry: ConversationEntry): string {
  if (entry.kind === 'human_message') return 'inline-conversation-human'
  if (entry.kind === 'agent_reply') return 'inline-conversation-agent'
  if (entry.kind === 'decision_response') return 'inline-conversation-decision-response'
  return 'inline-conversation-other'
}

function bubbleMeta(entry: ConversationEntry): string {
  if (entry.kind === 'human_message') return `e${entry.epoch} · you`
  if (entry.kind === 'agent_reply') return `e${entry.epoch} · agent`
  if (entry.kind === 'decision_response') return 'decision answered'
  return entry.kind
}

function bubbleText(entry: ConversationEntry): string | undefined {
  if (entry.kind === 'decision_response') {
    const option = (entry.selected_option ?? '').trim()
    const note = (entry.text ?? '').trim()
    if (option && note && note !== option) return `${option} — ${note}`
    return option || note || undefined
  }
  return entry.text
}

function bubbleWaits(entry: ConversationEntry): boolean {
  return entry.kind === 'human_message' && Boolean(entry.wait_for_confirmation)
}

// Only a non-default delivery target is announced: a plain Worker interjection keeps the
// pre-target board rendering.
function bubbleTarget(entry: ConversationEntry): string {
  if (entry.kind !== 'human_message') return ''
  const target = (entry.target ?? '').trim().toLowerCase()
  return target && target !== 'worker' ? target : ''
}


const decisionSubmitting = ref<Record<string, boolean>>({})
const decisionErrors = ref<Record<string, string>>({})

async function onRespond(cardId: string, payload: RespondDecisionPayload) {
  if (decisionSubmitting.value[cardId]) return
  decisionSubmitting.value = { ...decisionSubmitting.value, [cardId]: true }
  decisionErrors.value = { ...decisionErrors.value, [cardId]: '' }
  try {
    const response = await respondDecision(cardId, payload)
    // Forward the typed server result so the run workspace only applies an API-confirmed status.
    emit('decision-answered', { nodeAddr: props.nodeAddr, response })
    // Answering the question pins the board: the node may resume on this same refresh.
    tabChosenByOperator = true
    await loadDetail()
    await loadLogs(true)
  } catch (err) {
    // Keep the pending card and the operator's draft intact so a rejected grant can be corrected.
    decisionErrors.value = {
      ...decisionErrors.value,
      [cardId]: err instanceof Error ? err.message : 'Failed to submit decision'
    }
  } finally {
    decisionSubmitting.value = { ...decisionSubmitting.value, [cardId]: false }
  }
}

async function submitInterject() {
  const text = draft.value.trim()
  if (!text || sending.value || boardDisabled.value) return
  sending.value = true
  sendError.value = ''
  try {
    await postBoardMessage(
      props.runId,
      props.nodeAddr,
      text,
      waitForConfirmation.value,
      interjectTarget.value
    )
    draft.value = ''
    await loadDetail()
  } catch (err) {
    sendError.value = err instanceof Error ? err.message : 'Failed to post board message'
  } finally {
    sending.value = false
  }
}

function openResumeModal() {
  resumeMessage.value = ''
  resumeExtraQCRounds.value = 0
  resumeResetQCRounds.value = true
  resumeError.value = ''
  resumeModalOpen.value = true
}

function closeResumeModal() {
  if (resuming.value) return
  resumeModalOpen.value = false
}

function normalizeExtraRounds(raw: number | string): number {
  const parsed = typeof raw === 'number' ? raw : Number.parseInt(raw, 10)
  return Number.isFinite(parsed) && parsed > 0 ? Math.trunc(parsed) : 0
}

async function submitResume() {
  if (resuming.value) return
  const extraRounds = normalizeExtraRounds(resumeExtraQCRounds.value)
  resuming.value = true
  resumeError.value = ''
  try {
    await resumeNode(props.runId, props.nodeAddr, {
      resetQcRounds: resumeResetQCRounds.value,
      extraQcRounds: extraRounds,
      message: resumeMessage.value
    })
    resumeModalOpen.value = false
    await loadDetail()
  } catch (err) {
    resumeError.value = err instanceof Error ? err.message : 'Failed to resume node'
  } finally {
    resuming.value = false
  }
}

function openForceSucceedModal() {
  forceSucceedReason.value = ''
  forceSucceedAllowUnverified.value = false
  forceSucceedError.value = ''
  forceSucceedModalOpen.value = true
}

function closeForceSucceedModal() {
  if (forcingSucceed.value) return
  forceSucceedModalOpen.value = false
}

async function submitForceSucceed() {
  if (forceSucceedSubmitDisabled.value) return
  forcingSucceed.value = true
  forceSucceedError.value = ''
  try {
    const response = await forceSucceedNode(props.runId, props.nodeAddr, {
      reason: forceSucceedReason.value,
      allowUnverifiedGatekeeper:
        forceSucceedNeedsRiskAck.value && forceSucceedAllowUnverified.value,
      expectedCheckpointSha: forceSucceedCheckpointSHA.value || undefined
    })
    forceSucceedModalOpen.value = false
    emit('force-succeeded', { nodeAddr: props.nodeAddr, response })
    await loadDetail()
  } catch (err) {
    forceSucceedError.value =
      err instanceof Error ? err.message : 'Failed to force-succeed node'
  } finally {
    forcingSucceed.value = false
  }
}

async function submitRerun() {
  const reason = rerunReason.value.trim()
  if (!reason || rerunning.value) return
  rerunning.value = true
  rerunError.value = ''
  try {
    await rerunNode(props.runId, props.nodeAddr, {
      reason,
      clearConversation: clearConversation.value
    })
    rerunReason.value = ''
    clearConversation.value = false
    await loadDetail()
  } catch (err) {
    rerunError.value = err instanceof Error ? err.message : 'Failed to rerun node'
  } finally {
    rerunning.value = false
  }
}

function openPreview(artifact: PublishedArtifact, kind: PreviewKind) {
  previewArtifact.value = artifact
  previewKind.value = kind
}

function closePreview() {
  previewArtifact.value = null
}

async function copyWorkBranch() {
  if (!workBranch.value) return
  try {
    await navigator.clipboard?.writeText(workBranch.value)
    copiedBranch.value = true
    setTimeout(() => {
      copiedBranch.value = false
    }, 1500)
  } catch {
    copiedBranch.value = false
  }
}
</script>

<template>
  <div class="node-inline-panel" data-testid="node-inline-panel" :data-node-addr="nodeAddr">
    <div class="inline-tabs" role="tablist">
      <button
        type="button"
        role="tab"
        data-testid="inline-tab-logs"
        :aria-selected="activeTab === 'logs'"
        :class="{ active: activeTab === 'logs' }"
        @click="selectTab('logs')"
      >
        Logs
      </button>
      <button
        type="button"
        role="tab"
        data-testid="inline-tab-config"
        :aria-selected="activeTab === 'config'"
        :class="{ active: activeTab === 'config' }"
        @click="selectTab('config')"
      >
        Config
      </button>
      <button
        type="button"
        role="tab"
        data-testid="inline-tab-diary"
        :aria-selected="activeTab === 'diary'"
        :class="{ active: activeTab === 'diary' }"
        @click="selectTab('diary')"
      >
        Diary &amp; Artifacts
      </button>
      <button
        type="button"
        role="tab"
        data-testid="inline-tab-actions"
        :aria-selected="activeTab === 'actions'"
        :class="{ active: activeTab === 'actions' }"
        @click="selectTab('actions')"
        :title="
          pendingDecisionCount
            ? `Actions (${pendingDecisionCount} pending decision${
                pendingDecisionCount === 1 ? '' : 's'
              })`
            : 'Actions'
        "
      >
        Actions
        <span
          v-if="pendingDecisionCount"
          class="tab-badge"
          data-testid="inline-actions-badge"
        >{{ pendingDecisionCount }}</span>
      </button>
      <div class="inline-tab-tools">
        <span v-show="activeTab === 'logs'" class="inline-tab-log-tools">
          <button
            v-if="logsTruncated"
            type="button"
            class="inline-tool-btn"
            data-testid="log-load-all"
            @click="loadLogs(false)"
          >
            Load full archive
          </button>
          <button
            type="button"
            class="inline-tool-btn"
            data-testid="log-fullscreen"
            @click="fullscreen = true"
          >
            Fullscreen
          </button>
        </span>
        <button
          type="button"
          class="inline-tool-btn inline-refresh"
          data-testid="inline-refresh"
          title="Refresh node detail"
          :disabled="loadingLogs || loadingDetail"
          @click="refreshNow"
        >
          Refresh
        </button>
      </div>
    </div>

    <div v-if="provenance" class="inline-provenance">
      <button
        v-if="provenance.reusedFrom"
        type="button"
        class="provenance-badge reused"
        data-testid="inline-node-reused"
        :title="`Reused from run ${provenance.reusedFrom.source_run_id}`"
        @click="
          emit('open-reused-node', {
            runId: provenance.reusedFrom.source_run_id,
            nodeAddr: provenance.nodeAddr
          })
        "
      >
        Reused · epoch {{ provenance.reusedFrom.source_epoch }}
      </button>
      <span
        v-if="provenance.overridden"
        class="provenance-badge overridden"
        data-testid="inline-node-overridden"
      >
        Overridden
      </span>
    </div>

    <div v-if="configChips.length" class="inline-config-chips" data-testid="inline-config-chips">
      <button
        v-for="chip in configChips"
        :key="chip.key"
        type="button"
        class="config-chip"
        :data-testid="`inline-chip-${chip.key}`"
        :title="`${chip.label}: ${chip.value}`"
        style="flex: 0 0 auto"
        @click="selectTab('config')"
      >
        {{ chip.value }}
      </button>
    </div>

    <p v-if="detailError" class="error-text" data-testid="inline-detail-error">{{ detailError }}</p>

    <section
      v-show="activeTab === 'logs'"
      class="inline-panel-body inline-panel-logs-body"
      data-testid="inline-panel-logs"
    >
      <p v-if="logError" class="error-text" data-testid="inline-log-error">{{ logError }}</p>
      <!-- While the fullscreen terminal is open the embedded table must stop following: two live
           followers on the same stream would keep moving each other's viewport. -->
      <LogTable
        :lines="logs"
        :compact="true"
        :revision="logRevision"
        :active="activeTab === 'logs' && active !== false && !fullscreen"
      />
    </section>

    <section
      v-show="activeTab === 'config'"
      class="inline-panel-body custom-scroll"
      data-testid="inline-panel-config"
    >
      <NodeConfigTab
        :run-id="runId"
        :node-addr="nodeAddr"
        :detail="detail"
        @writable-paths-granted="onWritablePathsGranted"
      />
    </section>

    <section
      v-show="activeTab === 'diary'"
      class="inline-panel-body custom-scroll"
      data-testid="inline-panel-diary"
    >
      <div class="branch-row">
        <span class="muted">Work branch</span>
        <code class="mono">{{ workBranch || '—' }}</code>
        <button
          v-if="workBranch"
          type="button"
          data-testid="copy-work-branch"
          @click="copyWorkBranch"
        >
          {{ copiedBranch ? 'Copied' : 'Copy' }}
        </button>
      </div>

      <h4>Checkpoints ({{ checkpoints.length }})</h4>
      <p v-if="!checkpoints.length" class="muted">No checkpoints yet.</p>
      <ul v-else class="checkpoint-list">
        <li v-for="cp in checkpoints" :key="`${cp.epoch}-${cp.seq}`" class="checkpoint-item">
          <div class="row">
            <strong>#{{ cp.seq }}</strong>
            <span class="muted">e{{ cp.epoch }}</span>
            <span class="badge">{{ cp.status }}</span>
            <code class="mono">{{ cp.branch }}</code>
          </div>
          <div class="row mono muted">
            <span>{{ cp.initial_sha }}</span>
            <span>→</span>
            <span>{{ cp.final_sha }}</span>
          </div>
          <ul v-if="cp.diary?.completed?.length" class="diary-list" data-testid="diary-completed">
            <li v-for="item in cp.diary.completed" :key="item">✓ {{ item }}</li>
          </ul>
          <ul v-if="cp.diary?.decisions?.length" class="diary-list" data-testid="diary-decisions">
            <li v-for="item in cp.diary.decisions" :key="item">⚖ {{ item }}</li>
          </ul>
          <ul
            v-if="cp.diary?.test_evidence?.length"
            class="diary-list"
            data-testid="diary-test-evidence"
          >
            <li v-for="item in cp.diary.test_evidence" :key="item">🔬 {{ item }}</li>
          </ul>
          <ul v-if="cp.diary?.next_steps?.length" class="diary-list" data-testid="diary-next-steps">
            <li v-for="item in cp.diary.next_steps" :key="item">→ {{ item }}</li>
          </ul>
        </li>
      </ul>

      <h4>Artifacts ({{ artifacts.length }})</h4>
      <p v-if="!artifacts.length" class="muted">No published artifacts.</p>
      <ul v-else class="artifact-list">
        <li v-for="art in artifacts" :key="art.id" class="artifact-item">
          <span class="mono">{{ art.rel_path || art.name }}</span>
          <span class="muted">{{ art.size_bytes }} B</span>
          <button
            v-if="isHtmlArtifact(art)"
            type="button"
            @click="openPreview(art, 'html')"
          >
            Preview
          </button>
          <button
            v-else-if="isTextPreviewableArtifact(art)"
            type="button"
            @click="openPreview(art, 'text')"
          >
            Preview
          </button>
          <button v-else type="button" @click="openPreview(art, 'link')">Open / Download</button>
        </li>
      </ul>
    </section>

    <section
      v-show="activeTab === 'actions'"
      class="inline-panel-body custom-scroll"
      data-testid="inline-panel-actions"
    >
      <div class="inline-actions-bar">
        <button
          type="button"
          class="btn"
          data-testid="inline-diverge"
          @click="emit('diverge', nodeAddr)"
        >
          Diverge from this node
        </button>
      </div>
      <div
        ref="boardStreamEl"
        class="conversation-stream"
        data-testid="inline-board-stream"
      >
        <p v-if="!streamRows.length" class="muted">No conversation yet.</p>
        <template v-for="row in streamRows" :key="row.entry.id">
          <div v-if="row.card" class="bubble decision">
            <div
              :data-decision-id="row.entry.card_id"
              :data-testid="`inline-decision-${row.entry.card_id}`"
            >
              <DecisionCardItem
                :card="row.card"
                :submitting="Boolean(decisionSubmitting[row.entry.card_id])"
                @respond="onRespond"
              />
              <p
                v-if="decisionErrors[row.entry.card_id]"
                class="error-text inline-decision-error"
                :data-testid="`inline-decision-error-${row.entry.card_id}`"
              >
                {{ decisionErrors[row.entry.card_id] }}
              </p>
            </div>
          </div>

          <div v-else-if="row.entry.kind === 'decision_request'" class="bubble decision">
            <div class="decision-readonly" data-testid="inline-decision-readonly">
              <span class="bubble-meta mono">decision request</span>
              <p>{{ row.entry.question || row.entry.text }}</p>
              <ul v-if="row.entry.options?.length" class="option-list">
                <li v-for="opt in row.entry.options" :key="opt">{{ opt }}</li>
              </ul>
            </div>
          </div>

          <div
            v-else-if="row.entry.kind === 'rerun_divider'"
            class="rerun-divider"
            data-testid="inline-rerun-divider"
          >
            <span>rerun{{ row.entry.text ? ` — ${row.entry.text}` : '' }}</span>
          </div>

          <div
            v-else
            class="bubble"
            :class="bubbleClass(row.entry)"
            :data-testid="bubbleTestId(row.entry)"
          >
            <span class="bubble-meta mono">{{ bubbleMeta(row.entry) }}</span>
            <p>{{ bubbleText(row.entry) }}</p>
            <span v-if="bubbleWaits(row.entry)" class="badge">waits for confirmation</span>
            <span
              v-if="bubbleTarget(row.entry)"
              class="badge target-badge"
              :data-testid="`inline-target-badge-${bubbleTarget(row.entry)}`"
            >{{ bubbleTarget(row.entry) }} only</span>
          </div>
        </template>
      </div>

      <details
        v-if="archivedRows.length"
        class="archived-section"
        data-testid="inline-archived-toggle"
      >
        <summary>Archived entries ({{ archivedRows.length }})</summary>
        <div class="conversation-stream">
          <template v-for="row in archivedRows" :key="row.entry.id">
            <div v-if="row.card" class="bubble decision">
              <div
                :data-decision-id="row.entry.card_id"
                :data-testid="`inline-decision-${row.entry.card_id}`"
              >
                <DecisionCardItem
                  :card="row.card"
                  :submitting="Boolean(decisionSubmitting[row.entry.card_id])"
                  @respond="onRespond"
                />
                <p
                  v-if="decisionErrors[row.entry.card_id]"
                  class="error-text inline-decision-error"
                  :data-testid="`inline-decision-error-${row.entry.card_id}`"
                >
                  {{ decisionErrors[row.entry.card_id] }}
                </p>
              </div>
            </div>

            <div v-else-if="row.entry.kind === 'decision_request'" class="bubble decision">
              <div class="decision-readonly" data-testid="inline-decision-readonly">
                <span class="bubble-meta mono">decision request</span>
                <p>{{ row.entry.question || row.entry.text }}</p>
                <ul v-if="row.entry.options?.length" class="option-list">
                  <li v-for="opt in row.entry.options" :key="opt">{{ opt }}</li>
                </ul>
              </div>
            </div>

            <div
              v-else-if="row.entry.kind === 'rerun_divider'"
              class="rerun-divider"
              data-testid="inline-rerun-divider"
            >
              <span>rerun{{ row.entry.text ? ` — ${row.entry.text}` : '' }}</span>
            </div>

            <div
              v-else
              class="bubble"
              :class="bubbleClass(row.entry)"
              :data-testid="bubbleTestId(row.entry)"
            >
              <span class="bubble-meta mono">{{ bubbleMeta(row.entry) }}</span>
              <p>{{ bubbleText(row.entry) }}</p>
              <span v-if="bubbleWaits(row.entry)" class="badge">waits for confirmation</span>
              <span
                v-if="bubbleTarget(row.entry)"
                class="badge target-badge"
                :data-testid="`inline-target-badge-${bubbleTarget(row.entry)}`"
              >{{ bubbleTarget(row.entry) }} only</span>
            </div>
          </template>
        </div>
      </details>

    <form class="interject-form" @submit.prevent="submitInterject">
      <textarea
        v-model="draft"
        data-testid="inline-message-input"
        rows="2"
        :disabled="boardDisabled || sending"
        placeholder="Interject on the node board…"
      />
      <div class="interject-actions">
        <label class="field interject-target">
          <span>Target</span>
          <select v-model="interjectTarget" data-testid="inline-interject-target">
            <option value="worker">Worker</option>
            <option value="qc">QC</option>
            <option value="both">Both</option>
          </select>
        </label>
        <label class="checkbox">
          <input
            v-model="waitForConfirmation"
            type="checkbox"
            data-testid="inline-wait-for-confirmation"
          />
          <span>Wait for confirmation</span>
        </label>
        <button type="submit" :disabled="!draft.trim() || sending || boardDisabled">
          {{ sending ? 'Sending…' : 'Send' }}
        </button>
      </div>
      <p v-if="boardDisabled" class="muted">{{ boardDisabledReason }}</p>
      <p v-if="sendError" class="error-text">{{ sendError }}</p>
    </form>

      <div v-if="canResumeFromCheckpoint" class="resume-entry">
        <button
          type="button"
          data-testid="inline-resume-open"
          @click="openResumeModal"
        >
          Resume from Checkpoint
        </button>
      </div>

      <div v-if="canForceSucceedNode" class="resume-entry">
        <button
          type="button"
          data-testid="inline-force-succeed-open"
          @click="openForceSucceedModal"
        >
          Approve &amp; Mark Succeeded
        </button>
      </div>

      <form class="rerun-form" @submit.prevent="submitRerun">
        <label class="field">
          <span>Rerun reason (required)</span>
          <input v-model="rerunReason" type="text" data-testid="inline-rerun-reason" />
        </label>
        <label class="checkbox">
          <input v-model="clearConversation" type="checkbox" data-testid="inline-clear-conversation" />
          <span>Clear conversation</span>
        </label>
        <button type="submit" data-testid="inline-rerun" :disabled="!rerunReason.trim() || rerunning">
          {{ rerunning ? 'Rerunning…' : 'Rerun node' }}
        </button>
        <p v-if="rerunError" class="error-text">{{ rerunError }}</p>
      </form>
    </section>

    <Teleport to="body">
      <div
        v-if="resumeModalOpen"
        class="resume-modal"
        data-testid="resume-node-modal"
        role="dialog"
        aria-modal="true"
      >
        <header class="modal-header">
          <span>Resume {{ nodeAddr }} from checkpoint</span>
          <button type="button" data-testid="resume-modal-close" @click="closeResumeModal">
            Close
          </button>
        </header>
        <form class="resume-form" @submit.prevent="submitResume">
          <label class="field">
            <span>Guidance message (optional)</span>
            <textarea
              v-model="resumeMessage"
              rows="3"
              data-testid="resume-message-input"
              placeholder="Optional guidance queued on the node board…"
            />
          </label>
          <label class="field">
            <span>Additional QC rounds</span>
            <input
              v-model.number="resumeExtraQCRounds"
              type="number"
              min="0"
              data-testid="resume-extra-qc-rounds"
            />
          </label>
          <label class="checkbox">
            <input
              v-model="resumeResetQCRounds"
              type="checkbox"
              data-testid="resume-reset-qc-rounds"
            />
            <span>Reset QC round budget</span>
          </label>
          <button type="submit" data-testid="resume-submit" :disabled="resuming">
            {{ resuming ? 'Resuming…' : 'Resume from Checkpoint' }}
          </button>
          <p v-if="resumeError" class="error-text" data-testid="resume-error">{{ resumeError }}</p>
        </form>
      </div>
    </Teleport>

    <Teleport to="body">
      <div
        v-if="forceSucceedModalOpen"
        class="resume-modal"
        data-testid="force-succeed-node-modal"
        role="dialog"
        aria-modal="true"
      >
        <header class="modal-header">
          <span>Approve &amp; Mark Succeeded: {{ nodeAddr }}</span>
          <button
            type="button"
            data-testid="force-succeed-modal-close"
            @click="closeForceSucceedModal"
          >
            Close
          </button>
        </header>
        <form class="resume-form" @submit.prevent="submitForceSucceed">
          <p class="muted">
            This promotes the node's latest valid checkpoint to its work branch and hands off to
            downstream nodes, bypassing the normal worker/QC pass.
          </p>
          <p data-testid="force-succeed-checkpoint-sha">
            Checkpoint SHA: <span class="mono">{{ forceSucceedCheckpointSHA || 'unknown' }}</span>
          </p>
          <p data-testid="force-succeed-gatekeeper-status">
            Gatekeeper:
            <span v-if="forceSucceedGatekeeperVerified">verified</span>
            <span v-else class="error-text">unverified</span>
          </p>
          <label v-if="forceSucceedNeedsRiskAck" class="checkbox">
            <input
              v-model="forceSucceedAllowUnverified"
              type="checkbox"
              data-testid="force-succeed-allow-unverified"
            />
            <span>I understand this checkpoint was not verified by the gatekeeper</span>
          </label>
          <label class="field">
            <span>Audit reason (required)</span>
            <textarea
              v-model="forceSucceedReason"
              rows="2"
              data-testid="force-succeed-reason-input"
              placeholder="Why is this failed checkpoint being force-accepted?"
            />
          </label>
          <button
            type="submit"
            data-testid="force-succeed-submit"
            :disabled="forceSucceedSubmitDisabled"
          >
            {{ forcingSucceed ? 'Approving…' : 'Approve & Mark Succeeded' }}
          </button>
          <p v-if="forceSucceedError" class="error-text" data-testid="force-succeed-error">
            {{ forceSucceedError }}
          </p>
        </form>
      </div>
    </Teleport>

    <Teleport to="body">
      <div
        v-if="fullscreen"
        class="inline-terminal-modal"
        data-testid="log-fullscreen-modal"
        role="dialog"
        aria-modal="true"
      >
        <header class="modal-header">
          <span class="mono">{{ nodeAddr }} · logs</span>
          <button type="button" data-testid="log-fullscreen-close" @click="fullscreen = false">
            Close
          </button>
        </header>
        <LogTable :lines="logs" :revision="logRevision" :active="fullscreen" />
      </div>
    </Teleport>

    <Teleport to="body">
      <div
        v-if="previewArtifact"
        class="artifact-preview-modal"
        data-testid="artifact-preview-modal"
        role="dialog"
        aria-modal="true"
      >
        <header class="modal-header">
          <span class="mono">{{ previewArtifact.rel_path || previewArtifact.name }}</span>
          <button type="button" data-testid="artifact-preview-close" @click="closePreview">
            Close
          </button>
        </header>
        <ArtifactSandboxPreview
          v-if="previewKind === 'html'"
          :run-id="runId"
          :artifact-id="previewArtifact.id"
          :title="previewArtifact.rel_path || previewArtifact.name"
        />
        <ArtifactTextPreview
          v-else-if="previewKind === 'text'"
          :run-id="runId"
          :artifact-id="previewArtifact.id"
          :title="previewArtifact.rel_path || previewArtifact.name"
        />
        <ArtifactLinkActions
          v-else
          :run-id="runId"
          :artifact-id="previewArtifact.id"
          :title="previewArtifact.rel_path || previewArtifact.name"
        />
      </div>
    </Teleport>
  </div>
</template>

<style scoped>
.node-inline-panel {
  /* The panel is the last flex child of the inline card: it must own its scroll, never grow the
     page. `min-height: 0` on every ancestor of the scroll container makes the chain real. */
  width: 100%;
  height: 100%;
  flex: 1 1 auto;
  display: flex;
  flex-direction: column;
  gap: 0.35rem;
  min-width: 0;
  min-height: 0;
  overflow: hidden;
  --log-viewer-max-height: none;
}

.node-inline-panel button {
  font-size: 0.74rem;
  padding: 0.2rem 0.5rem;
}

.inline-provenance {
  display: flex;
  flex: 0 0 auto;
  flex-wrap: wrap;
  gap: 6px;
  padding: 6px 0 0;
}

.provenance-badge {
  display: inline-flex;
  align-items: center;
  padding: 1px 8px;
  border: 1px solid var(--border, #1f2937);
  border-radius: 999px;
  background: transparent;
  color: var(--text-2, #94a3b8);
  font-size: 0.7rem;
  white-space: nowrap;
}

.provenance-badge.reused {
  border-color: var(--purple, #8b5cf6);
  color: var(--purple, #8b5cf6);
  cursor: pointer;
}

.provenance-badge.reused:hover {
  background: color-mix(in srgb, var(--purple, #8b5cf6) 14%, transparent);
}

.provenance-badge.overridden {
  border-color: var(--accent, #38bdf8);
  color: var(--accent, #38bdf8);
}

.inline-config-chips {
  display: flex;
  flex: 0 0 auto;
  flex-wrap: nowrap;
  gap: 6px;
  padding: 6px 0 0;
  overflow: hidden;
  min-width: 0;
}

.inline-config-chips .config-chip {
  flex: 0 0 auto;
  max-width: 136px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  padding: 1px 8px;
  border: 1px solid var(--border, #1f2937);
  border-radius: 999px;
  background: transparent;
  color: var(--text-2, #94a3b8);
  font-size: 0.68rem;
  cursor: pointer;
}

.inline-config-chips .config-chip:hover {
  border-color: var(--accent, #38bdf8);
  color: var(--accent, #38bdf8);
}

.inline-tabs {
  display: flex;
  flex: 0 0 auto;
  align-items: center;
  gap: 0.25rem;
  border-bottom: 1px solid var(--border, #1f2937);
}

.inline-tab-tools {
  margin-left: auto;
  display: inline-flex;
  align-items: center;
  gap: 0.3rem;
  padding-bottom: 0.18rem;
}

.inline-tab-log-tools {
  display: inline-flex;
  align-items: center;
  gap: 0.3rem;
}

.inline-tabs button[role='tab'] {
  background: transparent;
  border: 0;
  border-bottom: 2px solid transparent;
  border-radius: 0;
  color: inherit;
  opacity: 0.72;
  cursor: pointer;
  padding: 0.26rem 0.55rem;
  font-size: 0.76rem;
  display: inline-flex;
  align-items: center;
  gap: 0.25rem;
}

.inline-tabs .tab-badge {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 1.05rem;
  height: 1.05rem;
  padding: 0 0.28rem;
  border-radius: 999px;
  background: #f59e0b;
  color: #1b1204;
  font-size: 0.62rem;
  font-weight: 700;
  line-height: 1;
}

.inline-tabs button[role='tab'].active {
  opacity: 1;
  border-bottom-color: #38bdf8;
}

.inline-tabs .inline-tool-btn {
  font-size: 0.68rem;
  padding: 0.12rem 0.42rem;
  border-radius: 5px;
  background: #16233a;
  border: 1px solid #263449;
  color: #cbd5f5;
  opacity: 0.92;
  white-space: nowrap;
}

.inline-tabs .inline-tool-btn:hover:not(:disabled) {
  border-color: #38bdf8;
  opacity: 1;
}

.inline-panel-body {
  display: flex;
  flex: 1 1 auto;
  flex-direction: column;
  gap: 0.5rem;
  min-width: 0;
  min-height: 0;
}

/* Exactly one vertical scroller per tab: the body, never the card around it. */
.inline-panel-body.custom-scroll {
  overflow-y: auto;
  overscroll-behavior: contain;
}

/* Children keep their intrinsic height and let the body scroll. Without this the flex algorithm
   compresses the board stream (`min-height: 0`) and paints bubbles / decision cards over the
   interject and rerun forms, so clicks land on the wrong control. */
.inline-panel-body.custom-scroll > * {
  flex-shrink: 0;
}

.inline-panel-logs-body {
  overflow: hidden;
}

.branch-row {
  display: flex;
  align-items: center;
  gap: 0.5rem;
  flex-wrap: wrap;
}

.checkpoint-list,
.artifact-list,
.diary-list,
.option-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 0.3rem;
}

.checkpoint-item,
.artifact-item {
  border: 1px solid var(--border, #1f2937);
  border-radius: 8px;
  padding: 0.4rem 0.55rem;
  display: flex;
  flex-direction: column;
  gap: 0.25rem;
  font-size: 0.8rem;
}

.artifact-item {
  flex-direction: row;
  align-items: center;
  justify-content: space-between;
  gap: 0.5rem;
  flex-wrap: wrap;
}

.row {
  display: flex;
  align-items: center;
  gap: 0.4rem;
  flex-wrap: wrap;
}

.inline-actions-bar {
  display: flex;
  flex: 0 0 auto;
  flex-wrap: wrap;
  gap: 0.5rem;
  margin-bottom: 0.5rem;
}

.conversation-stream {
  display: flex;
  flex: 0 0 auto;
  flex-direction: column;
  gap: 0.45rem;
}

.bubble {
  border-radius: 10px;
  padding: 0.45rem 0.6rem;
  border: 1px solid var(--border, #1f2937);
  font-size: 0.82rem;
}

.bubble p {
  margin: 0.15rem 0 0;
  white-space: pre-wrap;
  word-break: break-word;
}

.bubble.human {
  background: rgba(56, 189, 248, 0.09);
}

.bubble.agent {
  background: rgba(148, 163, 184, 0.08);
}

.bubble-meta {
  font-size: 0.68rem;
  opacity: 0.7;
}

.decision-readonly {
  border-left: 3px solid #fbbf24;
  padding-left: 0.5rem;
}

.rerun-divider {
  text-align: center;
  font-size: 0.72rem;
  opacity: 0.75;
  border-top: 1px dashed var(--border, #1f2937);
  padding-top: 0.35rem;
}

.archived-section {
  border: 1px solid var(--border, #1f2937);
  border-radius: 8px;
  padding: 0.3rem 0.5rem;
  font-size: 0.75rem;
}

.archived-section > summary {
  cursor: pointer;
  opacity: 0.8;
  list-style: revert;
}

.archived-section .conversation-stream {
  margin-top: 0.4rem;
  max-height: 220px;
  /* Capped height needs its own scroller now that the stream never shrinks, otherwise the
     archived bubbles would spill over the message/rerun forms below. */
  overflow-y: auto;
  overscroll-behavior: contain;
}

.rerun-form,
.interject-form {
  display: flex;
  flex: 0 0 auto;
  flex-direction: column;
  gap: 0.4rem;
  border-top: 1px solid var(--border, #1f2937);
  padding-top: 0.5rem;
}

.field {
  display: flex;
  flex-direction: column;
  gap: 0.2rem;
  font-size: 0.75rem;
}

.field input,
.interject-form textarea {
  background: #020617;
  border: 1px solid var(--border, #1f2937);
  border-radius: 6px;
  color: inherit;
  padding: 0.35rem 0.5rem;
  font: inherit;
  resize: vertical;
}

.checkbox {
  display: flex;
  align-items: center;
  gap: 0.35rem;
  font-size: 0.75rem;
}

.interject-actions {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 0.5rem;
}

.error-text {
  color: #fca5a5;
  margin: 0;
  font-size: 0.78rem;
}

.resume-modal {
  position: fixed;
  top: 50%;
  left: 50%;
  transform: translate(-50%, -50%);
  z-index: 70;
  width: min(32rem, 92vw);
  max-height: 86vh;
  overflow: auto;
  background: var(--panel, #0b1220);
  border: 1px solid var(--border, #1f2937);
  border-radius: 12px;
  box-shadow: 0 24px 60px rgba(2, 6, 23, 0.6);
  padding: 0.9rem;
  display: flex;
  flex-direction: column;
  gap: 0.6rem;
}

.resume-form {
  display: flex;
  flex-direction: column;
  gap: 0.6rem;
}

.inline-terminal-modal,
.artifact-preview-modal {
  position: fixed;
  inset: 5vh 5vw;
  z-index: 70;
  background: var(--panel, #0b1220);
  border: 1px solid var(--border, #1f2937);
  border-radius: 12px;
  box-shadow: 0 24px 60px rgba(2, 6, 23, 0.6);
  padding: 0.75rem;
  display: flex;
  flex-direction: column;
  gap: 0.5rem;
  overflow: hidden;
}

.inline-terminal-modal :deep(.log-viewer) {
  max-height: none;
  flex: 1 1 auto;
  min-height: 0;
}

.modal-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 0.5rem;
}
</style>
