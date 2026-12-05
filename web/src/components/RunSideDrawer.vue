<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue'
import { forkRun, getRunVars, upsertVars } from '../api/client'
import { navigateTo } from '../router'
import type {
  ForkRunPayload,
  PersistScope,
  RunOutputView,
  RunVariableItemView,
  RunVariablesResponse,
  VariableUIKind,
  VarScope,
  VarUpsertEntry
} from '../api/types'

interface Props {
  runId: string
  namespace?: string
  outputs?: RunOutputView[]
  revealSensitive?: boolean
  narrow?: boolean
  initialTab?: 'outputs' | 'vars'
  initialExpanded?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  namespace: '',
  outputs: () => [],
  revealSensitive: false,
  narrow: false,
  initialTab: 'outputs',
  initialExpanded: true
})

const emit = defineEmits<{
  (e: 'toggle-sensitive'): void
}>()

interface VarEditState {
  name: string
  kind: VariableUIKind
  typeExpr: string
  description: string
  sensitive: boolean
  isSet: boolean
  isCustom: boolean
  sourceScope: string
  /** Draft text; `input[type=number]` may hand back a number, hence the union. */
  raw: string | number
  boolValue: boolean
  error: string
  editing: boolean
  draft: string
  revealDraft: boolean
}

interface CustomVarState {
  id: number
  name: string
  kind: 'string' | 'number' | 'bool'
  /** `input[type=number]` may hand back a number, so never assume a string draft. */
  raw: string | number
  boolValue: boolean
  sensitive: boolean
  /** Secret entry is its own state machine; `draft` never coexists with a value in `raw`. */
  editing: boolean
  draft: string
  revealDraft: boolean
  error: string
}

const UI_KINDS: readonly VariableUIKind[] = ['string', 'number', 'bool', 'complex']
const SECRET_DOTS = '••••••••••••'

const expanded = ref(props.initialTab === 'vars' ? true : props.initialExpanded)
const activeTab = ref<'outputs' | 'vars'>(props.initialTab)
const loading = ref(false)
const errorBanner = ref('')
const items = ref<RunVariableItemView[]>([])
const editStates = reactive<Record<string, VarEditState>>({})
const customs = ref<CustomVarState[]>([])
const filterText = ref('')
const sensitiveOnly = ref(false)
const persistScope = ref<PersistScope>('none')
const showPreview = ref(false)
const saving = ref(false)
const forking = ref(false)
const varsLoaded = ref(false)
let loadedRunId = ''
let nextCustomId = 1

/**
 * Per-run response cache. The first paint must not touch the vars endpoint; a cached entry also
 * keeps tab ping-pong free of duplicate requests until a save/fork invalidates it.
 */
const varsCache = new Map<string, RunVariablesResponse>()

const outputs = computed(() => props.outputs)

const filteredItems = computed(() => {
  const keyword = filterText.value.trim().toLowerCase()
  return items.value.filter((item) => {
    const state = editStates[item.name]
    if (sensitiveOnly.value && !(state?.sensitive ?? item.sensitive)) return false
    if (!keyword) return true
    return (
      item.name.toLowerCase().includes(keyword) ||
      (item.description ?? '').toLowerCase().includes(keyword)
    )
  })
})

function normalizedKind(kind: string): VariableUIKind {
  return UI_KINDS.includes(kind as VariableUIKind) ? (kind as VariableUIKind) : 'complex'
}

function valueToDraft(value: unknown): string {
  if (value === undefined || value === null) return ''
  if (typeof value === 'string') return value
  return JSON.stringify(value, null, 2)
}

function makeState(item: RunVariableItemView): VarEditState {
  const sensitive = Boolean(item.sensitive)
  return {
    name: item.name,
    kind: normalizedKind(item.kind),
    typeExpr: item.type_expr || '',
    description: item.description || '',
    sensitive,
    isSet: Boolean(item.is_set),
    isCustom: Boolean(item.is_custom),
    sourceScope: item.source_scope || '',
    raw: sensitive ? '' : valueToDraft(item.value),
    boolValue: !sensitive && item.value === true,
    error: '',
    editing: sensitive ? !item.is_set : false,
    draft: '',
    revealDraft: false
  }
}

