# Feature Specification: `NodeDivergeModal.vue` HCL Editor + CSS-Variable Dual Theme + Lineage Badge

**Feature Directory**: `specs/079b-webui-node-diverge-hcl-editor-modal/`

**Created**: 2026-12-05

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/079b-webui-node-diverge-hcl-editor-modal.md` (verbatim authority)

**Design reference**: `docs/stage6/run-ui-dag-and-vars-design.md` §2 layout, §3.3 node detail,
§4.5 node diverge, §4.6 editor/theme

**Depends on**: `075b`/`075c`/`075d` (server-side `GET .../hcl` + `POST .../diverge` REST — landing
in parallel, **absent from this tree**), `078a` (`NodeInlinePanel`), `079` (lazy-loaded editor
conventions). This slice defines the client types defensively and never assumes runtime availability.

## Goal

1. A lazy-loaded **CodeMirror 6 + `codemirror-lang-hcl`** editor (`HclCodeEditor.vue`) that renders
   full `.sofa.hcl` syntax (block headers, `<<-EOT` heredocs, `${...}` interpolation, `#` comments),
   line numbers, bracket matching and folding.
2. A **CSS-variable driven dual theme** (`hclEditorTheme.ts`) — `dark` / `light` semantic tokens
   (`--cm-*`) combined with an `EditorView.theme(...)` + `HighlightStyle` extension inside a
   `Compartment`, so a `data-theme` flip reconfigures only the theme and preserves document,
   history and cursor.
3. A `<Teleport to="body">` full-screen-capable modal (`NodeDivergeModal.vue`) that prefills the
   node's complete HCL from `GET /api/v1/runs/{run_id}/nodes/{node_addr}/hcl`, offers
   `base_mode` / `override_mode` radios, an `available_symbols` capsule strip, and submits
   `POST /api/v1/runs/{run_id}/diverge`.
4. **Context-aware autocompletion** (`@codemirror/autocomplete`) from `available_symbols`
   (`sandbox.*`, `harness.*`, `model_provider.*`, `go_tool.*`, `mcp.*`, `self.*`).
5. **`422` structured diagnostics** (`@codemirror/lint`) rendered as inline squiggles at the exact
   1-based `line` / `column`, with the draft preserved for correction.
6. A **lineage badge** (`diverged from <node>` / `reused`) shown in `RunDetailView.vue` and the
   `Diverge` action wired into `NodeInlinePanel.vue`.

## Boundaries

- Frontend-only. Source files touched (allowlist): `web/package.json`, `web/package-lock.json`,
  `web/vite.config.ts`, `web/src/style.css`, `web/src/__tests__/setup.ts`, `web/src/api/types.ts`,
  `web/src/api/client.ts`, `web/src/lib/hclEditorTheme.ts` (new),
  `web/src/components/HclCodeEditor.vue` (new), `web/src/components/NodeDivergeModal.vue` (new),
  `web/src/components/NodeInlinePanel.vue`, `web/src/components/DagCanvas.vue`,
  `web/src/views/RunDetailView.vue`, new `*.spec.ts` files, regenerated `internal/webui/dist/**`
  (only via `scripts/build-webui.go`), `specs/079b-webui-node-diverge-hcl-editor-modal/**`.
- **Never** touched: any Go source, `internal/actor/**`, `internal/sandbox/**`, or the other two
  parallel slices' files.
- No new UI state library, no global singleton. Theme is CSS-variable driven so `dark`/`light` stays
  token-based, never component-local hard-coded hex.

## User Scenarios & Testing

### User Story 1 — Open the diverge editor from a node action (P1)

An operator opens a node's `Actions` tab and clicks `Diverge`. A modal mounts with the node's full
HCL prefilled and the submit button enabled once the fetch resolves.

**Acceptance Scenarios**

1. **Given** `getNodeHCL` resolves `{ hcl: 'worker "impl" {}' }`, **Then** the editor's
   `getValue()` equals that HCL and the submit button is enabled.
