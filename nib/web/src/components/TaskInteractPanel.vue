<script setup lang="ts">
import { computed, onUnmounted, reactive, ref, watch } from 'vue'
import { ApiError } from '../api/client'
import { streamInteractTask } from '../api/sse'
import type { InteractEvent, InteractTaskRequest } from '../api/types'

const MAX_INTERACT_TURNS = 50
const MAX_EVENTS_PER_TURN = 500

type TurnStatus = 'running' | 'completed' | 'failed' | 'aborted' | 'interrupted'

interface InteractTurn {
  key: string
  method: string
  channel?: string
  events: InteractEvent[]
  status: TurnStatus
}

const props = defineProps<{
  taskId: string
  generation?: number
  status: string
  enabled: boolean
  authVersion: number
}>()

const method = ref('ask')
const channel = ref('')
const payloadMode = ref<'text' | 'raw'>('text')
const payloadText = ref('')
const turns = ref<InteractTurn[]>([])
const streaming = ref(false)
const errorMessage = ref('')
const validationError = ref('')

let abortController: AbortController | null = null
let currentTurn: InteractTurn | null = null
let contextGeneration = 0
let turnCounter = 0
let disposed = false

const sendDisabled = computed(() => props.status !== 'RUNNING' || streaming.value)

function isAbortError(error: unknown): boolean {
  if (error instanceof DOMException && error.name === 'AbortError') return true
  if (error instanceof Error && error.name === 'AbortError') return true
  return false
}

function formatError(error: unknown): string {
  if (error instanceof ApiError) return `HTTP ${error.status} ${error.code}: ${error.message}`
  if (error instanceof Error && error.message !== '') return error.message
  return 'Interact request could not be completed'
}

function safeJson(value: unknown): string {
  if (value === null || value === undefined) return ''
  if (typeof value === 'string') return value
  try {
    const encoded = JSON.stringify(value, (_key, item: unknown) => {
      if (typeof item === 'bigint') return item.toString()
      return item
    })
    return typeof encoded === 'string' ? encoded : String(value)
  } catch {
    try {
      return String(value)
    } catch {
      return ''
    }
  }
}

function formatPayloadText(payload: unknown): string {
  if (typeof payload === 'string') return payload
  if (payload !== null && typeof payload === 'object' && !Array.isArray(payload)) {
    const record = payload as Record<string, unknown>
    if (typeof record.message === 'string') return record.message
    if (typeof record.text === 'string') return record.text
  }
  return safeJson(payload)
}

function interactEventText(event: InteractEvent): string {
  if (event === null || typeof event !== 'object') return ''
  if (event.event_type === 'failed' || event.error_code !== undefined || event.error_message !== undefined) {
    const code = typeof event.error_code === 'string' && event.error_code !== '' ? event.error_code : 'INTERACT_ERROR'
    const message = typeof event.error_message === 'string' ? event.error_message : ''
    const payload = event.payload === undefined || event.payload === null ? '' : ` (${formatPayloadText(event.payload)})`
    return message === '' ? `${code}${payload}` : `${code}: ${message}${payload}`
  }
  if (event.payload === undefined || event.payload === null) return ''
  return formatPayloadText(event.payload)
}

function applyEvent(turn: InteractTurn, event: InteractEvent): void {
  if (turn.events.length >= MAX_EVENTS_PER_TURN) turn.events.shift()
  turn.events.push(event)
  if (event.event_type === 'failed' && event.terminal === true) {
    turn.status = 'failed'
  } else if (event.event_type === 'completed' && event.terminal === true && turn.status === 'running') {
    turn.status = 'completed'
  }
}

async function handleSend(): Promise<void> {
  if (streaming.value || props.status !== 'RUNNING') return
  validationError.value = ''
  errorMessage.value = ''
  const trimmedMethod = method.value.trim()
  if (trimmedMethod === '') {
    validationError.value = 'Method is required'
    return
  }
  let payload: unknown
  if (payloadMode.value === 'raw') {
    const raw = payloadText.value.trim()
    if (raw !== '') {
      try {
        payload = JSON.parse(raw) as unknown
      } catch {
        validationError.value = 'Invalid JSON payload: unable to parse'
        return
      }
    }
  } else {
    const text = payloadText.value.trim()
    if (text !== '') payload = { prompt: text }
  }
  const trimmedChannel = channel.value.trim()
  const request: InteractTaskRequest = { method: trimmedMethod }
  if (props.generation !== undefined) request.generation = props.generation
  if (trimmedChannel !== '') request.channel = trimmedChannel
  if (payload !== undefined) request.payload = payload

  const generation = contextGeneration
  const controller = new AbortController()
  abortController = controller
  streaming.value = true
  const turn = reactive<InteractTurn>({
    key: `turn-${++turnCounter}`,
    method: trimmedMethod,
    channel: trimmedChannel !== '' ? trimmedChannel : undefined,
    events: [],
    status: 'running',
  })
  currentTurn = turn
  turns.value.push(turn)
  if (turns.value.length > MAX_INTERACT_TURNS) {
    turns.value.splice(0, turns.value.length - MAX_INTERACT_TURNS)
  }
  let sawFrame = false
  try {
    await streamInteractTask(props.taskId, request, {
      onEvent: (event) => {
        if (disposed || generation !== contextGeneration) return
        if (event === null || typeof event !== 'object') return
        sawFrame = true
        applyEvent(turn, event)
      },
    }, controller.signal)
    if (disposed || generation !== contextGeneration) return
    if (turn.status === 'running') {
      turn.status = sawFrame ? 'interrupted' : 'completed'
    }
  } catch (error) {
    if (disposed || generation !== contextGeneration) return
    if (isAbortError(error)) {
      if (turn.status === 'running') turn.status = 'aborted'
      return
    }
    if (turn.status === 'running') turn.status = 'failed'
    errorMessage.value = formatError(error)
  } finally {
    if (!disposed && generation === contextGeneration && abortController === controller) {
      abortController = null
      streaming.value = false
      if (currentTurn === turn) currentTurn = null
    }
  }
}

