# Tasks: Harden `LogTable` sticky-bottom follow (Issue #29)

**Feature Directory**: `specs/fix-issue29-logtable-autoscroll/`

**Scope**: `web/src/components/LogTable.vue` + `web/src/components/LogTable.spec.ts` only.

## Phase 1 — Red: failing regression tests

- [x] T001 Add helpers to `web/src/components/LogTable.spec.ts`: per-element mutable viewport metrics, `FakeResizeObserver` (records instances/observed targets, `trigger()` refires the callback), `scrollWriteCounter(viewer)` (wraps the `scrollTop` setter), and a `wheel` dispatcher (`deltaY`, bubbles, cancelable).
- [x] T002 Add test (a) "keeps following across repeated bursty appends with sub-pixel scroll jitter": no `↓ Latest` pill; after each frame `scrollTop === scrollHeight`.
- [x] T003 Add test (b) "ignores the scroll event echoed by its own programmatic scroll": after a follow frame grows `scrollHeight` and reports a jittered `scrollTop`, follow stays on and the next frame lands on the newest row.
- [x] T004 Add test (c) "disengages on wheel-up / scroll-up and `↓ Latest` re-arms": wheel-up reveals the pill without any scroll event; scroll-up disengages; clicking `↓ Latest` hides it, jumps to bottom, and keeps following new lines.
- [x] T005 Add test (d) "keeps following when top-window trimming shrinks scrollHeight and clamps scrollTop": follow stays on and re-pins to the new bottom.
- [x] T006 Add test (e) "ResizeObserver observes container + table and re-pins on growth": instance observes the viewer and `.log-table`, a triggered callback after `scrollHeight` growth re-pins; disconnects on active=false/unmount and does not scroll after user scroll-away.
- [x] T007 Add test (f) "coalesces writes: one scrollTop assignment per frame and no loop": three synchronous appends → exactly one write; an extra idle frame → no further writes.
- [x] T008 Run `npx vitest run src/components/LogTable.spec.ts` and record the red evidence (which new tests fail and why).

## Phase 2 — Green: minimal implementation

- [x] T009 Add `FOLLOW_EPSILON` and `programmaticScroll`; rewrite `scrollToBottom()` to elide no-op writes and arm the suppression flag only when it actually writes.
- [x] T010 Rewrite `onScroll()` around `distance`/`shrank`/`movedUp`/`echo`: epsilon bottom detection, echo suppression (consumed once), shrink tolerance (no disengage on top-row trimming), scroll-away only on upward intent beyond the dead band.
- [x] T011 Add `@wheel.passive` `onWheel` handler: wheel-up while following and scrollable disengages follow, cancels the pending frame and disarms the echo flag.
- [x] T012 Add `ResizeObserver` lifecycle: `syncResizeObserver()` attaches one observer for container + `.log-table` when `active && follow`, otherwise disconnects; callback schedules one coalesced re-pin; `watch([active, follow], …, { flush: 'post' })`, `onMounted` sync, `onUnmounted` disconnect.
- [x] T013 Run the six new tests and confirm green; confirm all 24 pre-existing `LogTable` tests still pass.

## Phase 3 — Refactor & verification

- [x] T014 Refactor for clarity (small pure helpers such as `isAtBottom`/`observeTargets`, named constants, no duplicated geometry reads) while keeping the suite green.
- [x] T015 Run `npm run typecheck` in `web/` and record the result.
- [x] T016 Run `npx vitest run` (full frontend suite) in `web/` and record the result.
- [x] T017 Run `npm run build` in `web/` and record the result.
- [x] T018 Mark every task `[x]`, write `/.sofa/artifacts/summary.md`, and checkpoint/complete the slice. No `git add/commit/push`.

## Phase 4 — QC round 1 rework

- [x] T019 (QC-001) Make `scrollToBottom()` elide writes against the reachable bottom `max(0, scrollHeight - clientHeight)` and arm `programmaticScroll` only when the write actually changes `scrollTop`.
- [x] T020 (QC-002) Consult the programmatic echo before the scroll-away classification, bounded by `|scrollTop - lastScrollTop| <= FOLLOW_THRESHOLD` so genuine user movement still disengages; treat any height decrease (including 1 px) as a shrink.
- [x] T021 (QC-003) Latch explicit upward intent (`upwardIntent`) on wheel-up and genuine scroll-away; suppress dead-band re-engagement while latched; clear it on a true return to the tail, a downward move back into the dead band, wheel-down, or `Latest`.
- [x] T022 (QC-004) Reconcile the `ResizeObserver` content target unconditionally: unobserve the old table and clear `observedContent` even when no replacement exists, then observe a replacement when it renders.
- [x] T023 (QC-005) Replace the raw `scrollTop` spy with `clampedScrollTop` (browser clamp + write counter), add `unobserved` tracking to `FakeResizeObserver`, and extend the suite with browser-clamped no-op writes, a distinguishable echo vs. genuine scroll-away, wheel-up followed by an in-dead-band scroll, table removal/re-observation, active-unmount disconnect, and observer/append coalescing.
- [x] T024 Re-run red/green against the previously delivered engine, then `npm run typecheck`, `npx vitest run`, `npm run build`, and update the artifacts.

## Evidence

- **T008 Red** (`npx vitest run src/components/LogTable.spec.ts`, 2026-12-08): `6 failed | 24 passed (30)`.
  All six new issue #29 tests failed against `HEAD` for the expected reasons: bursty appends with
  `-0.5px` jitter showed the `Latest` pill; the programmatic echo disengaged follow; wheel-up did not
  reveal the pill (no `@wheel` handler); top-window trimming disengaged follow; no
  `ResizeObserver` instance existed; a capped-buffer frame still performed 1 redundant scroll write.
- **T013 Green** (same command after implementation): `30 passed (30)` — the 24 pre-existing tests
  plus the 6 new ones.
- **T015** `npm run typecheck`: `tsc --noEmit` passed with no output/errors.
- **T016** `npx vitest run` (full suite): `Test Files 28 passed (28)`, `Tests 532 passed (532)`.
- **T017** `npm run build`: `✓ built in 2.73s` (87 modules transformed; only the pre-existing
  `index`/`RunDetailView`/`hcl-editor`/`WorkersView`/`HclCodeEditor` chunks emitted).
- **T018** Working tree contains only `web/src/components/LogTable.vue`,
  `web/src/components/LogTable.spec.ts` and this spec directory; no Go/other-Vue/shared-style
  change, no `git add/commit/push`.
- **T024 (QC round 1) Red**: with the previously delivered `LogTable.vue` restored, the strengthened
  suite reports `6 failed | 27 passed (33)`. The failures map 1:1 to the accepted blockers:
  `treats a late programmatic echo ...` (QC-002), `does not rewrite an already-pinned,
  browser-clamped viewport` (QC-001), `disengages on wheel-up ...` (QC-003),
  `keeps following when top-window trimming ...` (QC-002 1 px shrink),
  `releases the observed table when the list empties ...` (QC-004), and
  `coalesces a resize callback and an append ...` (QC-005).
- **T024 Green**: `33 passed (33)` on the repaired engine.
- **T024** `npm run typecheck`: pass. `npx vitest run`: `28 files / 535 tests passed`.
  `npm run build`: `✓ built in 3.34s`.
