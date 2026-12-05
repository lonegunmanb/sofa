# Tasks: `079b` Node Diverge HCL Editor Modal

**Feature Directory**: `specs/079b-webui-node-diverge-hcl-editor-modal/`

**Blueprint**: `docs/stage6/079b-webui-node-diverge-hcl-editor-modal.md`

TDD order is mandatory (AGENTS.md §4): every story lists the failing test task before its
implementation task. `RED` tasks were executed and observed failing before the matching `GREEN`
task was started.

## Story 0 — Dependencies & test harness

- [x] T0.1 GREEN — add `codemirror`, `@codemirror/{state,view,language,autocomplete,lint}`,
      `@lezer/highlight`, `codemirror-lang-hcl@^0.2.0` to `web/package.json`; run
      `npm --prefix web install` (lockfile updated).
- [x] T0.2 GREEN — add jsdom polyfills (`Range.prototype.getClientRects` /
      `getBoundingClientRect`, `document.elementFromPoint`, `ResizeObserver`) to
      `web/src/__tests__/setup.ts` (polyfills only, never mock the editor).

## Story 1 — Pure theme/diagnostic/completion helpers (`web/src/lib/hclEditorTheme.ts`)

- [x] T1.1 RED — write `web/src/lib/hclEditorTheme.spec.ts`: `toCmDiagnostics` maps 1-based
      `{line:2,column:3}` to the correct document offset and clamps out-of-range values;
      `symbolCompletions` returns stable deduped labels including `self.<attr>`;
      `buildEditorTheme('dark')` vs `('light')` return different extensions.
- [x] T1.2 RED — run `npx vitest run src/lib/hclEditorTheme.spec.ts` and confirm
      `Failed to resolve import "./hclEditorTheme"`.
- [x] T1.3 GREEN — implement `buildEditorTheme(mode)`, `toCmDiagnostics(diags, doc?)`,
      `symbolCompletions(symbols?)` with CSS-variable tokens and stable ordering.
- [x] T1.4 VERIFY — `npx vitest run src/lib/hclEditorTheme.spec.ts` green.

## Story 2 — API types & client (`web/src/api/{types.ts,client.ts}`)

- [x] T2.1 RED — write `web/src/api/client.spec.ts` (or extend) asserting `ApiError` exposes
      `payload` for a JSON `422` body and never throws on a non-JSON body; `getNodeHCL` /
      `divergeRun` hit the expected URLs.
- [x] T2.2 RED — run it and confirm the new exports are missing.
- [x] T2.3 GREEN — add `AvailableSymbols`, `NodeHCLResponse`, `DivergeRunRequest`,
      `DivergeRunResponse`, `HclDiagnostic`; extend `NodeRunSummary` / `RunDetailResponse`;
      add optional `payload` to `ApiError`; add `getNodeHCL` / `divergeRun`.

## Story 3 — `HclCodeEditor.vue`

- [x] T3.1 RED — write `web/src/components/HclCodeEditor.spec.ts`: mounts with `modelValue` HCL,
      `getValue()` round-trips, `setDiagnostics` applies without throwing, `reconfigureTheme`
      preserves the document text and does not recreate the view (stable `view.dom` identity).
- [x] T3.2 RED — run it and confirm `Failed to resolve import "./HclCodeEditor.vue"`.
- [x] T3.3 GREEN — implement the `EditorView` with `hcl()`, theme `Compartment`, autocomplete
      source, lint bridge, `update:modelValue` emit, `defineExpose`, and a `MutationObserver`
      on `data-theme` (disconnect on unmount).

## Story 4 — `NodeDivergeModal.vue`

- [x] T4.1 RED — write `web/src/components/NodeDivergeModal.spec.ts`: prefill from `getNodeHCL`;
      `base_mode`/`override_mode` reflected in the POST body; `422` keeps the modal open and
      forwards diagnostics to the editor ref spy; `201` emits `created` and navigates with
      `?node=` encoded; `getNodeHCL` 404 shows fallback and still allows `override_mode=replace`;
      wheel event on the overlay does not reach `DagCanvas`; `data-theme` flip reconfigures theme
      exactly once; lineage badge renders only when lineage data exists.
