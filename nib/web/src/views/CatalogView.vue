<script setup lang="ts">
import { computed, getCurrentInstance, onBeforeMount, onUnmounted, ref, watch } from 'vue'
import { ApiError, getCatalog, type CatalogFilter } from '../api/client'
import type { ExecutorSchema, StageDefinition, TaskKindSchema } from '../api/types'
import JsonSchemaViewer from '../components/JsonSchemaViewer.vue'
import { currentRoute, replaceQuery } from '../router'

const props = defineProps<{ authVersion?: number }>()

if (import.meta.env.MODE === 'test') {
  const componentInstance = getCurrentInstance()
  onBeforeMount(() => {
    if (componentInstance !== null) {
      Reflect.deleteProperty(componentInstance, 'devtoolsRawSetupState')
      componentInstance.exposed = null
    }
  })
}

const STAGE_COLOR_PATTERN = /^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/
const FALLBACK_STAGE_RGB = 'rgb(148, 163, 184)'
const CAPABILITY_LABELS = [
  ['checkpoint', 'checkpoint'],
  ['pause', 'pause'],
  ['decision', 'decision'],
  ['live_query', 'live query'],
  ['readiness', 'readiness'],
] as const

const routeAtSetup = currentRoute.value
const serviceFilter = ref(routeAtSetup.name === 'catalog' ? (routeAtSetup.service ?? '').trim() : '')
const executorFilter = ref(routeAtSetup.name === 'catalog' ? (routeAtSetup.executor ?? '').trim() : '')
const searchQuery = ref('')
const schemas = ref<ExecutorSchema[]>([])
const errorMessage = ref('')

let fetchSeq = 0
let disposed = false

function taskKindsOf(schema: ExecutorSchema): TaskKindSchema[] {
  return Array.isArray(schema.task_kinds) ? schema.task_kinds : []
}

function stagesOf(kind: TaskKindSchema): StageDefinition[] {
  return Array.isArray(kind.stages) ? kind.stages : []
}

function formatError(error: unknown): string {
  if (error instanceof ApiError) {
    if (error.status === 403) return `Forbidden namespace access: ${error.message}`
    return `${error.code}: ${error.message}`
  }
  if (error instanceof Error && error.message !== '') return error.message
  return 'Request failed'
}

function hexToRgb(color: string | undefined): string {
  if (typeof color !== 'string' || !STAGE_COLOR_PATTERN.test(color)) return FALLBACK_STAGE_RGB
  const digits = color.slice(1)
  const expanded = digits.length === 3
    ? digits.split('').map((char) => char + char).join('')
    : digits
  const red = parseInt(expanded.slice(0, 2), 16)
  const green = parseInt(expanded.slice(2, 4), 16)
  const blue = parseInt(expanded.slice(4, 6), 16)
  return `rgb(${red}, ${green}, ${blue})`
}

function enabledCapabilities(kind: TaskKindSchema): string[] {
  const capabilities = kind.capabilities
  if (capabilities === null || typeof capabilities !== 'object') return []
  return CAPABILITY_LABELS
    .filter(([key]) => capabilities[key] === true)
    .map(([, label]) => label)
}

const filteredSchemas = computed(() => {
  const term = searchQuery.value.trim().toLowerCase()
  if (term === '') return schemas.value
  return schemas.value.filter((schema) => {
    const fields: Array<string | undefined> = [schema.executor, schema.display_name]
    for (const kind of taskKindsOf(schema)) {
      fields.push(kind.kind, kind.display_name, kind.description)
    }
    return fields.some((field) => typeof field === 'string' && field.toLowerCase().includes(term))
  })
})

function catalogFilterFromRoute(): CatalogFilter {
  const route = currentRoute.value
  if (route.name !== 'catalog') return {}
  const filter: CatalogFilter = {}
  const service = (route.service ?? '').trim()
  const executor = (route.executor ?? '').trim()
  if (service !== '') filter.service = service
  if (executor !== '') filter.executor = executor
  return filter
}