function handleAbort(): void {
  if (currentTurn !== null && currentTurn.status === 'running') {
    currentTurn.status = 'aborted'
  }
  abortController?.abort()
}

function resetConversation(): void {
  contextGeneration += 1
  const controller = abortController
  abortController = null
  controller?.abort()
  currentTurn = null
  streaming.value = false
  turns.value = []
  errorMessage.value = ''
  validationError.value = ''
}

watch(
  () => [props.taskId, props.authVersion] as const,
  (next, previous) => {
    if (disposed) return
    if (next[0] === previous[0] && next[1] === previous[1]) return
    resetConversation()
  },
)

watch(
  () => props.enabled,
  (enabled) => {
    if (!enabled && !disposed) resetConversation()
  },
)

onUnmounted(() => {
  disposed = true
  contextGeneration += 1
  const controller = abortController
  abortController = null
  controller?.abort()
  currentTurn = null
  streaming.value = false
})
</script>

<template>
  <section v-if="enabled" class="task-interact-panel" data-testid="task-interact-panel">
    <p v-if="status !== 'RUNNING'" class="interact-status-hint" role="status">
      Task status is {{ status }} — Interact is available only while RUNNING.
    </p>

    <div class="interact-form">
      <label>
        <span>Method</span>
        <input v-model="method" type="text" name="method" aria-label="Method" :disabled="streaming" />
      </label>
      <label>
        <span>Channel</span>
        <input v-model="channel" type="text" name="channel" aria-label="Channel" :disabled="streaming" />
      </label>
      <label>
        <span>Payload mode</span>
        <select v-model="payloadMode" name="payloadMode" aria-label="Payload mode" :disabled="streaming">
          <option value="text">Text</option>
          <option value="raw">Raw JSON</option>
        </select>
      </label>
      <label class="payload-field">
        <span>Payload</span>
        <textarea v-model="payloadText" name="payload" aria-label="Payload" rows="3" :disabled="streaming" />
      </label>
      <div class="interact-actions">
        <button type="button" aria-label="Send" :disabled="sendDisabled" @click="handleSend">Send</button>
        <button v-if="streaming" type="button" aria-label="Abort" @click="handleAbort">Abort</button>
      </div>
    </div>

    <p v-if="validationError !== ''" class="interact-error">{{ validationError }}</p>
    <p v-if="errorMessage !== ''" class="interact-error">{{ errorMessage }}</p>

    <div class="interact-turns">
      <article v-for="turn in turns" :key="turn.key" class="interact-turn">
        <header class="turn-header">
          <span class="turn-method">{{ turn.method }}</span>
          <span v-if="turn.channel" class="turn-channel">{{ turn.channel }}</span>
          <span v-if="turn.status === 'aborted'" class="turn-aborted">Aborted</span>
          <span v-else-if="turn.status === 'completed'" class="turn-completed">Completed</span>
          <span v-else-if="turn.status === 'interrupted'" class="turn-interrupted">Interrupted before terminal event</span>
        </header>
        <ol class="turn-events">
          <li v-for="(event, index) in turn.events" :key="`${turn.key}-${index}`" class="turn-event">
            <span v-if="interactEventText(event) !== ''" class="event-payload">{{ interactEventText(event) }}</span>
          </li>
        </ol>
      </article>
    </div>
  </section>
</template>

<style scoped>
.task-interact-panel {
  display: grid;
  gap: 0.6rem;
}

.interact-status-hint {
  margin: 0;
  padding: 0.45rem 0.6rem;
  border: 1px solid var(--border);
  border-radius: 6px;
  font-size: 0.82rem;
}

.interact-form {
  display: grid;
  gap: 0.45rem;
}

.interact-form label {
  display: grid;
  gap: 0.2rem;
  font-size: 0.8rem;
}

.interact-form input,
.interact-form select,
.interact-form textarea {
  padding: 0.3rem 0.45rem;
  border: 1px solid var(--input-border);
  border-radius: 6px;
  background-color: var(--input-bg);
  color: var(--input-fg);
  font: inherit;
}

.interact-actions {
  display: flex;
  gap: 0.4rem;
}

.interact-actions button {
  cursor: pointer;
  border: 1px solid var(--border);
  border-radius: 6px;
  padding: 0.3rem 0.65rem;
  background-color: var(--button-bg);
  color: var(--button-fg);
}

.interact-actions button:disabled {
  cursor: not-allowed;
  opacity: 0.55;
}

.interact-error {
  margin: 0;
  padding: 0.45rem 0.6rem;
  border: 1px solid var(--accent);
  border-radius: 6px;
  font-size: 0.82rem;
}

.interact-turns {
  display: grid;
  gap: 0.5rem;
}

.interact-turn {
  display: grid;
  gap: 0.25rem;
  padding: 0.45rem;
  border: 1px solid var(--border);
  border-radius: 6px;
  background-color: var(--surface);
}

.turn-header {
  display: flex;
  flex-wrap: wrap;
  gap: 0.4rem;
  font-size: 0.78rem;
}

.turn-method,
.turn-channel {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}

.turn-aborted,
.turn-completed {
  color: var(--accent);
  font-weight: 600;
}

.turn-interrupted {
  color: var(--accent);
  font-weight: 600;
}

.turn-events {
  display: grid;
  gap: 0.2rem;
  margin: 0;
  padding: 0;
  list-style: none;
  max-height: 18rem;
  overflow: auto;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 0.78rem;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}
</style>
