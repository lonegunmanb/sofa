# Feature Specification — 078b WebUI Run Workspace & Active Beacons

**Feature branch**: `078b-webui-run-workspace-and-active-beacons`
**Blueprint**: `docs/stage6/078b-webui-run-workspace-and-active-beacons.md`
**Design reference**: `docs/stage6/run-ui-dag-and-vars-design.md` §2, §3.3, §4.5, §4.6
**Scope owner files**: `web/index.html`, `web/src/style.css`, `web/src/api/client.ts`, `web/src/App.vue`,
`web/src/views/RunsView.vue`, `web/src/views/DecisionsView.vue`, `web/src/views/RunDetailView.vue`,
`web/src/__tests__/run-dag-ws.spec.ts`. No Go package, router, canvas, log-table or inline-panel edit is allowed.

## 1. Problem

The dashboard still opens a **topic-unfiltered** global WebSocket on every route, so every LLM token
delta (`sofa-events`) is parsed by the top bar, the runs list and the decisions list. The pending
decision badge downloads entire decision payloads (including up to 256 KiB `widget_html` cards) just
to read a number, and every streamed frame triggers an immediate full re-scan with no debounce.
`RunDetailView` remains a static `DagGraph` card wall: no active beacons, no `?node=` deep-link focus,
no in-canvas `NodeInlinePanel`, and no mobile layout. `RunsView` overflows a 5-column table on phones,
and iOS WebView form controls auto-zoom because the viewport lacks `viewport-fit=cover` and 16px inputs.

## 2. Stories

### US1 — Topic-filtered global feed with bounded reconnect
As an operator on any route, I only receive low-frequency run-state frames, and a dropped socket
recovers by itself without a manual refresh.

Acceptance
- `connectWS(runId, onEvent, opts?)` keeps the legacy URL exactly `/api/v1/ws?run_id=<id>` when
  `topics` is absent, appends `&topics=` / `?topics=` (comma-joined) otherwise.
- Unintentional close reconnects at `500ms -> 1s -> 2s -> 5s` (capped); an explicit `close()` clears
  timers and never reconnects.
- `App.vue`, `RunsView.vue`, `DecisionsView.vue` subscribe to `['sofa.run.events']`.
- `RunDetailView.vue` keeps `connectWS(props.runId, handleWSEvent)` (no topics) so per-run
  `sofa-events` deltas still arrive.

### US2 — Lightweight pending-decision badge
As an operator, the top bar badge must cost one small `count_only` request instead of megabytes of HTML.

Acceptance
- `getPendingDecisionCount()` calls `GET /api/v1/decisions?status=PENDING&count_only=true`, reads
  `{count}`, and falls back to `GET ...?status=PENDING&exclude_widgets=true` length counting when the
  server has no `count` field or the request fails with a non-auth error.
- `widget_html` is never fetched for the badge.
- `loadPendingDecisionCount` refresh requests driven by WS frames are coalesced into one call per
  300 ms window; the initial and token-change loads stay immediate. All state is cleared on unmount.

### US3 — Full-bleed run workspace with in-place panels and beacons
As an operator, `/runs/{id}` is a canvas workspace: active beacons, node search, deep-link focus,
multi-card inline log panels, collapse, and a mobile bottom sheet.

Acceptance
- `<main>` gets `.content-fullbleed` on `run-detail`.
- `run` stays a `shallowRef`; live logs live in a non-reactive `Map<string, LogEvent[]>` plus a
  `shallowRef<Record<string, number>>` revision map. Buckets are pushed in place, trimmed to 2000
  entries for collapsed nodes, coalesced via `queueMicrotask`, and a node revision is bumped only
  while that node is expanded.
- `DagCanvas` receives `nodes/focusedNodeAddr/expandedNodeAddrs/unfoldSucceededGroups/pathSpotlight/searchQuery`,
  handles `focus-node|toggle-expand|share-node-url|toggle-unfold-groups`, and exposes
  `focusNode/fitGraph`. The `#expanded` slot mounts one `<NodeInlinePanel :key="canonical_address">`
  per expanded node with `:live-logs` and `:live-logs-revision`.
- Top bar: `← All Runs`, run id, status badge, Pause (Planned), Pause (Immediate), Resume, Delete,
  deep-link input + copy, node search, collapse cards. Mobile collapses low-frequency controls into
  `操作 ▾` and the deep-link input into a `🔗` copy button.
- Beacon rail lists `RUNNING` / `WAITING_HUMAN` / `FAILED` nodes; clicking focuses + expands and
  syncs `?node=`; `轮巡运行中` rotates through `RUNNING` nodes; horizontal scroll under 768px.
- `Run Outputs` sidebar stays, with `Reveal Sensitive` / `Mask Sensitive`.
- Desktop node click opens the selected-node inspector drawer (legacy contract) while explicit
  `展开输出` toggles and deep links/beacons drive in-canvas `NodeInlinePanel` instances.
- Under `< 768px` (`matchMedia('(max-width: 767px)')`) a node click teleports a
  `data-testid="mobile-node-sheet"` at `78dvh` (toggle `94dvh`) to `document.body`, with drag handle,
  `✕`, safe-area padding, hosting `NodeInlinePanel`.

### US4 — Responsive shell and list views
Acceptance
- `web/index.html` uses `viewport-fit=cover`; `style.css` provides `100dvh`, safe-area variables and
  `@media (max-width: 767px) and (hover: none) { input, select, textarea { font-size: 16px } }`.
- `App.vue` splits the heavy `RunDetailView` (DAG canvas chunk) behind `defineAsyncComponent`; the three
  light list/form views (`RunsView`, `DecisionsView`, `SettingsView`) stay in the shell chunk because a
  lazily loaded chunk cannot resolve inside the single `flushPromises()` used by existing specs
  (see `research.md` R10). `< 768px` nav is single-row scrollable, auth
  collapses to status dot + short `Auth`, `.content` padding is `0.75rem`.
- `RunsView` desktop table is wrapped in `.table-scroll-wrap`; `< 768px` renders one rounded card per
  row (hidden `thead`, truncated clickable Run ID + status badge, Namespace + compact time, primary
  `Inspect`, remaining actions inside `更多 ▾`).
- `RunsView`/`DecisionsView` WS-driven reloads are debounced 300 ms with timer cleanup on unmount;
  the initial load stays immediate.

## 3. Out of scope
- `079` `RunSideDrawer`, `079b` diverge modal, backend/API changes, `DagCanvas`/`LogTable`/
  `NodeInlinePanel` internals, `router.ts` helpers (consumed read-only).

## 4. Success criteria
- All pre-existing Vitest cases remain green; new WS/workspace cases fail first then pass.
- No `[...bucket, ev]` log copies, no deep `ref()` over run payloads, no unfiltered global WS, no
  `widget_html` polling.
- `npm test -- --run`, `npm run typecheck` and `npm run build` pass.