async function fetchCatalog(): Promise<void> {
  const seq = ++fetchSeq
  try {
    const response = await getCatalog(catalogFilterFromRoute())
    if (disposed || seq !== fetchSeq) return
    schemas.value = Array.isArray(response?.schemas) ? response.schemas : []
    errorMessage.value = ''
  } catch (error) {
    if (disposed || seq !== fetchSeq) return
    schemas.value = []
    errorMessage.value = formatError(error)
  }
}

function syncRouteToFilters(): void {
  const route = currentRoute.value
  if (route.name !== 'catalog') return
  serviceFilter.value = (route.service ?? '').trim()
  executorFilter.value = (route.executor ?? '').trim()
}

function updateRouteFromFilters(): void {
  const route = currentRoute.value
  if (route.name !== 'catalog') return
  const currentService = (route.service ?? '').trim()
  const currentExecutor = (route.executor ?? '').trim()
  const service = serviceFilter.value.trim()
  const executor = executorFilter.value.trim()
  serviceFilter.value = service
  executorFilter.value = executor
  if (service === currentService && executor === currentExecutor) return
  replaceQuery({
    service: service === '' ? undefined : service,
    executor: executor === '' ? undefined : executor,
  })
}

function onServiceInput(event: Event): void {
  serviceFilter.value = (event.target as HTMLInputElement).value
  updateRouteFromFilters()
}

function onExecutorInput(event: Event): void {
  executorFilter.value = (event.target as HTMLInputElement).value
  updateRouteFromFilters()
}

function resetFilters(): void {
  searchQuery.value = ''
  serviceFilter.value = ''
  executorFilter.value = ''
  const route = currentRoute.value
  const hasRouteFilter = route.name === 'catalog' && (route.service !== undefined || route.executor !== undefined)
  if (hasRouteFilter) {
    replaceQuery({ service: undefined, executor: undefined })
  } else {
    void fetchCatalog()
  }
}

function retry(): void {
  void fetchCatalog()
}

watch(
  () => currentRoute.value,
  () => {
    if (disposed || currentRoute.value.name !== 'catalog') return
    syncRouteToFilters()
    void fetchCatalog()
  },
  { immediate: true, flush: 'sync' },
)

watch(
  () => props.authVersion,
  () => {
    if (disposed) return
    schemas.value = []
    errorMessage.value = ''
    void fetchCatalog()
  },
  { flush: 'sync' },
)

onUnmounted(() => {
  disposed = true
  fetchSeq += 1
})
</script>

