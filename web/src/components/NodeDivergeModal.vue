<script setup lang="ts">
import {
  computed,
  defineAsyncComponent,
  nextTick,
  onBeforeUnmount,
  onMounted,
  ref,
  shallowRef,
  watch
} from 'vue'
import { ApiError, divergeNode, getNodeHCL } from '../api/client'
import type {
  AvailableSymbols,
  DivergeBaseMode,
  DivergeLineage,
  DivergeOverrideMode,
  DivergeRunRequest,
  DivergeRunResponse,
  HclDiagnostic
} from '../api/types'
import { navigateTo } from '../router'
import { normalizeDiagnostic, symbolCompletions, type EditorThemeMode } from '../lib/hclSymbols'

interface HclEditorExposed {
  getValue(): string
  focus(): void
  setDiagnostics(diags: HclDiagnostic[]): void
  reconfigureTheme(mode: EditorThemeMode): void
  insertText(text: string): void
}

const HclCodeEditor = defineAsyncComponent(() => import('./HclCodeEditor.vue'))

const props = withDefaults(
  defineProps<{
    runId: string
    nodeAddr: string
    open: boolean
    namespace?: string
    lineage?: DivergeLineage
  }>(),
  {
    namespace: 'default',
    lineage: undefined
  }
)

const emit = defineEmits<{
  (e: 'created', run: DivergeRunResponse): void
  (e: 'update:open', value: boolean): void
}>()

const NARROW_QUERY = '(max-width: 767px)'

const editorRef = ref<HclEditorExposed | null>(null)
const panelRef = ref<HTMLElement | null>(null)
/** The element that opened the dialog, so dismissing it can hand focus back on the same page. */
let returnFocusTo: HTMLElement | null = null
/** True between opening and the first editor mount, so focus lands in the editor once it exists. */
let initialFocusPending = false
let wasOpen = false

const FOCUSABLE_SELECTOR =
  'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), ' +
  'textarea:not([disabled]), [tabindex]:not([tabindex="-1"])'
const narrow = shallowRef(
  typeof window !== 'undefined' && typeof window.matchMedia === 'function'
    ? window.matchMedia(NARROW_QUERY).matches
    : false
)

const loading = ref(false)
const submitting = ref(false)
const editorUnavailable = ref(false)
const loadError = ref('')
const originalHcl = ref('')
const draftHcl = ref('')
const hasWorkHead = ref(false)
const symbols = ref<AvailableSymbols>()
const baseMode = ref<DivergeBaseMode>('base')
const overrideMode = ref<DivergeOverrideMode>('replace')
const submitError = ref('')
/** A 422 may arrive before the lazy editor mounts; hold the diagnostics until it can show them. */
const pendingDiagnostics = shallowRef<HclDiagnostic[]>([])
/** Set when a 422 described a revision that is no longer on screen, so it cannot be underlined. */
const diagnosticsStale = ref(false)

/** Bumped whenever the modal target changes, so an older in-flight load can never write state. */
let loadToken = 0
/** Bumped whenever a launch starts or the target changes, fencing every post-await side effect. */
let submitToken = 0
/** Aborts the in-flight HCL load when the target changes, the modal closes, or it unmounts. */
let loadAbort: AbortController | undefined

const isDirty = computed(() => draftHcl.value !== originalHcl.value)
const symbolsAvailable = computed(() => symbolCompletions(symbols.value).length > 0)
const canLaunch = computed(() => !loading.value && !submitting.value && !loadError.value)
const lineageText = computed(() => {
  const lineage = props.lineage
  if (!lineage) return ''
  const base = `diverged from ${lineage.diverged_from_node}`
  return lineage.base_mode ? `${base} (${lineage.base_mode})` : base
})

function resetState(): void {
  originalHcl.value = ''
  draftHcl.value = ''
  hasWorkHead.value = false
  symbols.value = undefined
  baseMode.value = 'base'
  overrideMode.value = 'replace'
  submitError.value = ''
  editorUnavailable.value = false
  loadError.value = ''
  pendingDiagnostics.value = []
  diagnosticsStale.value = false
  submitting.value = false
}

/**
 * Load the node's HCL projection. A 404 means the server-side diverge slice is not available yet,
 * so the modal degrades to a no-override launch instead of blocking; any other failure is surfaced
 * and keeps the launch disabled.
 */