function clearStates() {
  for (const name of Object.keys(editStates)) {
    delete editStates[name]
  }
}

function applyResponse(response: RunVariablesResponse) {
  items.value = response.vars ?? []
  clearStates()
  for (const item of items.value) {
    editStates[item.name] = makeState(item)
  }
  varsLoaded.value = true
}

function resetForRun(runId: string) {
  loadedRunId = runId
  items.value = []
  clearStates()
  customs.value = []
  errorBanner.value = ''
  showPreview.value = false
  filterText.value = ''
  sensitiveOnly.value = false
  varsLoaded.value = false
}

async function ensureVarsLoaded() {
  if (!props.runId || props.runId !== loadedRunId) return
  const cached = varsCache.get(props.runId)
  if (cached) {
    applyResponse(cached)
    return
  }
  if (varsLoaded.value) return
  loading.value = true
  errorBanner.value = ''
  try {
    const response = await getRunVars(props.runId)
    varsCache.set(props.runId, response)
    if (props.runId !== loadedRunId) return
    applyResponse(response)
  } catch (err) {
    errorBanner.value = errorMessage(err)
  } finally {
    loading.value = false
  }
}

function invalidateAndReload() {
  varsCache.delete(props.runId)
  varsLoaded.value = false
  return ensureVarsLoaded()
}

function selectTab(tab: 'outputs' | 'vars') {
  activeTab.value = tab
}

function toggleExpanded() {
  expanded.value = !expanded.value
}

function errorMessage(err: unknown): string {
  if (err instanceof Error) return err.message
  return String(err)
}

function toggleBool(name: string) {
  const state = editStates[name]
  if (state) state.boolValue = !state.boolValue
}

function editSecret(name: string) {
  const state = editStates[name]
  if (!state) return
  state.editing = true
  state.draft = ''
  state.revealDraft = false
}

function toggleReveal(name: string) {
  const state = editStates[name]
  if (state) state.revealDraft = !state.revealDraft
}

function cancelSecret(name: string) {
  const state = editStates[name]
  if (!state) return
  state.editing = false
  state.draft = ''
  state.revealDraft = false
}

function burnSecrets() {
  for (const name of Object.keys(editStates)) {
    const state = editStates[name]
    if (!state.sensitive) continue
    state.draft = ''
    state.revealDraft = false
    state.editing = false
  }
  for (const custom of customs.value) {
    custom.draft = ''
    custom.revealDraft = false
    custom.editing = false
  }
}

function addCustom() {
  customs.value = [
    ...customs.value,
    {
      id: nextCustomId++,
      name: '',
      kind: 'string',
      raw: '',
      boolValue: false,
      sensitive: false,
      editing: false,
      draft: '',
      revealDraft: false,
      error: ''
    }
  ]
}

function removeCustom(id: number) {
  customs.value = customs.value.filter((c) => c.id !== id)
}

/** A custom row only bears a secret for string/number kinds; a bool has no draft worth masking. */
function isSecretCustom(custom: CustomVarState): boolean {
  return custom.sensitive && custom.kind !== 'bool'
}

function customRawText(custom: CustomVarState): string {
  return custom.raw === null || custom.raw === undefined ? '' : String(custom.raw)
}

function findCustom(id: number): CustomVarState | undefined {
  return customs.value.find((c) => c.id === id)
}

/**
 * Flipping the sensitivity flag moves the value between the plaintext draft and the secret draft so
 * the secret never lingers in a field the template renders in clear text.
 */
function onCustomSensitiveChange(custom: CustomVarState) {
  custom.error = ''
  if (isSecretCustom(custom)) {
    custom.editing = true
    custom.revealDraft = false
    const carried = customRawText(custom)
    if (carried !== '') {
      custom.draft = carried
      custom.raw = ''
    }
    return
  }
  custom.editing = false
  custom.draft = ''
  custom.revealDraft = false
}

function editCustomSecret(id: number) {
  const custom = findCustom(id)
  if (!custom) return
  custom.editing = true
  custom.draft = ''
  custom.revealDraft = false
}

function toggleCustomReveal(id: number) {
  const custom = findCustom(id)
  if (custom) custom.revealDraft = !custom.revealDraft
}

