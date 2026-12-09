# Tasks: Compact inline Logs follow on sliding windows and Refresh (Issue #41)

**Feature Directory**: `specs/fix-issue41-compact-logs-autoscroll/`

**Scope**: `web/src/components/LogTable.vue`, `web/src/components/NodeInlinePanel.vue` and their specs.

## Phase 1 — Red: failing regression tests

- [x] T001 Read the issue #29 follow engine, the `visibleLines` windowing math and `loadLogs`/`refreshNow` before changing anything.
- [x] T002 Add the CSS assertion to `LogTable.spec.ts`: `.log-viewer` declares `overflow-anchor: none`.
- [x] T003 Add the sliding-window test: eviction past `windowSize` with `H_new >= H_old` and an anchored `scrollTop` keeps `follow === true` (no pill, next frame on the latest row).
- [x] T004 Add the follow-up test: the eviction exemption is passive only, so a later upward move with no content shift still reveals `↓ Latest`.
- [x] T005 Add the full-replacement test: a `revision` bump with identical keys/tail signature and `scrollTop = 0` re-pins and keeps following.
- [x] T006 Add the `NodeInlinePanel` manual Refresh test: clicking `inline-refresh` while pinned re-pins the embedded viewer.
- [x] T007 Add the wiring assertion: `NodeInlinePanel.vue` passes `:revision="logRevision"` to both tables.
- [x] T008 Run the issue #41 tests against the pre-fix engine and record the red evidence (3 failed, 1 new-by-construction pass).

## Phase 2 — Green: minimal implementation

- [x] T009 Add `overflow-anchor: none` to the `.log-viewer` rule in `LogTable.vue`.
- [x] T010 Add the `revision` prop (default `0`) and a `contentShifted` passive-shift flag.
- [x] T011 Detect window eviction via the first-visible-key/row-count signature (`windowSignature`, `immediate` baseline) and arm the exemption while `active && follow`.
- [x] T012 Arm the exemption on a `revision` bump while `active && follow` and schedule the coalesced follow frame.
- [x] T013 Rewrite the `onScroll` pause branch to require `!shrank && (!passiveShift || explicitIntent)`, consume the exemption per shift, and keep re-pinning in the passive branch.
- [x] T014 Add explicit-intent handling: scrollbar-gutter pointer press, touch gesture, and navigation keys, cleared on release/consumption; make the viewer focusable with `tabindex="0"`.
- [x] T015 Clear the exemption in `runScheduledScroll` and when follow disengages so it can never mask a later user scroll.
- [x] T016 Add `logRevision` to `NodeInlinePanel`, bump it after each successful `loadLogs`, and pass it to the compact and fullscreen `LogTable` call sites.
- [x] T017 Re-run the targeted specs and confirm green (98 tests across `LogTable.spec.ts` and `NodeInlinePanel.spec.ts`).

## Phase 3 — Refactor & verification

- [x] T018 Wrap the eviction predicate for readability; no behavioural change.
- [x] T019 Run `npm run typecheck` in `web/` and record the result.
- [x] T020 Run `npx vitest run` (full frontend suite) in `web/` and record the result.
- [x] T021 Run `npm run build` in `web/` and record the result.
- [x] T022 Mark every task `[x]`, write `/.sofa/artifacts/summary.md`, and complete the slice. No `git add/commit/push`.

## Evidence

- **T008 Red** (targeted, pre-fix `onScroll`/revision watcher restored in a scratch copy): `3 failed | 1 passed`
  for the issue #41 block — eviction follow, passive-then-genuine scroll, and refresh re-pin failed
  with `follow` already `false`/pill visible; the CSS test passed only because it asserts the new rule.
- **T017 Green** (targeted): `src/components/LogTable.spec.ts (37 tests)` and
  `src/components/NodeInlinePanel.spec.ts (61 tests)` — `98 passed (98)`.
- **T019** `npm run typecheck`: `tsc --noEmit` passed with no output/errors.
- **T020** `npx vitest run` (full suite): `Test Files 30 passed (30)`, `Tests 562 passed (562)`.
- **T021** `npm run build`: `✓ built in 2.78s` (87 modules transformed).
- **T022** Working tree contains only the two SFCs, their two specs and this spec directory; no Go,
  other-Vue, shared-style or API change, and no Git command was run.
