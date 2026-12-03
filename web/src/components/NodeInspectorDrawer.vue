<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import {
  getNode,
  getNodeLogs,
  listDecisions,
  postDiaryMessage,
  rerunNode,
  respondDecision
} from '../api/client'
import type {
  AfterStepView,
  DecisionCard,
  LogEvent,
  LogUsage,
  NodeDetailResponse,
  PublishedArtifact,
  RespondDecisionPayload
} from '../api/types'
import { buildLogLines } from '../lib/logStream'
import { isHtmlArtifact, isTextPreviewableArtifact } from '../lib/artifactKind'
import ArtifactSandboxPreview from './ArtifactSandboxPreview.vue'
import ArtifactTextPreview from './ArtifactTextPreview.vue'
import ArtifactLinkActions from './ArtifactLinkActions.vue'
import DecisionCardItem from './DecisionCardItem.vue'

const props = defineProps<{
  runId: string
  nodeAddr: string
  liveLogs: LogEvent[]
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

const interjectMessage = ref('')
const waitForConfirmation = ref(false)
const rerunReason = ref('')
const previewArtifact = ref<PublishedArtifact | null>(null)
const textPreviewArtifact = ref<PublishedArtifact | null>(null)
const linkArtifact = ref<PublishedArtifact | null>(null)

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

async function loadPendingDecisions(startedAt: number) {
  decisionError.value = ''
  try {
    const cards = await listDecisions({ run_id: props.runId, status: 'PENDING' })
    if (startedAt !== selectionGeneration) return
    const addresses = selectedAddresses.value
    pendingDecisions.value = cards.filter((card) => addresses.has(card.node_addr))
  } catch (err) {
    if (startedAt !== selectionGeneration) return
    pendingDecisions.value = []
    decisionError.value = err instanceof Error ? err.message : 'Failed to load pending decisions'
  }
}

async function loadInspector() {
  if (!props.runId || !props.nodeAddr) return
  const startedAt = ++selectionGeneration
  loading.value = true
  errorMessage.value = ''
  try {
    const [nodeResp, logsResp] = await Promise.all([
      getNode(props.runId, props.nodeAddr),
      getNodeLogs(props.runId, props.nodeAddr)
    ])
    if (startedAt !== selectionGeneration) return
    detail.value = nodeResp
    detailSelectionKey.value = currentSelectionKey()
    historicalLogs.value = logsResp
    await loadPendingDecisions(startedAt)
  } catch (err) {
    if (startedAt !== selectionGeneration) return
    errorMessage.value = err instanceof Error ? err.message : 'Failed to load node details'
  } finally {
    if (startedAt === selectionGeneration) loading.value = false
  }
}

watch(() => [props.runId, props.nodeAddr], () => {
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
  detailSelectionKey.value = ''
  loadInspector()
}, { immediate: true })

const combinedLogs = computed(() => {
  const merged = [...historicalLogs.value, ...props.liveLogs]
  const seen = new Set<string>()
  const out: LogEvent[] = []
  for (const ev of merged) {
    const key = ev.event_id || `${ev.timestamp}|${ev.epoch}|${ev.kind}|${ev.text ?? ''}|${ev.error ?? ''}`
    if (seen.has(key)) continue
    seen.add(key)
    out.push(ev)
  }
  return out
})

const logLines = computed(() => buildLogLines(combinedLogs.value))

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
  try {
    await rerunNode(props.runId, props.nodeAddr, rerunReason.value.trim() || undefined)
    actionStatus.value = 'Rerun requested; downstream nodes invalidated.'
    rerunReason.value = ''
    emit('mutated')
    await loadInspector()
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Rerun failed'
  }
}

async function handleInterject() {
  const msg = interjectMessage.value.trim()
  if (!msg) return
  actionStatus.value = ''
  errorMessage.value = ''
  try {
    await postDiaryMessage(props.runId, props.nodeAddr, msg, waitForConfirmation.value)
    interjectMessage.value = ''
    actionStatus.value = waitForConfirmation.value
      ? 'Interjection queued (awaiting human confirmation).'
      : 'Interjection queued.'
    await loadInspector()
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Failed to send interjection'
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
        <h4>Node Controls &amp; Human Interjection</h4>
        <div class="row">
          <input
            v-model="rerunReason"
            type="text"
            placeholder="Optional rerun reason"
            style="flex: 1"
          />
          <button type="button" class="warn" @click="handleRerun">Rerun Node</button>
        </div>

        <form class="interject-form" @submit.prevent="handleInterject">
          <textarea
            v-model="interjectMessage"
            rows="2"
            placeholder="Send diary interjection to active worker..."
          />
          <div class="row" style="justify-content: space-between">
            <label class="row">
              <input v-model="waitForConfirmation" type="checkbox" />
              <span>Wait for human confirmation after agent responds</span>
            </label>
            <button type="submit" class="primary" :disabled="!interjectMessage.trim()">
              Send Interjection
            </button>
          </div>
        </form>
      </section>

      <section v-if="currentDetail.interjection_log?.length || currentDetail.pending_interjections?.length" class="section-block">
        <h4>Interjection Timeline</h4>
        <ul class="plain-list">
          <li v-for="ij in currentDetail.interjection_log ?? []" :key="ij.id" class="timeline-item">
            <span class="badge">{{ ij.status }}</span>
            <span>{{ ij.message }}</span>
            <span v-if="ij.wait_for_confirmation" class="badge">wait_for_confirmation</span>
          </li>
        </ul>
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

      <section v-if="pendingDecisions.length || decisionError" class="section-block">
        <h4>Pending Decisions ({{ pendingDecisions.length }})</h4>
        <p v-if="decisionError" class="error-text">{{ decisionError }}</p>
        <DecisionCardItem
          v-for="card in pendingDecisions"
          :key="card.card_id"
          :card="card"
          :submitting="submittingDecision"
          @respond="handleRespondDecision"
        />
      </section>

      <section class="section-block">
        <h4>Execution Logs (Live + JSONL)</h4>
        <div ref="logViewer" class="log-viewer mono" data-testid="node-log-viewer">
          <div v-if="logLines.length === 0" class="muted">No log events yet.</div>
          <div v-for="line in logLines" :key="line.key" class="log-line">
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

.plain-list {
  list-style: none;
  padding: 0;
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 0.35rem;
}

.timeline-item {
  display: flex;
  gap: 0.5rem;
  align-items: center;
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
