# Feature Specification: fix Actions tab overlap in `NodeInlinePanel` (flex-shrink collapse)

**Feature Directory**: `specs/fix-issue27-inline-panel-overlap/`

**Created**: 2026-12-08

**Status**: Implemented by this slice

**Issue**: GitHub Issue #27 — `bug(webui): Actions tab forms overlap DecisionCardItem in NodeInlinePanel due to flex-shrink on .conversation-stream`

## Problem

The Actions tab of `web/src/components/NodeInlinePanel.vue` renders one vertical scroller
(`.inline-panel-body.custom-scroll`, `display: flex; flex-direction: column; overflow-y: auto`)
whose children are the `.inline-actions-bar`, the `.conversation-stream` (board bubbles and
`DecisionCardItem` cards), the archived `<details>` section, the interject form and the rerun form.

`.conversation-stream` declares `min-height: 0`, so it is both shrinkable and explicitly allowed to
collapse below its content height. Every child keeps the default `flex: 0 1 auto`, so when the sum
of the children's intrinsic heights exceeds the tab body height (long board history, several
decision cards, the two forms), the flex algorithm shrinks them instead of letting the body scroll.
The board bubbles and `DecisionCardItem` cards are therefore painted on top of the interject/rerun
forms: the clickable decision buttons and the textarea overlap, so answering a card or typing a
message hits the wrong control.

## Behavioural requirements

1. **FR-1** — `.conversation-stream` in `NodeInlinePanel.vue` MUST NOT shrink: it keeps its
   intrinsic (content) height so the tab body scrolls instead (`flex: 0 0 auto`, no
   `min-height: 0`).
2. **FR-2** — `.inline-actions-bar` MUST NOT shrink (`flex: 0 0 auto`) so the "Diverge from this
   node" row always keeps its full height.
3. **FR-3** — Every direct child of a scroll-owning tab body MUST be non-shrinkable:
   `.inline-panel-body.custom-scroll > * { flex-shrink: 0; }`. This is the structural guard: any
   future child added to Config / Diary / Actions cannot reintroduce the overlap.
4. **FR-4** — Exactly one vertical scroller per tab is preserved: the tab body keeps
   `overflow-y: auto` and `.node-inline-panel` keeps `overflow: hidden`; the Logs tab
   (`.inline-panel-logs-body`) keeps `overflow: hidden` for the embedded `LogTable`.
5. **FR-5** — The Logs tab is unaffected: `LogTable` remains the only scroller there and the tab
   body's `min-height: 0` chain (`min-height: 0` on `.node-inline-panel`, `.inline-panel-body`) is
   kept, because those elements must be allowed to shrink inside the inline card.
6. **FR-6** — `web/src/components/NodeInspectorDrawer.vue` is audited for the same pattern. Its
   board conversation is an independently bounded scroller (`.board-stream`,
   `max-height: 340px; overflow-y: auto`) inside an unconstrained page-flow column, so the overlap
   cannot occur and no production CSS change is required; a regression test pins that contract.

## Non-goals

- No change to `DecisionCardItem.vue`, `DagCanvas.vue`, `RunDetailView.vue`, `web/src/api/**`, any Go
  package, or the checked-in `web/dist` / `internal/webui/dist` bundles.
- No new dependency, no API/schema change, no visual redesign of the Actions tab.

## Acceptance criteria

- Vitest: `web/src/components/NodeInlinePanel.overlap.spec.ts` asserts the computed
  `flex-shrink` of the board stream and action bar is `0`, that `.conversation-stream` no longer
  declares `min-height: 0`, that the actions body is the vertical scroller, and that the drawer
  audit contract holds.
- `npm run typecheck`, `npx vitest run`, `npm run build` all pass in `web/`.
- `go run ./scripts/check-go-quality.go` passes.
