# Implementation Plan: fix Actions tab overlap in `NodeInlinePanel`

**Feature Directory**: `specs/fix-issue27-inline-panel-overlap/`

**Tech Stack**: Vue 3 + TypeScript (`web/`), Vitest + Vue Test Utils (jsdom, `css: true`).

## Investigation

- `.inline-panel-body` is `display: flex; flex-direction: column; min-height: 0`.
- `.inline-panel-body.custom-scroll` adds `overflow-y: auto` — the tab body is the single scroller.
- `.conversation-stream` is `display: flex; flex-direction: column; min-height: 0` and every child
  of the body is `flex: 0 1 auto` (initial value). With `min-height: 0`, the stream can be
  compressed below its content height, so bubbles/`DecisionCardItem` cards paint over the sibling
  interject and rerun forms instead of the body scrolling.
- `NodeInspectorDrawer.vue` renders `.board-stream` with `max-height: 340px; overflow-y: auto`
  inside `.inspector-drawer` (a page-flow column with no height constraint, no `min-height: 0`,
  no `overflow: hidden`). Because the drawer never clamps its children, `.board-stream`'s own
  bounded scroller means no shrink-to-overlap is possible → audit result: no fix needed.
- Vitest runs with `css: true`, and `NodeDivergeModal.spec.ts` already asserts `flexShrink` from a
  real scoped SFC rule, so computed-style assertions are viable for this regression test.

## Approach

1. RED: add `web/src/components/NodeInlinePanel.overlap.spec.ts` that mounts `NodeInlinePanel`
   on the Actions tab and asserts (a) `.inline-board-stream` computed `flex-shrink: 0`,
   (b) `.inline-actions-bar` computed `flex-shrink: 0`, (c) `.conversation-stream` does not
   compute `min-height: 0px`, (d) `[data-testid="inline-panel-actions"]` is the vertical scroller
   (`overflow-y: auto`), (e) a second test mounts `NodeInspectorDrawer` and pins the audited
   contract: `.board-stream` is an independent bounded scroller and the drawer root does not clamp
   (no `overflow: hidden`, no `min-height: 0`).
2. GREEN (minimal production CSS, `web/src/components/NodeInlinePanel.vue` only):
   - `.conversation-stream`: add `flex: 0 0 auto;`, drop `min-height: 0;`.
   - `.inline-actions-bar`: add `flex: 0 0 auto;`.
   - `.inline-panel-body.custom-scroll > *`: add `flex-shrink: 0;` structural guard.
3. `NodeInspectorDrawer.vue`: no change (audit documented in `spec.md` FR-6 and pinned by the test).
4. Verify: `npm run typecheck`, `npx vitest run`, `npm run build` in `web/`, plus
   `go run ./scripts/check-go-quality.go`.

## Risks

- Making tab-body children non-shrinkable is exactly what enables body scrolling, but the Logs tab
  relies on `min-height: 0` on `.inline-panel-body` (kept) so `LogTable` can still fill and scroll.
  The `.custom-scroll` selector does not apply to `.inline-panel-logs-body`.
- No JSX/template change, so no runtime behaviour change beyond layout.