function cancelCustomSecret(id: number) {
  const custom = findCustom(id)
  if (!custom) return
  custom.editing = false
  custom.draft = ''
  custom.revealDraft = false
}

/** `v-model` on `input[type=number]` hands back a number, so never assume a string draft. */
function rawText(state: VarEditState): string {
  return state.raw === null || state.raw === undefined ? '' : String(state.raw)
}

function valueFor(state: VarEditState): unknown {
  if (state.kind === 'bool') return state.boolValue
  const raw = rawText(state)
  if (state.kind === 'number') {
    return raw.trim() === '' ? 0 : Number(raw)
  }
  if (state.kind === 'complex') {
    if (raw.trim() === '') return null
    try {
      return JSON.parse(raw)
    } catch {
      return null
    }
  }
  return raw
}

function validateState(state: VarEditState): boolean {
  state.error = ''
  if (state.sensitive) return true
  const raw = rawText(state)
  if (state.kind === 'number' && raw.trim() !== '') {
    if (!Number.isFinite(Number(raw))) {
      state.error = '必须为有限数字'
      return false
    }
  }
  if (state.kind === 'complex' && raw.trim() !== '') {
    try {
      JSON.parse(raw)
    } catch (err) {
      state.error = `JSON 解析失败：${(err as Error).message}`
      return false
    }
  }
  return true
}

function validateCustom(custom: CustomVarState): boolean {
  custom.error = ''
  if (custom.name.trim() === '') {
    custom.error = '变量名不能为空'
    return false
  }
  const raw = isSecretCustom(custom) ? custom.draft : customRawText(custom)
  if (custom.kind === 'number' && raw.trim() !== '' && !Number.isFinite(Number(raw))) {
    custom.error = '必须为有限数字'
    return false
  }
  return true
}

function validateAll(): boolean {
  let valid = true
  for (const item of items.value) {
    const state = editStates[item.name]
    if (state && !validateState(state)) valid = false
  }
  for (const custom of customs.value) {
    if (!validateCustom(custom)) valid = false
  }
  if (!valid) {
    errorBanner.value = '请修正变量输入后再提交'
  } else {
    errorBanner.value = ''
  }
  return valid
}

function customValue(custom: CustomVarState): unknown {
  if (custom.kind === 'bool') return custom.boolValue
  const raw = isSecretCustom(custom) ? custom.draft : customRawText(custom)
  if (custom.kind === 'number') {
    return raw.trim() === '' ? 0 : Number(raw)
  }
  return raw
}

/** Empty secret drafts are omitted so an untouched write-only row is never posted as `""`. */
function customEntry(custom: CustomVarState): VarUpsertEntry | null {
  const name = custom.name.trim()
  if (!name) return null
  if (isSecretCustom(custom)) {
    if (custom.draft.trim() === '') return null
    return { name, value: customValue(custom), sensitive: true }
  }
  return { name, value: customValue(custom), sensitive: false }
}

function buildEntries(): VarUpsertEntry[] | null {
  if (!validateAll()) return null
  const entries: VarUpsertEntry[] = []
  for (const item of items.value) {
    const state = editStates[item.name]
    if (!state) continue
    if (state.sensitive) {
      // A locked or untouched secret is never re-submitted as an empty string.
      if (state.editing && state.draft !== '') {
        entries.push({ name: state.name, value: state.draft, sensitive: true })
      }
      continue
    }
    entries.push({ name: state.name, value: valueFor(state), sensitive: false })
  }
  for (const custom of customs.value) {
    const entry = customEntry(custom)
    if (entry) entries.push(entry)
  }
  return entries
}

function buildForkVars(): Record<string, unknown> {
  const vars: Record<string, unknown> = {}
  for (const item of items.value) {
    const state = editStates[item.name]
    if (!state) continue
    if (state.sensitive) {
      if (state.editing && state.draft !== '') {
        vars[state.name] = state.draft
      }
      continue
    }
    vars[state.name] = valueFor(state)
  }
  return vars
}

function buildCustomEntries(): VarUpsertEntry[] {
  const entries: VarUpsertEntry[] = []
  for (const custom of customs.value) {
    const entry = customEntry(custom)
    if (entry) entries.push(entry)
  }
  return entries
}

