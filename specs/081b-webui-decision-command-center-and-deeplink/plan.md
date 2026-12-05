# Implementation Plan — 081b

## 1. Constitution check

| Principle | Verification |
|-----------|--------------|
| I. Spec-First | `spec.md`, this plan, `research.md`, `data-model.md`, `contracts/`, `tasks.md` are authored before production edits. |
| II. Strict TDD | Every behaviour has a RED task in `tasks.md` immediately followed by its GREEN task; observed failure text is recorded. |
| III. Pure core boundaries | Only the Vue router/state layer changes. No backend, no container, no Actor boundary touched. |
| IV. Runtime enforcement | The concept widget still renders only inside 081a's sandboxed iframe; `visible=false` unmounts it, so the single-iframe cap is enforced by the frozen component, not by prompt text. |
| V. Parity | The page consumes the same REST/WS contract as the CLI; no second source of truth. |
| VI. Surgical sizing | Single-purpose slice: 2 router files + 2 view files + the embedded `dist` rebuild. No HCL, no Actor, no API change. |

**Result**: PASS — no complexity-tracking exception required.

## 2. Technical context

- Vue 3.5 `<script setup lang="ts">`, `shallowRef` for the card list, `computed` for the filter funnel.
- Vitest 3 + Vue Test Utils 2 + jsdom (`web/vite.config.ts` already uses `environment: 'jsdom'`).
- Router is a realm singleton (`globalThis.__sofaRouterState__`) so tests may reset it.
- `DecisionCardItem.vue` (081a) is frozen: props `card`, `submitting`, `visible`, `inTimeline`; emit
  `respond(cardId, payload)`. Draft preservation therefore relies on keeping the component instance
  mounted (`v-show` + stable `:key`), not on lifting state.

## 3. File map

| File | Change |
|------|--------|
| `web/src/router.ts` | `decisionId` on `ParsedRoute`; `/decisions/{id}` parsing with alias queries; `replaceDecisionUrl` + `buildDecisionShareUrl` over one builder. |
| `web/src/router.spec.ts` | Extend with deep-link parsing, alias, round-trip and replace-state tests; keep every existing test. |
| `web/src/views/DecisionsView.vue` | Rewrite as left triage queue + single-focus cockpit with the mount-once stash, filters, search, `j`/`k`, submit-and-next, copy link, DAG jump, pinned fallback, narrow master-detail. |
| `web/src/views/DecisionsView.spec.ts` | New suite covering AC-4…AC-10. |
| `specs/081b-…/**` | Spec Kit artifacts + TDD task log. |
| `internal/webui/dist/**` | Regenerated only by `go run ./scripts/build-webui.go`. |

## 4. Risks & mitigations

| Risk | Mitigation |
|------|------------|
| Re-rendering the list on every WebSocket frame wipes a half-typed draft | Stable `:key` + `v-show` stash (never `v-if` in the cockpit) + never reset `selectedCardId` while it is still queued. |
| More than one widget iframe on screen | Only the focused card passes `visible=true`; 081a destroys the iframe on `visible=false`. Asserted in the suite. |
| Deep link triggers a `getDecision` request on every loader tick | Dedup by the exact `(id, run, node)` triple in `pinnedKey`. |
| Alias queries (`run_id`/`node_addr`) drift from the canonical ones | One `parsePath` branch reads both; one href builder writes only `run`/`node`. |
| jsdom lacks `matchMedia` and `clipboard` | Guard both with `typeof`/optional chaining; tests stub only what they need. |
| `decodeURIComponent` throws on stray `%` | `safeDecode` wraps the single decode in `try/catch` and falls back to the raw segment. |

## 5. Rollout

No migration. The embedded dashboard is rebuilt from `web/dist` into `internal/webui/dist` with the
existing script; `.keep` is preserved by the script.