async function loadNodeHcl(): Promise<void> {
  const token = ++loadToken
  submitToken += 1
  loadAbort?.abort()
  const controller = new AbortController()
  loadAbort = controller
  resetState()
  loading.value = true
  try {
    const data = await getNodeHCL(props.runId, props.nodeAddr, controller.signal)
    if (token !== loadToken) return
    const hcl = data.hcl ?? ''
    originalHcl.value = hcl
    draftHcl.value = hcl
    hasWorkHead.value = Boolean(data.has_work_head)
    symbols.value = data.available_symbols
  } catch (error) {
    if (token !== loadToken) return
    if (error instanceof ApiError && error.status === 404) {
      editorUnavailable.value = true
      return
    }
    loadError.value =
      error instanceof ApiError
        ? `HTTP ${error.status}: ${error.message}`
        : error instanceof Error
          ? error.message
          : String(error)
  } finally {
    if (token === loadToken) loading.value = false
  }
}

function close(): void {
  loadAbort?.abort()
  loadAbort = undefined
  emit('update:open', false)
}

function closeFromUi(): void {
  if (submitting.value) return
  close()
}

/**
 * Wheel gestures over the editor and the symbol scrollers belong to those elements: the event must
 * not reach `DagCanvas`, where a wheel means "zoom the graph", but their own scrolling must survive.
 */
function onWheel(event: WheelEvent): void {
  const target = event.target as Element | null
  event.stopPropagation()
  if (target?.closest?.('.hcl-code-editor, .symbol-panel, .symbol-strip')) return
  event.preventDefault()
}

function panelFocusables(): HTMLElement[] {
  const panel = panelRef.value
  if (!panel) return []
  return [...panel.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR)].filter(
    (element) => !element.hasAttribute('hidden') && element.getAttribute('aria-hidden') !== 'true'
  )
}

/**
 * The dialog is teleported to `<body>`, so without an explicit cycle Tab would walk back into the
 * DAG and node panel controls the overlay is covering.
 */
function trapTab(event: KeyboardEvent): void {
  const items = panelFocusables()
  if (!items.length) {
    event.preventDefault()
    panelRef.value?.focus()
    return
  }
  const first = items[0]
  const last = items[items.length - 1]
  const index = items.indexOf(document.activeElement as HTMLElement)
  if (event.shiftKey) {
    if (index <= 0) {
      event.preventDefault()
      last.focus()
    }
    return
  }
  // A missing index means focus sits on the dialog shell (or inside CodeMirror's content DOM),
  // which is not a cycle member: start the cycle at the first control.
  if (index === -1 || index === items.length - 1) {
    event.preventDefault()
    first.focus()
  }
}

function onKeydown(event: KeyboardEvent): void {
  // Keyboard input belongs to the modal. Without this the teleported overlay lets ordinary keys
  // and a CodeMirror-consumed Escape reach the DAG canvas behind it.
  event.stopPropagation()
  if (event.key === 'Tab') {
    trapTab(event)
    return
  }
  if (event.key !== 'Escape' || submitting.value) return
  // CodeMirror marks the Escape that dismisses its autocomplete popup as handled; closing here would
  // throw away the operator's unsaved HCL, so only an unhandled Escape closes the modal.
  if (event.defaultPrevented) return
  close()
}

const SYMBOL_TESTID_PREFIX = 'diverge-symbol-'

function focusedSymbolLabel(): string | null {
  const active = document.activeElement
  if (!(active instanceof HTMLElement)) return null
  const testId = active.getAttribute('data-testid')
  return testId?.startsWith(SYMBOL_TESTID_PREFIX)
    ? testId.slice(SYMBOL_TESTID_PREFIX.length)
    : null
}

/**
 * The symbol surface is chosen by `v-if`, so a breakpoint flip unmounts the focused capsule and
 * focus falls back to `<body>` — outside the teleported overlay, where neither the Escape handling
 * nor the Tab trap can reach the dialog.
 */
function ensureFocusContained(symbolLabel: string | null): void {
  const panel = panelRef.value
  if (!panel) return
  const active = document.activeElement
  if (active instanceof HTMLElement && panel.contains(active)) return
  const replacement = symbolLabel
    ? [...panel.querySelectorAll<HTMLElement>(`[data-testid^="${SYMBOL_TESTID_PREFIX}"]`)].find(
        (element) =>
          element.getAttribute('data-testid') === `${SYMBOL_TESTID_PREFIX}${symbolLabel}`
      )
    : undefined
  if (replacement && !replacement.hasAttribute('disabled')) {
    replacement.focus()
    if (document.activeElement === replacement) return
  }
  panel.focus()
}

