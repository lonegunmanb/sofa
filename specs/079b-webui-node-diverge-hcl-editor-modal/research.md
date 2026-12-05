# Research: `079b` Node Diverge HCL Editor Modal

## R1 — HCL language package choice

**Decision**: `codemirror-lang-hcl@^0.2.0`.

**Rationale**: The blueprint mandates it; it is a Lezer-based CodeMirror 6 language with block
headers, heredocs, `${...}` interpolation and `#` comments. Version `0.2.0` (2026-08-26) is the
current `latest`, ships `dist/index.js` (ESM) + `dist/index.cjs`, and exports `hcl()`.

**Alternatives considered**: hand-written StreamLanguage (rejected — re-implements a maintained
grammar, violating the "never re-implement upstream" rule).

## R2 — Backend REST availability

**Decision**: Define client types defensively; never assume runtime availability.

**Rationale**: `GET /api/v1/runs/{run_id}/nodes/{node_addr}/hcl` and
`POST /api/v1/runs/{run_id}/diverge` land in parallel as `075c`/`075d` and do **not** exist in this
tree. All new response fields are optional; a `404` on the HCL fetch renders an "editor unavailable"
fallback and still allows `override_mode: 'replace'` submission.

## R3 — `ApiError` payload

**Decision**: Add an optional third constructor arg `payload?: unknown`.

**Rationale**: `ApiError(status, message)` currently discards the JSON body, but `422` diagnostics
live in `payload.diagnostics`. The change is additive (existing `new ApiError(status, msg)` call
sites keep working) and the body is parsed in a `try/catch` so a non-JSON error body never throws.

## R4 — Theme reconfigure without state loss

**Decision**: `Compartment` + `view.dispatch({ effects: themeCompartment.reconfigure(...) })`.

**Rationale**: Dispatching an effect preserves document, selection and history — unlike recreating
the `EditorView`. A `MutationObserver` on `document.documentElement` `data-theme` drives the mode; it
is disconnected in `onUnmounted`.

## R5 — jsdom polyfills

**Decision**: Add minimal polyfills in `web/src/__tests__/setup.ts`.

**Rationale**: CodeMirror calls `Range.prototype.getClientRects` /
`getBoundingClientRect`, `document.elementFromPoint` and `ResizeObserver`, none of which jsdom
implements. Returning empty rects / no-op observers keeps the real editor mountable; the editor is
never mocked.

## R6 — Chunk splitting

**Decision**: `build.rollupOptions.output.manualChunks` maps
`codemirror|@codemirror|@lezer|codemirror-lang-hcl` to `hcl-editor`.

**Rationale**: Keeps the initial bundle flat; the editor loads only when the modal opens.
