# Implementation Plan — 078b WebUI Run Workspace & Active Beacons

## Technical context
- Vue 3 `<script setup>` + TypeScript, Vitest + Vue Test Utils (`jsdom`), Vite build.
- No new dependency. Everything is composed from existing `DagCanvas.vue`, `NodeInlinePanel.vue`,
  `LogTable.vue`, `router.ts` public APIs.

## Constitution gates
- **No Spec, No Code**: this directory plus `tasks.md` gates every source edit.
- **TDD**: each behavior has a failing Vitest case recorded in `tasks.md` before implementation.
- **Frontend safety**: untrusted artifact HTML stays in `ArtifactSandboxPreview` inside
  `NodeInlinePanel`; the new mobile sheet only hosts the panel and never injects HTML.
- **No golden re-implementation**: untouched (frontend slice).

## Phases

### Phase 0 — Contracts
Write `research.md`, `data-model.md`, `contracts/*`, `quickstart.md`, `tasks.md`.

### Phase 1 — RED (client)
Extend `web/src/__tests__/run-dag-ws.spec.ts`:
1. `connectWS` legacy URL, `topics` query composition, intentional close, backoff schedule.
2. `getPendingDecisionCount` count fast path + `exclude_widgets` fallback + no `widget_html`.

Run `npx vitest run src/__tests__/run-dag-ws.spec.ts`; record failure output in `tasks.md`.

### Phase 2 — GREEN (client)
`client.ts`: add `WSOptions { topics?: string[]; autoReconnect?: boolean }`, keep the callbacks
overload, build the query in a helper, add capped backoff with timer cleanup, add
`getPendingDecisionCount()`.

### Phase 3 — RED/GREEN (shell + list views)
`App.vue`: async views, topic-filtered feed, coalesced badge refresh, full-bleed class, mobile top bar.
`RunsView.vue`/`DecisionsView.vue`: topics + 300 ms WS debounce + timer cleanup; cards markup.
`index.html`/`style.css`: viewport-fit, dvh, safe area, 16px controls, full-bleed, table wrap.

### Phase 4 — RED/GREEN (workspace)
`RunDetailView.vue`:
- `rawLogsByNode` Map + `liveLogSeqByNode` shallow map + microtask flush + 2000 trim for collapsed.
- `DagCanvas` integration, `#expanded` `NodeInlinePanel`, beacon rail, search, deep-link, collapse.
- Top bar desktop/mobile variants, mobile bottom sheet `Teleport`.
- Deep-link watch keyed on `[route.nodeAddr, nodes.length]` with `nextTick` + `focusNode(addr, true)`.
- `Run Outputs` sidebar + reveal/mask preserved.
- Legacy `NodeInspectorDrawer` kept mounted for the selected node so the existing board-conversation
  and exact-log-request contracts stay green; card clicks open it while explicit expand toggles and
  beacons/deep links mount in-canvas `NodeInlinePanel`s.

### Phase 5 — Verification
`npm test -- --run`, `npm run typecheck`, `npm run build`; fix regressions; tick `tasks.md`.

## Risk log
| Risk | Mitigation |
| --- | --- |
| Existing board-conversation spec requires the legacy drawer and exactly one log fetch on card click | Keep drawer for card selection; suppress the canvas auto-expand emitted by that same click; inline panels are driven by explicit toggles/beacons/deep links |
| Existing badge specs mock only `listDecisions` | `App.vue` consumes the client namespace and falls back to `listDecisions` when `getPendingDecisionCount` is absent |
| Async views delay first paint in specs | A lazily loaded chunk cannot resolve inside the single `flushPromises()` that `waiting-human-contract` QC-007 performs (measured 30–440 ms cold transform per SFC). Only the heavy `RunDetailView` is `defineAsyncComponent`; `RunsView`/`DecisionsView`/`SettingsView` stay in the shell chunk. Build confirms the split: `index-*.js` 114 kB vs `RunDetailView-*.js` 83 kB |
| Legacy URL assertions | `topics` omitted for the run-detail socket, so the query stays exactly `?run_id=` |
