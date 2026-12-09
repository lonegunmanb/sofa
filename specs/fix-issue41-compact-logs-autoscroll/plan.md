# Implementation Plan: Compact inline Logs follow on sliding windows and Refresh (Issue #41)

## Constitution Check

| Principle | Verification |
| --- | --- |
| I. Spec-First | This directory (`spec.md` → `plan.md` → `tasks.md`) precedes the code change. |
| II. Strict TDD | Regression tests were added and confirmed red against the pre-fix engine (3 failed). |
| III. Pure Core & Boundaries | UI-only change inside two SFCs; scroll intent is pure local state. |
| IV. Runtime Enforcement | N/A (no security/QC surface touched). |
| V. Parity/Traceability | N/A (frontend-only); behaviour asserted under jsdom. |
| VI. Research & Sizing | Existing issue #29 follow engine and `loadLogs` refresh path inspected first. |

## Architecture

### `web/src/components/LogTable.vue`

```
props
  + revision?: number      // parent signals a full row-buffer replacement

state
  contentShifted: boolean  // passive window/replacement shift under an active follower
  dragIntent: boolean      // scrollbar-gutter pointer / touch gesture held
  keyIntent: boolean       // ArrowUp/PageUp/Home armed for one scroll event

windowSignature = `${visibleLines.length}:${visibleLines[0]?.key}`
  watch(..., { flush: 'post', immediate: true })
    evicted = firstKey changed && rows.length <= lastWindowRows
    lastWindowRows/lastFirstKey = current
    if evicted && active && follow -> contentShifted = true; scheduleScroll()

watch(() => props.revision, { flush: 'post' })
  if active && follow -> contentShifted = true; scheduleScroll()

runScheduledScroll()
  frameId = null; contentShifted = false      // frame handled the shift
  if active && follow -> scrollToBottom()

onScroll()
  explicitIntent = dragIntent || keyIntent; keyIntent = false
  passiveShift = contentShifted
  if distanceFromBottom > EPS: contentShifted = false
  pause only when !shrank && (!passiveShift || explicitIntent) &&
                    distance > THRESHOLD && (upwardIntent || movedUp)
  otherwise follow && lastScrollHeight > 0 -> scheduleScroll()   // re-pin

intent handlers
  onPointerDown: only the scrollbar gutter (offsetX >= clientWidth - 1) arms dragIntent
  onTouchStart: arms dragIntent; window pointerup/cancel/touchend/touchcancel clears it
  onKeydown: ArrowUp/PageUp/Home -> keyIntent; ArrowDown/PageDown/End -> upwardIntent = false

style
  .log-viewer { overflow-anchor: none; }
```

### `web/src/components/NodeInlinePanel.vue`

```
const logRevision = ref(0)
loadLogs(): after publishLogs()/ingestLive() -> logRevision.value += 1
template: <LogTable :revision="logRevision" ...>  (compact + fullscreen)
```

## Why this shape

- `overflow-anchor: none` removes the browser compensation that caused the upward `scrollTop` shift.
  The JS exemption is defence in depth for engines that still move the offset (and for jsdom tests).
- Eviction is detected from the *first visible key* plus the row count, not `scrollHeight`: heights
  are layout-dependent, while a key advance with a non-growing window uniquely identifies eviction.
- The exemption is scoped to the shift (`contentShifted`) and consumed by one `scroll` event and by
  the follow frame, so an unrelated later user scroll is still classified as a scroll-away.
- Explicit intent (wheel, scrollbar-gutter press, touch, navigation keys) overrides the exemption,
  so scanning back during heavy streaming still pauses immediately.
- The `revision` prop is required because a refresh can produce byte-identical keys and tail
  signature; only the parent knows the buffer was replaced.

## Test plan (Red → Green → Refactor)

| # | Test | Red reason on pre-fix engine |
| --- | --- | --- |
| a | `.log-viewer` declares `overflow-anchor: none` | rule absent |
| b | eviction past `windowSize`, `H_new >= H_old`, keeps follow | upward shift classified as scroll-away |
| c | eviction shift passive, next genuine scroll-away still pauses | follow was already false |
| d | full replacement (same keys/tail) re-pins | no revision signal; `scrollTop = 0` disengages |
| e | `NodeInlinePanel` manual Refresh re-pins | `tailSignature` unchanged, no follow frame |

## Verification

```bash
cd web
npx vitest run src/components/LogTable.spec.ts src/components/NodeInlinePanel.spec.ts
npm run typecheck
npx vitest run
npm run build
```

Evidence is recorded in `tasks.md` and `/.sofa/artifacts/summary.md`.

## Complexity Tracking

No exception required: two SFCs and their specs, no new dependency, no cross-cutting concern.
