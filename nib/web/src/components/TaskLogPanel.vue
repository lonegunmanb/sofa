<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { ApiError, listTaskEvents } from '../api/client'
import type { StageDefinition, TaskEvent, WSEvent } from '../api/types'
import { connectEventStream } from '../api/ws'
import {
  createTaskLogState,
  mergeTaskEvents,
  mergeTaskSnapshotWithLive,
  mergeTaskSnapshots,
  type TaskLogState,
} from '../lib/taskLogs'

const props = withDefaults(defineProps<{
  taskId: string
  generation?: number
  stages?: readonly StageDefinition[]
  stageFilter?: string
  authVersion: number
}>(), {
  stageFilter: '',
  stages: () => [],
})

const emit = defineEmits<{ 'update:stageFilter': [stageId: string] }>()

interface SnapshotResult {
  events: TaskEvent[]
  truncated: boolean
}

type SnapshotSource = 'fallback' | 'reconcile'

const logState = ref<TaskLogState>(createTaskLogState())
const snapshotTruncated = ref(false)
const errorMessage = ref('')
const keyword = ref('')

let contextSeq = 0
let disposed = false
let stream: { close(): void } | undefined
let streamGeneration = 0
let openedGeneration = -1
let liveState: TaskLogState = createTaskLogState()
let fallbackSnapshot: SnapshotResult | null = null
let reconcileSnapshot: SnapshotResult | null = null
let fallbackError = ''
let reconcileError = ''
let snapshotLoaded = false
let liveDisabled = false

const activeFilter = computed(() => props.stageFilter ?? '')
const showTruncated = computed(() => snapshotTruncated.value || logState.value.evicted)

const availableStages = computed<StageDefinition[]>(() => {
  const list: StageDefinition[] = []
  const seen = new Set<string>()
  for (const stage of props.stages ?? []) {
    if (stage === null || typeof stage !== 'object') continue
    if (typeof stage.id !== 'string' || stage.id.trim() === '' || seen.has(stage.id)) continue
    seen.add(stage.id)
    list.push({
      id: stage.id,
      label: typeof stage.label === 'string' && stage.label.trim() !== '' ? stage.label : stage.id,
      color: stage.color,
    })
  }
  for (const entry of logState.value.entries) {
    if (entry.stageId === '' || seen.has(entry.stageId)) continue
    seen.add(entry.stageId)
    list.push({ id: entry.stageId, label: entry.stageId })
  }
  return list
})

const filteredEntries = computed(() => {
  const stage = activeFilter.value
  const query = keyword.value.trim().toLowerCase()
  return logState.value.entries.filter((entry) => {
    if (stage !== '' && entry.stageId !== stage) return false
    if (query === '') return true
    return entry.formattedPayload.toLowerCase().includes(query)
      || entry.event.type.toLowerCase().includes(query)
      || entry.stageId.toLowerCase().includes(query)
  })
})

function stageLabel(stageId: string): string {
  if (stageId === '') return ''
  const match = availableStages.value.find((stage) => stage.id === stageId)
  return match !== undefined ? match.label : stageId
}

function isClearingError(error: unknown): boolean {
  return error instanceof ApiError && (error.status === 401 || error.status === 403 || error.status === 404)
}

function formatError(error: unknown): string {
  if (error instanceof ApiError) return `HTTP ${error.status} ${error.code}: ${error.message}`
  if (error instanceof Error && error.message !== '') return error.message
  return 'Unable to load task logs'
}

function decodeEventPayload(raw: unknown): TaskEvent | null {
  let value: unknown = raw
  if (typeof raw === 'string') {
    try {
      value = JSON.parse(raw) as unknown
    } catch {
      return null
    }
  }
  if (value === null || typeof value !== 'object' || Array.isArray(value)) return null
  const record = value as Record<string, unknown>
  if (typeof record.task_id !== 'string' || record.task_id === '') return null
  if (typeof record.generation !== 'number' || !Number.isFinite(record.generation)) return null
  return record as unknown as TaskEvent
}