function upsertScope(): VarScope {
  if (persistScope.value === 'namespace') return 'namespace'
  if (persistScope.value === 'global') return 'global'
  return 'run'
}

async function saveVars() {
  if (saving.value) return
  const entries = buildEntries()
  if (!entries) return
  saving.value = true
  try {
    await upsertVars(upsertScope(), entries, {
      namespace: props.namespace,
      runId: props.runId
    })
    burnSecrets()
    customs.value = []
    showPreview.value = false
    errorBanner.value = ''
    await invalidateAndReload()
  } catch (err) {
    errorBanner.value = errorMessage(err)
  } finally {
    saving.value = false
  }
}

async function submitFork() {
  if (forking.value) return
  if (!validateAll()) return
  forking.value = true
  errorBanner.value = ''
  try {
    const payload: ForkRunPayload = {
      persist_scope: persistScope.value,
      vars: buildForkVars()
    }
    if (props.namespace) payload.namespace = props.namespace
    const newCustom = buildCustomEntries()
    if (newCustom.length) payload.new_custom = newCustom
    const response = await forkRun(props.runId, payload)
    burnSecrets()
    customs.value = []
    showPreview.value = false
    navigateTo('/runs/' + response.run_id)
  } catch (err) {
    errorBanner.value = errorMessage(err)
  } finally {
    forking.value = false
  }
}

function maskedJson(): Record<string, unknown> {
  const masked: Record<string, unknown> = {}
  for (const item of items.value) {
    const state = editStates[item.name]
    if (!state) continue
    masked[state.name] = state.sensitive ? '<sensitive>' : valueFor(state)
  }
  for (const custom of customs.value) {
    const name = custom.name.trim()
    if (!name) continue
    masked[name] = isSecretCustom(custom) ? '<sensitive>' : customValue(custom)
  }
  return masked
}

const maskedPreview = computed(() => JSON.stringify(maskedJson(), null, 2))

watch(
  () => [expanded.value, activeTab.value, props.runId] as const,
  ([open, tab, runId]) => {
    if (runId !== loadedRunId) resetForRun(runId)
    if (open && tab === 'vars') void ensureVarsLoaded()
  },
  { immediate: true }
)

watch(
  () => props.narrow,
  (narrow) => {
    if (narrow) expanded.value = false
  },
  { immediate: true }
)

defineExpose({ toggle: toggleExpanded })
</script>

