# Feature Specification: Compact inline Logs keep following on sliding-window updates and Refresh (Issue #41)

**Feature Directory**: `specs/fix-issue41-compact-logs-autoscroll/`

**Created**: 2026-12-09

**Status**: Implemented by this slice

**Issue**: GitHub Issue #41 — "bug(webui,logs): compact inline Logs still stop auto-scrolling on
sliding-window updates and Refresh"

## Problem

The compact inline terminal (`LogTable` with `compact`, 300-row window) still loses its sticky-bottom
follow in two situations where the operator never scrolled:

1. **Sliding-window eviction.** Once `visibleLines` reaches `windowSize` (300), every append evicts
   the oldest visible row. Chrome's default **scroll anchoring** compensates for the removed nodes
   above the viewport by pulling `scrollTop` upward. `onScroll` sees an upward `scrollTop` move with
   `scrollHeight` unchanged or grown (`H_new >= H_old`), so `shrank` is false and the event is
   classified as a user scroll-away → `follow = false` and the `↓ Latest` pill appears.
2. **Manual Refresh.** `NodeInlinePanel.loadLogs(true)` rebuilds the accumulator and replaces every
   row with fresh `LogLine` keys (the accumulator sequence restarts). When the refreshed payload is
   equivalent, `tailSignature` is unchanged, so no follow frame is scheduled, while the row remount
   can reset `scrollTop` to `0`. The next `scroll` event then pauses follow even though the operator
   was pinned.

## Scope

In scope (four files plus this spec directory):

- `web/src/components/LogTable.vue`
- `web/src/components/NodeInlinePanel.vue`
- `web/src/components/LogTable.spec.ts`
- `web/src/components/NodeInlinePanel.spec.ts`

Out of scope: every other file — no Go, no other Vue component, no shared stylesheet, no routing, no
API, no new dependency. `.git/` and `.sofa/` control files are never touched.

## User Scenarios & Testing

### User Story 1 — follow survives sliding-window eviction (Priority: P0)

As an operator watching a streaming compact log, I want the terminal to keep pinning the newest row
after the buffer exceeds the 300-row window, so evicted top rows never look like a scroll-away.

**Acceptance**

1. `.log-viewer` declares `overflow-anchor: none`, so Chrome's scroll anchoring cannot move
   `scrollTop` when rows are evicted above the viewport.
2. An eviction past `windowSize` with `H_new >= H_old` and an upward `scrollTop` shift keeps
   `follow = true`: no `↓ Latest` pill and the next frame lands on the latest line.
3. A subsequent upward move with no content shift is still a genuine user scroll-away and pauses
   follow (the exemption is consumed per content shift).

### User Story 2 — Refresh keeps the viewer pinned (Priority: P0)

As an operator clicking `Refresh` while pinned, I want the terminal to stay on the newest row even
though every row was replaced with fresh keys and the tail identity did not change.

**Acceptance**

1. `loadLogs` bumps a monotonic `logRevision` that is passed to both `LogTable` call sites.
2. A revision bump while `follow` is active marks the shift passive and schedules a re-pin, even when
   `tailSignature` and row keys are identical.
3. The re-pinned viewer continues to follow subsequent appends.

### User Story 3 — genuine intent still wins (Priority: P1)

As an operator scrolling with the wheel, scrollbar, touch or keyboard, I want explicit upward intent
to pause follow immediately, even if a content shift coincides.

**Acceptance**

1. Wheel-up continues to pause follow immediately (unchanged `onWheel` path).
2. A scrollbar-gutter pointer press, a touch gesture, or an `ArrowUp`/`PageUp`/`Home` key arms the
   explicit-intent latch; `ArrowDown`/`PageDown`/`End` clears upward intent.
3. The intent latch is consumed by the next `scroll` event and is released on pointer/touch end.

## Functional Requirements

- **FR-1** Add `overflow-anchor: none` to the `.log-viewer` rule (Chrome/Edge scroll anchoring).
- **FR-2** Track a `contentShifted` passive-shift flag, armed when the visible window's first key
  advances without the row count growing (eviction) or when the parent bumps the `revision` prop,
  but only while `active && follow`.
- **FR-3** In `onScroll`, a passive shift with no explicit user intent must never set
  `follow = false`; it re-pins through the existing `follow && lastScrollHeight > 0` branch.
- **FR-4** Consume the passive-shift flag on the first non-bottom `scroll` event and clear it when
  the coalesced follow frame runs, so a later genuine scroll is classified normally.
- **FR-5** Model explicit upward intent (`dragIntent`, `keyIntent`) separately from passive shifts;
  drag intent covers scrollbar-gutter pointer presses and touch gestures and is cleared on release.
- **FR-6** Expose a `revision` prop (default `0`); `NodeInlinePanel.loadLogs` bumps it after every
  successful fetch and passes it to both the compact and the fullscreen `LogTable`.
- **FR-7** Preserve `FOLLOW_EPSILON`/`FOLLOW_THRESHOLD`, the programmatic-echo handling, the
  `ResizeObserver` lifecycle, the virtualization window, `↓ Latest`, and all existing test ids.

## Success Metrics

- New regression tests fail against the pre-fix engine (3/4 issue #41 tests red, the CSS assertion
  is new by construction) and pass after the fix.
- `npm run typecheck`, `npx vitest run`, and `npm run build` all pass in `web/`.
- All pre-existing `LogTable`/`NodeInlinePanel` tests remain green.