2. **Given** the modal is open, **Then** a wheel event on the overlay is `preventDefault()`-ed and
   does not reach the underlying `DagCanvas` zoom handler.

### User Story 2 — Switch base / override modes (P1)

**Acceptance Scenarios**

1. **Given** `has_work_head: true`, **Then** selecting `Continue from Node Head` submits
   `base_mode: 'work_head'`; selecting `replace` submits `override_mode: 'replace'`.
2. **Given** `has_work_head: false`, **Then** the `work_head` radio is `disabled`.

### User Story 3 — Autocomplete and symbol capsules (P2)

**Acceptance Scenarios**

1. **Given** `available_symbols.sandboxes = ['base']` and `self_attrs = ['name']`, **Then**
   `symbolCompletions` returns deduped stable labels including `self.name` and `sandbox.base`.

### User Story 4 — `422` diagnostics keep the draft (P1)

**Acceptance Scenarios**

1. **Given** a `422` payload with `diagnostics: [{ line: 3, column: 3, summary: 'bad' }]`, **Then**
   the modal stays open, an error banner is visible, and the editor receives the mapped diagnostics
   (via a `setDiagnostics` spy) without losing the edited text.
2. **Given** the operator edits and resubmits successfully (`201`), **Then** the modal emits
   `created` and navigates to `/runs/{run_id}?node=<encoded diverged_from_node>`.

### User Story 5 — Graceful degradation when the endpoint is absent (P1)

**Acceptance Scenarios**

1. **Given** `getNodeHCL` returns `404`, **Then** an "editor unavailable" fallback renders and
   `override_mode: 'replace'` submission is still allowed.

### User Story 6 — Live theme switch preserves the document (P2)

**Acceptance Scenarios**

1. **Given** the editor is mounted, **Then** flipping `document.documentElement.dataset.theme`
   reconfigures the theme exactly once and preserves `getValue()` and the `view.dom` identity.

### User Story 7 — Lineage badge (P2)

**Acceptance Scenarios**

1. **Given** `parent_run_id` / `diverged_from_node` are absent, **Then** no `lineage-badge` renders.
2. **Given** they are present, **Then** `lineage-badge` shows the node address and base mode.

### User Story 8 — Mobile full-screen (P3)

**Acceptance Scenarios**

1. **Given** viewport `< 768px`, **Then** the modal is `100vw x 100dvh` with a horizontally
   scrollable symbol capsule strip.

## Functional Requirements

- **FR-1**: `HclCodeEditor.vue` exposes `getValue()`, `focus()`, `setDiagnostics(diags)`,
  `reconfigureTheme(mode)` and emits `update:modelValue`.
- **FR-2**: `hclEditorTheme.ts` exports pure `buildEditorTheme(mode)`, `toCmDiagnostics(diags)`,
  `symbolCompletions(symbols?)` unit-testable without a DOM.
- **FR-3**: `ApiError` gains an optional third `payload?: unknown` populated from the JSON body
  without ever throwing a parse error.
- **FR-4**: `getNodeHCL` / `divergeRun` are added to `client.ts` using `apiRequest`.
- **FR-5**: Theme switching reconfigures only the theme `Compartment`; a `MutationObserver` watches
  `document.documentElement[data-theme]` and disconnects on unmount.
- **FR-6**: `vite.config.ts` splits CodeMirror/lezer/hcl into a dedicated `hcl-editor` chunk.
- **FR-7**: `style.css` defines all `--cm-*` variables for `:root, [data-theme="dark"]` and
  `[data-theme="light"]`.

## Success Criteria

- `npm --prefix web run typecheck` — zero errors.
- `npm --prefix web test -- --run` — full suite green.
- `npm --prefix web run build` — emits a separate `hcl-editor` chunk.
- `gofmt -l .` clean, `go vet ./...` and `go test ./... -count=1` green.
