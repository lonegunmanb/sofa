<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { basicSetup, EditorView } from 'codemirror'
import { Compartment, EditorState } from '@codemirror/state'
import {
  autocompletion,
  closeCompletion,
  type CompletionContext,
  type CompletionResult
} from '@codemirror/autocomplete'
import { setDiagnostics as cmSetDiagnostics } from '@codemirror/lint'
import { hcl } from 'codemirror-lang-hcl'
import type { AvailableSymbols, HclDiagnostic } from '../api/types'
import { buildEditorTheme, type EditorThemeMode } from '../lib/hclEditorTheme'
import { symbolCompletions, toCmDiagnostics } from '../lib/hclSymbols'

const props = withDefaults(
  defineProps<{
    modelValue: string
    symbols?: AvailableSymbols
    theme?: EditorThemeMode
    readonly?: boolean
    ariaLabel?: string
  }>(),
  {
    symbols: undefined,
    theme: undefined,
    readonly: false,
    ariaLabel: 'HCL editor'
  }
)

const emit = defineEmits<{
  (e: 'update:modelValue', value: string): void
  (e: 'theme-change', mode: EditorThemeMode): void
}>()

const HCL_BLOCK_KEYWORDS = [
  'variable',
  'locals',
  'sandbox',
  'harness',
  'model_provider',
  'go_tool',
  'mcp',
  'worker',
  'agent',
  'gatekeeper'
]

const host = ref<HTMLDivElement | null>(null)
const view = shallowRef<EditorView>()

/** Root `data-theme`, tracked only while no explicit mode takes precedence. */
const rootMode = shallowRef<EditorThemeMode>(readDocumentTheme())
/** Set by an imperative `reconfigureTheme()` call; a `theme` prop still wins over it. */
const imperativeMode = shallowRef<EditorThemeMode | null>(null)
const resolvedMode = computed<EditorThemeMode>(
  () => props.theme ?? imperativeMode.value ?? rootMode.value
)
const appliedMode = shallowRef<EditorThemeMode>(resolvedMode.value)

const themeCompartment = new Compartment()
const editableCompartment = new Compartment()
let observer: MutationObserver | undefined
let syncingExternalValue = false

function readDocumentTheme(): EditorThemeMode {
  if (typeof document === 'undefined') return 'dark'
  return document.documentElement.dataset.theme === 'light' ? 'light' : 'dark'
}

function symbolSource(context: CompletionContext): CompletionResult | null {
  // Defence in depth for the draft lock: `@codemirror/autocomplete` gates typing/keys on
  // `state.readOnly` but its tooltip pointer handler calls `applyCompletion` directly.
  if (context.state.readOnly) return null
  const word = context.matchBefore(/[\w.]*/)
  if (!word) return null
  if (word.from === word.to && !context.explicit) return null
  const options = [
    ...HCL_BLOCK_KEYWORDS.map((label) => ({ label, type: 'keyword', detail: 'block' })),
    ...symbolCompletions(props.symbols).map((c) => ({
      label: c.label,
      type: c.type,
      detail: c.detail
    }))
  ]
  return { from: word.from, options }
}

/**
 * `@codemirror/autocomplete`'s tooltip registers its own `mousedown` listener that calls
 * `applyCompletion` directly, bypassing the `state.readOnly` checks used by typing and the keymap.
 * Closing the completion state on lock dismisses the popup, but for one render beat the tooltip DOM
 * can still be present — and clicking it then reads a null `open` field. This capture-phase guard
 * runs before that listener and swallows the gesture while the draft is frozen.
 */
function onTooltipMouseDown(event: MouseEvent): void {
  if (!view.value?.state.readOnly) return
  const target = event.target as HTMLElement | null
  if (!target || typeof target.closest !== 'function') return
  if (!target.closest('.cm-tooltip-autocomplete')) return
  event.preventDefault()
  event.stopPropagation()
}

function getValue(): string {
  return view.value?.state.doc.toString() ?? props.modelValue
}

function focus(): void {
  view.value?.focus()
}

/** Replace the lint diagnostics shown in the gutter/tooltip with server-reported errors. */
function setDiagnostics(diags: HclDiagnostic[]): void {
  const current = view.value
  if (!current) return
  current.dispatch(cmSetDiagnostics(current.state, toCmDiagnostics(diags, current.state.doc)))
}

