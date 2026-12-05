# Research — 081b

## 1. Router realm-singleton pattern (`web/src/router.ts`)

`routerStore()` stashes `{ href: Ref<string>, bound: boolean }` on `globalThis.__sofaRouterState__`.
`currentHref` is seeded from `window.location` once, and a single `popstate` listener re-reads it.
`currentRoute` is a `computed(() => parseRunHref(currentHref.value))`. Every in-app mutation
(`navigateTo`, `replaceRunNodeQuery`) must therefore write **both** the browser history entry and
`currentHref` or `currentRoute` will not recompute. `replaceDecisionUrl` follows the
`replaceRunNodeQuery` shape exactly; `buildDecisionShareUrl` mirrors `buildRunNodeShareUrl`
(`window.location.origin` when a window exists, relative otherwise).

**Decision:** extract one private `decisionHref(cardId, runId, nodeAddr)` builder used by both, so the
two cannot diverge, and reuse the existing `decodeURIComponent`-once rationale from the `/runs/`
branch (`URLSearchParams.get` already percent-decodes).

## 2. `DecisionCardItem.vue` (081a) contract — frozen

- Props: `card: DecisionCard`, `submitting?: boolean` (default `false`), `visible?: boolean`
  (default `true`), `inTimeline?: boolean`.
- Emits: `respond(cardId: string, payload: RespondDecisionPayload)`.
- Form state (`answerText`, `questionDrafts`, radio selection) is component-local `ref`s; it is **not**
  exposed or resettable from the parent.
- `shouldMountIframe = hasWidget && widgetExpanded && visible !== false`; the `<iframe>` is rendered
  with `v-if`, so flipping `visible` to `false` destroys the sandbox context (and removes the
  `document.querySelectorAll('[data-testid="decision-widget-iframe"]')` node).
- Changing `props.card.card_id` only resets `widgetExpanded`; it never clears `answerText` or
  `questionDrafts`.

**Decision (draft preservation):** mount the whole filtered list once in the cockpit inside a
`v-for` keyed by `card.card_id`, keep every wrapper mounted, hide non-focused wrappers with `v-show`,
and pass `:visible="isActive && (!isNarrow || mobilePane === 'detail')"`. Switching cards (keyboard,
WebSocket reload, submit-next) never destroys an instance, so drafts are preserved without touching
the frozen component.

Because the parent cannot observe the form, dirty tracking uses a capture-phase native
`input`/`change` listener on the cockpit wrapper, recording `draftsByCard[activeId] = { touched: true }`
for the "未提交草稿" row marker. Submitting clears the entry.

## 3. WebSocket refresh contract

`connectWS(undefined, cb, { topics: ['sofa.run.events'] })` with a 300 ms trailing debounce
(`REFRESH_DEBOUNCE_MS`) is already the `078b` contract in `App.vue` and the old `DecisionsView`.
`onUnmounted` must clear the timer and `close()` the handle.

**Decision (anti-steal):** the loader records the previous pending id set, fetches with
`excludeWidgets: true`, and *only* changes `selectedCardId` when it is no longer present in the filtered
queue. New pending ids raise `newCardsBanner` (`N 张新高优待办已入列`) and never reorder the focused card.
Because the cockpit keeps instances mounted by key, the reload cannot wipe a draft either.

## 4. Deep-link resolution

`currentRoute` is a computed over `currentHref`, so the view watches
`() => [currentRoute.value.decisionId, runId, nodeAddr]`. Initial resolution must wait for the first
`listDecisions` payload, so the loader calls the same `resolveDeepLink()` after loading. A module-scope
`pinnedKey` string (`id|run|node`) dedups the `getDecision` call across the immediate watch, the
loader, and WebSocket reloads, guaranteeing exactly one request per distinct triple.

`getDecision(id, { runId, nodeAddr })` sends `?run=&node=`, which `handleGetDecision` accepts for the
`O(1)` single-node lookup (`080b`).

## 5. Narrow-screen media query

jsdom has no `matchMedia`; `App.vue` already guards with `typeof window.matchMedia === 'function'` and
uses `addEventListener?.('change', …)`. The view reuses that pattern with `(max-width: 1023px)` and
removes the listener in `onUnmounted`. Tests stub a minimal `MediaQueryList` (`{ matches }`) plus
`addEventListener`/`removeEventListener` no-ops.

## 6. Filter-state decisions

- Namespace filter is a single active namespace or `''` (all); clicking the active pill toggles it off.
- Category chips are the six controlled values (`release-gate` + the five agent categories), matching
  `DecisionCategory` in `web/src/api/types.ts`.
- Search is client-side across the fields named in the blueprint; no server round-trip, so the ISR-like
  responsiveness of `j`/`k` and typing is preserved.
- Sorting is client-side because the server ordering (`080b`) is an optimisation hint, not a contract
  for a locally filtered/triaged list.

## 7. Alternatives rejected

| Alternative | Why rejected |
|-------------|--------------|
| Lift drafts into the parent by editing 081a | 081a is frozen for this slice. |
| `v-if` per card in the cockpit | Destroys the component instance → half-typed draft lost, violating FR-081b-6/10. |
| Server-side search on every keystroke | Adds latency behind an `exclude_widgets` fetch and a new API parameter; not needed for ≤ hundreds of cards. |
| Fetch the whole queue for a pinned deep link | Violates the `O(1)` deep-link goal; a single `getDecision` with `run`+`node` is strictly cheaper. |

## 8. Deliberate deviations from the blueprint text

1. **Cockpit `:visible` gating.** The blueprint spells
   `:visible="card.card_id === selectedCardId && mobilePane === 'detail'"`. `mobilePane` is a
   *narrow-only* pane selector and stays `'list'` on desktop, so the literal expression keeps every
   desktop widget dormant and contradicts required test §6.1 (“expand the widget on the focused
   card”). Implemented instead as
   `isCockpitActive(card) = !pinned && card_id === selected && cockpitVisible`, where
   `cockpitVisible = !isNarrow || mobilePane === 'detail'` collapses to `true` on desktop. The
   single-iframe cap is unchanged: exactly one slot is active at a time and `visible=false` destroys
   081a's iframe.
2. **Pane hiding uses `v-show` + conditional testid, not `v-if`.** Destroying the cockpit subtree when
   returning to the narrow list pane would throw away half-typed drafts (FR-081b-6/10), so both panes
   stay mounted and the `data-testid` (`decision-queue` / `decision-cockpit`) is only exposed while the
   pane is on screen. Tests therefore still observe exactly one visible pane.
3. **Tag chips drive the search box.** §5.1 declares no `tagFilter`, and §5.2 already makes `#tags`
   searchable, so clicking a `#tag` chip writes the tag into `searchQuery` (click again to clear)
   instead of introducing an eleventh piece of filter state.