watch(narrow, () => {
  const symbolLabel = focusedSymbolLabel()
  void nextTick().then(() => ensureFocusContained(symbolLabel))
})

function captureReturnFocus(): void {
  const active = document.activeElement
  returnFocusTo =
    active instanceof HTMLElement && active !== document.body && !panelRef.value?.contains(active)
      ? active
      : null
}

function restoreReturnFocus(): void {
  const target = returnFocusTo
  returnFocusTo = null
  if (!target?.isConnected) return
  target.focus()
}

function readEditorHcl(): string | undefined {
  if (editorUnavailable.value) return undefined
  return editorRef.value?.getValue() ?? (draftHcl.value || undefined)
}

function applyPendingDiagnostics(): void {
  editorRef.value?.setDiagnostics(pendingDiagnostics.value)
}

/**
 * `ApiError.payload` is `unknown`, so a 422 body must be validated before CodeMirror sees it. Only a
 * real array of well-formed diagnostics can be underlined; anything else keeps the HTTP banner.
 */
function diagnosticsFromPayload(payload: unknown): HclDiagnostic[] {
  if (typeof payload !== 'object' || payload === null) return []
  const { diagnostics } = payload as { diagnostics?: unknown }
  if (!Array.isArray(diagnostics)) return []
  // `payload` is `unknown`, so each entry is normalised at this boundary: coordinates are either a
  // validated 1-based integer or omitted, and an entry that cannot be placed is dropped alone.
  return diagnostics
    .map((candidate) => normalizeDiagnostic(candidate))
    .filter((diag): diag is HclDiagnostic => diag !== null)
}

/**
 * A 422 describes the coordinates of the revision that was posted. If the buffer has moved on since
 * then (a programmatic change, a retarget, or a race with the draft lock) mapping those positions
 * would underline unrelated text, so the result is surfaced instead of painted.
 */
function applyValidationDiagnostics(
  submitted: string | undefined,
  diags: HclDiagnostic[]
): void {
  const current = editorRef.value?.getValue() ?? draftHcl.value
  if (submitted === undefined || current === submitted) {
    diagnosticsStale.value = false
    pendingDiagnostics.value = diags
    applyPendingDiagnostics()
    return
  }
  diagnosticsStale.value = true
  pendingDiagnostics.value = []
  editorRef.value?.setDiagnostics([])
}

async function submit(): Promise<void> {
  if (!canLaunch.value) return
  const token = ++submitToken
  const runId = props.runId
  const nodeAddr = props.nodeAddr
  // The exact revision this launch validates; a 422 is only meaningful against it.
  const submitted = readEditorHcl()
  submitting.value = true
  submitError.value = ''
  diagnosticsStale.value = false
  pendingDiagnostics.value = []
  try {
    const body: DivergeRunRequest = {
      namespace: props.namespace,
      base_mode: baseMode.value,
      override_mode: overrideMode.value,
      inline_hcl: submitted
    }
    const created = await divergeNode(runId, nodeAddr, body)
    if (token !== submitToken || !props.open) return
    emit('created', created)
    const target = created.diverged_from_node ?? nodeAddr
    navigateTo(`/runs/${created.run_id}?node=${encodeURIComponent(target)}`)
    close()
  } catch (error) {
    // A response for a modal instance the operator already left must not paint the current one.
    if (token !== submitToken || !props.open) return
    if (error instanceof ApiError) {
      if (error.status === 422) {
        // Set the banner first: it must stay visible even when the body carries no usable
        // diagnostics, and nothing about the inline mapping may swallow the HTTP summary.
        submitError.value = error.message
        applyValidationDiagnostics(submitted, diagnosticsFromPayload(error.payload))
      } else {
        submitError.value = `HTTP ${error.status}: ${error.message}`
      }
    } else {
      submitError.value = error instanceof Error ? error.message : String(error)
    }
  } finally {
    if (token === submitToken) submitting.value = false
  }
}

function insertSymbol(label: string): void {
  // The draft is frozen while a launch is in flight, so no symbol can land after the snapshot.
  if (submitting.value) return
  editorRef.value?.insertText(label)
}

function restoreOriginal(): void {
  if (submitting.value) return
  draftHcl.value = originalHcl.value
  pendingDiagnostics.value = []
  diagnosticsStale.value = false
  editorRef.value?.setDiagnostics([])
}

