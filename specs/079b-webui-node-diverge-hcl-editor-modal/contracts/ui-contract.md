# UI Contract: `079b` Node Diverge HCL Editor Modal

**Feature Directory**: `specs/079b-webui-node-diverge-hcl-editor-modal/`

## Components

### `HclCodeEditor.vue`

**Props**

| Prop | Type | Default | Notes |
|------|------|---------|-------|
| `modelValue` | `string` | `''` | initial document |
| `theme` | `'dark' \| 'light'` | auto (`data-theme`) | explicit override |
| `symbols` | `AvailableSymbols` | `undefined` | autocomplete source (values are already qualified, e.g. `sandbox.go_dev`) |
| `readonly` | `boolean` | `false` | applied through one shared `editable` `Compartment` that carries **both** `EditorView.editable.of(!readonly)` and `EditorState.readOnly.of(readonly)`; DOM editability alone is not enough, because commands such as `undo`/`redo` still mutate the buffer. Toggling reconfigures only that compartment, so the document, history and cursor are untouched |
| `ariaLabel` | `string` | `'HCL editor'` | accessible name of the editable surface |

The effective theme is resolved reactively as **`theme` prop → imperative `reconfigureTheme()` → root
`data-theme`**, with the *prop* authoritative: `reconfigureTheme()` only records the imperative request
and re-runs the same resolution, so calling it while a `theme` prop is set cannot desynchronise the
applied compartment from the declared mode. A root `data-theme` change can never overwrite an explicit
`theme` prop, and switching any source reconfigures only the theme `Compartment` (document, undo
history and cursor are preserved — a real `undo` still succeeds after a re-theme).
The resolved mode is also written to the host as `data-editor-theme`, and `style.css` scopes the
`--cm-*` palette under `.hcl-code-editor[data-editor-theme=…]` rather than `[data-theme]`, so an
explicit editor mode selects its own colours instead of the page's.

Autocompletion is wired as `autocompletion({ override: [symbolSource] })` with
`activateOnTyping` left at its default `true`, so typing a reference prefix or a dot opens matching
suggestions **without** any manual invocation (079b lines 50-51). `@codemirror/autocomplete` treats any
transaction annotated `input.type` as an activation trigger; the regression test therefore drives a
real `Transaction.userEvent.of('input.type')` insert and must never call `startCompletion()`, so that
disabling typing activation, or dropping the typing trigger, fails the suite. Inline symbol capsules
and manual `startCompletion()` paths remain as additional, independent affordances.

The highlight style is exported as `hclHighlightStyle` and covers the tags the HCL grammar actually
emits, not just the generic ones: `labelName` (block labels), the operator family including
`HeredocStart` (`<<`/`<<-`), `special(brace)` (`${` / `}` interpolation and strip markers),
`special(controlKeyword)` (heredoc identifiers) and delimiter punctuation. Each maps to a CSS variable
(`--cm-token-label`, `--cm-token-operator`, `--cm-token-interpolation`, `--cm-token-punctuation`) that
is declared in every palette block, so a label, a heredoc opener and an interpolation delimiter can
never fall through to the base foreground.

**Emits**

| Event | Payload |
|-------|---------|
| `update:modelValue` | `string` |
| `theme-change` | `'dark' \| 'light'` |

**Exposed API** (`defineExpose`)

| Method | Signature |
|--------|-----------|
| `getValue` | `() => string` |
| `focus` | `() => void` |
| `setDiagnostics` | `(diags: HclDiagnostic[]) => void` |
| `reconfigureTheme` | `(mode?: 'dark' \| 'light') => void` |
| `insertText` | `(text: string) => void` — inserts at the caret and refocuses |
| `view` | `EditorView \| undefined` (`shallowRef`) |

**DOM**

- Root: `[data-testid="hcl-code-editor"]`
- CodeMirror mounts `.cm-editor` inside the root.

### `NodeDivergeModal.vue`

**Props**

| Prop | Type | Notes |
|------|------|-------|
| `runId` | `string` | |
| `nodeAddr` | `string` | |
| `namespace` | `string` | defaults `'default'` |
| `open` | `boolean` | |
| `lineage` | `DivergeLineage` | `{ parent_run_id, diverged_from_node, base_mode }`; badge hidden when absent |

**Emits**

| Event | Payload |
|-------|---------|
| `update:open` | `boolean` |
| `created` | `DivergeRunResponse` |

**Load / launch fencing**

- Every load carries a monotonic token **and** an `AbortController` (passed to
  `getNodeHCL(runId, nodeAddr, signal)`); a response (success *or* failure, including `finally`) that
  no longer matches the current target is discarded, so an out-of-order response can never overwrite
  the current node's HCL or work-head flag.