/**
 * Reconfigure only the theme compartment, so the document, undo history and cursor stay untouched.
 * A change of the resolved mode (prop, imperative override or root `data-theme`) lands here once.
 */
function applyTheme(next: EditorThemeMode): void {
  if (appliedMode.value === next) return
  appliedMode.value = next
  view.value?.dispatch({ effects: themeCompartment.reconfigure(buildEditorTheme(next)) })
}

function reconfigureTheme(next?: EditorThemeMode): void {
  // Only record the imperative request: the resolution path (prop → imperative → root) decides
  // what is actually applied, so an explicit `theme` prop always wins over this method.
  imperativeMode.value = next ?? null
  applyTheme(resolvedMode.value)
}

function insertText(text: string): void {
  const current = view.value
  if (!current) return
  const selection = current.state.selection.main
  current.dispatch({
    changes: { from: selection.from, to: selection.to, insert: text },
    selection: { anchor: selection.from + text.length }
  })
  current.focus()
}

watch(resolvedMode, (next, prev) => {
  if (next === prev) return
  applyTheme(next)
  emit('theme-change', next)
})

onMounted(() => {
  if (!host.value) return
  appliedMode.value = resolvedMode.value
  view.value = new EditorView({
    state: EditorState.create({
      doc: props.modelValue,
      extensions: [
        basicSetup,
        hcl(),
        themeCompartment.of(buildEditorTheme(appliedMode.value)),
        autocompletion({ override: [symbolSource] }),
        EditorView.lineWrapping,
        editableCompartment.of([
          // `editable` only drops contenteditable from the DOM; `readOnly` is the state facet that
          // makes commands such as undo/redo no-ops, so the frozen draft cannot be rewritten.
          EditorState.readOnly.of(props.readonly),
          EditorView.editable.of(!props.readonly)
        ]),
        EditorView.contentAttributes.of({ 'aria-label': props.ariaLabel }),
        EditorView.updateListener.of((update) => {
          if (update.docChanged && !syncingExternalValue) {
            emit('update:modelValue', update.state.doc.toString())
          }
        })
      ]
    }),
    parent: host.value
  })
  view.value.dom.addEventListener('mousedown', onTooltipMouseDown, true)

  if (typeof MutationObserver !== 'undefined') {
    observer = new MutationObserver(() => {
      rootMode.value = readDocumentTheme()
    })
    observer.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ['data-theme']
    })
  }
})

onBeforeUnmount(() => {
  observer?.disconnect()
  observer = undefined
  view.value?.dom.removeEventListener('mousedown', onTooltipMouseDown, true)
  view.value?.destroy()
  view.value = undefined
})

watch(
  () => props.readonly,
  (next) => {
    const current = view.value
    // Locking must also disarm a popup that is already on screen: the tooltip's pointer handler
    // applies a completion straight from `mousedown` without consulting `state.readOnly`, so
    // closing the completion state is what makes that click inert.
    if (next && current) closeCompletion(current)
    // Switching editability must not touch the document, history or cursor.
    current?.dispatch({
      effects: editableCompartment.reconfigure([
        EditorState.readOnly.of(next),
        EditorView.editable.of(!next)
      ])
    })
  }
)

watch(
  () => props.modelValue,
  (next) => {
    const current = view.value
    if (!current) return
    if (current.state.doc.toString() === next) return
    syncingExternalValue = true
    current.dispatch({ changes: { from: 0, to: current.state.doc.length, insert: next } })
    syncingExternalValue = false
  }
)

defineExpose({
  getValue,
  focus,
  setDiagnostics,
  reconfigureTheme,
  insertText,
  view
})
</script>

<template>
  <div ref="host" class="hcl-code-editor" :data-editor-theme="appliedMode"></div>
</template>

<style scoped>
.hcl-code-editor {
  height: 100%;
  min-height: 0;
  overflow: hidden;
}

.hcl-code-editor :deep(.cm-editor) {
  height: 100%;
}

.hcl-code-editor :deep(.cm-scroller) {
  overflow: auto;
}
</style>
