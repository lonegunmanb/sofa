<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue'
import {
  connectWS,
  listDecisions,
  respondDecision,
  type WSConnectionHandle
} from '../api/client'
import type { DecisionCard, DecisionCardStatus, RespondDecisionPayload } from '../api/types'
import DecisionCardItem from '../components/DecisionCardItem.vue'

const RUN_EVENT_TOPICS = ['sofa.run.events']
// A fan-out of node transitions must not fan out into one card query per frame.
const REFRESH_DEBOUNCE_MS = 300

const cards = ref<DecisionCard[]>([])
const statusFilter = ref<DecisionCardStatus | ''>('PENDING')
const loading = ref(false)
const submitting = ref(false)
const errorMessage = ref('')

let wsHandle: WSConnectionHandle | null = null
let refreshTimer: ReturnType<typeof setTimeout> | null = null

function clearRefreshTimer() {
  if (refreshTimer === null) return
  clearTimeout(refreshTimer)
  refreshTimer = null
}

async function loadDecisions() {
  clearRefreshTimer()
  loading.value = true
  errorMessage.value = ''
  try {
    const loaded = await listDecisions({ status: statusFilter.value })
    cards.value = Array.isArray(loaded) ? loaded : []
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Failed to load decisions'
  } finally {
    loading.value = false
  }
}

function scheduleLoadDecisions() {
  if (refreshTimer !== null) return
  refreshTimer = setTimeout(() => {
    refreshTimer = null
    void loadDecisions()
  }, REFRESH_DEBOUNCE_MS)
}

async function handleRespond(cardId: string, payload: RespondDecisionPayload) {
  submitting.value = true
  errorMessage.value = ''
  try {
    await respondDecision(cardId, payload)
    await loadDecisions()
  } catch (err) {
    errorMessage.value = err instanceof Error ? err.message : 'Failed to submit decision'
  } finally {
    submitting.value = false
  }
}

onMounted(() => {
  void loadDecisions()
  wsHandle = connectWS(
    undefined,
    (ev) => {
      if (ev.topic === 'sofa.run.events') {
        scheduleLoadDecisions()
      }
    },
    { topics: RUN_EVENT_TOPICS }
  )
})

onUnmounted(() => {
  clearRefreshTimer()
  wsHandle?.close()
  wsHandle = null
})
</script>

<template>
  <section class="decisions-view">
    <div class="card row" style="justify-content: space-between">
      <div class="row">
        <h2 style="margin: 0">Human Decisions &amp; Trap Cards</h2>
        <select v-model="statusFilter" @change="loadDecisions">
          <option value="PENDING">PENDING</option>
          <option value="ANSWERED">ANSWERED</option>
          <option value="INVALIDATED">INVALIDATED</option>
          <option value="">All</option>
        </select>
      </div>
      <button type="button" @click="loadDecisions" :disabled="loading">Refresh</button>
    </div>

    <p v-if="errorMessage" class="card error-banner">{{ errorMessage }}</p>

    <div v-if="cards.length === 0 && !loading" class="card muted">
      No matching decision cards.
    </div>

    <DecisionCardItem
      v-for="card in cards"
      :key="card.card_id"
      :card="card"
      :submitting="submitting"
      @respond="handleRespond"
    />
  </section>
</template>

<style scoped>
.decisions-view {
  display: flex;
  flex-direction: column;
  gap: 1rem;
}

.error-banner {
  border-color: var(--danger);
  color: #fca5a5;
}
</style>
