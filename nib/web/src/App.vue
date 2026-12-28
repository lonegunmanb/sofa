<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue'
import * as api from './api/client'
import { currentRoute, navigate, type Route } from './router'

const route = currentRoute
const theme = ref<'light' | 'dark'>('dark')
const tokenBarOpen = ref(false)
const tokenInput = ref('')

let unsubscribeUnauthorized: (() => void) | undefined

function go(target: Route): void {
  navigate(target)
}

function toggleTokenBar(): void {
  tokenBarOpen.value = !tokenBarOpen.value
}

function saveToken(): void {
  api.setApiToken(tokenInput.value)
}

function clearToken(): void {
  api.clearApiToken()
  tokenInput.value = ''
}

function toggleTheme(): void {
  theme.value = theme.value === 'dark' ? 'light' : 'dark'
  document.documentElement.dataset.theme = theme.value
}

onMounted(() => {
  const existing = document.documentElement.dataset.theme
  if (existing === 'light' || existing === 'dark') theme.value = existing
  else document.documentElement.dataset.theme = theme.value
  unsubscribeUnauthorized = api.onUnauthorized(() => {
    tokenBarOpen.value = true
  })
})

onUnmounted(() => {
  unsubscribeUnauthorized?.()
  unsubscribeUnauthorized = undefined
})
</script>

<template>
  <div class="app-shell">
    <nav class="top-nav" aria-label="Primary navigation">
      <span class="brand">nib</span>
      <div class="nav-links">
        <button
          type="button"
          :class="{ active: route.name === 'runs' || route.name === 'run-detail' }"
          @click="go({ name: 'runs' })"
        >
          Runs
        </button>
        <button type="button" :class="{ active: route.name === 'catalog' }" @click="go({ name: 'catalog' })">
          Catalog
        </button>
        <button type="button" :class="{ active: route.name === 'workers' }" @click="go({ name: 'workers' })">
          Workers
        </button>
      </div>
      <div class="nav-actions">
        <button type="button" aria-label="Toggle light or dark theme" @click="toggleTheme">
          {{ theme === 'dark' ? 'Light' : 'Dark' }}
        </button>
        <button type="button" @click="toggleTokenBar">Token</button>
      </div>
    </nav>

    <section v-if="tokenBarOpen" class="auth-bar" aria-label="Bearer token">
      <label for="nib-api-token">API token</label>
      <input id="nib-api-token" v-model="tokenInput" type="password" autocomplete="off" />
      <button type="button" @click="saveToken">Save token</button>
      <button type="button" @click="clearToken">Clear token</button>
    </section>

    <main class="route-shell">
      <section v-if="route.name === 'runs'" data-testid="runs-view" class="placeholder">
        <h1>Runs</h1>
        <p>Run list view shell.</p>
      </section>
      <section v-else-if="route.name === 'run-detail'" data-testid="run-detail-view" class="placeholder">
        <h1>Run {{ route.runId }}</h1>
        <p v-if="route.taskId !== undefined">Selected task: {{ route.taskId }}</p>
      </section>
      <section v-else-if="route.name === 'catalog'" data-testid="catalog-view" class="placeholder">
        <h1>Catalog</h1>
        <p>Executor catalog view shell.</p>
      </section>
      <section v-else-if="route.name === 'workers'" data-testid="workers-view" class="placeholder">
        <h1>Workers</h1>
        <p>Worker pool view shell.</p>
      </section>
    </main>
  </div>
</template>

<style scoped>
.app-shell {
  min-height: 100vh;
}

.top-nav {
  display: flex;
  align-items: center;
  gap: 1rem;
  padding: 0.75rem 1.25rem;
  border-bottom: 1px solid var(--border);
  background-color: var(--surface);
  color: var(--foreground);
}

.brand {
  font-weight: 700;
  letter-spacing: 0.04em;
}

.nav-links,
.nav-actions {
  display: flex;
  align-items: center;
  gap: 0.5rem;
}

.nav-actions {
  margin-left: auto;
}

button {
  cursor: pointer;
  border: 1px solid var(--border);
  border-radius: 6px;
  padding: 0.35rem 0.7rem;
  background-color: var(--button-bg);
  color: var(--button-fg);
}

button:hover {
  background-color: var(--button-hover-bg);
}

button.active {
  border-color: var(--accent);
  color: var(--accent);
}

.auth-bar {
  display: flex;
  align-items: center;
  gap: 0.5rem;
  padding: 0.6rem 1.25rem;
  border-bottom: 1px solid var(--border);
  background-color: var(--surface);
  color: var(--foreground);
}

.auth-bar label {
  color: var(--foreground);
}

.auth-bar input {
  min-width: 16rem;
  padding: 0.35rem 0.5rem;
  border: 1px solid var(--input-border);
  border-radius: 6px;
  background-color: var(--input-bg);
  color: var(--input-fg);
}

.route-shell {
  padding: 1.5rem 1.25rem;
}

.placeholder h1 {
  margin-top: 0;
}
</style>
