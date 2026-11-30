<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue'
import {
  clearApiToken,
  connectWS,
  getApiToken,
  listDecisions,
  setApiToken,
  type WSConnectionHandle
} from './api/client'
import { currentRoute, navigateTo } from './router'
import DecisionsView from './views/DecisionsView.vue'
import RunDetailView from './views/RunDetailView.vue'
import RunsView from './views/RunsView.vue'
import SettingsView from './views/SettingsView.vue'

const tokenInput = ref(getApiToken())
const tokenSaved = ref(Boolean(getApiToken()))
const showTokenDialog = ref(false)
const pendingDecisionCount = ref(0)

let wsHandle: WSConnectionHandle | null = null
// Only the newest pending-count request may publish its result, so a slow
// response can never resurrect an obsolete badge count.
let countGeneration = 0

async function loadPendingDecisionCount() {
  const startedAt = ++countGeneration
  try {
    const cards = await listDecisions({ status: 'PENDING' })
    if (startedAt !== countGeneration) return
    pendingDecisionCount.value = cards.length
  } catch {
    if (startedAt !== countGeneration) return
    pendingDecisionCount.value = 0
  }
}

function startDecisionFeed() {
  wsHandle?.close()
  wsHandle = connectWS(undefined, {
    onEvent: (ev) => {
      if (ev.topic === 'sofa.run.events') {
        void loadPendingDecisionCount()
      }
    }
  })
}

// Credentials changed: invalidate in-flight counts bound to the old token,
// reset the badge and reconnect the event feed with the current credentials.
function refreshDecisionFeed() {
  countGeneration += 1
  pendingDecisionCount.value = 0
  startDecisionFeed()
  void loadPendingDecisionCount()
}

onMounted(() => {
  void loadPendingDecisionCount()
  startDecisionFeed()
})

onUnmounted(() => {
  countGeneration += 1
  wsHandle?.close()
  wsHandle = null
})

function saveToken() {
  setApiToken(tokenInput.value)
  tokenSaved.value = Boolean(getApiToken())
  showTokenDialog.value = false
  refreshDecisionFeed()
}

function removeToken() {
  clearApiToken()
  tokenInput.value = ''
  tokenSaved.value = false
  showTokenDialog.value = false
  refreshDecisionFeed()
}
</script>

<template>
  <div class="shell">
    <header class="topbar">
      <div class="row">
        <strong class="brand mono">sofa</strong>
        <nav class="row">
          <button
            type="button"
            :class="{ primary: currentRoute.name === 'runs' || currentRoute.name === 'run-detail' }"
            @click="navigateTo('/runs')"
          >
            Runs
          </button>
          <button
            type="button"
            :class="{ primary: currentRoute.name === 'decisions' }"
            @click="navigateTo('/decisions')"
          >
            Decisions
            <span
              v-if="pendingDecisionCount > 0"
              class="badge pending-decisions-badge"
              data-testid="pending-decisions-badge"
              >{{ pendingDecisionCount }}</span
            >
          </button>
          <button
            type="button"
            :class="{ primary: currentRoute.name === 'settings' }"
            @click="navigateTo('/settings')"
          >
            Settings
          </button>
        </nav>
      </div>

      <div class="row">
        <span class="badge">{{ tokenSaved ? 'Bearer Token (sessionStorage)' : 'Dev / No Token' }}</span>
        <button type="button" @click="showTokenDialog = !showTokenDialog">
          {{ showTokenDialog ? 'Close Auth' : 'API Token' }}
        </button>
      </div>
    </header>

    <div v-if="showTokenDialog" class="card token-dialog">
      <div class="row" style="justify-content: space-between">
        <div>
          <strong>Session Bearer Token (<code>SOFA_API_TOKEN</code>)</strong>
          <div class="muted">Stored strictly in <code>window.sessionStorage</code> for this browser tab.</div>
        </div>
        <form class="row" @submit.prevent="saveToken">
          <input
            v-model="tokenInput"
            type="password"
            placeholder="Enter SOFA_API_TOKEN"
            autocomplete="off"
          />
          <button type="submit" class="primary">Save Token</button>
          <button type="button" class="danger" @click="removeToken">Clear</button>
        </form>
      </div>
    </div>

    <main class="content">
      <RunDetailView
        v-if="currentRoute.name === 'run-detail' && currentRoute.runId"
        :run-id="currentRoute.runId"
        @back="navigateTo('/runs')"
        @deleted="navigateTo('/runs')"
      />
      <DecisionsView v-else-if="currentRoute.name === 'decisions'" />
      <SettingsView v-else-if="currentRoute.name === 'settings'" />
      <RunsView v-else />
    </main>
  </div>
</template>

<style scoped>
.shell {
  min-height: 100vh;
  display: flex;
  flex-direction: column;
}

.topbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 1rem;
  flex-wrap: wrap;
  padding: 0.75rem 1.25rem;
  background: var(--bg-1);
  border-bottom: 1px solid var(--border);
}

.brand {
  font-size: 1.15rem;
  color: var(--accent);
  margin-right: 0.5rem;
}

.token-dialog {
  margin: 1rem 1.25rem 0;
  border-color: var(--accent);
}

.pending-decisions-badge {
  margin-left: 0.35rem;
  background: #dc2626;
  color: #ffffff;
}

.content {
  padding: 1.25rem;
  max-width: 1280px;
  width: 100%;
  margin: 0 auto;
}
</style>