- [x] T4.2 RED — run it and confirm `Failed to resolve import "./NodeDivergeModal.vue"`.
- [x] T4.3 GREEN — implement `<Teleport to="body">`, async editor, radios, symbol capsule strip,
      submit/cancel, inline alert, `<768px` full-screen CSS, lineage badge.
- [x] T4.4 VERIFY — `npx vitest run src/components/NodeDivergeModal.spec.ts` green.

## Story 5 — Integration (`NodeInlinePanel.vue`, `RunDetailView.vue`, `DagCanvas.vue`)

- [x] T5.1 RED — write `web/src/components/LineageBadge.spec.ts` (or focused
      `RunDetailView.spec.ts`): hidden when lineage absent, shows node addr + base mode when present.
- [x] T5.2 RED — run it and confirm the badge is missing.
- [x] T5.3 GREEN — add the `Diverge` action to `NodeInlinePanel.vue` (local state, no store);
      render the lineage badge and mount the modal in `RunDetailView.vue`.
- [x] T5.4 GREEN — `web/vite.config.ts` `manualChunks` + `chunkSizeWarningLimit`;
      `web/src/style.css` `--cm-*` tokens for `:root, [data-theme="dark"]` / `[data-theme="light"]`.

## Story 6 — Verification gates

- [x] T6.1 VERIFY — `npm --prefix web run typecheck` (zero errors).
- [x] T6.2 VERIFY — `npm --prefix web test -- --run` (full suite green).
- [x] T6.3 VERIFY — `npm --prefix web run build` / `go run ./scripts/build-webui.go` (separate
      `hcl-editor` chunk).
- [x] T6.4 VERIFY — `gofmt -l .` (no output), `go vet ./...`, `go test ./... -count=1`.
- [x] T6.5 VERIFY — `git status --porcelain` lists only allowlisted files.

## Verification evidence (hand-off)

| Gate | Command | Result |
|------|---------|--------|
| deps | `npm --prefix web install` | `web/package-lock.json` updated (+143 packages) |
| typecheck | `npm --prefix web run typecheck` | exit 0, zero TS errors |
| web tests | `npm --prefix web test -- --run` | 22 files / 265 tests passed |
| build | `go run ./scripts/build-webui.go` | `web/dist` + staged `internal/webui/dist`; separate `hcl-editor-BKjdvYr4.js` chunk (435.30 kB, gzip 142.34 kB) |
| gofmt | `gofmt -l .` | no output |
| vet | `go vet ./...` | exit 0 |
| go tests | `go test ./... -count=1` | all `ok` |
| scope | `git status --porcelain` | only allowlisted paths (`web/src/**`, `web/vite.config.ts`, `specs/079b-*/**`, regenerated `internal/webui/dist/**`) |

### Notes / deviations

1. **Spec-helper spy target.** `vi.spyOn(wrapper.findComponent(X).vm, …)` is ineffective with Vue
   Test Utils: the wrapper's public-instance proxy routes reads through `instance.exposeProxy` while
   `defineProperty` lands on the render context, so the spy is never invoked. Tests therefore read
   `vm.$.exposeProxy ?? vm` (and, for lint state, assert the real `forEachDiagnostic` output).
2. **`NodeDivergeModal` receives one `lineage` prop.** `RunDetailResponse.lineage?: DivergeLineage`
   is forwarded verbatim; the earlier flat `parentRunId`/`divergedFromNode`/`lineageBaseMode` props
   are gone because the 075b provenance contract is a nested object.
3. **No `LineageBadge.vue` extraction.** The badge is inlined in `RunDetailView.vue` (and the modal)
   and covered by `RunDetailView.spec.ts`, as permitted by the contract.
4. **Pure helpers live in `web/src/lib/hclSymbols.ts`.** `buildEditorTheme` needs real CodeMirror
   runtime imports, but `symbolCompletions`/`toCmDiagnostics` must stay import-free so the modal can
   reference them without pulling CodeMirror into the run route's static graph. `hclSymbols.ts`
   imports CodeMirror **types only**, which are erased at compile time.

### QC round 1 repair (all 11 blockers)