<template>
  <section
    class="run-side-drawer"
    :class="{ 'is-collapsed': !expanded, 'is-overlay': expanded && narrow }"
    data-testid="run-side-drawer"
  >
    <header class="drawer-head">
      <button
        v-if="narrow && expanded"
        type="button"
        class="ghost drawer-back"
        data-testid="side-drawer-close"
        @click="expanded = false"
      >
        ← 返回画布
      </button>
      <div class="drawer-tabs" role="tablist">
        <button
          type="button"
          role="tab"
          data-testid="drawer-tab-outputs"
          :aria-selected="activeTab === 'outputs'"
          :class="{ active: activeTab === 'outputs' }"
          @click="selectTab('outputs')"
        >
          Run Outputs
        </button>
        <button
          type="button"
          role="tab"
          data-testid="drawer-tab-vars"
          :aria-selected="activeTab === 'vars'"
          :class="{ active: activeTab === 'vars' }"
          @click="selectTab('vars')"
        >
          Input Variables
        </button>
      </div>
      <button
        type="button"
        class="ghost drawer-collapse"
        data-testid="side-drawer-collapse"
        :aria-label="expanded ? 'Collapse drawer' : 'Expand drawer'"
        @click="toggleExpanded"
      >
        {{ expanded ? '›' : '‹' }}
      </button>
    </header>

    <div v-show="expanded" class="drawer-body">
      <section
        v-show="activeTab === 'outputs'"
        class="drawer-panel"
        data-testid="drawer-panel-outputs"
      >
        <div class="row outputs-head">
          <h3 data-testid="run-outputs" style="margin: 0">Run Outputs</h3>
        </div>
        <button type="button" data-testid="toggle-sensitive" @click="emit('toggle-sensitive')">
          {{ revealSensitive ? 'Mask Sensitive' : 'Reveal Sensitive' }}
        </button>
        <div v-if="outputs.length === 0" class="muted">No outputs evaluated yet.</div>
        <table v-else class="outputs-table">
          <thead>
            <tr>
              <th>Name</th>
              <th>Value</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="out in outputs" :key="out.name">
              <td class="mono">
                {{ out.name }}
                <span class="badge">{{ out.sensitive ? 'sensitive' : 'plain' }}</span>
              </td>
              <td class="mono">{{ out.unknown ? '(unknown)' : JSON.stringify(out.value) }}</td>
            </tr>
          </tbody>
        </table>
      </section>

      <section v-show="activeTab === 'vars'" class="drawer-panel" data-testid="drawer-panel-vars">
        <p v-if="errorBanner" class="error-banner" data-testid="vars-error-banner">
          {{ errorBanner }}
        </p>
        <p v-if="loading" class="muted">Loading variables…</p>

        <div class="vars-toolbar">
          <input
            v-model="filterText"
            class="vars-filter"
            data-testid="vars-filter"
            placeholder="Filter variables"
          />
          <label class="inline">
            <input v-model="sensitiveOnly" type="checkbox" data-testid="vars-sensitive-only" />
            仅敏感
          </label>
          <label class="inline">
            保存位置
            <select v-model="persistScope" data-testid="vars-scope-select">
              <option value="none">仅本次运行</option>
              <option value="namespace">命名空间</option>
              <option value="global">全局</option>
            </select>
          </label>
          <button type="button" data-testid="add-custom-var" @click="addCustom">+ 新增</button>
        </div>

        <div class="vars-list">
          <div
            v-for="item in filteredItems"
            :key="item.name"
            class="var-row"
            :data-testid="`var-row-${item.name}`"
          >
            <div class="var-meta">
              <strong class="mono">{{ item.name }}</strong>
              <span class="badge">{{ item.kind }}</span>
              <span v-if="item.is_custom" class="badge">自定义</span>
              <span v-if="item.sensitive" class="badge">只写</span>
              <span class="muted">{{ item.source_scope }}</span>
            </div>
            <p v-if="item.description" class="muted var-hint">{{ item.description }}</p>

            <template v-if="editStates[item.name]?.sensitive">
              <div v-if="!editStates[item.name].editing" class="secret-locked">
                <span class="secret-dots" data-testid="masked-secret-placeholder">{{ SECRET_DOTS }}</span>
                <span class="muted">
                  {{ editStates[item.name].isSet ? '已设置 · 只写保护' : '未设置 · 只写保护' }}
                </span>
                <button
                  type="button"
                  :data-testid="`btn-edit-secret-${item.name}`"
                  @click="editSecret(item.name)"
                >
                  重新设置
                </button>
              </div>
              <div v-else class="secret-editor">
                <input
                  v-model="editStates[item.name].draft"
                  :data-testid="`secret-input-${item.name}`"
                  :type="editStates[item.name].revealDraft ? 'text' : 'password'"
                  autocomplete="off"
                />
                <button
                  type="button"
                  class="ghost"
                  :data-testid="`btn-toggle-reveal-${item.name}`"
                  @click="toggleReveal(item.name)"
                >
                  {{ editStates[item.name].revealDraft ? '隐藏' : '显示' }}
                </button>
                <button
                  type="button"
                  class="ghost"
                  :data-testid="`btn-cancel-secret-${item.name}`"
                  @click="cancelSecret(item.name)"
                >
                  取消
                </button>
              </div>
            </template>

            <template v-else>
              <template v-if="editStates[item.name]?.kind === 'bool'">
                <button
                  type="button"
                  class="bool-toggle"
                  :data-testid="`var-toggle-bool-${item.name}`"
                  @click="toggleBool(item.name)"
                >
                  {{ editStates[item.name].boolValue ? 'true' : 'false' }}
                </button>
              </template>
              <input
                v-else-if="editStates[item.name]?.kind === 'number'"
                v-model="editStates[item.name].raw"
                type="number"
                step="any"
                :data-testid="`var-input-number-${item.name}`"
              />
              <textarea
                v-else-if="editStates[item.name]?.kind === 'complex'"
                v-model="editStates[item.name].raw"
                class="mono"
                rows="3"
                :data-testid="`var-input-complex-${item.name}`"
              ></textarea>
              <input
                v-else
                v-model="editStates[item.name].raw"
                type="text"
                :data-testid="`var-input-string-${item.name}`"
              />
              <p
                v-if="editStates[item.name]?.error"
                class="field-error"
                :data-testid="`var-error-${item.name}`"
              >
                {{ editStates[item.name].error }}
              </p>
            </template>
          </div>

          <div v-for="custom in customs" :key="`custom-${custom.id}`" class="var-row custom-row">
            <div class="var-meta">
              <input
                v-model="custom.name"
                class="mono"
                placeholder="变量名"
                :data-testid="`custom-var-name-${custom.id}`"
              />
              <select v-model="custom.kind">
                <option value="string">string</option>
                <option value="number">number</option>
                <option value="bool">bool</option>
              </select>
              <label v-if="custom.kind !== 'bool'" class="inline">
                <input
                  v-model="custom.sensitive"
                  type="checkbox"
                  :data-testid="`custom-var-sensitive-${custom.id}`"
                  @change="onCustomSensitiveChange(custom)"
                />
                敏感
              </label>
              <button type="button" class="ghost" @click="removeCustom(custom.id)">删除</button>
            </div>

            <template v-if="isSecretCustom(custom)">
              <div v-if="!custom.editing" class="secret-locked">
                <span class="secret-dots" :data-testid="`custom-masked-secret-${custom.id}`">{{ SECRET_DOTS }}</span>
                <span class="muted">{{
                  custom.draft !== '' ? '已设置 · 只写保护' : '未设置 · 只写保护'
                }}</span>
                <button
                  type="button"
                  :data-testid="`btn-edit-custom-secret-${custom.id}`"
                  @click="editCustomSecret(custom.id)"
                >
                  设置
                </button>
              </div>
              <div v-else class="secret-editor">
                <input
                  v-model="custom.draft"
                  :data-testid="`custom-secret-input-${custom.id}`"
                  :type="custom.revealDraft ? 'text' : 'password'"
                  autocomplete="off"
                />
                <button
                  type="button"
                  class="ghost"
                  :data-testid="`btn-toggle-custom-reveal-${custom.id}`"
                  @click="toggleCustomReveal(custom.id)"
                >
                  {{ custom.revealDraft ? '隐藏' : '显示' }}
                </button>
                <button
                  type="button"
                  class="ghost"
                  :data-testid="`btn-cancel-custom-secret-${custom.id}`"
                  @click="cancelCustomSecret(custom.id)"
                >
                  取消
                </button>
              </div>
            </template>
            <button
              v-else-if="custom.kind === 'bool'"
              type="button"
              class="bool-toggle"
              :data-testid="`custom-var-toggle-${custom.id}`"
              @click="custom.boolValue = !custom.boolValue"
            >
              {{ custom.boolValue ? 'true' : 'false' }}
            </button>
            <input
              v-else
              v-model="custom.raw"
              :type="custom.kind === 'number' ? 'number' : 'text'"
              :data-testid="`custom-var-value-${custom.id}`"
            />
            <p v-if="custom.error" class="field-error" :data-testid="`custom-var-error-${custom.id}`">
              {{ custom.error }}
            </p>
          </div>
        </div>

        <div class="vars-actions">
          <button type="button" data-testid="preview-vars-json" @click="showPreview = !showPreview">
            预览脱敏 JSON
          </button>
          <button type="button" data-testid="save-vars" :disabled="saving" @click="saveVars">
            {{ saving ? '保存中…' : '保存变量集' }}
          </button>
          <button type="button" class="primary" data-testid="fork-run" :disabled="forking" @click="submitFork">
            {{ forking ? '发起中…' : '保存并用此参数发起新 Run' }}
          </button>
        </div>
        <pre v-if="showPreview" class="mono masked-preview" data-testid="masked-vars-preview">{{
          maskedPreview
        }}</pre>
      </section>
    </div>
  </section>