- Only `404` degrades to the no-override fallback (`inline_hcl: undefined`). Any other failure sets
  `diverge-load-error` and keeps submit disabled.
- Every launch captures `runId`/`nodeAddr` plus a submit token before awaiting. Post-await effects
  (emit `created`, `navigateTo`, `update:open`, error/diagnostic application) are skipped when the
  token is stale or the modal is closed while the POST is in flight. Close/Cancel are disabled while
  submitting.
- **Unmount is fenced too.** Leaving Run Detail unmounts an open modal without changing `open`, so
  `onBeforeUnmount` bumps both tokens and aborts the load; a launch that completes afterwards emits
  nothing and never calls `navigateTo`.
- A `422` arriving before the lazy editor mounts is retained and applied once the editor exists.

**Draft integrity during a pending launch**

- `submit()` snapshots the exact HCL string (`submitted`) *before* setting `submitting`, and the
  snapshot is the `inline_hcl` body.
- While `submitting`, the draft is frozen: `<HclCodeEditor :readonly="submitting">` (the editor's
  `editable` compartment, which sets `EditorView.editable` **and** `EditorState.readOnly`), so no
  typing *and* no command keybinding (e.g. `Ctrl+Z`) can rewrite the posted revision.
  Autocomplete is locked by the same switch: locking calls `closeCompletion()`, `symbolSource()`
  returns `null` while `state.readOnly`, and a capture-phase `mousedown` listener on `view.dom`
  swallows gestures on `.cm-tooltip-autocomplete`. This is required because
  `@codemirror/autocomplete`'s tooltip `mousedown` handler calls `applyCompletion()`, which
  dispatches changes without consulting `readOnly`, unlike the keymap's `acceptCompletion()`.
  `diverge-restore` is disabled, and every symbol capsule is disabled.
  `insertSymbol()`/`restoreOriginal()` also guard on `submitting`.
- A `422` is only painted when the live buffer still equals `submitted`. If the buffer has moved on
  (a programmatic change, a retarget), the diagnostics are cleared and
  `[data-testid="diverge-diagnostics-stale"]` explains that the block changed since validation,
  instead of underlining unrelated text at coordinates from a different revision.
- `ApiError.payload` is `unknown`, so a `422` body is validated before CodeMirror sees it: the HTTP
  summary (`diverge-error`) is assigned first, and `diagnostics` is only mapped when it really is an
  array of objects with a string `summary`. A malformed body therefore keeps the banner visible and
  produces no inline diagnostics instead of rejecting the handler.
- The payload is normalized once at the intake boundary: `diagnosticsFromPayload()` maps every entry
  through `normalizeDiagnostic()` (exported from `lib/hclSymbols.ts`), so no downstream caller can
  ever receive an unresolved coordinate. An entry without a string `summary` is dropped; a
  `line`/`column` that is present but not a finite number >= 1 is omitted (a `line` omission would
  shift the range, so an unusable `line` drops the entry; an unusable `column` falls back to the
  start of the line); missing positions are simply absent.
- Coordinates are re-validated per entry as defence in depth: `toCmDiagnostics()` coerces
  `line`/`column` to
  finite 1-based integers, drops *only* the entry whose reported line is unusable, degrades a
  malformed column to offset 0, and clamps to the document. One bad entry can never throw in
  CodeMirror (`Text.line(NaN)`) or hide the valid diagnostics beside it.

**Layout and event isolation**

- The narrow layout is driven by `window.matchMedia('(max-width: 767px)')` and applied as the
  `is-narrow` class on the overlay and panel (not a CSS `@media` block), so the contract is
  observable and testable at runtime: panel `width: 100vw`, `height: 100dvh`, overlay `padding: 0`
  and `align-items: stretch`.
- `@wheel` **always** calls `stopPropagation()` and calls `preventDefault()` only outside
  `.hcl-code-editor, .symbol-panel, .symbol-strip`, so the editor and the symbol scrollers keep native
  scrolling while `DagCanvas` never receives a zoom gesture.
- `@keydown` **always** calls `stopPropagation()` (keyboard isolation for the teleported overlay) and
  closes only on `Escape` that CodeMirror has not handled (`event.defaultPrevented === false`), so a
  popup-dismissing Escape never destroys the modal or the unsaved draft.

**Keyboard focus containment (QC-024)**

Stopping propagation only isolates events that *originate inside* the overlay, so the dialog must also
own keyboard focus:

- On open, the triggering element is captured (`document.activeElement`) as the return target and
  focus moves into the dialog: the `.diverge-panel` shell is focusable (`tabindex="-1"`) and takes
  focus first, then `watch(editorRef)` hands focus to the lazy editor once it mounts — but only when
  focus is still on the panel shell or `body`, so an operator who already tabbed elsewhere is never
  overridden.