| QC | Repair |
|----|--------|
| QC-001 | `client.divergeNode(runId, nodeAddr, body)` posts to `/runs/{run_id}/nodes/{node_id}/diverge` with both segments encoded; the modal passes the node address it loaded. |
| QC-002 | `qualify()` only prefixes a namespace when the wire value lacks it, so qualified 075c values pass through verbatim. |
| QC-003 | `lineage` object consumed by the run header (clickable `lineage-parent-link`), plus `dag-node-reused`/`dag-node-overridden` and `inline-node-reused`/`inline-node-overridden` badges with reused-source navigation. |
| QC-004 | Symbol/diagnostic helpers moved to a CodeMirror-type-only module; the `hcl-editor` chunk is now reachable only through the async component loader (verified in the emitted graph). |
| QC-005 | `originalHcl` retained separately from `draftHcl` with a `diverge-restore` action, a `diverge-work-head-reason` explanation, a desktop `diverge-symbol-panel` and a mobile `diverge-symbol-strip`. |
| QC-006 | Monotonic load token discards stale successes/failures/`finally` writes; only `404` degrades to the fallback, anything else sets `diverge-load-error` and blocks launch. |
| QC-007 | Theme resolved as prop → imperative → root, reactively reconfigured in the theme `Compartment` only, with host-scoped `data-editor-theme` palettes. |
| QC-008 | Diagnostics underline `from: line.from + (column - 1)` to `to: line.to`, clamped in-line, and a `422` is retained until the editor mounts. |
| QC-009 | Behaviour tests rewritten against contract-shaped fixtures: real popup/accept, caret insertion, work_head+replace body, dynamic-node prefill, 422→edit→201 recovery with a bracketed address, mobile layout, provenance links/badges. |
| QC-011 | Wheel over the editor/symbol scrollers stops propagation without cancelling default scrolling; Escape is honoured only when the editor did not consume it. |
| QC-012 | Submit captures its originating `runId`/`nodeAddr` + token; post-await effects and diagnostics are fenced against target change/close/reopen. |

### QC round 2 repair (upheld findings + QC-013)

Every item below was executed RED-first: the test was added, observed failing against the pre-repair
source (the exact regression was re-introduced to prove the assertion bites), and only then was the
source repaired.

| QC | RED test task | Observation | GREEN task |
|----|---------------|-------------|------------|
| QC-007 | T7.1 `HclCodeEditor.spec.ts` — theme prop outranks `reconfigureTheme()`; real `undo` after a re-theme | Failed against `applyTheme(next ?? resolvedMode.value)`; failed against a `setState`-based theme swap (`undo` returned `false`) | T7.2 `reconfigureTheme()` records `imperativeMode` only and re-runs `props.theme → imperative → root`; palettes scoped to `.hcl-code-editor[data-editor-theme]` |
| QC-009a | T7.3 `NodeDivergeModal.spec.ts` — pre-edited draft is the posted/validated revision, then 422 → correct → 201 with `worker['impl']` | Failed against the previous "submit unchanged, edit afterwards" flow | T7.4 `submit()` snapshots `submitted` before setting `submitting` and compares it in `applyValidationDiagnostics` |
| QC-009b | T7.5 `RunDetailView.spec.ts` — real `pushState` to `/runs/run-0?node=worker.a` plus destination focus/expansion | Failed both when the badge dropped `?node=` and when the shared-link watcher stopped expanding | T7.6 keep `openReusedNode` encoding the node; rely on the `?node=` watcher to focus + expand the destination card |
| QC-009c | T7.7 narrow viewport: `100vw`/`100dvh` panel, `padding: 0`, horizontally scrollable flex capsule strip | Failed when the `is-narrow` class was not bound | T7.8 bind `is-narrow` from `matchMedia` and style it as a class; enable `css: true` in the vitest config |
| QC-009d | T7.9 `HclCodeEditor.spec.ts` — real `undo()` after a theme reconfigure | Failed against a state-resetting theme swap | T7.10 theme change stays a `Compartment` reconfigure |
| QC-011 | T7.11 real autocomplete popup: Escape closes the popup but keeps the modal and draft; ordinary keys never reach `document` | Failed when `stopPropagation()` was only called on the unhandled-Escape path | T7.12 `onKeydown()` always `stopPropagation()`, closes only on `!event.defaultPrevented` |
| QC-012 | T7.13 unmount while a deferred POST is pending, then resolve 201 / reject 422 | Failed against an unfenced `onBeforeUnmount` (fires `created` + `navigateTo`) | T7.14 `onBeforeUnmount` bumps `submitToken`/`loadToken`, aborts the load, clears `submitting` |
| QC-013 | T7.15 draft lock (`contenteditable=false`, restore/capsules disabled) and a programmatic edit before a 422 | Failed when diagnostics were painted regardless of the submitted revision | T7.16 `editable` compartment + `readonly` prop, `insertSymbol`/`restoreOriginal` guards, `diverge-diagnostics-stale` notice |
| QC-010 | T7.17 scope/boundary wording in the hand-off summary | — | T7.18 summary rewritten; lazy boundary re-verified from the emitted graph |