<template>
  <section class="catalog-view" data-testid="catalog-view">
    <header class="view-header">
      <h1>Catalog</h1>
    </header>

    <div class="catalog-filters" aria-label="Catalog filters">
      <label>
        <span>Service</span>
        <input
          :value="serviceFilter"
          data-testid="catalog-service"
          type="text"
          placeholder="Any service"
          @input="onServiceInput"
          @change="onServiceInput"
        />
      </label>
      <label>
        <span>Executor</span>
        <input
          :value="executorFilter"
          data-testid="catalog-executor"
          type="text"
          placeholder="Any executor"
          @input="onExecutorInput"
          @change="onExecutorInput"
        />
      </label>
      <label>
        <span>Search</span>
        <input v-model="searchQuery" data-testid="catalog-search" type="text" placeholder="Filter loaded schemas" />
      </label>
    </div>

    <div v-if="errorMessage !== ''" class="error-banner" role="alert">
      <span>{{ errorMessage }}</span>
      <button type="button" @click="resetFilters">Reset</button>
      <button type="button" @click="retry">Retry</button>
    </div>
    <div v-else-if="filteredSchemas.length === 0" class="empty-state" data-testid="catalog-empty">No schemas found.</div>
    <div v-else class="catalog-list">
      <article
        v-for="schema in filteredSchemas"
        :key="`${schema.service}/${schema.executor}`"
        class="catalog-card"
        data-testid="catalog-card"
      >
        <header class="catalog-card-header">
          <h2>{{ schema.display_name || schema.executor }}</h2>
          <span class="badge" data-testid="catalog-service">{{ schema.service }}</span>
          <span v-if="schema.service === 'nib'" class="badge builtin-badge" data-testid="catalog-builtin">Built-in</span>
          <code data-testid="catalog-executor">{{ schema.executor }}</code>
          <span v-if="schema.version" class="badge" data-testid="catalog-version">{{ schema.version }}</span>
          <time v-if="schema.updated_at" :datetime="schema.updated_at">{{ schema.updated_at }}</time>
        </header>

        <div
          v-for="kind in taskKindsOf(schema)"
          :key="kind.kind"
          class="task-kind"
          data-testid="catalog-task-kind"
        >
          <div class="task-kind-header">
            <span v-if="typeof kind.icon === 'string' && kind.icon !== ''" class="task-icon">{{ kind.icon }}</span>
            <span class="task-kind-name">{{ kind.display_name || kind.kind }}</span>
            <code data-testid="catalog-kind-id">{{ kind.kind }}</code>
          </div>
          <p v-if="kind.description" class="task-description">{{ kind.description }}</p>

          <div v-if="stagesOf(kind).length > 0" class="task-stages">
            <span
              v-for="stage in stagesOf(kind)"
              :key="stage.id"
              class="stage-badge"
              data-testid="catalog-stage"
            >
              <span
                class="stage-dot"
                data-testid="catalog-stage-dot"
                :style="{ backgroundColor: hexToRgb(stage.color) }"
              />
              {{ stage.label }}
            </span>
          </div>

          <div class="capabilities" data-testid="catalog-capabilities">
            <span v-for="capability in enabledCapabilities(kind)" :key="capability" class="badge">
              {{ capability }}
            </span>
          </div>

          <details class="payload-schema">
            <summary>Payload schema</summary>
            <JsonSchemaViewer :schema="kind.payload_schema" />
          </details>
        </div>
      </article>
    </div>
  </section>
</template>

<style scoped>
.catalog-view {
  display: grid;
  gap: 1rem;
}

.view-header h1 {
  margin: 0;
}

.catalog-filters,
.catalog-card-header,
.task-kind-header,
.task-stages,
.capabilities,
.error-banner {
  display: flex;
  flex-wrap: wrap;
  gap: 0.6rem;
  align-items: center;
}

.catalog-filters label {
  display: grid;
  gap: 0.2rem;
  font-size: 0.85rem;
}

.catalog-filters input {
  padding: 0.35rem 0.5rem;
  border: 1px solid var(--input-border);
  border-radius: 6px;
  background-color: var(--input-bg);
  color: var(--input-fg);
}

.catalog-list {
  display: grid;
  gap: 0.9rem;
}

.catalog-card {
  display: grid;
  gap: 0.75rem;
  padding: 0.9rem;
  border: 1px solid var(--border);
  border-radius: 8px;
  background-color: var(--surface);
}

.catalog-card-header h2 {
  margin: 0;
}

.task-kind {
  display: grid;
  gap: 0.45rem;
  padding: 0.65rem;
  border: 1px solid var(--border);
  border-radius: 6px;
}

.task-kind-name {
  font-weight: 600;
}

.task-icon {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}

.badge,
.stage-badge {
  display: inline-flex;
  align-items: center;
  gap: 0.3rem;
  padding: 0.05rem 0.4rem;
  border: 1px solid var(--border);
  border-radius: 999px;
  font-size: 0.8rem;
}

.builtin-badge {
  border-color: var(--accent);
  color: var(--accent);
}

.stage-dot {
  width: 0.55rem;
  height: 0.55rem;
  border-radius: 50%;
  display: inline-block;
}

.payload-schema summary {
  cursor: pointer;
}

.error-banner {
  padding: 0.75rem;
  border: 1px solid var(--accent);
  border-radius: 8px;
  background-color: var(--surface);
}

.empty-state {
  padding: 0.75rem;
  border: 1px solid var(--border);
  border-radius: 8px;
  background-color: var(--surface);
}

button {
  cursor: pointer;
  border: 1px solid var(--border);
  border-radius: 6px;
  padding: 0.35rem 0.7rem;
  background-color: var(--button-bg);
  color: var(--button-fg);
}
</style>
