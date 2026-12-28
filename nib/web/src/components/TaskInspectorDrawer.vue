<script setup lang="ts">
import { computed, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import {
  ApiError, answerDecision, cancelTask, getTask, listDecisions, pauseTask, resumeTask,
} from '../api/client'
import type {
  Decision, ExecutorSchema, GetTaskResp, ResumeTaskRequest, TaskKindSchema, TaskStageEntry,
  TopologyNode,
} from '../api/types'
import { parseStageSnapshot, resolveNodeSchema, safeHexColor } from '../lib/schemaLookup'
import JsonSchemaViewer from './JsonSchemaViewer.vue'
import TaskInteractPanel from './TaskInteractPanel.vue'
import TaskLogPanel from './TaskLogPanel.vue'

type Tab = 'overview' | 'schema' | 'logs' | 'checkpoints' | 'interact'
type DecisionMode = 'text' | 'raw'

interface SafeArtifact {
  name: string
  type: string
  rel_path: string
  blob_key: string
  digest: string
  size_bytes?: number
  grantAttached: boolean
}

interface SafeSecretRef {
  name: string
  source: string
  scope: string
}

interface SafeCheckpoint {
  seq?: number
  generation?: number
  attempt?: number
  blob_key: string
  outcome_digest: string
  saved_at: string
}

interface SafeDependency {
  task_id: string
  condition: string
  on_upstream_fail: string
}

const props = defineProps<{
  runId: string
  taskId: string
  node?: TopologyNode
  runService?: string
  catalogIndex?: ReadonlyMap<string, ExecutorSchema>
  authVersion: number
}>()

const emit = defineEmits<{ close: []; mutated: [] }>()

const taskDetail = ref<GetTaskResp | null>(null)
const decisions = ref<Decision[]>([])
const actionError = ref('')
const decisionError = ref('')
const actionConflict = ref('')
const decisionConflict = ref('')
const confirmingCancel = ref(false)
const selectedStageFilter = ref('')
const activeTab = ref<Tab>('overview')
const decisionDrafts = reactive<Record<string, string>>({})
const decisionModes = reactive<Record<string, DecisionMode>>({})
const mutatingAction = ref(false)
const decisionSubmitting = ref(false)
const taskNotFound = ref(false)

let contextSeq = 0
let taskSeq = 0
let decisionSeq = 0
let disposed = false
let lastDecisionLookupSignature = ''

const isPlanned = computed(() => props.node?.planned === true)

const schemaNode = computed<TopologyNode>(() => {
  if (props.node) return props.node
  const detail = taskDetail.value
  const spec = detail?.spec
  return {
    task_id: props.taskId,
    planned: false,
    status: detail?.status ?? '',
    executor: spec?.executor,
    task_kind: spec?.task_kind,
    display_name: spec?.display_name,
  }
})

const resolvedSchema = computed(() => resolveNodeSchema(
  schemaNode.value,
  props.catalogIndex ?? new Map<string, ExecutorSchema>(),
  props.runService,
))
const taskKind = computed<TaskKindSchema | undefined>(() => resolvedSchema.value.taskKind)
const caps = computed(() => taskKind.value?.capabilities)
const stageDefinitions = computed(() => taskKind.value?.stages ?? [])

const spec = computed(() => taskDetail.value?.spec)
const payloadPreview = computed(() => safePretty(spec.value?.payload))
const resourcesPreview = computed(() => {
  const resources = spec.value?.resources
  return resources === undefined || resources === null ? '' : safePretty(resources)
})

const inputArtifacts = computed(() => normalizeArtifacts(spec.value?.inputs))
const terminalArtifacts = computed(() => normalizeArtifacts(taskDetail.value?.terminal?.artifact_refs))
const secretRefs = computed<SafeSecretRef[]>(() => {
  const raw = spec.value?.secret_refs
  if (!Array.isArray(raw)) return []
  const list: SafeSecretRef[] = []
  for (const item of raw) {
    if (item === null || typeof item !== 'object') continue
    const record = item as Record<string, unknown>
    list.push({
      name: typeof record.name === 'string' ? record.name : '',
      source: typeof record.source === 'string' ? record.source : '',
      scope: typeof record.scope === 'string' ? record.scope : '',
    })
  }
  return list
})
const dependencies = computed<SafeDependency[]>(() => {
  const raw = spec.value?.depends_on
  if (!Array.isArray(raw)) return []
  const list: SafeDependency[] = []
  for (const item of raw) {
    if (item === null || typeof item !== 'object') continue
    const record = item as Record<string, unknown>
    list.push({
      task_id: typeof record.task_id === 'string' ? record.task_id : '',
      condition: typeof record.condition === 'string' ? record.condition : '',
      on_upstream_fail: typeof record.on_upstream_fail === 'string' ? record.on_upstream_fail : '',
    })
  }
  return list
})

const checkpointHistory = computed<SafeCheckpoint[]>(() => {
  const raw = taskDetail.value?.checkpoint_history
  if (!Array.isArray(raw)) return []
  const list: SafeCheckpoint[] = []
  for (const item of raw) {
    if (item === null || typeof item !== 'object') continue
    const record = item as Record<string, unknown>
    list.push({
      seq: finiteNumber(record.seq),
      generation: finiteNumber(record.generation),
      attempt: finiteNumber(record.attempt),
      blob_key: typeof record.blob_key === 'string' ? record.blob_key : '',
      outcome_digest: typeof record.outcome_digest === 'string' ? record.outcome_digest : '',
      saved_at: typeof record.saved_at === 'string' ? record.saved_at : '',
    })
  }
  return list
})
const showCheckpoints = computed(() =>
  caps.value?.checkpoint !== false
  || (taskDetail.value?.checkpoint_seq ?? 0) > 0
  || checkpointHistory.value.length > 0
)
const showInteract = computed(() => caps.value?.live_query === true)

const stageSnapshot = computed(() => parseStageSnapshot(props.node?.stage_snapshot))
const timelineEntries = computed(() => stageSnapshot.value?.stages ?? [])

const sortedAnnotations = computed<Array<[string, string]>>(() => {
  const raw = taskDetail.value?.status_annotations
  if (raw === null || raw === undefined || typeof raw !== 'object') return []
  return Object.entries(raw)
    .filter((entry): entry is [string, string] => typeof entry[1] === 'string')
    .sort(([left], [right]) => left.localeCompare(right))
})

const decisionSectionVisible = computed(() => {
  const detail = taskDetail.value
  if (detail === null || isPlanned.value) return false
  return detail.status === 'WAITING_HUMAN' || !!detail.pending_decision_id || caps.value?.decision === true
})

const canPause = computed(() => {
  const detail = taskDetail.value
  if (detail === null || caps.value?.pause === false) return false
  return ['QUEUED', 'CLAIMING', 'LAUNCHING', 'RUNNING'].includes(detail.status ?? '')
})
const canResume = computed(() => {
  const detail = taskDetail.value
  if (detail === null) return false
  if (detail.status === 'DECISION_ANSWERED') return true
  return detail.status === 'PAUSED' && caps.value?.pause !== false
})
const canCancel = computed(() => {
  const detail = taskDetail.value
  if (detail === null) return false
  return !['SUCCEEDED', 'FAILED', 'CANCELED'].includes(detail.status ?? '')
})
const resumeRequiresDecisionId = computed(() => {
  const detail = taskDetail.value
  if (detail === null) return false
  return detail.status === 'DECISION_ANSWERED'
    || (!!detail.pending_decision_id && detail.decision_answer !== null && detail.decision_answer !== undefined)
})

const nodeRefreshKey = computed(() => {
  const node = props.node
  if (node === undefined || node.planned === true) return ''
  return [
    props.taskId,
    typeof node.task_id === 'string' ? node.task_id : '',
    typeof node.status === 'string' ? node.status : '',
    node.generation ?? '',
    node.attempt ?? '',
    node.ready === undefined ? '' : String(node.ready),
    node.readiness_message ?? '',
    node.termination_reason ?? '',
    node.last_attempt_reason ?? '',
  ].join('|')
})

function finiteNumber(value: unknown): number | undefined {
  return typeof value === 'number' && Number.isFinite(value) ? value : undefined
}

function safePretty(value: unknown): string {
  if (value === undefined) return ''
  if (value === null) return 'null'
  if (typeof value === 'string') {
    const trimmed = value.trim()
    if (trimmed !== '' && (trimmed.startsWith('{') || trimmed.startsWith('['))) {
      try {
        return JSON.stringify(JSON.parse(trimmed), null, 2)
      } catch {
        return value
      }
    }
    return value
  }
  try {
    const encoded = JSON.stringify(value, (_key, item: unknown) => {
      if (typeof item === 'bigint') return item.toString()
      return item
    }, 2)
    return typeof encoded === 'string' ? encoded : String(value)
  } catch {
    try {
      return String(value)
    } catch {
      return ''
    }
  }
}

function normalizeArtifact(raw: unknown): SafeArtifact | null {
  if (raw === null || typeof raw !== 'object' || Array.isArray(raw)) return null
  const record = raw as Record<string, unknown>
  const name = typeof record.name === 'string' ? record.name : ''
  const blobKey = typeof record.blob_key === 'string' ? record.blob_key : ''
  if (name === '' && blobKey === '') return null
  return {
    name,
    type: typeof record.type === 'string' ? record.type : '',
    rel_path: typeof record.rel_path === 'string' ? record.rel_path : '',
    blob_key: blobKey,
    digest: typeof record.digest === 'string' ? record.digest : '',
    size_bytes: finiteNumber(record.size_bytes),
    grantAttached: typeof record.grant_token === 'string' && record.grant_token.trim() !== '',
  }
}

function normalizeArtifacts(raw: unknown): SafeArtifact[] {
  if (!Array.isArray(raw)) return []
  return raw.map(normalizeArtifact).filter((item): item is SafeArtifact => item !== null)
}

function stageDefinition(stageId: string): { label?: string; color?: string } | undefined {
  return stageDefinitions.value.find((stage) => stage.id === stageId)
}

function stageLabel(stageId: string): string {
  const definition = stageDefinition(stageId)
  return definition?.label || stageId
}

function stageColor(stageId: string): string | undefined {
  return safeHexColor(stageDefinition(stageId)?.color)
}

function metricEntries(entry: TaskStageEntry): Array<[string, number]> {
  const metrics = entry.metrics
  if (metrics === null || metrics === undefined || typeof metrics !== 'object') return []
  return Object.entries(metrics)
    .filter((item): item is [string, number] => typeof item[1] === 'number' && Number.isFinite(item[1]))
    .sort(([left], [right]) => left.localeCompare(right))
}

function isClearingError(error: unknown): boolean {
  return error instanceof ApiError && (error.status === 401 || error.status === 403 || error.status === 404)
}

function formatError(error: unknown): string {
  if (error instanceof ApiError) return `HTTP ${error.status} ${error.code}: ${error.message}`
  if (error instanceof Error && error.message !== '') return error.message
  return 'Request could not be completed'
}

function clearDecisionDrafts(): void {
  for (const key of Object.keys(decisionDrafts)) delete decisionDrafts[key]
  for (const key of Object.keys(decisionModes)) delete decisionModes[key]
}

function applyDecisions(list: Decision[]): void {
  const nextIds = new Set(list.map((item) => item.id))
  for (const key of Object.keys(decisionDrafts)) {
    if (!nextIds.has(key)) delete decisionDrafts[key]
  }
  for (const key of Object.keys(decisionModes)) {
    if (!nextIds.has(key)) delete decisionModes[key]
  }
  for (const item of list) {
    if (!(item.id in decisionDrafts)) decisionDrafts[item.id] = ''
    if (!(item.id in decisionModes)) decisionModes[item.id] = 'text'
  }
  decisions.value = list
}

function tabAllowed(tab: Tab): boolean {
  if (tab === 'overview' || tab === 'schema') return true
  if (isPlanned.value) return false
  if (tab === 'logs') return true
  if (tab === 'checkpoints') return showCheckpoints.value
  if (tab === 'interact') return showInteract.value
  return false
}

function ensureValidTab(): void {
  if (!tabAllowed(activeTab.value)) activeTab.value = 'overview'
}

function decisionLookupSignature(): string {
  const detail = taskDetail.value
  if (detail === null) return ''
  return [
    props.taskId,
    props.authVersion,
    detail.generation ?? 0,
    detail.pending_decision_id ?? '',
    caps.value?.decision === true ? '1' : '0',
  ].join('|')
}

function resetForContext(): void {
  contextSeq += 1
  taskSeq += 1
  decisionSeq += 1
  taskDetail.value = null
  decisions.value = []
  actionError.value = ''
  decisionError.value = ''
  actionConflict.value = ''
  decisionConflict.value = ''
  confirmingCancel.value = false
  selectedStageFilter.value = ''
  activeTab.value = 'overview'
  clearDecisionDrafts()
  mutatingAction.value = false
  decisionSubmitting.value = false
  taskNotFound.value = false
  lastDecisionLookupSignature = ''
  ensureValidTab()
}

async function loadDecisions(context: number): Promise<void> {
  const seq = ++decisionSeq
  lastDecisionLookupSignature = decisionLookupSignature()
  try {
    const response = await listDecisions({ task_id: props.taskId, status: 'PENDING' })
    if (disposed || context !== contextSeq || seq !== decisionSeq) return
    const raw = Array.isArray(response?.decisions) ? response.decisions : []
    const generation = taskDetail.value?.generation
    const pendingId = taskDetail.value?.pending_decision_id
    const matching = raw.filter((item) => item !== null && typeof item === 'object'
      && (!item.generation || item.generation === generation))
    const ordered = matching
      .map((item, index) => ({ item, index }))
      .sort((left, right) => {
        const leftPending = left.item.id === pendingId ? 0 : 1
        const rightPending = right.item.id === pendingId ? 0 : 1
        return leftPending - rightPending || left.index - right.index
      })
      .map(({ item }) => item)
    applyDecisions(ordered)
    decisionError.value = ''
  } catch (error) {
    if (disposed || context !== contextSeq || seq !== decisionSeq) return
    if (isClearingError(error)) decisions.value = []
    decisionError.value = formatError(error)
  }
}

async function loadTask(context: number): Promise<void> {
  if (isPlanned.value) return
  const seq = ++taskSeq
  try {
    const response = await getTask(props.taskId)
    if (disposed || context !== contextSeq || seq !== taskSeq) return
    if (response === null || typeof response !== 'object' || response.found === false) {
      taskNotFound.value = true
      taskDetail.value = null
      decisions.value = []
      clearDecisionDrafts()
      decisionError.value = ''
      lastDecisionLookupSignature = ''
      ensureValidTab()
      return
    }
    taskNotFound.value = false
    taskDetail.value = response
    actionError.value = ''
    ensureValidTab()
    if (decisionSectionVisible.value) {
      await loadDecisions(context)
    } else {
      decisionSeq += 1
      decisions.value = []
      clearDecisionDrafts()
      decisionError.value = ''
    }
  } catch (error) {
    if (disposed || context !== contextSeq || seq !== taskSeq) return
    if (isClearingError(error)) {
      taskNotFound.value = error instanceof ApiError && error.status === 404
      taskDetail.value = null
      decisions.value = []
      clearDecisionDrafts()
      decisionError.value = ''
      confirmingCancel.value = false
      lastDecisionLookupSignature = ''
      ensureValidTab()
    }
    actionError.value = formatError(error)
  }
}

async function runAction(kind: 'pause' | 'resume' | 'cancel'): Promise<void> {
  const detail = taskDetail.value
  if (detail === null || mutatingAction.value) return
  mutatingAction.value = true
  actionError.value = ''
  actionConflict.value = ''
  const context = contextSeq
  const controlVersion = (detail.control_version ?? 0) + 1
  try {
    if (kind === 'pause') {
      await pauseTask(props.taskId, { generation: detail.generation, control_version: controlVersion })
    } else if (kind === 'resume') {
      const request: ResumeTaskRequest = { generation: detail.generation, control_version: controlVersion }
      if (resumeRequiresDecisionId.value && detail.pending_decision_id) {
        request.decision_id = detail.pending_decision_id
      }
      await resumeTask(props.taskId, request)
    } else {
      confirmingCancel.value = false
      await cancelTask(props.taskId, { generation: detail.generation, control_version: controlVersion })
    }
    if (disposed || context !== contextSeq) return
    emit('mutated')
    await loadTask(context)
  } catch (error) {
    if (disposed || context !== contextSeq) return
    const formatted = formatError(error)
    if (error instanceof ApiError && error.status === 409) {
      actionConflict.value = formatted
    } else {
      actionError.value = formatted
    }
    if (kind !== 'cancel') confirmingCancel.value = false
    if (error instanceof ApiError && error.status === 409) {
      await loadTask(context)
    }
  } finally {
    if (!disposed && context === contextSeq) mutatingAction.value = false
  }
}

async function submitDecision(item: Decision): Promise<void> {
  const detail = taskDetail.value
  if (detail === null || decisionSubmitting.value || mutatingAction.value) return
  decisionError.value = ''
  decisionConflict.value = ''
  const mode = decisionModes[item.id] ?? 'text'
  const draft = decisionDrafts[item.id] ?? ''
  let answer: unknown
  if (mode === 'raw') {
    const raw = draft.trim()
    if (raw === '') {
      decisionError.value = 'Answer is required'
      return
    }
    try {
      answer = JSON.parse(raw) as unknown
    } catch {
      decisionError.value = 'Invalid JSON answer: unable to parse'
      return
    }
  } else {
    if (draft.trim() === '') {
      decisionError.value = 'Answer is required'
      return
    }
    answer = draft
  }
  decisionSubmitting.value = true
  const context = contextSeq
  try {
    await answerDecision(item.id, { task_id: props.taskId, generation: detail.generation, answer })
    if (disposed || context !== contextSeq) return
    emit('mutated')
    await loadTask(context)
  } catch (error) {
    if (disposed || context !== contextSeq) return
    const formatted = formatError(error)
    if (error instanceof ApiError && error.status === 409) {
      decisionConflict.value = formatted
    } else {
      decisionError.value = formatted
    }
    if (error instanceof ApiError && error.status === 409) {
      await loadTask(context)
    }
  } finally {
    if (!disposed && context === contextSeq) decisionSubmitting.value = false
  }
}

function selectStage(stageId: string): void {
  selectedStageFilter.value = stageId
  activeTab.value = 'logs'
}

watch(
  [() => props.node, () => props.catalogIndex, taskDetail, taskKind],
  () => { ensureValidTab() },
  { immediate: true, flush: 'sync' },
)

watch(
  decisionSectionVisible,
  (visible) => {
    if (disposed) return
    if (!visible) {
      lastDecisionLookupSignature = ''
      if (decisions.value.length > 0 || Object.keys(decisionDrafts).length > 0 || decisionError.value !== '') {
        decisionSeq += 1
        decisions.value = []
        clearDecisionDrafts()
        decisionError.value = ''
      }
      return
    }
    if (taskDetail.value === null || isPlanned.value) return
    if (decisionLookupSignature() === lastDecisionLookupSignature) return
    void loadDecisions(contextSeq)
  },
)

watch(
  () => [props.taskId, props.authVersion, props.node?.planned === true, nodeRefreshKey.value] as const,
  (next, previous) => {
    if (disposed) return
    const taskChanged = next[0] !== previous[0]
    const authChanged = next[1] !== previous[1]
    const plannedChanged = next[2] !== previous[2]
    const nodeChanged = next[3] !== previous[3]
    if (!taskChanged && !authChanged && !plannedChanged && !nodeChanged) return
    if (taskChanged || authChanged || plannedChanged) {
      resetForContext()
      if (next[2]) return
      void loadTask(contextSeq)
      return
    }
    if (nodeChanged && next[3] !== '') void loadTask(contextSeq)
  },
)

onMounted(() => {
  contextSeq += 1
  ensureValidTab()
  if (!isPlanned.value) void loadTask(contextSeq)
})

onUnmounted(() => {
  disposed = true
  contextSeq += 1
  taskSeq += 1
  decisionSeq += 1
})
</script>

<template>
  <aside class="task-inspector-drawer" data-testid="task-inspector-drawer">
    <header class="drawer-header">
      <div class="drawer-title">
        <h2>{{ taskDetail?.spec?.display_name || props.node?.display_name || props.taskId }}</h2>
        <code>{{ props.taskId }}</code>
      </div>
      <div v-if="taskDetail !== null && !isPlanned" class="drawer-controls">
        <button
          v-if="canPause"
          type="button"
          aria-label="Pause"
          :disabled="mutatingAction"
          @click="runAction('pause')"
        >Pause</button>
        <button
          v-if="canResume"
          type="button"
          aria-label="Resume"
          :disabled="mutatingAction"
          @click="runAction('resume')"
        >Resume</button>
        <button
          v-if="canCancel && !confirmingCancel"
          type="button"
          aria-label="Cancel"
          :disabled="mutatingAction"
          @click="confirmingCancel = true"
        >Cancel</button>
        <button
          v-if="canCancel && confirmingCancel"
          type="button"
          aria-label="Confirm cancel"
          :disabled="mutatingAction"
          @click="runAction('cancel')"
        >Confirm cancel</button>
      </div>
      <button type="button" class="close-button" aria-label="Close" @click="emit('close')">Close</button>
    </header>

    <p v-if="actionError !== ''" class="drawer-error" role="alert">{{ actionError }}</p>
    <p v-if="actionConflict !== ''" class="drawer-error" role="alert">{{ actionConflict }}</p>
    <p v-if="decisionConflict !== ''" class="drawer-error" role="alert">{{ decisionConflict }}</p>

    <nav class="drawer-tabs" role="tablist">
      <button
        type="button"
        role="tab"
        aria-label="Overview & Stages"
        :aria-selected="activeTab === 'overview'"
        @click="activeTab = 'overview'"
      >Overview &amp; Stages</button>
      <button
        type="button"
        role="tab"
        aria-label="Schema & Payload"
        :aria-selected="activeTab === 'schema'"
        @click="activeTab = 'schema'"
      >Schema &amp; Payload</button>
      <button
        type="button"
        role="tab"
        aria-label="Logs"
        :aria-selected="activeTab === 'logs'"
        :disabled="!tabAllowed('logs')"
        :aria-disabled="!tabAllowed('logs') ? 'true' : 'false'"
        @click="activeTab = 'logs'"
      >Logs</button>
      <button
        v-if="showCheckpoints"
        type="button"
        role="tab"
        aria-label="Checkpoints"
        :aria-selected="activeTab === 'checkpoints'"
        :disabled="!tabAllowed('checkpoints')"
        :aria-disabled="!tabAllowed('checkpoints') ? 'true' : 'false'"
        @click="activeTab = 'checkpoints'"
      >Checkpoints</button>
      <button
        v-if="showInteract"
        type="button"
        role="tab"
        aria-label="Interact"
        :aria-selected="activeTab === 'interact'"
        :disabled="!tabAllowed('interact')"
        :aria-disabled="!tabAllowed('interact') ? 'true' : 'false'"
        @click="activeTab = 'interact'"
      >Interact</button>
    </nav>

    <div v-if="activeTab === 'overview'" class="tab-panel">
      <template v-if="isPlanned">
        <section class="planned-overview">
          <h3>PLANNED</h3>
          <p v-if="props.node?.display_name">{{ props.node.display_name }}</p>
          <p v-if="props.node?.task_kind">Task kind: {{ props.node.task_kind }}</p>
          <p v-if="props.node?.executor">Executor: {{ props.node.executor }}</p>
        </section>
      </template>
      <p v-else-if="taskDetail === null && taskNotFound" class="state-message" data-testid="task-missing">
        Task not found. The task may have been removed or never existed.
      </p>
      <p v-else-if="taskDetail === null" class="state-message">Loading task details…</p>
      <template v-else>
        <dl class="detail-grid">
          <div><dt>Status</dt><dd>{{ taskDetail.status ?? 'UNKNOWN' }}</dd></div>
          <div v-if="taskDetail.generation !== undefined"><dt>Generation</dt><dd>{{ taskDetail.generation }}</dd></div>
          <div v-if="taskDetail.attempt !== undefined"><dt>Attempt</dt><dd>{{ taskDetail.attempt }}</dd></div>
          <div v-if="taskDetail.process_id"><dt>Process</dt><dd>{{ taskDetail.process_id }}</dd></div>
          <div v-if="taskDetail.lease_id"><dt>Lease</dt><dd>{{ taskDetail.lease_id }}</dd></div>
          <div v-if="taskDetail.ready !== undefined"><dt>Ready</dt><dd>{{ String(taskDetail.ready) }}</dd></div>
          <div v-if="taskDetail.readiness_message"><dt>Readiness</dt><dd>{{ taskDetail.readiness_message }}</dd></div>
          <div v-if="taskDetail.last_attempt_reason"><dt>Last attempt reason</dt><dd>{{ taskDetail.last_attempt_reason }}</dd></div>
        </dl>

        <section v-if="sortedAnnotations.length > 0" class="annotations-section">
          <h3>Status Annotations</h3>
          <dl class="detail-grid">
            <div v-for="[key, value] in sortedAnnotations" :key="key">
              <dt>{{ key }}</dt><dd>{{ value }}</dd>
            </div>
          </dl>
        </section>

        <section v-if="taskDetail.terminal" class="terminal-section">
          <h3>Terminal</h3>
          <dl class="detail-grid">
            <div v-if="taskDetail.terminal.status"><dt>Status</dt><dd>{{ taskDetail.terminal.status }}</dd></div>
            <div v-if="taskDetail.terminal.termination_reason"><dt>Termination reason</dt><dd>{{ taskDetail.terminal.termination_reason }}</dd></div>
            <div v-if="taskDetail.terminal.error_message"><dt>Error</dt><dd>{{ taskDetail.terminal.error_message }}</dd></div>
            <div v-if="taskDetail.terminal.outcome_digest"><dt>Outcome digest</dt><dd>{{ taskDetail.terminal.outcome_digest }}</dd></div>
            <div v-if="taskDetail.terminal.finished_at"><dt>Finished</dt><dd>{{ taskDetail.terminal.finished_at }}</dd></div>
          </dl>
          <h4>Artifacts</h4>
          <ul v-if="terminalArtifacts.length > 0" class="artifact-list">
            <li v-for="(artifact, index) in terminalArtifacts" :key="`${artifact.name}-${artifact.blob_key}-${index}`" class="artifact-row">
              <span v-if="artifact.name" class="artifact-name">{{ artifact.name }}</span>
              <span v-if="artifact.type" class="artifact-type">{{ artifact.type }}</span>
              <span v-if="artifact.rel_path" class="artifact-path">{{ artifact.rel_path }}</span>
              <span v-if="artifact.blob_key" class="artifact-blob">{{ artifact.blob_key }}</span>
              <span v-if="artifact.digest" class="artifact-digest">{{ artifact.digest }}</span>
              <span v-if="artifact.size_bytes !== undefined" class="artifact-size">{{ artifact.size_bytes }}</span>
              <span v-if="artifact.grantAttached" class="grant-badge">Cross-NS Grant: attached</span>
            </li>
          </ul>
          <p v-else class="state-message">No terminal artifacts.</p>
        </section>

        <section class="stage-timeline">
          <h3>Stage Timeline</h3>
          <p v-if="timelineEntries.length === 0" class="state-message">No stage events yet.</p>
          <div
            v-for="(entry, index) in timelineEntries"
            :key="`${entry.stage_id}-${entry.iteration ?? 0}-${index}`"
            class="stage-entry"
          >
            <button
              type="button"
              class="stage-select"
              :aria-label="stageLabel(entry.stage_id)"
              @click="selectStage(entry.stage_id)"
            >
              <span v-if="stageColor(entry.stage_id)" class="stage-dot" :style="{ backgroundColor: stageColor(entry.stage_id) }"></span>
              <span class="stage-name">{{ stageLabel(entry.stage_id) }}</span>
              <span class="stage-status">{{ entry.status }}</span>
            </button>
            <p v-if="entry.summary" class="stage-summary">{{ entry.summary }}</p>
            <p v-if="entry.iteration !== undefined || entry.started_at || entry.finished_at" class="stage-times">
              <span v-if="entry.iteration !== undefined">Iteration {{ entry.iteration }}</span>
              <span v-if="entry.started_at">Started {{ entry.started_at }}</span>
              <span v-if="entry.finished_at">Finished {{ entry.finished_at }}</span>
            </p>
            <ul v-if="metricEntries(entry).length > 0" class="stage-metrics">
              <li v-for="[key, value] in metricEntries(entry)" :key="key">{{ key }}: {{ value }}</li>
            </ul>
          </div>
        </section>

        <section v-if="decisionSectionVisible" class="decision-section">
          <h3>Pending Decisions</h3>
          <p v-if="decisionError !== ''" class="decision-error">{{ decisionError }}</p>
          <p v-if="decisions.length === 0" class="state-message">No pending decisions.</p>
          <article v-for="item in decisions" :key="item.id" class="decision-card">
            <header class="decision-header">
              <span class="decision-id">{{ item.id }}</span>
              <span v-if="item.prompt" class="decision-prompt">{{ item.prompt }}</span>
            </header>
            <pre v-if="item.metadata !== undefined" class="decision-metadata"><code>{{ safePretty(item.metadata) }}</code></pre>
            <label class="decision-field">
              <span>Answer mode</span>
              <select v-model="decisionModes[item.id]" :aria-label="`Answer mode for ${item.id}`" :disabled="decisionSubmitting">
                <option value="text">Plain Text</option>
                <option value="raw">Raw JSON</option>
              </select>
            </label>
            <label class="decision-field">
              <span>Answer</span>
              <textarea
                v-model="decisionDrafts[item.id]"
                name="decisionAnswer"
                :aria-label="`Answer for ${item.id}`"
                rows="3"
                :disabled="decisionSubmitting"
              />
            </label>
            <button
              type="button"
              aria-label="Submit answer"
              :disabled="decisionSubmitting"
              @click="submitDecision(item)"
            >Submit answer</button>
          </article>
        </section>
      </template>
    </div>

    <div v-else-if="activeTab === 'schema'" class="tab-panel">
      <section v-if="taskKind?.payload_schema !== undefined" class="schema-section">
        <h3>Payload Schema</h3>
        <JsonSchemaViewer :schema="taskKind.payload_schema" title="Payload Schema" />
      </section>
      <template v-if="taskDetail !== null">
        <section class="payload-section">
          <h3>Payload</h3>
          <pre v-if="payloadPreview !== ''" class="code-preview"><code>{{ payloadPreview }}</code></pre>
          <p v-else class="state-message">No payload.</p>
        </section>
        <section class="resources-section">
          <h3>Resources</h3>
          <pre v-if="resourcesPreview !== ''" class="code-preview"><code>{{ resourcesPreview }}</code></pre>
        </section>
        <section class="dependencies-section">
          <h3>Depends On</h3>
          <p v-if="dependencies.length === 0" class="state-message">No dependencies.</p>
          <ul v-else class="dependency-list">
            <li v-for="(dependency, index) in dependencies" :key="`${dependency.task_id}-${index}`">
              <span>{{ dependency.task_id }}</span>
              <span v-if="dependency.condition"> ({{ dependency.condition }})</span>
              <span v-if="dependency.on_upstream_fail"> — {{ dependency.on_upstream_fail }}</span>
            </li>
          </ul>
        </section>
        <section class="secrets-section">
          <h3>Secret References</h3>
          <p v-if="secretRefs.length === 0" class="state-message">No secret references.</p>
          <ul v-else class="secret-list">
            <li v-for="(secret, index) in secretRefs" :key="`${secret.name}-${index}`" class="secret-row">
              <span>name: {{ secret.name }}</span>
              <span>source: {{ secret.source }}</span>
              <span>scope: {{ secret.scope }}</span>
            </li>
          </ul>
        </section>
        <section class="inputs-section">
          <h3>Input Artifacts</h3>
          <p v-if="inputArtifacts.length === 0" class="state-message">No input artifacts.</p>
          <ul v-else class="artifact-list">
            <li v-for="(artifact, index) in inputArtifacts" :key="`${artifact.name}-${artifact.blob_key}-${index}`" class="artifact-row">
              <span v-if="artifact.name" class="artifact-name">{{ artifact.name }}</span>
              <span v-if="artifact.type" class="artifact-type">{{ artifact.type }}</span>
              <span v-if="artifact.rel_path" class="artifact-path">{{ artifact.rel_path }}</span>
              <span v-if="artifact.blob_key" class="artifact-blob">{{ artifact.blob_key }}</span>
              <span v-if="artifact.digest" class="artifact-digest">{{ artifact.digest }}</span>
              <span v-if="artifact.size_bytes !== undefined" class="artifact-size">{{ artifact.size_bytes }}</span>
              <span v-if="artifact.grantAttached" class="grant-badge">Cross-NS Grant: attached</span>
            </li>
          </ul>
        </section>
      </template>
    </div>

    <div v-else-if="activeTab === 'logs'" class="tab-panel">
      <TaskLogPanel
        v-model:stageFilter="selectedStageFilter"
        :task-id="props.taskId"
        :generation="taskDetail?.generation ?? props.node?.generation"
        :stages="stageDefinitions"
        :auth-version="props.authVersion"
      />
    </div>

    <div v-else-if="activeTab === 'checkpoints'" class="tab-panel">
      <template v-if="taskDetail !== null">
        <dl class="detail-grid">
          <div v-if="taskDetail.checkpoint_seq !== undefined"><dt>Checkpoint seq</dt><dd>{{ taskDetail.checkpoint_seq }}</dd></div>
          <div v-if="taskDetail.checkpoint_digest"><dt>Checkpoint digest</dt><dd>{{ taskDetail.checkpoint_digest }}</dd></div>
          <div v-if="taskDetail.checkpoint_blob_key"><dt>Checkpoint blob key</dt><dd>{{ taskDetail.checkpoint_blob_key }}</dd></div>
        </dl>
        <p v-if="checkpointHistory.length === 0" class="state-message">No checkpoints recorded.</p>
        <ul v-else class="checkpoint-list">
          <li v-for="(checkpoint, index) in checkpointHistory" :key="`${checkpoint.seq ?? index}-${index}`" class="checkpoint-row">
            <span v-if="checkpoint.seq !== undefined">seq: {{ checkpoint.seq }}</span>
            <span v-if="checkpoint.generation !== undefined">generation: {{ checkpoint.generation }}</span>
            <span v-if="checkpoint.attempt !== undefined">attempt: {{ checkpoint.attempt }}</span>
            <span v-if="checkpoint.blob_key">blob: {{ checkpoint.blob_key }}</span>
            <span v-if="checkpoint.outcome_digest">outcome: {{ checkpoint.outcome_digest }}</span>
            <span v-if="checkpoint.saved_at">saved: {{ checkpoint.saved_at }}</span>
          </li>
        </ul>
      </template>
      <p v-else class="state-message">No task data.</p>
    </div>

    <div v-else-if="activeTab === 'interact' && showInteract" class="tab-panel">
      <TaskInteractPanel
        :task-id="props.taskId"
        :generation="taskDetail?.generation ?? props.node?.generation"
        :status="taskDetail?.status ?? props.node?.status ?? ''"
        :enabled="showInteract"
        :auth-version="props.authVersion"
      />
    </div>
  </aside>
</template>

<style scoped>
.task-inspector-drawer {
  display: grid;
  gap: 0.6rem;
  padding: 0.75rem;
  border: 1px solid var(--border);
  border-radius: 8px;
  background-color: var(--surface);
}

.drawer-header {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  gap: 0.45rem;
}

.drawer-title {
  display: grid;
  gap: 0.15rem;
  min-width: 0;
  flex: 1;
}

.drawer-title h2 {
  margin: 0;
  font-size: 1rem;
  overflow-wrap: anywhere;
}

.drawer-title code {
  font-size: 0.78rem;
  overflow-wrap: anywhere;
}

.drawer-controls,
.drawer-tabs {
  display: flex;
  flex-wrap: wrap;
  gap: 0.35rem;
}

.drawer-tabs {
  border-bottom: 1px solid var(--border);
  padding-bottom: 0.35rem;
}

.drawer-tabs button[aria-selected='true'] {
  border-color: var(--accent);
  color: var(--accent);
  font-weight: 600;
}

.drawer-tabs button:disabled {
  cursor: not-allowed;
  opacity: 0.5;
}

.tab-panel {
  display: grid;
  gap: 0.65rem;
  min-width: 0;
}

.tab-panel h3 {
  margin: 0 0 0.25rem;
  font-size: 0.92rem;
}

.tab-panel h4 {
  margin: 0.4rem 0 0.2rem;
  font-size: 0.85rem;
}

.detail-grid {
  display: grid;
  gap: 0.2rem;
  margin: 0;
  font-size: 0.82rem;
}

.detail-grid > div {
  display: grid;
  grid-template-columns: minmax(6rem, auto) minmax(0, 1fr);
  gap: 0.4rem;
}

.detail-grid dt {
  color: var(--accent);
}

.detail-grid dd {
  margin: 0;
  overflow-wrap: anywhere;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}

.stage-entry {
  display: grid;
  gap: 0.2rem;
  padding: 0.35rem 0;
  border-bottom: 1px dashed var(--border);
}

.stage-select {
  display: inline-flex;
  align-items: center;
  gap: 0.4rem;
  justify-self: start;
}

.stage-dot {
  display: inline-block;
  width: 0.6rem;
  height: 0.6rem;
  border-radius: 50%;
}

.stage-status,
.stage-times,
.stage-summary,
.decision-id,
.decision-prompt,
.artifact-row,
.secret-row,
.checkpoint-row {
  font-size: 0.8rem;
  overflow-wrap: anywhere;
}

.stage-status,
.decision-id {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  color: var(--accent);
}

.stage-metrics,
.artifact-list,
.secret-list,
.checkpoint-list,
.dependency-list {
  display: grid;
  gap: 0.2rem;
  margin: 0;
  padding: 0;
  list-style: none;
  font-size: 0.78rem;
}

.artifact-row,
.secret-row,
.checkpoint-row {
  display: flex;
  flex-wrap: wrap;
  gap: 0.4rem;
  padding: 0.25rem 0.35rem;
  border: 1px solid var(--border);
  border-radius: 5px;
}

.grant-badge {
  color: var(--accent);
  font-weight: 600;
}

.decision-section {
  display: grid;
  gap: 0.5rem;
  padding-top: 0.4rem;
  border-top: 1px solid var(--border);
}

.decision-card {
  display: grid;
  gap: 0.35rem;
  padding: 0.45rem;
  border: 1px solid var(--border);
  border-radius: 6px;
}

.decision-header {
  display: flex;
  flex-wrap: wrap;
  gap: 0.4rem;
  align-items: baseline;
}

.decision-field {
  display: grid;
  gap: 0.15rem;
  font-size: 0.78rem;
}

.decision-field select,
.decision-field textarea {
  padding: 0.25rem 0.4rem;
  border: 1px solid var(--input-border);
  border-radius: 5px;
  background-color: var(--input-bg);
  color: var(--input-fg);
  font: inherit;
}

.decision-metadata,
.code-preview {
  margin: 0;
  padding: 0.4rem;
  border: 1px solid var(--border);
  border-radius: 5px;
  background-color: var(--background);
  color: var(--foreground);
  font-size: 0.75rem;
  overflow: auto;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}

.drawer-error,
.decision-error {
  margin: 0;
  padding: 0.4rem 0.55rem;
  border: 1px solid var(--accent);
  border-radius: 5px;
  font-size: 0.8rem;
}

.state-message {
  margin: 0;
  font-size: 0.8rem;
  color: var(--accent);
}

button {
  cursor: pointer;
  border: 1px solid var(--border);
  border-radius: 6px;
  padding: 0.25rem 0.55rem;
  background-color: var(--button-bg);
  color: var(--button-fg);
  font: inherit;
}

button:hover:not(:disabled) {
  background-color: var(--button-hover-bg);
}
</style>