### Verification evidence (QC round 2 hand-off)

| Gate | Command | Result |
|------|---------|--------|
| deps | `npm --prefix web install` | `@codemirror/commands@^6.11.2` promoted to an explicit dependency (already resolved transitively); lockfile updated |
| typecheck | `npm --prefix web run typecheck` | exit 0, zero TS errors |
| web tests | `npx vitest run` | 23 files / 298 tests passed (was 290; +8 new) |
| build | `go run ./scripts/build-webui.go` | rebuilt; entry has no static/preload reference to `hcl-editor`; `RunDetailView` only dynamic-imports `HclCodeEditor` |
| gofmt | `gofmt -l .` | no output |
| vet | `go vet ./...` | exit 0 |
| go tests | `go test ./... -count=1` | all `ok` |
| scope | `git status --porcelain` | only allowlisted paths (`web/**`, `specs/079b-*/**`, `internal/webui/dist/**`) |

### QC round 3 repair (upheld QC-009 residual + QC-016/017/018)

RED-first again: every test below was observed failing against the pre-repair source before the fix.

| QC | RED test task | Observation | GREEN task |
|----|---------------|-------------|------------|
| QC-016 | T8.1 `HclCodeEditor.spec.ts` — real `Ctrl+Z` on `.cm-content` while `readonly`, then unlocked; T8.2 `NodeDivergeModal.spec.ts` — real `Ctrl+Z` during a deferred POST | Failed: the draft reverted | T8.3 the `editable` compartment now carries `EditorState.readOnly.of(readonly)` alongside `EditorView.editable.of(!readonly)`, so both DOM input and command keybindings are frozen |
| QC-017 | T8.4 `RunDetailView.spec.ts` — open the modal on `run-1/worker.impl`, switch the reused view to `run-2` exposing the same address | Failed: the modal stayed mounted and re-loaded the destination pair | T8.5 the `runId` watcher clears `divergeNodeAddr`/`divergeOpen`; the `v-if` unmount plus the existing token/abort fence discards in-flight work |
| QC-018 | T8.6 `NodeDivergeModal.spec.ts` — 422 with `diagnostics: 'invalid'` | Failed with an unhandled `TypeError: diags.map is not a function` and no banner | T8.7 `submitError` is assigned first; `diagnosticsFromPayload()` requires `Array.isArray` plus object entries with a string `summary` before mapping |
| QC-009 | T8.8 `RunDetailView.spec.ts` — the destination assertion now pins `data-node-addr="worker.a"` on the inline panel and asserts `worker.z` is absent | Failed when the deep link was mutated to expand the last node instead of the linked one | T8.9 add `data-node-addr` to the `NodeInlinePanel` root so a deep-link test can prove *which* card was focused |

### Verification evidence (QC round 3 hand-off)

| Gate | Command | Result |
|------|---------|--------|
| typecheck | `npm --prefix web run typecheck` | exit 0, zero TS errors |
| web tests | `npx vitest run` | 23 files / 302 tests passed (was 298; +4 new) |
| build | `go run ./scripts/build-webui.go` | rebuilt; `index` has no reference to `hcl-editor`; `RunDetailView` only `import("./HclCodeEditor-*.js")`, which statically pulls `hcl-editor` |
| gofmt | `gofmt -l ./cmd ./internal ./plugins` | no output |
| vet | `go vet ./...` | exit 0 |
| go tests | `go test ./... -count=1` | all `ok` |