watch(editorRef, (editor) => {
  if (!editor) return
  if (pendingDiagnostics.value.length) editor.setDiagnostics(pendingDiagnostics.value)
  // The lazy editor resolves after the dialog is already open and focused on the panel shell; hand
  // the caret over only while the shell (or `<body>`) still owns focus. An operator who already
  // reached a real control such as Cancel must keep it.
  if (initialFocusPending) {
    initialFocusPending = false
    const active = document.activeElement
    const shellOrNothing =
      !(active instanceof HTMLElement) || active === document.body || active === panelRef.value
    if (shellOrNothing) editor.focus()
  }
})

watch(
  () => [props.open, props.runId, props.nodeAddr] as const,
  ([open]) => {
    const justOpened = open && !wasOpen
    wasOpen = open
    if (!open) {
      // Invalidate any pending work so a late response cannot touch a closed modal.
      loadToken += 1
      submitToken += 1
      loadAbort?.abort()
      loadAbort = undefined
      submitting.value = false
      initialFocusPending = false
      restoreReturnFocus()
      return
    }
    if (justOpened) {
      captureReturnFocus()
      initialFocusPending = true
      // The dialog must own the keyboard immediately, even before the lazy editor chunk resolves.
      void nextTick().then(() => {
        if (props.open) panelRef.value?.focus()
      })
    }
    void loadNodeHcl()
  },
  { immediate: true }
)

let mediaQueryList: MediaQueryList | undefined
const syncNarrow = (event: MediaQueryListEvent): void => {
  narrow.value = event.matches
}

onMounted(() => {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return
  mediaQueryList = window.matchMedia(NARROW_QUERY)
  narrow.value = mediaQueryList.matches
  mediaQueryList.addEventListener?.('change', syncNarrow)
})

onBeforeUnmount(() => {
  mediaQueryList?.removeEventListener?.('change', syncNarrow)
  mediaQueryList = undefined
  // Leaving Run Detail unmounts an open modal without changing `open`, so fence here too: every
  // post-await continuation in `loadNodeHcl()`/`submit()` is discarded and no emit or navigation
  // from a superseded instance can reach the operator's current page.
  loadToken += 1
  submitToken += 1
  loadAbort?.abort()
  loadAbort = undefined
  submitting.value = false
  const wasShowing = wasOpen
  wasOpen = false
  if (wasShowing) restoreReturnFocus()
})
</script>