- `Tab`/`Shift+Tab` are trapped against the panel's focusables (`a[href]`,
  `button|input:not([disabled])`, `select`, `textarea`, `[tabindex]:not([tabindex="-1"])`, skipping
  `hidden`/`aria-hidden` descendants): `Shift+Tab` at (or before) the first control wraps to the
  last, `Tab` at the last control — or from a non-member element such as the panel shell — wraps to
  the first. A background control can therefore never be reached while the dialog is open.
- Focus returns to the captured trigger on close and on unmount, guarded by `isConnected` so a
  detached trigger (route change) is a no-op consistent with the load/launch unmount fences.
- Verified from the **real** trigger: `RunDetailView.spec.ts` activates
  `[data-testid="inline-diverge"]`, asserts focus lands inside `[data-testid="node-diverge-modal"]`,
  then asserts `Escape` closes the dialog and restores focus to that button.

**Ongoing containment across state changes (QC-026 / QC-027)**

Containment must survive the dialog's own re-renders, not just its opening:

- **Responsive relayout (QC-026).** The symbol surfaces are chosen with `v-if` on `narrow`, so a
  breakpoint flip unmounts the focused capsule and browser focus falls back to `<body>` — outside the
  teleported overlay, where neither the Escape handling nor the Tab trap can reach the dialog. A
  `watch(narrow)` captures the focused capsule's symbol label synchronously (before the re-render),
  then after `nextTick` verifies the panel still contains `document.activeElement`; if not, it focuses
  the same symbol's capsule in the new layout, falling back to the panel shell when the capsule is
  absent or disabled, so both directions of the flip keep Escape and Tab live.
- **Lazy-editor handoff (QC-027).** The initial handoff is permitted *only* while the panel shell
  itself, `document.body`, or no focused element owns focus. A control the operator already reached
  during `getNodeHCL` (footer Cancel, the radios, Restore) keeps focus; the editor never steals it.

**DOM `data-testid` list**

| testid | Element |
|--------|---------|
| `node-diverge-modal` | overlay root (also carries `is-narrow` on small screens) |
| `diverge-panel` | panel; `is-narrow` makes it full-screen (`100vw × 100dvh`) |
| `diverge-editor` | async editor host |
| `diverge-restore` | "Restore original block" (disabled while the draft equals the fetched original) |
| `diverge-fallback` | "editor unavailable" fallback (404 only) |
| `diverge-load-error` | non-404 load failure; submit stays disabled |
| `diverge-base-mode-base` | `base` radio |
| `diverge-base-mode-work-head` | `work_head` radio |
| `diverge-override-mode-merge` | `merge` radio |
| `diverge-override-mode-replace` | `replace` radio |
| `diverge-work-head-reason` | explanation shown next to a disabled `work_head` radio |
| `diverge-symbol-panel` | desktop (≥768px) right-side symbol reference, beside the editor |
| `diverge-symbol-strip` | mobile (<768px) horizontally scrollable capsule strip above the editor |
| `diverge-symbol-<label>` | one symbol capsule; `<label>` is the qualified wire value verbatim |
| `diverge-submit` | submit button |
| `diverge-cancel-footer` | footer cancel button |
| `diverge-close` | header close (×) button |
| `diverge-loading` | loading placeholder |
| `diverge-error` | inline alert |
| `diverge-diagnostics-stale` | notice shown when a `422` described a revision that is no longer displayed |
| `lineage-badge` | lineage badge (shared) |

### Lineage badge (markup lives in `RunDetailView.vue` and `NodeDivergeModal.vue`)

`RunDetailView.vue` derives the badge from `RunDetailResponse.lineage?: DivergeLineage` (the 075b
provenance shape); no standalone `LineageBadge.vue` is extracted.

| Source | Field |
|--------|-------|
| `RunDetailResponse` | `lineage?: DivergeLineage` → `{ parent_run_id, diverged_from_node, base_mode }` |

The header badge is a **link**: `[data-testid="lineage-parent-link"]` with
`href="/runs/{parent_run_id}"` wrapping `[data-testid="lineage-badge"]`, and clicking it navigates to
the parent run. Renders nothing when `lineage` is absent.

`NodeDivergeModal.vue` receives the same object through the single `lineage` prop (deliberately *not*
named `baseMode`, which is the editable radio state).

### Node provenance badges

`DivergeLineage` is complemented by per-node provenance. `NodeRunSummary` carries
`reused_from?: { source_run_id, source_epoch }` and `overridden?: boolean`.

