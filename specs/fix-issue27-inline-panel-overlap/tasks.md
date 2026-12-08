# Tasks: fix Actions tab overlap in `NodeInlinePanel`

**Feature**: `specs/fix-issue27-inline-panel-overlap/`

Legend: `[P]` = parallelisable with the sibling task. Every test task precedes the implementation
task that makes it pass (Constitution Principle II).

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md`, `plan.md`, `tasks.md` before any production edit.
- [x] T002 Record the `web/` baseline. The workspace was reset before this slice, so no separate
  pre-edit full-suite run was captured; the post-change run is `29 files / 539 tests passed`, of
  which `4` are the new spec file, i.e. all `535` pre-existing assertions still pass unchanged.

## Phase 2 — RED tests

- [x] T003 [P] `web/src/components/NodeInlinePanel.overlap.spec.ts`: mount the panel with a
  `WAITING_HUMAN` detail carrying board history + a `PENDING` card, open the Actions tab, and
  assert `.inline-board-stream` (`.conversation-stream`) computes `flex-shrink: 0`,
  `flex-basis: auto` and no `min-height: 0px`.
- [x] T004 [P] Same spec: assert `.inline-actions-bar` computes `flex-shrink: 0`, and that
  `[data-testid="inline-panel-actions"]` stays the single vertical scroller (`display: flex`,
  `flex-direction: column`, `overflow-y: auto`) while the stream itself does not scroll.
- [x] T005 [P] Same spec: assert the structural guard — every direct child of the Actions tab body
  computes `flex-shrink: 0`, so a newly added child cannot reintroduce the overlap, and the
  `DecisionCardItem` host (`inline-decision-dec-1`) still renders inside the stream.
- [x] T006 [P] Same spec: pin the `NodeInspectorDrawer` audit — `.board-stream` is an independent
  bounded scroller (`overflow-y: auto`, `max-height: 340px`, no `min-height: 0px`) and the drawer
  root is a page-flow column that does not clamp its children (`overflow` not `hidden`,
  `min-height` not `0px`).
- [x] T007 Run `npx vitest run src/components/NodeInlinePanel.overlap.spec.ts` and record the RED
  output.

### RED evidence (T007)

- Before the SFC edit: `Tests 3 failed | 1 passed (4)`.
  - `keeps the board stream at its intrinsic height…` → `expected '' to be '0'` (`flex-shrink`
    undeclared, so the initial `1` shrink applies).
  - `pins the actions bar and lets the tab body own the single vertical scroll` →
    `expected '' to be '0'` on `.inline-actions-bar`.
  - `makes every direct child of a scroll-owning tab body non-shrinkable` →
    `expected '' to be '0'` on the tab-body children.
  - The `NodeInspectorDrawer` audit test already passed, confirming no drawer fix is required.

## Phase 3 — GREEN implementation

- [x] T008 `web/src/components/NodeInlinePanel.vue`: add `flex: 0 0 auto;` to
  `.inline-actions-bar` and `.conversation-stream`, remove `min-height: 0` from
  `.conversation-stream`, add `.inline-panel-body.custom-scroll > * { flex-shrink: 0; }`, and give
  the capped `.archived-section .conversation-stream` its own `overflow-y: auto` so the now-fixed
  height cannot spill over the forms below.
- [x] T009 `web/src/components/NodeInspectorDrawer.vue`: audit only — its `.board-stream` is an
  independently bounded scroller inside a page-flow column, so the shrink-to-overlap pattern is
  absent and no CSS change is made (documented in `spec.md` FR-6, pinned by T006).
- [x] T010 Targeted vitest green; no unrelated assertion regressed.

### GREEN evidence (T010)

- `npx vitest run src/components/NodeInlinePanel.overlap.spec.ts` → **4 passed (4)**.

## Phase 4 — Full verification and artifacts

- [x] T011 `npm run typecheck` in `web/` passes (`tsc --noEmit`, no output).
- [x] T012 `npx vitest run` (full suite) passes → **29 files / 539 tests passed**.
- [x] T013 `npm run build` in `web/` passes (`✓ built in 3.49s`).
- [x] T014 `go run ./scripts/check-go-quality.go` passes.
- [x] T015 Write `/.sofa/artifacts/summary.md` with the change summary and verification results.
