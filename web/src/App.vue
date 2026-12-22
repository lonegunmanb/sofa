<script setup lang="ts">
import { defineAsyncComponent, onMounted, onUnmounted, ref } from 'vue'
import * as api from './api/client'
import type { WSConnectionHandle } from './api/client'
import { currentRoute, navigateTo } from './router'
import RunsView from './views/RunsView.vue'
import DecisionsView from './views/DecisionsView.vue'
import SettingsView from './views/SettingsView.vue'

// The run workspace (DAG canvas + inline panels + log tables) is by far the heaviest surface, so it
// stays in its own chunk and is only fetched when an operator opens a run: the shell paints and the
// list views stay interactive while that chunk downloads.
const RunDetailView = defineAsyncComponent(() => import('./views/RunDetailView.vue'))
// Fleet observability is an occasional inspection surface (poll-only, no websocket), so it also
// stays out of the shell chunk and is fetched on first navigation to `/workers`.
const WorkersView = defineAsyncComponent(() => import('./views/WorkersView.vue'))
// The three list/form views are deliberately part of the shell chunk. Navigation to them is
// expected to paint within the same tick (009/QC-007 asserts the Decisions surface right after a
// single flush), and a lazily fetched chunk can never resolve that fast.

const RUN_EVENT_TOPICS = ['sofa.run.events']
// A burst of run events (a fan-out of node transitions) refreshes the badge once, not once per frame.
const PENDING_COUNT_COALESCE_MS = 300

const tokenInput = ref(api.getApiToken())
const tokenSaved = ref(Boolean(api.getApiToken()))
const showTokenDialog = ref(false)
const pendingDecisionCount = ref(0)
const isNarrow = ref(false)

let wsHandle: WSConnectionHandle | null = null
let countTimer: ReturnType<typeof setTimeout> | null = null
// Set when a frame arrives inside an open coalesce window: the timer guarantees a trailing
// refresh, so a delete transition inside the window can never be dropped forever.
let countTrailing = false
let narrowQuery: MediaQueryList | null = null
// Only the newest pending-count request may publish its result, so a slow
// response can never resurrect an obsolete badge count.
let countGeneration = 0

async function fetchPendingDecisionCount(): Promise<number> {
  // A truncated test double (or an older client bundle) may not expose the count endpoint at all;
  // reading the property itself can throw on a mocked module namespace, so guard the access.
  let countEndpoint: (() => Promise<number>) | undefined
  try {
    const candidate = (api as unknown as Record<string, unknown>).getPendingDecisionCount
    if (typeof candidate === 'function') {
      countEndpoint = candidate as () => Promise<number>
    }
  } catch {
    countEndpoint = undefined
  }
  if (countEndpoint) {
    return countEndpoint()
  }
  const cards = await api.listDecisions({ status: 'PENDING' })
  return cards.length
}

async function loadPendingDecisionCount() {
  const startedAt = ++countGeneration
  try {
    const count = await fetchPendingDecisionCount()
    if (startedAt !== countGeneration) return
    pendingDecisionCount.value = count
  } catch {
    if (startedAt !== countGeneration) return
    pendingDecisionCount.value = 0
  }
}

/**
 * Trailing-guaranteed coalescer: the first frame refreshes immediately and every frame inside the
 * window folds into a trailing refresh, so a 10-event burst costs two requests at most and the
 * latest transition (for example DELETING -> DELETED) is never dropped.
 */
function schedulePendingDecisionCount() {
  if (countTimer !== null) {
    countTrailing = true
    return
  }
  countTimer = setTimeout(() => {
    countTimer = null
    if (countTrailing) {
      countTrailing = false
      schedulePendingDecisionCount()
    }
  }, PENDING_COUNT_COALESCE_MS)
  void loadPendingDecisionCount()
}

/** A direct UI mutation (delete) refreshes now and preserves an open window's trailing pass. */
function refreshPendingDecisionCountAfterDelete() {
  if (countTimer !== null) {
    countTrailing = true
  }
  void loadPendingDecisionCount()
}

function clearCountTimer() {
  countTrailing = false
  if (countTimer === null) return
  clearTimeout(countTimer)
  countTimer = null
}

function handleRunDeleted() {
  refreshPendingDecisionCountAfterDelete()
}

function handleRunDetailDeleteAccepted() {
  refreshPendingDecisionCountAfterDelete()
}

function handleRunDetailDeleted() {
  navigateTo('/runs')
}

function startDecisionFeed() {
  wsHandle?.close()
  wsHandle = api.connectWS(
    undefined,
    (ev) => {
      if (ev.topic === 'sofa.run.events') {
        schedulePendingDecisionCount()
      }
    },
    { topics: RUN_EVENT_TOPICS }
  )
}