| testid | Surface | Behaviour |
|--------|---------|-----------|
| `dag-node-reused` | `DagCanvas.vue` node card | navigates to `/runs/{source_run_id}?node={node}` |
| `dag-node-overridden` | `DagCanvas.vue` node card | static badge |
| `inline-node-reused` | `NodeInlinePanel.vue` header | emits `open-reused-node` with `{ runId, nodeAddr }` |
| `inline-node-overridden` | `NodeInlinePanel.vue` header | static badge |

`RunDetailView.vue` handles `open-reused-node` from both surfaces with
`navigateTo('/runs/{runId}?node={encodeURIComponent(nodeAddr)}')`.

The panel root also carries `data-node-addr` (the effective canonical address it was mounted with), so
a deep-link test can prove *which* card was focused rather than merely that some panel exists.

## Run-scoped modal ownership

`App.vue` reuses the same `RunDetailView` instance across `run-detail` routes, so a change of `runId`
must not leave the diverge modal bound to the new run with the old node: the `runId` watcher clears
`divergeNodeAddr` and `divergeOpen`, closing the modal. The cleared `v-if` unmounts it, and the existing
unmount fence (token bump + abort) discards any in-flight load or launch, so a destination run is never
queried with a node the operator did not select there.

Closing the already-open modal is not enough on its own: while the destination `getRun` is in flight the
previous payload is still rendered, so its node cards remain clickable. Two fences cover that window:

- `loadRun()` takes a monotonic revision (`runLoadSeq`) plus a snapshot of the route's `runId`; success,
  error and `finally` all discard a response whose revision/route is no longer current, so an abandoned
  payload can never be installed out of order.
- `openDivergeModal(nodeAddr)` admits an action only when the rendered payload owns the route
  (`run.run_id === props.runId`) **and** the address exists in that payload. A card from the previous run
  therefore neither opens the modal nor issues `getNodeHCL(destination, staleNode)`.

## REST Payloads

**API client** (`web/src/api/client.ts`)

| Function | Signature |
|----------|-----------|
| `getNodeHCL` | `(runId, nodeAddr, signal?: AbortSignal) => Promise<NodeHCLResponse>` — `signal` aborts a superseded load |
| `divergeNode` | `(runId, nodeAddr, body: DivergeRunRequest) => Promise<DivergeRunResponse>` — node-scoped POST, both segments percent-encoded |
| `ApiError` | `(status: number, message: string, payload?: unknown)` — `payload` is the parsed JSON body when available and never throws on a parse failure |

### `GET /api/v1/runs/{run_id}/nodes/{node_addr}/hcl` → `200`

```json
{
  "run_id": "run-1",
  "node_addr": "worker.impl",
  "kind": "worker",
  "hcl": "worker \"impl\" {\n  ...\n}\n",
  "has_work_head": true,
  "work_head_sha": "abc123",
  "base_sha": "def456",
  "available_symbols": {
    "sandboxes": ["sandbox.go_dev"],
    "harnesses": ["harness.copilot"],
    "model_providers": ["model_provider.openai"],
    "tools": ["go_tool.submit_slice_plan.id"],
    "mcp_tools": ["mcp.github.tool.search.id"],
    "mcp_resources": ["mcp.github.resource.repo"],
    "self_attrs": ["self.qc.criteria"]
  }
}
```

`available_symbols` values are **already fully qualified** (075c). Completion labels, capsule labels
and inserted text therefore use the wire value verbatim; the helper only prefixes a namespace when
the entry does not already carry it, so `sandbox.sandbox.go_dev` can never be produced.

### `POST /api/v1/runs/{run_id}/nodes/{node_id}/diverge` → `201`

Both path segments are `encodeURIComponent`-encoded by `client.divergeNode(runId, nodeAddr, body)`;
a canonical address such as `worker['impl']` becomes `worker%5B'impl'%5D`.

Request:

```json
{
  "namespace": "default",
  "base_mode": "base",
  "override_mode": "replace",
  "inline_hcl": "worker \"impl\" { ... }"
}
```

Response:

```json
{
  "run_id": "run-div-9",
  "parent_run_id": "run-1",
  "diverged_from_node": "worker.impl",
  "base_mode": "base",
  "namespace": "default",
  "status": "PENDING"
}
```

### `POST /api/v1/runs/{run_id}/nodes/{node_id}/diverge` → `422`

```json
{
  "error": "invalid override",
  "diagnostics": [
    { "node_addr": "worker.impl", "summary": "cannot modify terminate_tool_id", "detail": "line 3", "line": 3, "column": 3 }
  ]
}
```

Diagnostics are 1-based. The editor underlines `from: line.from + (column - 1)` to `to: line.to`
(clamped inside the reported line), so the squiggle runs from the reported column to the end of that
line and never leaks across the newline.
