# Feature Specification: Web UI `?node=` Deep-Link Router and Deterministic `dagLayout` Engine

**Feature Directory**: `specs/076-webui-router-deeplink-and-dag-layout-engine/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/076-webui-router-deeplink-and-dag-layout-engine.md` (verbatim authority)

**Design reference**: `docs/stage6/run-ui-dag-and-vars-design.md` §3.1–§3.3

**Depends on**: `076a` (backend `GetRunState` now returns `NodeRunSummary.depends_on` and
`parent_dynamic_addr`; `web/src/api/types.ts` already models both — this slice does not touch it)

## Goal

Deliver the two pure-frontend primitives the Stage 6 infinite DAG canvas (`077`–`081b`) consumes:

1. **Deep-linkable run focus.** `web/src/router.ts` keeps `window.location.pathname` and
   `window.location.search` in one reactive `href`, so `/runs/{run_id}?node={canonical_addr}`
   survives a page load, a `popstate`, or an in-app node selection without adding history entries.
2. **Deterministic layered geometry.** `web/src/lib/dagLayout.ts` turns `NodeRunSummary[]` into
   world-space node boxes, cubic-bezier edges, rank guides, a structural geometry key, and a
   `O(V + E)` causal-subgraph selector — all without DOM or Vue imports.

## Boundaries

- Pure TypeScript only. No `.vue` edits, no `vite.config.ts` / `package.json` edits, no Go edits.
- `dagLayout.ts` MUST NOT import Vue, DOM globals, or `window`.
- `router.ts` remains import-safe under SSR/Node (`typeof window !== 'undefined'` guards).
- Layout replaces force-directed positioning entirely; it is a simplified deterministic Sugiyama
  pipeline (longest-path rank + barycenter ordering).

## User Scenarios & Testing

### User Story 1 — Deep-link a node (Priority: P1)

A human pastes `/runs/run-99?node=module.webui.worker.dag_canvas_view` into the address bar and the
run detail view can read the focused node address from `currentRoute`.

**Acceptance Scenarios**:

1. **Given** `parsePath('/runs/run-99', '?node=module.webui.worker.dag_canvas_view')`, **Then** the
   result is exactly
   `{ name: 'run-detail', runId: 'run-99', nodeAddr: 'module.webui.worker.dag_canvas_view' }`.
2. **Given** `?node=dynamic_worker.s%5B%2201%22%5D`, **Then** `nodeAddr === 'dynamic_worker.s["01"]'`
   — exactly one decode, performed by `URLSearchParams.get`.
3. **Given** any legacy single-argument call (`parsePath('/runs/run-1')`, `'/runs'`,
   `'/decisions'`, `'/settings'`, `'/'`), **Then** behaviour is byte-identical to the previous
   implementation and `nodeAddr` is absent.
4. **Given** `replaceRunNodeQuery('run-1', 'worker.a')`, **Then** the address bar becomes
   `/runs/run-1?node=worker.a`, `currentRoute.value.nodeAddr === 'worker.a'`, and
   `window.history.length` does not grow (replaceState, not pushState).
5. **Given** `replaceRunNodeQuery('run-1')` or a blank/whitespace address, **Then** `?node=` is
   cleared.
6. **Given** a `popstate` after `pushState({}, '', '/runs/run-7?node=merge.gate')`, **Then**
   `currentRoute.value` resynchronizes to `run-7` / `merge.gate` reactively.
7. **Given** `buildRunNodeShareUrl('run-1', 'worker.a')`, **Then** the absolute URL
   `http://<origin>/runs/run-1?node=worker.a` is returned (query omitted for a blank address).

### User Story 2 — Fold homogeneous completed fan-out (Priority: P1)

A `dynamic_worker` with many children stays readable by collapsing anomaly-free completed slices
into one compound summary node while every non-`SUCCEEDED` child stays visible.

**Acceptance Scenarios**:

1. **Given** a `dynamic_worker` parent with 11 `SUCCEEDED`, 1 `RUNNING`, and 1 `FAILED` child plus a
   downstream `merge` that depends on the parent, **When** `unfoldSucceededGroups = false`,
   **Then** exactly one compound node exists with id `${parent}["+succeeded_group"]`,
   `isCompoundGroup === true`, `status === 'SUCCEEDED'`, `deps === [parent]`, and a label mentioning
   `11` and `已完成`.
2. **Then** the `RUNNING` and `FAILED` children remain independent, all three visible children
   (compound + 2) have edges into `merge`, and the raw `merge -> parent` edge is gone.
3. **Given** `unfoldSucceededGroups = true`, **Then** all 13 children appear individually and no
   compound node exists.
4. **Given** a child whose `depends_on` omits its parent, **Then** the parent is injected
   automatically from `parent_dynamic_addr` (or from a bracket-suffix address whose base exists).

### User Story 3 — Zero-overlap geometry under multi-card expansion (Priority: P1)

Expanding several cards never makes two card rectangles overlap and never moves an edge anchor off
the card header band.

**Acceptance Scenarios**:

1. **Given** three expanded cards spread over two adjacent columns, **Then** every pair of output
   `boxes` rectangles is disjoint (strict `<` / `>` comparisons).
2. **Then** the column immediately right of an expanded column shifts by exactly
   `CARD_EXPANDED_W - CARD_COLLAPSED_W === 198` px.
3. **Then** for every connected edge, `sy - source.y === PORT_OFFSET_Y` and
   `ty - target.y === PORT_OFFSET_Y`, both collapsed and expanded.

### User Story 4 — Causal tracing, key stability, and cycle tolerance (Priority: P2)

Selecting a node highlights exactly its transitive ancestors and descendants; visual-only state
churn never invalidates cached geometry; a malformed cyclic topology never hangs the renderer.

**Acceptance Scenarios**:

1. **Given** focus on a middle node, **Then** `computeCausalSubgraph` returns every transitive
   ancestor and descendant id plus their connecting edge keys and excludes sibling branches.
2. **Given** only visual fields change (`current_epoch`, `work_branch`, `commit_sha`,
   `error_message`, non-`SUCCEEDED` child status transitions), **Then**
   `buildDagGeometryKey` is unchanged.
3. **Given** `depends_on`, `parent_dynamic_addr`, the expanded set, fold eligibility, or
   `unfoldSucceededGroups` change, **Then** `buildDagGeometryKey` changes.
4. **Given** a cycle `a -> b -> a`, **Then** `buildDagLayout` terminates, assigning finite ranks and
   emitting both edges.

## Frozen Invariants

- `parsePath`'s second parameter defaults to `''`; every existing caller compiles unchanged.
- No double percent-decoding of `?node=`.
- `navigateTo` and `replaceRunNodeQuery` are idempotent against an unchanged href.
- The `popstate` listener is registered at most once per JavaScript realm.
- `buildDagLayout` is a pure function of `(nodes, expandedAddrs, unfoldSucceededGroups)`; shuffled
  input produces identical coordinates and an identical geometry key.
- Card geometry: collapsed `258 × 88`, expanded `456 × 336`; ports at `y + 44`; rank gap `96`; node
  gap `22`.
- `computeCausalSubgraph` is strictly `O(V + E)`: adjacency maps are built in one pass and the walk
  never rescans `nodes`.
- No DOM/Vue/`window` access inside `web/src/lib/dagLayout.ts`.

## Acceptance Criteria

- `web/src/router.spec.ts` and `web/src/lib/dagLayout.spec.ts` are RED before implementation and
  GREEN after.
- All legacy specs under `web/src/__tests__/` still pass.
- `npm run typecheck` is clean; `gofmt -l .`, `go vet ./...`, `go test ./... -count=1` remain clean.
