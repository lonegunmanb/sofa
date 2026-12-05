# Tasks: 081a Decision Card Brief, Ticketed Sandbox Widget & Multi-Question Forms

TDD order: every RED task precedes its GREEN implementation task. No `[NEEDS CLARIFICATION]`.

## Story 1 — API types & client helpers

- [x] T1.1 RED: `DecisionCardItem.spec.ts` imports `DecisionQuestion`, `DecisionAnswer`,
  `DecisionContextSnapshot` and mounts a card carrying `category`/`tags`/`snapshot`; observed
  TypeScript "has no exported member" and an empty brief region.
- [x] T1.2 GREEN: add `DecisionCategory`, `DecisionQuestion`, `DecisionAnswer`,
  `DecisionContextSnapshot` and optional `DecisionCard`/`RespondDecisionPayload` fields to
  `web/src/api/types.ts`.
- [x] T1.3 RED: spec calls `getDecision`, `mintDecisionWidgetTicket`, `buildDecisionWidgetUrl` and
  `listDecisions({namespace, category, tag, priority, excludeWidgets})`; observed
  "does not provide an export named …".
- [x] T1.4 GREEN: add the four helpers/params to `web/src/api/client.ts` with the exact 080b routes
  and relative URLs.

## Story 2 — Self-contained zero-click brief

- [x] T2.1 RED: `renders category, tags, context, recommended reason, blocking chain and snapshot
  evidence in the brief` fails: no `[data-testid="decision-brief-…"]` node.
- [x] T2.2 GREEN: render `decision-brief-<card_id>` with category/tags/priority/namespace, escaped
  `context`, `recommended_reason`, and the two-column snapshot (`node_kind`, `work_branch`, short
  `commit_sha`, `recent_human_context` / `blocking_nodes` or `0 downstream`, `completed`,
  `test_evidence`).

## Story 3 — Structured multi-question form

- [x] T3.1 RED: `emits answers keyed by question id and blocks submit until every question is
  answered` fails: no `question-option-…` controls and no `answers` payload.
- [x] T3.2 GREEN: render radio/checkbox groups per `multi_select`, `option_hints` subtitles,
  per-question notes, `recommended` badge, disable submit until complete, and emit
  `{answers: {[id]: {selected_options?, text?}}}`.
- [x] T3.3 RED: `ANSWERED multi-question card echoes the structured answers` fails.
- [x] T3.4 GREEN: render the structured `card.answers` read-only summary.

## Story 4 — Ticketed zero-egress sandbox widget

- [x] T4.1 RED: `mounts a ticketed sandbox iframe and never allows same-origin` fails: no
  `decision-widget-iframe`.
- [x] T4.2 GREEN: mint on expand (`ticketReqSeq` race guard) and render
  `sandbox="allow-scripts"` + `referrerpolicy="no-referrer"` + `loading="lazy"` with a relative
  `/api/v1/runs/.../decisions/.../widget?ticket=...` URL; `visible=false`/collapse/`ANSWERED`
  unmounts and aborts stale mints; mint failure falls back to `srcdoc` `widget_html`, else a neutral
  message.
- [x] T4.3 RED: `applies only the exact source+origin+type resize message with clamp and throttle`
  fails.
- [x] T4.4 GREEN: bind a `window` `message` listener, validate `source === iframe.contentWindow`,
  `origin === 'null'`, `type === 'sofa-widget-resize'`, numeric `height`; clamp 140–560 px, drop
  `< 4 px` deltas, throttle to 150 ms, remove the listener on unmount.
- [x] T4.5 RED: `ignores hostile resize and respond messages` fails.
- [x] T4.6 GREEN: hard-reject wrong origin/source/type and never emit `respond` from a widget message.

## Story 5 — Legacy 060e compatibility, quick-adopt & trap red line

- [x] T5.1 RED: `legacy single-question card still emits selected_option/answer_text` and
  `quick-adopt-recommended-…` cases fail.
- [x] T5.2 GREEN: keep the legacy template branch unchanged under `!hasStructuredQuestions`, add the
  non-trap quick-adopt button, and show `recommended_reason` next to the recommended option without
  auto-submitting.
- [x] T5.3 RED: `trap card shows neither custom answer nor quick-adopt` fails.
- [x] T5.4 GREEN: gate both `Other (Custom answer)` and quick-adopt behind `!isTrap`.

## Story 6 — Verification gates

- [x] T6.1 `npm --prefix web test -- --run src/components/DecisionCardItem.spec.ts` green.
- [x] T6.2 `npm --prefix web test -- --run` full suite green.
- [x] T6.3 `npm --prefix web run typecheck` green.
- [x] T6.4 `go run ./scripts/build-webui.go` green (last step touching web output).
- [x] T6.5 `go test ./internal/webui/... ./cmd/... -count=1`, `gofmt -l .`, `go vet ./...`,
  `go test ./... -count=1` green.
- [x] T6.6 `git status` shows exactly the four frontend files plus this spec directory.

## RED output (recorded before implementation)

`npm --prefix web test -- --run src/components/DecisionCardItem.spec.ts` after only the spec +
types/client scaffolding, before any `DecisionCardItem.vue` change:

```
 Tests  11 failed | 22 passed (33)
```

Representative first-failure reasons (each matched its intended RED cause):

- brief: `Cannot call element on an empty DOMWrapper` for `[data-testid="decision-brief-dec-brief-1"]`
  (no brief region rendered at all).
- structured form: `[data-testid="decision-multi-form-dec-multi-1"]` absent → `expected false to be true`.
- widget: `[data-testid="decision-widget-box"]` / `decision-widget-iframe` absent; `/widget-ticket`
  never requested.
- quick-adopt: `quick-adopt-recommended-dec-adopt-1` absent.
- answered echo: `decision-answers-dec-multi-1` absent.

## GREEN output (recorded after implementation)

```
npm --prefix web test -- --run src/components/DecisionCardItem.spec.ts
 Tests  33 passed (33)

npm --prefix web test -- --run
 Test Files  26 passed (26)
      Tests  410 passed (410)

npm --prefix web run typecheck      -> clean (tsc --noEmit, no output)
go run ./scripts/build-webui.go     -> ✓ built, Synced web/dist -> internal/webui/dist
go test ./internal/webui/... ./cmd/... -count=1 -> ok
gofmt -l .                          -> empty
go vet ./...                        -> clean
go test ./... -count=1              -> all ok
```

## Scope verification

`git status --porcelain` shows only `web/src/components/DecisionCardItem.vue` plus the regenerated
`internal/webui/dist/**` hashes from `go run ./scripts/build-webui.go`. `web/src/api/types.ts`,
`web/src/api/client.ts`, `web/src/components/DecisionCardItem.spec.ts` and this spec directory were
already captured by the host in earlier checkpoints; no forbidden file (DagCanvas, NodeInlinePanel,
LogTable, RunDetailView, DecisionsView, router, new `.vue`, backend Go) was touched.
