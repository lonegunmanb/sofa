# Data Model — 081b

## 1. `ParsedRoute` (router)

```ts
export interface ParsedRoute {
  name: 'runs' | 'run-detail' | 'decisions' | 'workers' | 'settings'
  runId?: string       // /runs/{id} or /decisions/{id}?run=/run_id=
  nodeAddr?: string    // /runs/{id}?node= or /decisions/{id}?node=/node_addr=
  decisionId?: string  // /decisions/{card_id}, decoded exactly once
}
```

Invariants:
- Bare `/decisions` never carries `decisionId`/`runId`/`nodeAddr` (legacy byte-compatibility).
- Decisions with a blank id (`/decisions/`) degrade to `{ name: 'decisions' }`.
- `runId`/`nodeAddr` are trimmed; blank values are omitted.

## 2. Filter state (view)

| State | Type | Default | Meaning |
|-------|------|---------|---------|
| `statusFilter` | `DecisionCardStatus \| ''` | `'PENDING'` | Server-side status filter (`''` = all). |
| `namespaceFilter` | `string` | `''` | Active namespace pill (`''` = all). |
| `priorityFilter` | `'ALL' \| 'P0' \| 'P1' \| 'P2'` | `'ALL'` | Blast-radius pill. |
| `categoryFilter` | `DecisionCategory \| ''` | `''` | Controlled domain chip. |
| `searchQuery` | `string` | `''` | Case-insensitive substring over question/context/node/run/#tags/branch. |

Filtered list is derived (`computed`), never stored, so a WebSocket reload cannot desynchronise it.

## 3. `draftsByCard`

```ts
type DraftTouch = { touched: boolean }
const draftsByCard = ref<Record<string, DraftTouch>>({})
```

- Written by a capture-phase `input`/`change` listener on the cockpit wrapper for the **active** card.
- Read by queue rows to render `未提交草稿` (`data-testid="decision-draft-marker-{id}"`).
- Deleted when the card is submitted successfully.
- The actual field values stay inside the frozen `DecisionCardItem` instance (that is why the cockpit
  uses `v-show` + stable keys instead of `v-if`).

## 4. `mobilePane` state machine

```
list --tap row / deep link / j|k--▶ detail --back nav / empty queue--▶ list
```

| Event | Desktop (`>= 1024px`) | Narrow (`< 1024px`) |
|-------|-----------------------|---------------------|
| Mount bare `/decisions` | both panes rendered | `list` |
| Mount `/decisions/{id}` | cockpit focused | `detail` (first paint) |
| Tap a queue row | focus changes | `detail` |
| `j` / `k` | focus changes | `detail` |
| Submit & Next (non-empty queue) | focus changes | stays `detail` |
| Submit & Next (empty queue) | empty cockpit | `list` |
| `mobile-decision-nav` back | n/a (hidden) | `list` |

`isNarrow` is driven by a guarded `window.matchMedia('(max-width: 1023px)')`; absent matchMedia means
desktop.

## 5. Selection / pinned state

| State | Type | Notes |
|-------|------|-------|
| `cards` | `shallowRef<DecisionCard[]>` | Raw server rows after local-drop pruning. |
| `selectedCardId` | `string` | The focused queue card. |
| `pinnedCard` | `shallowRef<DecisionCard \| null>` | Deep-linked card that is not in the filtered queue; rendered read-only. |
| `pinnedKey` | `string` (module scope) | `id\|run\|node` of the last `getDecision` attempt; dedup guard. |
| `submittedCardIds` | `Set<string>` | Locally dropped ids so a stale reload cannot resurrect a just-answered card; pruned once the server stops returning it. |
| `newCardsBanner` | `string` | Non-blocking "N 张新高优待办已入列" notice. |

`activeCard = pinnedCard ?? filtered.find(id === selectedCardId) ?? null`.

## 6. Cockpit stash

```
filteredCards ──v-for(:key=card_id)──▶ <div v-show="isActive" data-testid=active?cockpit-card:cockpit-stash>
                                          └── <DecisionCardItem :visible="isActive && paneVisible" />
pinnedCard ──────────────────────────▶ <div data-testid="decision-cockpit-pinned">
                                          └── <DecisionCardItem :submitting="true" :visible="paneVisible" />
```

Guarantees:
- Exactly one `decision-cockpit-card` node exists (the active queue card) unless a pin is shown.
- At most one `DecisionCardItem` receives `visible=true` at any time → at most one widget iframe.

## 6. Funnel ↔ selection invariant (QC-001)

`filteredCards` is the single source of truth for what the cockpit may show, so the selection is a
*derived* value with one legality rule:

- If `filteredCards` still contains `selectedCardId`, nothing happens (this is what keeps `j`/`k`,
  draft preservation and WebSocket refreshes stable — a newly arrived P0 never steals focus).
- Otherwise the selection re-anchors to `filteredCards[0]`, i.e. the highest-priority survivor under
  the active funnel ordering (P0 > P1 > P2 → `blocking_count` desc → `created_at` asc → `card_id`).
- An empty funnel clears the selection.

The re-anchor is mirrored into the URL **only when the page owns it** — `ownsDecisionUrl()` is true
when the route carries no `decisionId` or carries exactly the current `selectedCardId`. A foreign
`decisionId` (a pinned read-only card, or one still being fetched) is never rewritten, otherwise a
funnel change would silently corrupt a shareable deep link. `pinnedCard` short-circuits the whole
rule: only the explicit `decision-deeplink-back` button clears a pin.
