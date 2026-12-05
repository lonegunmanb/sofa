# Data Model: `079b` Node Diverge HCL Editor Modal

**Feature Directory**: `specs/079b-webui-node-diverge-hcl-editor-modal/`

## TypeScript Interfaces (`web/src/api/types.ts`, additive)

```ts
/** Symbols offered to the editor autocompletion source. Every list is optional. */
export interface AvailableSymbols {
  sandboxes?: string[]
  harnesses?: string[]
  model_providers?: string[]
  tools?: string[]
  mcp_tools?: string[]
  mcp_resources?: string[]
  self_attrs?: string[]
}

/** `GET /api/v1/runs/{run_id}/nodes/{node_addr}/hcl` */
export interface NodeHCLResponse {
  run_id: string
  node_addr: string
  kind: string
  hcl: string
  has_work_head: boolean
  work_head_sha?: string
  base_sha?: string
  available_symbols?: AvailableSymbols
}

/** `POST /api/v1/runs/{run_id}/diverge` request body. */
export interface DivergeRunRequest {
  namespace: string
  base_mode: 'base' | 'work_head'
  override_mode: 'merge' | 'replace'
  inline_hcl?: string
  override_file?: string
  overrides?: Record<string, unknown>
  envs?: Record<string, string>
  secrets?: Record<string, string>
}

/** `POST /api/v1/runs/{run_id}/diverge` -> `201` */
export interface DivergeRunResponse {
  run_id: string
  parent_run_id?: string
  diverged_from_node?: string
  base_mode?: string
  namespace?: string
  status?: string
}

/** One `422` diagnostic. `line` / `column` are 1-based. */
export interface HclDiagnostic {
  node_addr?: string
  summary: string
  detail?: string
  line?: number
  column?: number
}
```

### Extensions

```ts
export interface NodeRunSummary {
  // ...existing
  reused_from?: string
  overridden?: boolean
  parent_run_id?: string
  diverged_from_node?: string
}

export interface RunDetailResponse {
  // ...existing
  parent_run_id?: string
  diverged_from_node?: string
  base_mode?: string
}
```

## Component State Machine — `NodeDivergeModal.vue`

```
          ┌──────────┐  open()   ┌───────────┐  getNodeHCL ok  ┌─────────┐
  idle ──>│ loading  │──────────>│   ready   │<───────────────>│ editing │
          └────┬─────┘           └─────┬─────┘                 └────┬────┘
               │ 404                   │ 422                        │ submit
               v                       v                            v
          ┌──────────┐           ┌───────────┐               ┌───────────┐
          │ fallback │           │  invalid  │               │ submitting│
          └──────────┘           └───────────┘               └─────┬─────┘
               │                        ^                          │ 201
               └──── submit allowed ────┘                          v
                                                              emit('created')
                                                              navigateTo(...)
```

State fields:

| Field | Type | Notes |
|-------|------|-------|
| `loading` | `boolean` | disables submit while `getNodeHCL` is in flight |
| `fallback` | `boolean` | `true` when the HCL endpoint 404s |
| `submitError` | `string` | inline alert (`status: message`) |
| `submitting` | `boolean` | disables submit while `divergeRun` is in flight **and freezes the draft** (editor `readonly` → `EditorState.readOnly` + `EditorView.editable`, restore/capsules disabled) |
| `originalHcl` | `string` | fetched block, retained separately from the draft for `diverge-restore` |
| `draftHcl` | `string` | live editor text bound through `v-model` |
| `pendingDiagnostics` | `HclDiagnostic[]` | held while the lazy editor has not mounted yet |
| `submitted` (local) | `string \| undefined` | exact `inline_hcl` posted with the current launch; a `422` is only painted while the live buffer still equals it |
| `diagnosticsStale` | `boolean` | `true` when a `422` described a revision no longer on screen, so no squiggle is painted and the stale notice is shown instead |
| `narrow` | `boolean` | `window.matchMedia('(max-width: 767px)')`; drives the `is-narrow` full-screen class |
| `baseMode` | `'base' \| 'work_head'` | `work_head` disabled when `!has_work_head` |
| `overrideMode` | `'merge' \| 'replace'` | default `replace` |
| `returnFocusTo` | `HTMLElement \| null` | element that had focus when the dialog opened; restored on close/unmount only while `isConnected` |
| `initialFocusPending` | `boolean` | `true` from open until focus has been handed to the panel shell or the lazy editor |
| `wasOpen` | `boolean` | mirrors the last observed `open`, so unmount restores focus only for a dialog that was actually open |

Fencing state (non-reactive): `loadToken` / `submitToken` (monotonic counters compared after every
`await`, bumped on target change, close, and unmount) and `loadAbort` (the `AbortController` handed to
`getNodeHCL`).

Keyboard focus containment (QC-024) — the modal alone owns focus while it is open:

```
open ──► captureReturnFocus()         (returnFocusTo = document.activeElement)
     ──► nextTick: panelRef.focus()   (.diverge-panel has tabindex="-1")
     ──► watch(editorRef): editor.focus()  (only if focus is still panel/body)

Tab / Shift+Tab ──► trapTab(event): wrap first <-> last focusable in the panel
Escape (unhandled) / close / unmount ──► restoreReturnFocus()   (guarded by isConnected)
narrow flips ──► watch(narrow): capture the focused capsule's label, then after nextTick
                 ensureFocusContained(label): re-focus the same symbol in the new surface,
                 else the panel shell, so Escape and the Tab trap stay live
editor mounts ──► handoff only while the panel shell / body / no element owns focus
```

`RunDetailView.vue` adds a run-payload fence: `runLoadSeq` (monotonic revision) plus a captured
`runId`, compared in the success/error/`finally` paths of `loadRun()` so an abandoned run response can
never be installed, and a `payloadOwnsRoute` computed (`run.run_id === props.runId`) that gates
`openDivergeModal()` together with a `findNode()` membership check.

## Pure Helpers (`web/src/lib/hclEditorTheme.ts`)

| Export | Signature | Contract |
|--------|-----------|----------|
| `buildEditorTheme` | `(mode: 'dark' \| 'light') => Extension` | combines `EditorView.theme` + `syntaxHighlighting(hclHighlightStyle)`; `dark` vs `light` differ |
| `hclHighlightStyle` | `HighlightStyle` | styles the grammar's real tags — `labelName`, operator family (incl. `HeredocStart`), `special(brace)`, `special(controlKeyword)`, delimiters — through `--cm-token-*` variables |
| `toCmDiagnostics` | `(diags: HclDiagnostic[], doc: Text) => Diagnostic[]` | re-validates each entry's 1-based `line`/`column`; an unusable reported line drops only that entry, a malformed column degrades to offset 0, both endpoints clamp inside the line; stable `message` |
| `symbolCompletions` | `(symbols?: AvailableSymbols) => Completion[]` | deduped, stable order, `self.` prefix |
| `normalizeDiagnostic` | `(value: unknown) => HclDiagnostic \| null` | intake boundary used by `diagnosticsFromPayload()`; requires an object with a string `summary`, keeps a string `detail`, drops the entry when a present `line` is not a finite number >= 1, omits an unusable `column` (offset 0) and floors valid coordinates to 1-based integers |
| `diagnosticsFromPayload` (in `NodeDivergeModal.vue`) | `(payload: unknown) => HclDiagnostic[]` | maps every array entry through `normalizeDiagnostic` and filters nulls, so downstream helpers can never receive an unresolved coordinate |

## Editor affordances — `HclCodeEditor.vue`

| Affordance | Provided by | Asserted by |
|------------|-------------|-------------|
| Line numbers | `basicSetup` → `lineNumbers()`; `.cm-lineNumbers .cm-gutterElement` renders one cell per line (after CodeMirror's invisible width probe) | `HclCodeEditor.spec.ts` — 'renders a line number for every line of the document' |
| HCL block folding | `basicSetup` → `foldGutter()`/`codeFolding()` plus the grammar's `foldNodeProp`; `foldable()` returns the block range, `foldCode()`/`unfoldCode()` mutate the rendered lines | 'folds and unfolds an HCL block using the grammar fold ranges' |
| Bracket matching | `basicSetup` → `bracketMatching()`; `.cm-matchingBracket` decorates both partners at a bracket-adjacent cursor and nothing for an unmatched bracket | 'decorates the matching brace pair and nothing for an unmatched bracket' |
| Autocomplete lock | `closeCompletion()` + a `readOnly`-declining `symbolSource()` + a capture-phase `mousedown` guard, all tied to the `readonly` prop | 'dismisses an open completion popup and refuses pointer acceptance once locked' |
| Typing activation | `autocompletion({ override: [symbolSource] })` with `activateOnTyping` at its default `true`; any transaction annotated `input.type` starts a completion session, so `sandbox.` typed by the operator opens suggestions with no manual call | `HclCodeEditor.spec.ts` — 'opens matching symbol suggestions from a typed prefix, without manual invocation' (real `Transaction.userEvent.of('input.type')`, no `startCompletion()`; RED-proven by `activateOnTyping: false`) |

## Theme resolution — `HclCodeEditor.vue`

| Source | Priority | Notes |
|--------|----------|-------|
| `theme` prop | 1 (highest) | explicit override; authoritative over the imperative method |
| `reconfigureTheme(mode)` | 2 | records `imperativeMode` only, then re-runs the same resolution |
| root `data-theme` | 3 | tracked by a `MutationObserver` into `rootMode` |

`resolvedMode = props.theme ?? imperativeMode ?? rootMode` is a `computed`, so every source converges on
one value; `appliedMode` guards redundant work and is written to the host as `data-editor-theme`, which
is what the CSS palette selectors key off.
