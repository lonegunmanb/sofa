# Feature Specification: Harden `LogTable` sticky-bottom follow (Issue #29)

**Feature Directory**: `specs/fix-issue29-logtable-autoscroll/`

**Created**: 2026-12-08

**Status**: Implemented by this slice

**Issue**: GitHub Issue #29 — "LogTable auto-scroll frequently loses follow during streaming and
requires clicking Latest"

## Problem

`web/src/components/LogTable.vue` keeps a `follow` flag armed while the operator watches the newest
log row. During streaming the flag is disengaged even though the operator never scrolled away:

1. A programmatic `scrollToBottom()` write is followed by a browser `scroll` event whose
   `scrollTop` was captured before/around the write. Sub-pixel rounding or a layout expansion
   between the write and the event makes `scrollTop >= lastScrollTop` false, so the event is
   classified as a user scroll-away.
2. Back-to-back passive `scroll` events (font load, CSS transform, fractional `scrollHeight`) are
   indistinguishable from a genuine upward scroll once `scrollTop` jitters by a fraction of a pixel.
3. Top-window row trimming reduces `scrollHeight` (and can clamp `scrollTop`) while the viewer is
   still pinned; the current heuristic treats any non-bottom event with a shrinking
   `scrollHeight` as a user pause.
4. No `ResizeObserver` exists: when the container or the log table is resized/expanded while follow
   is engaged, the viewport stays at the old offset and drops follow on the next `scroll` event.

The operator then has to click the `↓ Latest` pill repeatedly.

## Scope

In scope (exactly two files plus this spec directory):

- `web/src/components/LogTable.vue`
- `web/src/components/LogTable.spec.ts`

Out of scope: every other file — no Go, no other Vue component, no shared stylesheet, no routing,
no API, no new dependency. `.git/` and `.sofa/` are never touched (the host owns checkpoints).

## User Scenarios & Testing

### User Story 1 — follow survives streaming (Priority: P0)

As an operator watching a live node log, I want the terminal to keep pinning the newest row through
bursty appends, layout jitter and window trimming, so I never have to click `Latest` while I have not
scrolled away.

**Acceptance**

1. Repeated appends keep `follow` engaged: no `↓ Latest` pill appears and `scrollTop` lands on the
   newest `scrollHeight` after each animation frame.
2. A `scroll` event caused by our own `scrollToBottom()` write never disengages follow, including
   when `scrollHeight` grows between the write and the event or `scrollTop` jitters by a sub-pixel
   amount.
3. A genuine user scroll-away (wheel-up intent or an upward `scrollTop` move beyond the follow
   threshold with unchanged content height) disengages follow and reveals `↓ Latest`.
4. Clicking `↓ Latest` re-engages follow and jumps to the newest row, and following continues for
   subsequent appends.
5. Top-window trimming (`scrollHeight` shrinks, `scrollTop` clamped) never disengages follow while
   the viewer was pinned.

### User Story 2 — resizes re-pin (Priority: P1)

As an operator resizing the panel or letting the table expand, I want the pinned terminal to stay on
the newest row.

**Acceptance**

1. A `ResizeObserver` observes the scroll container and the rendered log table whenever
   `active && follow`, is disconnected on unmount and when follow/active is disengaged, and
   re-pins to the newest row on resize/expansion.
2. Observer callbacks never fight a user scroll: after disengagement no programmatic scroll occurs.
3. Observer-driven re-pins are coalesced into the existing scheduled frame (no loop).

### User Story 3 — no duplicate or looping scroll writes (Priority: P1)

As a dashboard maintainer, I want deterministic scrolling so the UI cannot spin.

**Acceptance**

1. Multiple synchronous appends before a frame produce exactly one `scrollTop` write.
2. Once pinned, further frames without content change produce no additional writes.
3. Behaviour is deterministic under jsdom (rAF/setTimeout fallback, injectable ResizeObserver).

## Functional Requirements

- **FR-1** Keep the follow decision epsilon-based (`FOLLOW_EPSILON`) for bottom detection and
  scroll-direction jitter, and keep the existing dead band (`FOLLOW_THRESHOLD = 32`) for
  re-engagement.
- **FR-2** Compare `scrollTop` against the *reachable* bottom offset
  `max(0, scrollHeight - clientHeight)` when deciding whether a write is a no-op, because browsers
  clamp `scrollTop` to that offset. Arm programmatic-echo tracking only for an effective write, and
  consume the flag with the first resulting `scroll` event.
- **FR-3** Do not disengage follow when `scrollHeight` shrank (top-row trimming) while follow was
  engaged — for any decrease, not only decreases beyond the epsilon — and re-pin instead.
- **FR-4** Never disengage follow for an event whose `scrollTop` moved up by no more than the epsilon
  (sub-pixel/CSS transform jitter).
- **FR-5** Recognize a programmatic echo before classifying scroll-away, but only when the observed
  offset is within `FOLLOW_THRESHOLD` of the offset we wrote; a larger displacement is genuine user
  movement and must still disengage follow.
- **FR-6** Latch explicit upward intent (wheel-up, or a genuine upward scroll-away). While latched,
  proximity inside the dead band must not re-arm follow; only a real return to the tail, a downward
  move back into the dead band, or `↓ Latest` clears the latch.
- **FR-7** Attach one `ResizeObserver` (container + log table) while `active && follow`; release the
  observed table target unconditionally when it disappears (including when the list goes empty),
  observe the replacement when one renders, and disconnect on unmount, `active = false`, or follow
  disengaged (including via `↓ Latest` re-arm).
- **FR-8** Preserve `↓ Latest` semantics, the virtualization window (`visibleCount`,
  `Show older logs`), the existing test ids/classes, and all existing tests.
- **FR-9** No new runtime dependency, no shared stylesheet change, no Go change.

## Success Metrics

- Regression tests for scenarios (a)–(f) plus the QC rework scenarios (browser-clamped no-op writes,
  distinguishable echo vs. genuine scroll-away, wheel-up followed by an in-dead-band scroll,
  table removal/re-observation, active unmount disconnect, observer/append coalescing) fail against
  the previously delivered follow engine and pass after the fix.
- `npm run typecheck`, `npx vitest run`, and `npm run build` all pass in `web/`.
- All 24 pre-existing `LogTable` tests remain green.