### QC round 4 repair (QC-019/020/021)

RED-first again: every test below was observed failing against the pre-repair source before the fix.

| QC | RED test task | Observation | GREEN task |
|----|---------------|-------------|------------|
| QC-019 | T9.1 `RunDetailView.spec.ts` — mount `run-1`, defer `run-2`'s `getRun`, switch the reused view's `runId`, expand the still-rendered `run-1` card and click Diverge; T9.2 `RunDetailView.spec.ts` — let the abandoned `run-1` response resolve after `run-2`'s | Failed: the modal opened and `getNodeHCL` was invoked for the destination; and the late `run-1` payload replaced `run-2` | T9.3 `loadRun()` is fenced by a monotonic `runLoadSeq` plus a captured route id (success, error and `finally` all compare it); `openDivergeModal()` admits an action only when `run.run_id === props.runId` and the node exists in that payload |
| QC-020 | T9.4 `NodeDivergeModal.spec.ts` — 422 with `[{summary:'bad position', line:'not a line'}, {summary:'valid position', line:3, column:3}]`; T9.5 `hclSymbols.spec.ts` — the same mixed array plus a malformed-only column | Failed with an unhandled `TypeError` from `TextLeaf.lineInner` via `doc.line(NaN)`, zero painted diagnostics | T9.6 `toCmDiagnostics()` re-validates every entry's 1-based `line`/`column`: a reported-but-unusable line drops only that entry, a malformed column degrades to offset 0, and valid siblings keep their exact `line.from + (column - 1)` → `line.to` range |
| QC-021 | T9.7 `hclEditorTheme.spec.ts` — `highlightTree` over a block with a label, `<<-EOT` heredoc, `${self.name}` interpolation and a comment | Failed at the label assertion (`expected '' not to be ''`); label, `<<-`, `${` and the closing `}` produced no style span | T9.8 `hclHighlightStyle` is exported and now styles the grammar's real tags: `labelName`, the operator family (incl. `HeredocStart`), `special(brace)`/`special(controlKeyword)` and delimiter punctuation, mapped to new `--cm-token-label/operator/interpolation/punctuation` variables defined in all four palettes |

### Verification evidence (QC round 4 hand-off)

| Gate | Command | Result |
|------|---------|--------|
| typecheck | `npm --prefix web run typecheck` | exit 0, zero TS errors |
| web tests | `npx vitest run` | 23 files / 308 tests passed (was 302; +6 new) |
| build | `go run ./scripts/build-webui.go` | rebuilt; `index` has no reference to `hcl-editor`; `RunDetailView` statically imports only `index-*.js` and dynamically `import("./HclCodeEditor-*.js")`, whose own chunk statically pulls `hcl-editor-*.js` (435.31 kB) |
| gofmt | `gofmt -l ./cmd ./internal ./plugins` | no output |
| vet | `go vet ./...` | exit 0 |
| go tests | `go test ./... -count=1` | all `ok` |

### QC round 5 repair (QC-020/022/023)

RED-first again: each test was observed failing against the pre-repair source before the fix.

