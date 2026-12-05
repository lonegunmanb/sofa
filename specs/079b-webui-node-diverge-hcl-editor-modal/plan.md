# Implementation Plan: `079b` Node Diverge HCL Editor Modal

**Feature Directory**: `specs/079b-webui-node-diverge-hcl-editor-modal/`

**Branch**: `079b-webui-node-diverge-hcl-editor-modal`

## Summary

Add a lazy-loaded CodeMirror 6 HCL editor inside a `<Teleport to="body">` modal, driven by a
CSS-variable dual theme and a `Compartment` reconfigure path, wired to the (parallel) diverge REST
endpoints through defensive client types. Add a lineage badge to the run workspace.

## Technical Context

- **Language/Framework**: TypeScript 5.7, Vue 3.5 (`<script setup>`), Vite 6, Vitest 3, jsdom 26.
- **Editor**: CodeMirror 6 (`codemirror`, `@codemirror/{state,view,language,autocomplete,lint}`,
  `@lezer/highlight`) + `codemirror-lang-hcl@^0.2.0`.
- **Testing**: Vitest + Vue Test Utils; `fetch` mocked per test; real editor mounted under jsdom
  polyfills (never mocked).
- **Target**: Browser dashboard embedded via `//go:embed all:dist`.

## Constitution Check

| Principle | Compliance |
|-----------|-----------|
| I. Spec-First | This plan + spec + tasks precede code. |
| II. Strict TDD | Every story lists RED tests before GREEN implementation in `tasks.md`. |
| III. Pure Core | `hclEditorTheme.ts` pure helpers are unit-testable without a DOM. |
| IV. Runtime Enforcement | Untrusted HTML previews remain sandboxed (untouched); editor is trusted UI. |
| V. Parity/Traceability | Client types mirror the frozen REST contract; absent endpoints degrade gracefully. |
| VI. Research-First / Surgical | Scope is one modal + one editor + one badge; no Go edits. |

## Architecture

```
RunDetailView.vue ── lineage badge ──┐
                                     │
NodeInlinePanel.vue ─ Diverge ──> NodeDivergeModal.vue
                                     │  (Teleport to body)
                                     ├─ getNodeHCL(runId, nodeAddr)
                                     ├─ defineAsyncComponent(HclCodeEditor.vue)
                                     └─ divergeRun(runId, body) ──> navigateTo(...)

HclCodeEditor.vue ──> hclEditorTheme.ts (buildEditorTheme / toCmDiagnostics / symbolCompletions)
```

## Key Decisions

1. **Lazy chunk**: `defineAsyncComponent(() => import('./HclCodeEditor.vue'))` plus
   `manualChunks` mapping `codemirror|@codemirror|@lezer|codemirror-lang-hcl` to `hcl-editor`.
2. **Theme**: `EditorView.theme(...)` + `syntaxHighlighting(HighlightStyle.define(...))` referencing
   `var(--cm-*)`; a `Compartment` reconfigure keeps document/history/cursor.
3. **Diagnostics**: `@codemirror/lint` `setDiagnostics(state, cmDiags)`; `toCmDiagnostics` clamps
   1-based `line`/`column` to document bounds.
4. **Defensive REST**: `ApiError.payload` is additive; `getNodeHCL` 404 renders a fallback and still
   allows `override_mode: 'replace'` submission.
5. **Event isolation**: overlay `wheel`/`keydown` handlers call `stopPropagation()` (and
   `preventDefault()` on wheel) so `DagCanvas` never zooms.

## Risks

- jsdom lacks layout APIs CodeMirror needs → polyfill `Range.prototype.getClientRects`,
  `Range.prototype.getBoundingClientRect`, `document.elementFromPoint`, `ResizeObserver` in
  `setup.ts` (polyfills only, never mock the editor).
- `codemirror-lang-hcl` ships ESM + CJS; Vite/Vitest resolve the `import` condition.