// Credentials changed: invalidate in-flight counts bound to the old token,
// reset the badge and reconnect the event feed with the current credentials.
function refreshDecisionFeed() {
  countGeneration += 1
  clearCountTimer()
  pendingDecisionCount.value = 0
  startDecisionFeed()
  void loadPendingDecisionCount()
}

function syncNarrow() {
  isNarrow.value = Boolean(narrowQuery?.matches)
}

onMounted(() => {
  if (typeof window.matchMedia === 'function') {
    narrowQuery = window.matchMedia('(max-width: 767px)')
    syncNarrow()
    narrowQuery.addEventListener?.('change', syncNarrow)
  }
  void loadPendingDecisionCount()
  startDecisionFeed()
})

onUnmounted(() => {
  countGeneration += 1
  clearCountTimer()
  narrowQuery?.removeEventListener?.('change', syncNarrow)
  narrowQuery = null
  wsHandle?.close()
  wsHandle = null
})

function saveToken() {
  api.setApiToken(tokenInput.value)
  tokenSaved.value = Boolean(api.getApiToken())
  showTokenDialog.value = false
  refreshDecisionFeed()
}

function removeToken() {
  api.clearApiToken()
  tokenInput.value = ''
  tokenSaved.value = false
  showTokenDialog.value = false
  refreshDecisionFeed()
}
</script>

<template>
  <div class="shell">
    <header class="topbar" :class="{ 'is-narrow': isNarrow }">
      <div class="row topbar-nav">
        <strong class="brand mono">sofa</strong>
        <nav class="row nav-links">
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
            :class="{ primary: currentRoute.name === 'workers' }"
            @click="navigateTo('/workers')"
          >
            Workers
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

      <div class="row topbar-auth">
        <span
          class="auth-dot"
          :class="{ 'is-on': tokenSaved }"
          data-testid="auth-status-dot"
          :title="tokenSaved ? 'Session token loaded' : 'No session token'"
        />
        <span v-if="!isNarrow" class="badge">{{
          tokenSaved ? '****** (sessionStorage)' : 'Dev / No Token'
        }}</span>
        <button type="button" @click="showTokenDialog = !showTokenDialog">
          <template v-if="isNarrow">Auth</template>
          <template v-else>{{ showTokenDialog ? 'Close Auth' : 'API Token' }}</template>
        </button>
      </div>
    </header>

    <div v-if="showTokenDialog" class="card token-dialog">
      <div class="row" style="justify-content: space-between">
        <div>
          <strong>Session ****** (<code>SOFA_API_TOKEN</code>)</strong>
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

    <main class="content" :class="{ 'content-fullbleed': currentRoute.name === 'run-detail' }">
      <RunDetailView
        v-if="currentRoute.name === 'run-detail' && currentRoute.runId"
        :run-id="currentRoute.runId"
        @back="navigateTo('/runs')"
        @delete-accepted="handleRunDetailDeleteAccepted"
        @deleted="handleRunDetailDeleted"
      />
      <DecisionsView v-else-if="currentRoute.name === 'decisions'" />
      <WorkersView v-else-if="currentRoute.name === 'workers'" />
      <SettingsView v-else-if="currentRoute.name === 'settings'" />
      <RunsView v-else @deleted="handleRunDeleted" />
    </main>
  </div>
</template>

<style scoped>
.shell {
  height: 100vh;
  height: 100dvh;
  display: flex;
  flex-direction: column;
  min-height: 0;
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

.auth-dot {
  width: 0.55rem;
  height: 0.55rem;
  border-radius: 999px;
  background: var(--text-2);
  box-shadow: 0 0 0 1px var(--border);
}

.auth-dot.is-on {
  background: var(--ok);
  box-shadow: 0 0 6px rgba(34, 197, 94, 0.65);
}

.content {
  padding: 1.25rem;
  max-width: 1280px;
  width: 100%;
  margin: 0 auto;
  flex: 1 1 auto;
  min-height: 0;
  overflow: auto;
}

/* The run workspace owns the whole viewport: no page gutter, no inner scroll trap. */
.content.content-fullbleed {
  max-width: none;
  padding: 0;
  overflow: hidden;
  display: flex;
}

.content.content-fullbleed > * {
  flex: 1 1 auto;
  min-width: 0;
  min-height: 0;
}

/* Mobile shell: one scrollable row of navigation, short auth label, tighter gutters. */
.topbar.is-narrow {
  flex-wrap: nowrap;
  overflow-x: auto;
  gap: 0.5rem;
  padding: 0.75rem;
}

.topbar.is-narrow .topbar-nav,
.topbar.is-narrow .nav-links {
  flex-wrap: nowrap;
  flex: 0 0 auto;
}

.topbar.is-narrow .topbar-auth {
  margin-left: auto;
  flex: 0 0 auto;
}
</style>