</template>

<style scoped>
.run-side-drawer {
  flex: 0 0 400px;
  width: 400px;
  min-width: 380px;
  max-width: 420px;
  display: flex;
  flex-direction: column;
  border: 1px solid var(--border);
  border-radius: 10px;
  background: var(--bg-1);
  overflow: hidden;
}

.run-side-drawer.is-collapsed {
  flex: 0 0 2.75rem;
  width: 2.75rem;
  min-width: 2.75rem;
  max-width: 2.75rem;
}

.drawer-head {
  display: flex;
  align-items: center;
  gap: 0.35rem;
  padding: 0.35rem 0.5rem;
  border-bottom: 1px solid var(--border);
}

.drawer-tabs {
  display: flex;
  gap: 0.25rem;
  flex: 1 1 auto;
  min-width: 0;
  overflow: hidden;
}

.drawer-tabs button {
  font-size: 0.78rem;
  padding: 0.25rem 0.5rem;
  white-space: nowrap;
}

.drawer-tabs button.active {
  border-color: var(--accent, #22d3ee);
}

.run-side-drawer.is-collapsed .drawer-tabs,
.run-side-drawer.is-collapsed .drawer-collapse {
  display: none;
}

.run-side-drawer.is-collapsed .drawer-head {
  border-bottom: none;
  height: 100%;
  justify-content: center;
}

.drawer-back {
  background: transparent;
  white-space: nowrap;
}

.drawer-collapse {
  background: transparent;
}

.drawer-body {
  flex: 1 1 auto;
  min-height: 0;
  overflow: auto;
  padding: 0.65rem;
}

.drawer-panel {
  display: flex;
  flex-direction: column;
  gap: 0.6rem;
}

.outputs-head {
  justify-content: space-between;
}

.outputs-table :deep(th),
.outputs-table :deep(td) {
  font-size: 0.8rem;
}

.vars-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0.45rem;
  font-size: 0.78rem;
}

