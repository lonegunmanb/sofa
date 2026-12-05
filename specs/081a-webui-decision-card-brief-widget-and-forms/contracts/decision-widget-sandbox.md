# Contract: Decision Widget Sandbox & Ticket Protocol

**Scope**: `web/src/components/DecisionCardItem.vue` + `web/src/api/client.ts` against the existing
080b server routes. No backend change is introduced by this slice.

## 1. Ticket mint (`client.mintDecisionWidgetTicket`)

```ts
mintDecisionWidgetTicket(runId, cardId, nodeAddr?) =>
  POST /api/v1/runs/{encodeURIComponent(runId)}/decisions/{encodeURIComponent(cardId)}/widget-ticket
       [?node_addr={encodeURIComponent(nodeAddr)}]
```

- Response `{ ticket: string, expires_at: string }` (RFC 3339).
- The server scopes the ticket to exactly `(run_id, "decision-widget:" + card_id)` and defaults it to
  a 5-minute TTL.
- A `404` means the card genuinely has no widget; the UI falls back to `widget_html` if present,
  otherwise shows a neutral unavailable message.

## 2. Content URL (`client.buildDecisionWidgetUrl`)

```ts
buildDecisionWidgetUrl(runId, cardId, ticket?) =>
  `/api/v1/runs/{runId}/decisions/{cardId}/widget` + (ticket ? `?ticket=${encodeURIComponent(ticket)}` : '')
```

- Always relative to the dashboard origin; no host is ever hard-coded.
- The server responds with `ArtifactPreviewCSP`, `Origin-Agent-Cluster: ?1`,
  `Referrer-Policy: no-referrer`, `X-Content-Type-Options: nosniff`,
  `Cache-Control: private, no-store`.
- `ArtifactPreviewCSP` pins `default-src 'none'; connect-src 'none'; form-action 'none'`, so the
  document can execute inline script but cannot reach the network.

## 3. Iframe invariants (non-negotiable)

```html
<iframe
  sandbox="allow-scripts"
  referrerpolicy="no-referrer"
  loading="lazy"
  :src="widgetSrc"
/>
```

- `allow-scripts` is the **only** sandbox token.
- `allow-same-origin` is forbidden: without it the document origin is opaque `"null"`, so it cannot
  read dashboard storage/cookies or post same-origin requests.
- `allow-popups`, `allow-top-navigation`, `allow-forms`, `allow-modals` are forbidden.
- `loading="lazy"` and a single mount are required; collapsing/hiding/`ANSWERED` unmounts it.
- `widget_html` is never injected through `v-html`. The only fallback is a `srcdoc` iframe with the
  same sandbox tokens, `referrerpolicy="no-referrer"`, and an injected
  `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data: blob:; connect-src 'none'; form-action 'none'">`.

## 4. Mount lifecycle

```
shouldMountIframe = hasWidget && widgetExpanded && visible !== false
```

- Initial `widgetExpanded` is `true` only when `status === 'PENDING'`; historical
  `ANSWERED`/`INVALIDATED` cards start collapsed.
- On `false → true`, increment `ticketReqSeq`, mint, and accept the result only when
  `seq === ticketReqSeq` and the iframe is still mounted.
- On `true → false`, increment `ticketReqSeq`, clear `widgetSrc`, and `v-if` removes the iframe.
- A card transitioning out of `PENDING` collapses the widget.

## 5. `postMessage` resize protocol

Accepted message shape:

```ts
{ type: 'sofa-widget-resize', height: number }
```

Validation, in order:

1. `event.source === iframe.contentWindow` — identity, not just origin.
2. `event.origin === 'null'` — the opaque sandbox origin.
3. `event.data` is an object with `type === 'sofa-widget-resize'` and a finite numeric `height`.

Application rules:

- Clamp `height` to `[140, 560]` px.
- Drop the message when `|clamped - currentHeight| < 4` px.
- Drop the message when fewer than `150 ms` elapsed since the last applied resize.
- Any other `type` (including `respond`, `selected_option`, `approve`) is ignored — the widget can
  never drive a decision.

The listener is attached once on component mount and removed on unmount.

## 6. Height / responsive clamps

- JS clamp: `140 ≤ height ≤ 560`.
- CSS: `width: 100%`; on viewports `< 768px`, `max-height: min(420px, 55dvh)` so a long widget never
  swallows mobile scroll gestures.
- Option rows keep `min-height: 44px` for touch targets.
- The submit action bar reserves `env(safe-area-inset-bottom, 0px)`.

## 7. `respond` payloads

```ts
// structured (questions present)
{ run_id, node_addr, answers: { [questionId]: { selected_options?: string[], text?: string } } }

// legacy (no questions)
{ run_id, node_addr, selected_option?: string, answer_text: string }

// quick-adopt (non-trap, single-question)
{ run_id, node_addr, selected_option: card.recommended, answer_text: string }
```

Trap cards never render `Other (Custom answer)` or quick-adopt.