<template>
  <Teleport to="body">
    <div
      v-if="open"
      class="diverge-overlay"
      :class="{ 'is-narrow': narrow }"
      data-testid="node-diverge-modal"
      role="dialog"
      aria-modal="true"
      aria-label="Diverge from node"
      @wheel="onWheel"
      @keydown="onKeydown"
    >
      <div
        ref="panelRef"
        class="diverge-panel"
        :class="{ 'is-narrow': narrow }"
        data-testid="diverge-panel"
        tabindex="-1"
      >
        <header class="diverge-header">
          <div class="diverge-heading">
            <h2>Diverge from node</h2>
            <p class="diverge-subtitle">
              <code>{{ nodeAddr }}</code>
            </p>
          </div>
          <span
            v-if="lineageText"
            class="lineage-badge"
            data-testid="lineage-badge"
            :title="lineageText"
          >
            {{ lineageText }}
          </span>
          <button
            type="button"
            class="diverge-close"
            data-testid="diverge-close"
            aria-label="Close"
            :disabled="submitting"
            @click="closeFromUi"
          >
            ×
          </button>
        </header>

        <div class="diverge-modes">
          <fieldset class="mode-group">
            <legend>Base</legend>
            <label class="mode-option">
              <input
                v-model="baseMode"
                type="radio"
                value="base"
                data-testid="diverge-base-mode-base"
              />
              <span>base</span>
            </label>
            <label class="mode-option">
              <input
                v-model="baseMode"
                type="radio"
                value="work_head"
                data-testid="diverge-base-mode-work-head"
                :disabled="!hasWorkHead"
              />
              <span>work_head</span>
            </label>
            <span v-if="!hasWorkHead" class="mode-hint" data-testid="diverge-work-head-reason">
              no work-head commit for this node yet
            </span>
          </fieldset>

          <fieldset class="mode-group">
            <legend>Override</legend>
            <label class="mode-option">
              <input
                v-model="overrideMode"
                type="radio"
                value="merge"
                data-testid="diverge-override-mode-merge"
              />
              <span>merge</span>
            </label>
            <label class="mode-option">
              <input
                v-model="overrideMode"
                type="radio"
                value="replace"
                data-testid="diverge-override-mode-replace"
              />
              <span>replace</span>
            </label>
          </fieldset>
        </div>

        <div class="diverge-main">
          <div class="diverge-editor-column">
            <div
              v-if="narrow && symbolsAvailable && !loadError"
              class="symbol-strip"
              data-testid="diverge-symbol-strip"
            >
              <span class="symbol-strip-label">symbols</span>
              <button
                v-for="symbol in symbolCompletions(symbols)"
                :key="symbol.label"
                type="button"
                class="symbol-capsule"
                :data-testid="`diverge-symbol-${symbol.label}`"
                :disabled="submitting"
                @click="insertSymbol(symbol.label)"
              >
                {{ symbol.label }}
              </button>
            </div>

            <p v-if="loading" class="diverge-loading" data-testid="diverge-loading">Loading HCL…</p>

            <div v-else-if="loadError" class="diverge-load-error" data-testid="diverge-load-error">
              <strong>Node HCL could not be loaded.</strong>
              {{ loadError }}
            </div>

            <div
              v-else-if="editorUnavailable"
              class="diverge-fallback"
              data-testid="diverge-fallback"
            >
              <strong>Editor unavailable.</strong>
              The server has no HCL projection for this node yet. You can still diverge by replacing
              the node HCL later, or use <code>sofa diverge</code> with an override file.
            </div>

            <template v-else>
              <div class="editor-shell" data-testid="diverge-editor">
                <HclCodeEditor
                  ref="editorRef"
                  :model-value="draftHcl"
                  :symbols="symbols"
                  :readonly="submitting"
                  :aria-label="`HCL for node ${nodeAddr}`"
                  @update:model-value="draftHcl = $event"
                />
              </div>
              <div class="editor-actions">
                <button
                  type="button"
                  class="btn"
                  data-testid="diverge-restore"
                  :disabled="!isDirty || submitting"
                  @click="restoreOriginal"
                >
                  Restore original block
                </button>
              </div>
            </template>
          </div>

          <aside
            v-if="!narrow && symbolsAvailable && !loadError"
            class="symbol-panel"
            data-testid="diverge-symbol-panel"
            aria-label="Available symbols"
          >
            <span class="symbol-strip-label">symbols</span>
            <button
              v-for="symbol in symbolCompletions(symbols)"
              :key="symbol.label"
              type="button"
              class="symbol-capsule"
              :data-testid="`diverge-symbol-${symbol.label}`"
              :disabled="submitting"
              @click="insertSymbol(symbol.label)"
            >
              {{ symbol.label }}
            </button>
          </aside>
        </div>

        <p v-if="diagnosticsStale" class="diverge-notice" data-testid="diverge-diagnostics-stale">
          The block changed since this validation result, so its diagnostics are not shown. Re-run
          the launch to validate the current block.
        </p>

        <p v-if="submitError" class="diverge-error" data-testid="diverge-error">
          {{ submitError }}
        </p>

        <footer class="diverge-footer">
          <button
            type="button"
            class="btn"
            data-testid="diverge-cancel-footer"
            :disabled="submitting"
            @click="closeFromUi"
          >
            Cancel
          </button>
          <button
            type="button"
            class="btn btn-primary"
            data-testid="diverge-submit"
            :disabled="!canLaunch"
            @click="submit"
          >
            {{ submitting ? 'Diverging…' : 'Diverge run' }}
          </button>
        </footer>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.diverge-overlay {
  position: fixed;
  inset: 0;
  z-index: 60;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 16px;
  background: color-mix(in srgb, var(--bg-0) 72%, transparent);
  backdrop-filter: blur(2px);
  overscroll-behavior: contain;
}

.diverge-panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
  width: min(1080px, 100%);
  max-height: min(86vh, 100%);
  padding: 16px;
  border: 1px solid var(--border);
  border-radius: 12px;
  background: var(--bg-1);
  color: var(--text-0);
  box-shadow: 0 24px 60px rgb(0 0 0 / 45%);
}

.diverge-header {
  display: flex;
  align-items: center;
  gap: 12px;
}

.diverge-heading {
  flex: 1;
  min-width: 0;
}

.diverge-heading h2 {
  margin: 0;
  font-size: 1rem;
}