function matchesTask(event: TaskEvent): boolean {
  if (event.task_id !== props.taskId) return false
  if (props.generation !== undefined && props.generation > 0 && event.generation !== props.generation) {
    return false
  }
  return true
}

function handleWsEvent(frame: WSEvent, generation: number): void {
  if (disposed || liveDisabled || generation !== streamGeneration) return
  if (frame === null || typeof frame !== 'object' || frame.topic !== 'nib.task.logs') return
  const event = decodeEventPayload(frame.payload)
  if (event === null || !matchesTask(event)) return
  liveState = mergeTaskEvents(liveState, [event])
  if (snapshotLoaded) logState.value = mergeTaskEvents(logState.value, [event])
}

function closeStream(): void {
  streamGeneration += 1
  openedGeneration = -1
  if (stream !== undefined) {
    const active = stream
    stream = undefined
    active.close()
  }
}

function syncError(): void {
  errorMessage.value = reconcileError !== '' ? reconcileError : fallbackError
}

function applyDisplayedState(): void {
  if (disposed || liveDisabled) return
  const snapshotEvents = mergeTaskSnapshots(
    fallbackSnapshot?.events ?? [],
    reconcileSnapshot?.events ?? [],
  )
  logState.value = mergeTaskSnapshotWithLive(snapshotEvents, liveState)
  snapshotTruncated.value =
    fallbackSnapshot?.truncated === true || reconcileSnapshot?.truncated === true
  snapshotLoaded = true
  syncError()
}

function clearForDenial(error: unknown): void {
  liveDisabled = true
  liveState = createTaskLogState()
  fallbackSnapshot = null
  reconcileSnapshot = null
  fallbackError = ''
  reconcileError = ''
  snapshotLoaded = false
  logState.value = createTaskLogState()
  snapshotTruncated.value = false
  errorMessage.value = formatError(error)
  closeStream()
}

function handleSnapshotError(source: SnapshotSource, error: unknown): void {
  if (isClearingError(error)) {
    clearForDenial(error)
    return
  }
  const formatted = formatError(error)
  if (source === 'fallback') {
    fallbackError = formatted
  } else {
    reconcileError = formatted
  }
  if (!snapshotLoaded) {
    snapshotLoaded = true
    logState.value = mergeTaskSnapshotWithLive([], liveState)
  }
  syncError()
}

function handleStreamOpen(generation: number): void {
  if (disposed || liveDisabled || generation !== streamGeneration) return
  if (openedGeneration === generation) return
  openedGeneration = generation
  void loadSnapshot('reconcile', contextSeq)
}

function openStream(): void {
  closeStream()
  const generation = streamGeneration
  stream = connectEventStream({
    topics: ['nib.task.logs'],
    onEvent: (frame) => handleWsEvent(frame, generation),
    onStatusChange: (status) => {
      if (status === 'open') handleStreamOpen(generation)
    },
  })
}

async function loadSnapshot(source: SnapshotSource, context: number): Promise<void> {
  try {
    const response = await listTaskEvents(props.taskId, {
      generation: props.generation,
      tail_lines: 500,
    })
    if (disposed || context !== contextSeq || liveDisabled) return
    const events = Array.isArray(response?.events) ? response.events : []
    const snapshot: SnapshotResult = { events, truncated: response?.truncated === true }
    if (source === 'fallback') {
      fallbackSnapshot = snapshot
      fallbackError = ''
    } else {
      reconcileSnapshot = snapshot
      reconcileError = ''
      fallbackError = ''
    }
    applyDisplayedState()
  } catch (error) {
    if (disposed || context !== contextSeq || liveDisabled) return
    handleSnapshotError(source, error)
  }
}