| QC | RED test task | Observation | GREEN task |
|----|---------------|-------------|------------|
| QC-020 | T10.1 `hclSymbols.spec.ts` — table-driven `normalizeDiagnostic` over `[NaN, Infinity, -Infinity, 0, -2, '3', '', {}, [], true, () => 1]` for both `line` and `column`, plus missing/null positions and fractional values; T10.2 end-to-end normalized entry → `toCmDiagnostics` range | Failed: the intake forwarded arbitrary `unknown` coordinates, so the whole guarantee rested on one downstream function and two fixtures | T10.3 `normalizeDiagnostic()` in `lib/hclSymbols.ts` validates once at the intake boundary (string summary required; unusable present `line` drops the entry; unusable `column` → offset 0; valid values floored to 1-based integers) and `diagnosticsFromPayload()` maps through it; `toCmDiagnostics()` keeps re-validating as defence in depth |
| QC-022 | T10.4 `HclCodeEditor.spec.ts` — open a real popup via `startCompletion`, lock through the `readonly` prop, then dispatch a tooltip `mousedown`; T10.5 `NodeDivergeModal.spec.ts` — open a real popup on the fetched block, start a deferred launch, then accept an option | Failed with `AssertionError: expected 'active' to be null` — the popup survived the lock and its pointer handler applied the completion while `readOnly` was true | T10.6 locking calls `closeCompletion(current)`, `symbolSource()` returns `null` while `state.readOnly`, and a capture-phase `mousedown` listener on `view.dom` swallows `.cm-tooltip-autocomplete` gestures while locked; the listener is removed on unmount and the freeze stays scoped to the pending window |
| QC-023 | T10.7 `HclCodeEditor.spec.ts` — line-number gutter over a 7-line block; T10.8 `foldable`/`foldCode`/`unfoldCode` over a nested `tools { … }` block; T10.9 `.cm-matchingBracket` at a bracket-adjacent cursor plus an unmatched bracket | Failed respectively with `expected [] to deeply equal ['1'…'7']` (no `basicSetup`), `expected null not to be null` (no HCL grammar fold ranges) and `expected [] to deeply equal ['{','}']` | T10.10 the affordances remain delivered by `basicSetup` + `hcl()`; the suite now pins them so dropping `lineNumbers()`, `foldGutter()`/`codeFolding()`, `bracketMatching()` or the grammar's `foldNodeProp` fails a specific assertion |

### Verification evidence (QC round 5 hand-off)

| Gate | Command | Result |
|------|---------|--------|
| typecheck | `npm --prefix web run typecheck` | exit 0, zero TS errors |
| web tests | `npx vitest run` | 23 files / 339 tests passed (was 308; +31) |
| build | `go run ./scripts/build-webui.go` | rebuilt; `index-B8GIHtls.js` has 0 `hcl-editor`/`HclCodeEditor` references; `RunDetailView-CCxEEvuW.js` statically imports only `./index-B8GIHtls.js` and dynamically `import("./HclCodeEditor-N9xNlPp7.js")`, whose chunk statically pulls `hcl-editor-Zz81EHBt.js` (435.32 kB); `index.html` has no `modulepreload` |
| gofmt | `gofmt -l ./cmd ./internal ./plugins` | no output |
| vet | `go vet ./...` | exit 0 |
| go tests | `go test ./... -count=1` | all `ok` |

### QC round 6 repair (QC-024/025)

RED-first again: both tests were observed failing against the pre-repair source before the fix.

| QC | RED test task | Observation | GREEN task |
|----|---------------|-------------|------------|
| QC-024 | T11.1 `NodeDivergeModal.spec.ts` — focus a background button, open the modal, assert focus moved inside the panel, `Tab` at the last control wraps to the first, `Shift+Tab` at the first wraps to the last, and the background control is never reachable; T11.2 `NodeDivergeModal.spec.ts` — flip `open` to `false` and assert focus returns to the trigger; T11.3 `RunDetailView.spec.ts` — activate the **real** `[data-testid="inline-diverge"]` trigger and assert focus enters `[data-testid="node-diverge-modal"]`, `Escape` closes it and focus returns to that trigger | Failed with `AssertionError: expected false to be true` on "focus moved into the dialog": the overlay `@keydown` only sees events from focused descendants, so the still-focused trigger could `Tab` into the DAG behind the overlay and its `Escape` reached `DagCanvas` | T11.4 the `.diverge-panel` shell is focusable (`tabindex="-1"`) and takes focus on open while `captureReturnFocus()` records the trigger; `watch(editorRef)` hands focus to the lazy editor only when focus is still on the panel/body; `trapTab()` wraps both `Tab` directions over the panel's visible, enabled focusables (a non-member element such as the shell starts at the first control); `restoreReturnFocus()` runs on close and unmount, guarded by `isConnected` |
| QC-025 | T11.5 `HclCodeEditor.spec.ts` — dispatch a real `Transaction.userEvent.of('input.type')` insert of `sandbox.` (no `startCompletion()`), poll for an active popup, assert the `sandbox.go_dev` option, then `acceptCompletion()` and assert `sandbox = sandbox.go_dev` | Failed with `completion never became active: null` once `activateOnTyping: false` was set: every earlier popup assertion called `startCompletion()` by hand, so typing activation was unobservable | T11.6 `activateOnTyping` stays at its default `true`; the test now pins CodeMirror's `input.type` activation path, so disabling typing activation or removing the trigger fails it |