.diverge-subtitle {
  margin: 2px 0 0;
  color: var(--text-2);
  font-size: 0.8rem;
}

.lineage-badge {
  padding: 2px 8px;
  border: 1px solid var(--purple);
  border-radius: 999px;
  color: var(--purple);
  font-size: 0.72rem;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.diverge-close {
  border: none;
  background: transparent;
  color: var(--text-2);
  font-size: 1.25rem;
  line-height: 1;
  cursor: pointer;
}

.diverge-close:disabled {
  opacity: 0.45;
  cursor: not-allowed;
}

.diverge-modes {
  display: flex;
  flex-wrap: wrap;
  gap: 16px;
}

.mode-group {
  display: flex;
  align-items: center;
  gap: 10px;
  margin: 0;
  padding: 0;
  border: none;
}

.mode-group legend {
  padding: 0;
  color: var(--text-2);
  font-size: 0.72rem;
  text-transform: uppercase;
  letter-spacing: 0.06em;
}

.mode-option {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  font-size: 0.82rem;
  cursor: pointer;
}

.mode-hint {
  color: var(--text-2);
  font-size: 0.72rem;
  font-style: italic;
}

.diverge-main {
  display: flex;
  flex: 1;
  gap: 12px;
  min-height: 0;
}

.diverge-editor-column {
  display: flex;
  flex: 1;
  flex-direction: column;
  gap: 8px;
  min-width: 0;
  min-height: 0;
}

.editor-actions {
  display: flex;
  justify-content: flex-end;
}

.symbol-panel {
  display: flex;
  flex-direction: column;
  gap: 6px;
  flex: none;
  width: 220px;
  overflow-y: auto;
  padding: 8px;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: var(--bg-2);
}

.symbol-strip {
  display: flex;
  gap: 6px;
  align-items: center;
  overflow-x: auto;
  padding-bottom: 2px;
}

.symbol-strip-label {
  color: var(--text-2);
  font-size: 0.72rem;
  text-transform: uppercase;
  letter-spacing: 0.06em;
  flex: none;
}

.symbol-capsule {
  flex: none;
  padding: 2px 10px;
  border: 1px solid var(--border);
  border-radius: 999px;
  background: var(--bg-0);
  color: var(--text-1);
  font-family: ui-monospace, monospace;
  font-size: 0.72rem;
  cursor: pointer;
}

.symbol-panel .symbol-capsule {
  text-align: left;
  overflow: hidden;
  text-overflow: ellipsis;
}

.symbol-capsule:hover {
  border-color: var(--accent);
  color: var(--accent);
}

.editor-shell {
  flex: 1;
  min-height: 320px;
  border: 1px solid var(--border);
  border-radius: 8px;
  overflow: hidden;
  background: var(--cm-bg);
}

.diverge-loading,
.diverge-fallback,
.diverge-load-error {
  flex: 1;
  min-height: 200px;
  margin: 0;
  padding: 16px;
  border: 1px dashed var(--border);
  border-radius: 8px;
  color: var(--text-2);
  font-size: 0.85rem;
}

.diverge-load-error {
  border-color: var(--danger);
  color: var(--text-0);
}

.diverge-error {
  margin: 0;
  padding: 8px 12px;
  border: 1px solid var(--danger);
  border-radius: 8px;
  background: color-mix(in srgb, var(--danger) 14%, transparent);
  color: var(--text-0);
  font-size: 0.82rem;
}

.diverge-notice {
  margin: 0;
  padding: 8px 12px;
  border: 1px solid var(--border);
  border-radius: 8px;
  background: var(--bg-2);
  color: var(--text-1);
  font-size: 0.82rem;
}

.diverge-footer {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
}

/* The narrow breakpoint is owned by `matchMedia` in script (single source of truth) and applied
   as a class, so the full-screen contract is observable at runtime rather than only in a media
   query. 079b §3.2: below 768px the modal is the whole viewport. */
.diverge-overlay.is-narrow {
  padding: 0;
  align-items: stretch;
}

.diverge-panel.is-narrow {
  width: 100vw;
  max-width: 100vw;
  height: 100dvh;
  max-height: 100dvh;
  border: none;
  border-radius: 0;
  padding-top: calc(12px + var(--safe-top, 0px));
  padding-bottom: calc(12px + var(--safe-bottom, 0px));
}

.diverge-panel.is-narrow .editor-shell {
  min-height: 0;
}
</style>
