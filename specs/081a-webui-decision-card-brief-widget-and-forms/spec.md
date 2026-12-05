# Feature Specification: Decision Card Self-Contained Brief, Ticketed Sandbox Widget & Multi-Question Forms

**Feature Branch**: `081a-webui-decision-card-brief-widget-and-forms`
**Slice**: Stage 6 Batch 14 (1 of 2)
**Status**: Implemented
**Blueprint**: `docs/stage6/081a-webui-decision-card-brief-widget-and-forms.md` (wins over this spec on conflict)

## Problem

A decision card today shows a question, a free-form note, and a flat option list. An operator has to
leave the card to reconstruct what the node was doing (DAG page, diary, logs), never sees the
agent's `recommended_reason`, cannot answer the structured multi-question form the 080a protocol now
supports, and cannot view the agent-authored concept widget that 080b already offloads to the blob
store behind a short-lived ticket. The decision board is a triage surface; it must be readable in
place and must never widen the untrusted-HTML attack surface.

## User Scenarios

1. **Operator reads a card without leaving it.** The card renders category, tags, priority and
   namespace, the required `context` trigger facts, the agent's `recommended_reason`, and a two-column
   host-observed snapshot: left (`node_kind`, `work_branch`, short `commit_sha`,
   `recent_human_context`), right (downstream `blocking_nodes` or a `0 downstream` hint, the newest
   checkpoint's `completed` and `test_evidence`).
2. **Operator answers a multi-question card.** When `questions[]` is present the card renders one
   control group per question: checkboxes for `multi_select: true`, radios otherwise, a per-question
   note, and `option_hints` subtitles. Submit stays disabled until every question has a selected
   option or a note, and emits `answers: {question_id: {selected_options, text}}`.
3. **Operator answers a legacy single-question card.** When `questions[]` is absent/empty the exact
   060e path is preserved: declared radios, `Other (Custom answer)` on non-trap cards,
   `selected_option` + `answer_text` payload, and trap cards never render the custom option.
4. **Operator adopts the recommendation explicitly.** A recommended option shows
   `recommended_reason`; a non-trap single-question card offers a `quick-adopt-recommended-<id>`
   button. Nothing is ever auto-submitted.
5. **Operator opens the concept widget.** Only when `has_widget` is true, and only when expanded,
   the card mints a scoped ticket via `POST /api/v1/runs/{run_id}/decisions/{card_id}/widget-ticket`
   and mounts the ticketed content URL in a sandboxed iframe. Collapsing, hiding, or the card leaving
   `PENDING` unmounts the iframe and aborts the in-flight ticket request.
6. **A hostile widget cannot escape or spoof a decision.** Iframe attributes are exactly
   `sandbox="allow-scripts"` and `referrerpolicy="no-referrer"` (no `allow-same-origin`, no
   `allow-popups`, no `allow-top-navigation`, no `allow-forms`). Resize messages are accepted only
   from the exact iframe window, only from origin `"null"`, only for
   `{type: 'sofa-widget-resize', height}`, clamped to 140–560 px, ignored under a 4 px delta, and
   applied at most once per 150 ms. A forged `respond` message is ignored.

## Functional Requirements

- **FR-1** `web/src/api/types.ts` adds `DecisionCategory`, `DecisionQuestion`, `DecisionAnswer`,
  `DecisionContextSnapshot`, and optional additive `DecisionCard` fields mirroring the Go JSON tags
  exactly; `RespondDecisionPayload` gains optional `answers`.
- **FR-2** `web/src/api/client.ts` adds `getDecision(id, opts?)`, `mintDecisionWidgetTicket(runId,
  cardId, nodeAddr?)`, `buildDecisionWidgetUrl(runId, cardId, ticket?)`, and extends
  `listDecisions` with `namespace`, `category`, `tag`, `priority`, `exclude_widgets`. All URLs stay
  relative to the existing API base.
- **FR-3** `DecisionCardItem.vue` renders the brief, structured forms, recommendation rationale,
  and the ticketed widget inline (no new SFC).
- **FR-4** The legacy 060e DOM (`data-testid` values and payload shapes) is byte-for-byte preserved
  when `questions[]` is absent.
- **FR-5** Trap cards (`trap_human`, `trap_pr_closed`) never render `Other (Custom answer)` and never
  render the quick-adopt button.
- **FR-6** `visible?: boolean` (default `true`) and `inTimeline?: boolean` (default `false`) are
  optional props so all existing consumers (`DecisionsView.vue`, `NodeInlinePanel.vue`,
  `NodeInspectorDrawer.vue`) keep compiling and rendering unchanged.
- **FR-7** The untrusted widget is never injected with `v-html`; the only fallback path is a
  `srcdoc` iframe carrying the same sandbox plus a zero-egress CSP meta tag, or a neutral
  "preview unavailable" message.

## Non-Functional Requirements

- **NFR-1** Zero network egress from the widget: the sandbox has no `allow-same-origin`, so its
  origin is opaque `"null"`, and the server response carries `ArtifactPreviewCSP` with
  `connect-src 'none'`.
- **NFR-2** Deterministic, network-free tests: `fetch` is stubbed with `vi.stubGlobal`, timers use
  `vi.useFakeTimers()` for the 150 ms throttle.
- **NFR-3** Option labels are at least 44 px tall for touch, and the iframe is width-100 % with a
  narrow-screen max height of `min(420px, 55dvh)`.

## Out of Scope

- **No** `DagCanvas.vue`, `NodeInlinePanel.vue`, `LogTable.vue`, `RunDetailView.vue`,
  `DecisionsView.vue`, or `router.ts` changes (owned by slice 000 / 081b).
- **No** new `.vue` component file (the widget preview lives inside `DecisionCardItem.vue`).
- **No** backend, `internal/server/**`, `internal/webui/dist` hand edits, `.git/**`, or `.sofa/**`
  changes. `internal/webui/dist` is only regenerated by `go run ./scripts/build-webui.go`.
- **No** persistence of unsaved drafts, filter UI, or deep-link routing (081b).

## Acceptance Criteria

1. `npm --prefix web test -- --run src/components/DecisionCardItem.spec.ts` passes (RED first).
2. `npm --prefix web test -- --run` (full suite) passes, proving existing consumers are intact.
3. `npm --prefix web run typecheck` passes.
4. `go run ./scripts/build-webui.go` then `go test ./internal/webui/... ./cmd/... -count=1`,
   `gofmt -l .`, `go vet ./...`, `go test ./... -count=1` pass.
5. Exactly four frontend files plus this spec directory changed; no forbidden file touched.