### Verification evidence (QC round 6 hand-off)

| Gate | Command | Result |
|------|---------|--------|
| typecheck | `npm --prefix web run typecheck` | exit 0, zero TS errors |
| web tests | `npx vitest run` | 23 files / 343 tests passed (was 339; +4) |
| build | `go run ./scripts/build-webui.go` | rebuilt; `index-AOd2drti.js` has 0 `hcl-editor`/`HclCodeEditor` references; `RunDetailView-BBEmj_CG.js` statically imports only `index-AOd2drti.js` and dynamically `import("./HclCodeEditor-tSZHFq3k.js")`, whose chunk statically pulls `hcl-editor-Zz81EHBt.js`; `index.html` has no `modulepreload` |
| gofmt | `gofmt -l ./cmd ./internal ./plugins` | no output |
| vet | `go vet ./...` | exit 0 |
| go tests | `go test ./... -count=1` | all `ok` |

### QC round 7 repair (QC-026/027)

RED-first again: both tests were observed failing against the pre-repair source before the fix.

| QC | RED test task | Observation | GREEN task |
|----|---------------|-------------|------------|
| QC-026 | T12.1 `NodeDivergeModal.spec.ts` — focus the desktop `diverge-symbol-sandbox.go_dev` capsule, fire a real `matchMedia` change for `(max-width: 767px)`, assert focus is still inside `diverge-panel` and is the strip's capsule, then dispatch `Escape` from that focus and assert `update:open` false plus focus restoration to the trigger; T12.2 the mirrored wide-direction flip from a focused strip capsule | Both failed with `AssertionError: expected false to be true` on the containment assertion: the `v-if` swap unmounted the focused capsule and focus fell to `<body>`, outside the teleported overlay where neither the Escape handling nor the Tab trap could see it | T12.3 `watch(narrow)` captures the focused capsule's symbol label before the re-render, then after `nextTick` calls `ensureFocusContained(label)`, which re-focuses the same symbol on the new surface, else the panel shell (also when the capsule is absent or disabled) |
| QC-027 | T12.4 `NodeDivergeModal.spec.ts` — defer `getNodeHCL`, focus the footer `diverge-cancel-footer`, resolve the HCL, assert that button still owns focus and the editor host does not; T12.5 defer `getNodeHCL`, focus the `diverge-panel` shell, resolve, assert the editor receives focus | T12.4 failed with `AssertionError: expected true to be false` while the broad `panelRef.contains(active)` predicate was present: the CodeMirror mount stole focus from Cancel | T12.6 the handoff predicate is narrowed to the panel shell itself, `document.body`, or no focused element, so only the intended initial handoff happens and a control the operator already reached keeps focus |

### Verification evidence (QC round 7 hand-off)

| Gate | Command | Result |
|------|---------|--------|
| typecheck | `npm --prefix web run typecheck` | exit 0, zero TS errors |
| web tests | `npx vitest run` | 23 files / 347 tests passed (was 343; +4) |
| build | `go run ./scripts/build-webui.go` | rebuilt; `index-NuR_wFHi.js` has 0 `hcl-editor`/`HclCodeEditor` references; `RunDetailView-Cvkwo-5B.js` dynamically `import("./HclCodeEditor-Q22QaWwP.js")`, whose chunk statically pulls `hcl-editor-Zz81EHBt.js`; `index.html` has no `modulepreload` |
| gofmt | `gofmt -l ./cmd ./internal ./plugins` | no output |
| vet | `go vet ./...` | exit 0 |
| go tests | `go test ./... -count=1` | all `ok` |
