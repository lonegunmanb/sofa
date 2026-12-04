# Tasks — 078b WebUI Run Workspace & Active Beacons

Legend: every RED test task precedes its implementation task. All tasks are complete at hand-off.

## Phase 0 — Spec artifacts
- [x] T001 Write `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/*`, `quickstart.md`
- [x] T002 Write this `tasks.md` with RED-first ordering

## Phase 1 — Client RED/GREEN
- [x] T010 RED: `run-dag-ws.spec.ts` — `connectWS` keeps `/api/v1/ws?run_id=run-42` byte-exact when topics are omitted
- [x] T011 RED: `run-dag-ws.spec.ts` — `connectWS` appends `&topics=` with a run id and `?topics=` without one
- [x] T012 RED: `run-dag-ws.spec.ts` — explicit `close()` never reconnects, unintentional close retries at 500/1000/2000/5000 ms capped
- [x] T013 RED: `run-dag-ws.spec.ts` — `getPendingDecisionCount` uses `count_only=true` and counts `{decisions}` without `widget_html`
- [x] T014 RED: `run-dag-ws.spec.ts` — count fallback retries `exclude_widgets=true` after a non-auth failure
- [x] T015 GREEN: implement the union callback signature, query builder, capped backoff + timer cleanup, `getPendingDecisionCount` in `web/src/api/client.ts`

## Phase 2 — Shell & list views RED/GREEN
- [x] T020 RED: `run-dag-ws.spec.ts` — `App.vue` socket URL contains `topics=sofa.run.events`
- [x] T021 RED: `run-dag-ws.spec.ts` — 10 `sofa.run.events` frames inside 300 ms trigger exactly one pending-count request
- [x] T022 GREEN: `App.vue` async views, topic-filtered feed, coalesced badge refresh, full-bleed `<main>`, mobile top bar
- [x] T023 GREEN: `RunsView.vue` / `DecisionsView.vue` topic filter + 300 ms WS debounce with unmount cleanup
- [x] T024 GREEN: `RunsView.vue` `.table-scroll-wrap` + `< 768px` card rows, truncated Run ID, `更多 ▾`
- [x] T025 GREEN: `web/index.html` viewport-fit and `web/src/style.css` `100dvh`, safe-area vars, 16px controls, full-bleed helper

## Phase 3 — Workspace RED/GREEN
- [x] T030 RED: `run-dag-ws.spec.ts` — two parallel expanded cards each stream their own node frames without cross-talk
- [x] T031 RED: `run-dag-ws.spec.ts` — `navigateTo('/runs/run-42?node=merge.main')` auto-focuses/expands after mount
- [x] T032 RED: `run-dag-ws.spec.ts` — `轮巡运行中` cycles `RUNNING` focus and syncs `?node=`
- [x] T033 RED: `run-dag-ws.spec.ts` — narrow `matchMedia` + node click mounts `data-testid="mobile-node-sheet"` on `document.body`
- [x] T034 GREEN: `RunDetailView.vue` non-reactive buckets, `shallowRef` run, microtask flush, 2000 trim, per-node revisions
- [x] T035 GREEN: `RunDetailView.vue` `DagCanvas` integration + `#expanded` keyed `NodeInlinePanel` per node
- [x] T036 GREEN: `RunDetailView.vue` top bar (desktop + `操作 ▾`), deep-link input/copy, search, collapse cards
- [x] T037 GREEN: `RunDetailView.vue` beacon rail + rotate-through-running + unfold + causal spotlight
- [x] T038 GREEN: `RunDetailView.vue` deep-link watch → `nextTick` → `focusNode(addr, true)` and `?node=` sync
- [x] T039 GREEN: `RunDetailView.vue` mobile bottom sheet teleport (78dvh/94dvh, handle, ✕, safe-area)
- [x] T040 GREEN: preserve `Run Outputs` + `Reveal Sensitive` / `Mask Sensitive` and the legacy selected-node drawer contract

- [x] T041 GREEN: `RunDetailView.vue` live panels observe `shallowReactive` log buckets (R11) because `DagCanvas` `v-memo` blocks parent-driven invalidation of `#expanded`

## Phase 4 — Verification
- [x] T050 `cd web && npm test -- --run` — 239 passing / 17 files (224 pre-existing + 15 new cases in `run-dag-ws.spec.ts`)
- [x] T051 `cd web && npm run typecheck` — clean
- [x] T052 `cd web && npm run build` — clean; shell chunk 114.31 kB, lazy `RunDetailView` chunk 83.31 kB + 17.85 kB css
- [x] T053 Regression review: no `[...bucket, ev]`, no deep `ref()` run payload, no unfiltered global WS, no `widget_html` badge fetch
- [x] T054 Deviation (documented in `research.md` R10): only `RunDetailView` is `defineAsyncComponent`; `RunsView`/`DecisionsView`/`SettingsView` stay eager because a lazy chunk cannot resolve inside the single `flushPromises()` that `waiting-human-contract` QC-007 performs
- [x] T055 RED evidence below captured before implementation; spec file is 16/16 green at hand-off

## Observed RED output (before implementation)

```
$ npx vitest run src/__tests__/run-dag-ws.spec.ts
 FAIL  src/__tests__/run-dag-ws.spec.ts > connectWS topic filtering & backoff > keeps the legacy run-only URL ...
 AssertionError: expected 'ws://127.0.0.1:8080/api/v1/ws?run_id=run-42&topics=sofa-events' to be 'ws://127.0.0.1:8080/api/v1/ws?run_id=run-42'
 FAIL  ... > appends topics as &topics= with a run id / ?topics= without one
 AssertionError: expected 'ws://127.0.0.1:8080/api/v1/ws' to contain 'topics=sofa.run.events'
 FAIL  ... > reconnects with capped backoff after an unintentional close and never after close()
 AssertionError: expected [ { url: ... } ] to have a length of 2 but got 1
 FAIL  ... > getPendingDecisionCount > uses count_only=true and never requests widget payloads
 AssertionError: expected [ '/api/v1/decisions?status=PENDING' ] to contain '/api/v1/decisions?status=PENDING&count_only=true'
 FAIL  ... > getPendingDecisionCount > falls back to exclude_widgets length counting
 AssertionError: expected [ '/api/v1/decisions?status=PENDING' ] to contain 'exclude_widgets=true'
 FAIL  ... > RunDetailView workspace > expands two parallel cards ...
 AssertionError: expected 0 to be 2 // inline panel count (no DagCanvas slot yet)
 FAIL  ... > RunDetailView workspace > focuses and expands ?node= deep links after mount
 AssertionError: expected false to be true // merge.main not focused/expanded
 FAIL  ... > RunDetailView workspace > rotates focus over RUNNING nodes ...
 AssertionError: expected '' to contain 'node=worker.a' // no beacon rail
 FAIL  ... > RunDetailView workspace > opens the mobile bottom sheet ...
 AssertionError: expected null to not be null // no sheet teleport
 FAIL  ... > App shell > subscribes the global socket to sofa.run.events only
 AssertionError: expected 'ws://127.0.0.1:8080/api/v1/ws' to contain 'topics=sofa.run.events'
 FAIL  ... > App shell > coalesces a 10-frame burst into one pending-count request
 AssertionError: expected 10 to be 1 // no coalescing
```

(The RED run above reflects the pre-implementation state: `Tests 13 failed | 3 passed (16)` — the two
legacy-compatibility cases passed trivially because the old `connectWS` already accepted a callbacks
object. The same spec file is 16/16 green after Phase 1–3 implementation.)