function resetAndLoad(): void {
  if (disposed) return
  const context = ++contextSeq
  liveState = createTaskLogState()
  fallbackSnapshot = null
  reconcileSnapshot = null
  fallbackError = ''
  reconcileError = ''
  snapshotLoaded = false
  liveDisabled = false
  snapshotTruncated.value = false
  errorMessage.value = ''
  logState.value = createTaskLogState()
  openStream()
  void loadSnapshot('fallback', context)
}

function selectStage(stageId: string): void {
  emit('update:stageFilter', stageId)
}

onMounted(resetAndLoad)

watch(
  () => [props.taskId, props.generation, props.authVersion] as const,
  (next, previous) => {
    if (disposed) return
    if (next[0] === previous[0] && next[1] === previous[1] && next[2] === previous[2]) return
    resetAndLoad()
  },
)

onUnmounted(() => {
  disposed = true
  contextSeq += 1
  closeStream()
})
</script>

<template>
  <section class="task-log-panel" data-testid="task-log-panel">
    <div class="log-toolbar">
      <div class="stage-capsules" role="group" aria-label="Stage filter">
        <button
          type="button"
          :aria-pressed="activeFilter === ''"
          aria-label="All"
          @click="selectStage('')"
        >All</button>
        <button
          v-for="stage in availableStages"
          :key="stage.id"
          type="button"
          :aria-pressed="activeFilter === stage.id"
          :aria-label="stage.label"
          @click="selectStage(stage.id)"
        >{{ stage.label }}</button>
      </div>
      <label class="keyword-filter">
        <span>Search</span>
        <input
          v-model="keyword"
          type="search"
          name="logSearch"
          aria-label="Search logs"
          placeholder="Filter logs"
        />
      </label>
    </div>

    <p v-if="errorMessage !== ''" class="log-error" role="alert">{{ errorMessage }}</p>
    <p v-if="showTruncated" class="truncation-notice" role="status">
      Older logs were truncated; showing the latest retained events.
    </p>

    <ol class="log-entries">
      <li v-for="(entry, index) in filteredEntries" :key="`${entry.event.event_id ?? ''}-${index}`" class="log-entry">
        <span v-if="entry.stageId !== ''" class="log-stage">[{{ stageLabel(entry.stageId) }}]</span>
        <span class="log-type">{{ entry.event.type }}</span>
        <span class="log-payload">{{ entry.formattedPayload }}</span>
      </li>
    </ol>
  </section>
</template>

<style scoped>
.task-log-panel {
  display: grid;
  gap: 0.6rem;
}

.log-toolbar {
  display: grid;
  gap: 0.5rem;
}

.stage-capsules {
  display: flex;
  flex-wrap: wrap;
  gap: 0.35rem;
}

.stage-capsules button {
  cursor: pointer;
  border: 1px solid var(--border);
  border-radius: 999px;
  padding: 0.15rem 0.55rem;
  background-color: var(--button-bg);
  color: var(--button-fg);
}

.stage-capsules button[aria-pressed='true'] {
  border-color: var(--accent);
  color: var(--accent);
  font-weight: 600;
}

.keyword-filter {
  display: flex;
  align-items: center;
  gap: 0.4rem;
  font-size: 0.85rem;
}

.keyword-filter input {
  flex: 1;
  min-width: 0;
  padding: 0.3rem 0.5rem;
  border: 1px solid var(--input-border);
  border-radius: 6px;
  background-color: var(--input-bg);
  color: var(--input-fg);
}

.log-error,
.truncation-notice {
  margin: 0;
  padding: 0.45rem 0.6rem;
  border: 1px solid var(--accent);
  border-radius: 6px;
  font-size: 0.82rem;
}

.log-entries {
  display: grid;
  gap: 0.2rem;
  margin: 0;
  padding: 0;
  list-style: none;
  max-height: 26rem;
  overflow: auto;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 0.78rem;
}

.log-entry {
  display: flex;
  gap: 0.4rem;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}

.log-stage,
.log-type {
  color: var(--accent);
  flex: none;
}
</style>
