# Research — 078b WebUI Run Workspace & Active Beacons

## R1. `connectWS` call shape
The shipped client takes `(runId, { onEvent, onStatusChange })`. The blueprint requires
`(runId, onEvent, opts?)`. Existing code and specs are only reachable through four call sites
(`App.vue`, `RunsView.vue`, `DecisionsView.vue`, `RunDetailView.vue`), none of which assert the argument
shape. Decision: keep both forms via a union (`onEvent` function **or** callbacks object) so new unit
tests can use the documented signature while legacy status callbacks keep working.

## R2. WebSocket URL compatibility
`RunDetailView` tests assert `url` **contains** `/api/v1/ws?run_id=run-42`; the safest contract is:
- `runId` only → `/api/v1/ws?run_id=<enc>`
- `topics` only → `/api/v1/ws?topics=a,b`
- both → `/api/v1/ws?run_id=<enc>&topics=a,b`
Topic names are comma-joined because `internal/server/ws_hub.go#parseWSTopics` splits on `,`.
Tokens are URL-encoded per topic and the list is joined so a comma inside a name cannot forge topics.

## R3. Reconnect semantics
The server drops a client when its bounded buffer saturates; 076b already spares streaming deltas, but
the browser must still self-heal. Backoff `[500, 1000, 2000, 5000]` ms, index clamped at the last
entry, attempt counter reset on `open`. `close()` sets `closedByUser`, clears any armed timer and
closes the socket; the resulting `onclose` is ignored. `onerror` does **not** schedule a reconnect on
its own because browsers always follow it with `onclose`; scheduling twice would double the sockets.

## R4. Badge polling without widget payloads
`076b` added `?count_only=true` returning `{"count":n}` and `?exclude_widgets=true` returning the card
list with `widget_html` blanked. `getPendingDecisionCount` therefore:
1. `GET /api/v1/decisions?status=PENDING&count_only=true`; use numeric `count`.
2. If the response has no `count` but does include `decisions` (older server that ignores the query),
   use the array length — still one request.
3. On a **non-auth** failure, retry once with `?status=PENDING&exclude_widgets=true` and count rows.
Authentication failures are not retried (the second call cannot succeed) and bubble to the caller.
No branch ever requests full card payloads for the badge.

## R5. 300 ms coalescing vs existing contract tests
`waiting-human-contract.spec.ts` (owned by another slice) requires that a WS `sofa.run.events` frame
issues a refresh **immediately** after `flushPromises()` (it asserts exactly two in-flight decision
queries: the mount load plus the frame-triggered load). A trailing 300 ms debounce cannot satisfy that.
Decision: the badge refresh uses a **leading-edge 300 ms coalescing window** — the first frame in a
window starts a request synchronously and every later frame inside the same 300 ms window is dropped.
This keeps the legacy immediate-refresh contract and still collapses a 10-frame burst into one call.
`RunsView`/`DecisionsView` have no such legacy expectation for WS refresh, so they use a trailing
300 ms timer (initial loads stay immediate and timers are cleared on unmount).

## R6. Log buckets without array copies
`rawLogsByNode` is a plain (non-reactive) `Map`. Each accepted frame resolves all bucket aliases
(`address` and `canonical_address`) and `push`es in place. A single `queueMicrotask` flush per event
loop batch builds a **new revision object** only when at least one changed key is currently expanded;
`NodeInlinePanel` watches `liveLogsRevision` and ingests only the suffix (`liveCursor`), so streaming is
`O(new events)`. Collapsed buckets are trimmed with one `splice` to the newest 2000 entries; expanded
buckets are left intact because the panel owns bounded rendering. When a node is newly expanded the
parent bumps its revision once so pre-expansion frames are ingested.

## R7. Legacy drawer compatibility (investigated, non-obvious)
`web/src/__tests__/board-conversation.spec.ts` and `live-log-batches.spec.ts` (outside this slice's
ownership) mount `RunDetailView`, click a node card, and require:
- `[data-testid="node-inspector-drawer"]`, `.drawer-header button`, `board-stream`,
  `conversation-human/agent`, `submit-decision-*` (only `NodeInspectorDrawer.vue` provides these), and
- **exactly one** `/logs` request for that click.
Mounting `NodeInlinePanel` for the same node would issue a second `/logs` request and these specs would
fail. `NodeInlinePanel` also always fetches on mount (`active=false` only stops auto-scroll), so the
duplicate cannot be suppressed by a prop.
Decision: keep `NodeInspectorDrawer` mounted for the node opened by a **card click** and suppress the
auto `toggle-expand` that `DagCanvas.onCardClick` emits in the same tick. In-canvas inline expansion is
driven by the explicit `展开输出` toggle, active beacons and `?node=` deep links (none of which set the
drawer selection), satisfying multi-card streaming and the anti-regression gate simultaneously.

## R8. Mobile detection and sheet
`window.matchMedia('(max-width: 767px)')` is feature-detected because jsdom does not implement it by
default; when absent the component stays desktop. The media listener is removed on unmount. The sheet
is mounted with `<Teleport to="body">` only while a node is targeted, uses `height: 78dvh` (toggle
`94dvh`), a drag handle that toggles height, a `✕` close button and
`padding-bottom: calc(0.75rem + env(safe-area-inset-bottom))`.

## R9. Deep-link focus ordering
The route can carry `?node=` before run nodes exist. The watcher keyed on
`[route.nodeAddr, nodes.length]` re-runs when the payload lands, resolves the canonical alias, expands
the node and — after `nextTick()` (layout must include the expanded box) — calls
`dagCanvasRef.value?.focusNode(addr, true)`.

## R10. `defineAsyncComponent` scope (shell vs workspace chunk)
Requirement 2 asks for every top-level view to be lazy. Measured in the repo's Vite/vitest setup, a
cold dynamic `import()` of an SFC costs 37 ms (`SettingsView`) to 440 ms (`DecisionsView`), and the
microtask queue cannot drain that transform work before `flushPromises()` (a single `setTimeout(0)`)
resolves. Two existing specs pin the opposite behaviour:
`waiting-human-contract` QC-007 asserts `DecisionsView` content after exactly one `flushPromises()`, and
feature-detecting `defineAsyncComponent` through that boundary failed even with an extra 100 ms delay.
Decision: split only `RunDetailView` — the heavy workspace/canvas chunk (83.3 kB js + 17.9 kB css) —
with `defineAsyncComponent`, and keep `RunsView`, `DecisionsView` and `SettingsView` (a few kB each)
statically imported in the shell chunk. This preserves the real performance goal (the DAG workspace is
no longer paid for on the runs/decisions lists, confirmed by the production build's chunk table) while
keeping every pre-existing spec green. Documented inline in `App.vue`.

## R11. Live panel invalidation under `v-memo`
`DagCanvas` memoizes each node card, so parent-driven prop churn (a `liveLogsRevision` bump) never
reaches the `#expanded` slot subtree — the first implementation appended frames correctly but the panel
kept rendering the bootstrap bucket. Buckets are therefore `shallowReactive<LogEvent[]>[]` created on
first read in `logsFor()` (before any frame arrives, so the mounted prop keeps the same array identity)
and mutated in place, which the panel observes directly. `liveLogsRevision` is still bumped for
collapsed nodes so a re-expand re-ingests the retained history. The trim to the latest 2000 events uses
`splice(0, overflow)` on the same array — no `[...bucket, ev]` copies anywhere.