.vars-filter {
  min-width: 8rem;
  flex: 1 1 8rem;
}

.inline {
  display: inline-flex;
  align-items: center;
  gap: 0.3rem;
  white-space: nowrap;
}

.vars-list {
  display: flex;
  flex-direction: column;
  gap: 0.6rem;
}

.var-row {
  display: flex;
  flex-direction: column;
  gap: 0.35rem;
  padding: 0.55rem;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: var(--bg-2);
}

.var-meta {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 0.35rem;
}

.var-hint {
  margin: 0;
  font-size: 0.75rem;
}

.secret-locked,
.secret-editor {
  display: flex;
  align-items: center;
  gap: 0.45rem;
  flex-wrap: wrap;
}

.secret-dots {
  font-family: monospace;
  letter-spacing: 0.08em;
}

.secret-editor input {
  flex: 1 1 10rem;
  min-width: 8rem;
}

.bool-toggle {
  align-self: flex-start;
  font-family: monospace;
}

.field-error {
  margin: 0;
  color: #fca5a5;
  font-size: 0.75rem;
}

.vars-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 0.4rem;
  padding-bottom: calc(0.75rem + env(safe-area-inset-bottom, 0px));
}

.masked-preview {
  margin: 0;
  padding: 0.5rem;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: var(--bg-2);
  font-size: 0.75rem;
  max-height: 12rem;
  overflow: auto;
}

.error-banner {
  margin: 0;
  padding: 0.5rem 0.75rem;
  border: 1px solid var(--danger);
  border-radius: 8px;
  color: #fca5a5;
  font-size: 0.8rem;
}

.run-side-drawer.is-overlay {
  position: fixed;
  inset: 0;
  width: 100vw;
  height: 100dvh;
  max-width: none;
  min-width: 0;
  z-index: 45;
  border-radius: 0;
  border: none;
}

.run-side-drawer.is-overlay .drawer-body {
  padding-bottom: calc(0.75rem + env(safe-area-inset-bottom, 0px));
}

@media (max-width: 767px) {
  .run-side-drawer {
    flex: 0 0 2.75rem;
    width: 2.75rem;
    min-width: 2.75rem;
    max-width: 2.75rem;
  }

  .run-side-drawer.is-overlay {
    width: 100vw;
    max-width: none;
  }
}
</style>
