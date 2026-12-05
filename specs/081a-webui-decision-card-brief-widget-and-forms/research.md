# Research: 081a Decision Card Brief, Widget & Forms

## Investigated Sources

1. `docs/stage6/081a-webui-decision-card-brief-widget-and-forms.md` — authoritative acceptance
   contract (four-file boundary, behaviour, five TDD cases).
2. `docs/stage6/decision-command-center-design.md` §2.3 (zero-egress CSP + ticketed widget),
   §2.4 (blob offload + snapshot field rules), §5.1 (brief/form/iframe rules).
3. `internal/server/handlers.go`
   - `decisionCardView` (line ~1618) embeds `node.DecisionCard` and adds `namespace`, `priority`,
     `blocking_count`, `blocking_nodes`.
   - `handleGetDecision` (~2178) reads `run`/`run_id` and `node`/`node_addr` aliases plus
     `exclude_widgets`.
   - `handleMintDecisionWidgetTicket` (~2210) is `POST` on
     `/api/v1/runs/{run_id}/decisions/{card_id}/widget-ticket` and accepts `node_addr`/`node`.
   - `handleDecisionWidgetContent` (~2245) serves the ticketed HTML under `ArtifactPreviewCSP`,
     `Origin-Agent-Cluster: ?1`, `Referrer-Policy: no-referrer`, `X-Content-Type-Options: nosniff`,
     `Cache-Control: private, no-store`.
   - `handleListDecisions` (~1838) accepts `namespace`, `category`, `tag`, `priority`,
     `exclude_widgets`, `count_only`.
   - `handleRespondDecision` (~1963) accepts `run_id`, `node_addr`, `selected_option`,
     `answer_text`, and `answers map[string]node.DecisionAnswer`.
4. `internal/actor/node/types.go` — `DecisionAnswer{selected_options?, text?}`,
   `DecisionContextSnapshot{node_kind, work_branch?, commit_sha?, last_checkpoint_seq, completed?,
   test_evidence?, recent_human_context?}`, `DecisionCard` additive fields, and
   `session.DecisionQuestion{id, question, options?, option_hints?, multi_select?}` from
   `internal/session/diary.go`.
5. `internal/actor/node/actor.go` `validateDecisionAnswers` — every submitted question id must be
   declared, options must be declared, at most one selection on a single-select question, and at
   least one answer overall is required. This is why the UI requires *each* question to be answered
   (stricter than the server floor, never looser).
6. Existing component `web/src/components/ArtifactSandboxPreview.vue` — the established
   `sandbox="allow-scripts"` + `referrerpolicy="no-referrer"` pattern and relative `/api/v1/...`
   ticket URL construction are reused rather than re-invented.

## Key Findings / Decisions

- **URL shapes are exactly relative.** `buildDecisionWidgetUrl` mirrors
  `mintPreviewUrl`: `/api/v1/runs/{runId}/decisions/{cardId}/widget?ticket=...`.
- **`node_addr` is optional on mint** because `handleMintDecisionWidgetTicket` resolves the owning
  node when omitted; the card still passes `card.node_addr` to keep the lookup O(1).
- **No `allow-same-origin`.** The sandboxed document's origin is `"null"`, so the `postMessage`
  guard must compare against the literal string `'null'`.
- **Origin belongs to the sender, not the iframe.** jsdom and browsers both expose `event.origin`;
  trusting `event.source` alone would let a same-page script spoof a decision, so both checks are
  required.
- **Throttle uses `Date.now()`** so `vi.useFakeTimers()` + `vi.setSystemTime()` make the 150 ms
  window deterministic without real sleeps.
- **Draft preservation across the split form** lives in component-local state keyed by question id;
  081b owns cross-card draft persistence, so no `initialDraft` prop is added here.
- **`inTimeline` is accepted but behaviour-neutral** for now (adds a class only), because
  `NodeInlinePanel.vue`/`NodeInspectorDrawer.vue` are out of scope and must keep working untouched.

## Risks & Mitigations

| Risk | Mitigation |
| --- | --- |
| Breaking 060e tests by refactoring the template | Keep the legacy branch verbatim under `v-if="!hasStructuredQuestions"`; run the full suite. |
| Stale ticket after fast toggling | Monotonic `ticketReqSeq`; stale results discarded before assigning `widgetSrc`. |
| `iframe.contentWindow` null in jsdom | Iframe test mounts with `attachTo: document.body`; hostile-source tests send `source: window`. |
| Widget HTML XSS | Never `v-html`; fallback is a `sandbox="allow-scripts"` `srcdoc` iframe with `connect-src 'none'`. |
| Unbounded height growth | Hard clamp 140–560 px + 4 px deadband + 150 ms throttle. |
