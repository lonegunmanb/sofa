# Implementation Plan: Harden `LogTable` sticky-bottom follow (Issue #29)

## Constitution Check

| Principle | Verification |
| --- | --- |
| I. Spec-First | This directory (`spec.md` → `plan.md` → `tasks.md`) precedes code. |
| II. Strict TDD | Six failing Vitest regression tests are added first and observed red before implementation. |
| III. Pure Core & Boundaries | UI-only change inside one SFC; scroll intent is modelled as pure state transitions. |
| IV. Runtime Enforcement | N/A (no security/QC surface touched). |
| V. Parity/Traceability | N/A (no backend/state concern); behaviour asserted under jsdom. |
| VI. Research & Sizing | Scope limited to the two allowlisted files; existing follow engine investigated first. |

## Architecture

Single-file change in `web/src/components/LogTable.vue`; all logic stays inside `<script setup>`.

```
constants
  FOLLOW_EPSILON = 1        // sub-pixel / clamp jitter
  FOLLOW_THRESHOLD = 32     // dead band to re-engage follow

state
  follow: Ref<boolean>
  viewerEl: Ref<HTMLElement|null>
  lastScrollTop, lastScrollHeight      // previous observed geometry
  programmaticScroll: boolean          // armed by our own scrollTop write
  frameId / frameKind                  // one coalesced scroll per frame

scrollToBottom()
  bottom  = max(0, scrollHeight - clientHeight)     // the reachable, browser-clamped bottom
  if |scrollTop - bottom| > EPS:                    // no-op when already pinned
    before = scrollTop; scrollTop = scrollHeight
    if scrollTop !== before: programmaticScroll = true   // arm only for effective movement
  record lastScrollTop/lastScrollHeight

runScheduledScroll()
  frameId = null
  if !active || !follow: return
  scrollToBottom()

scheduleScroll()
  if !active || !follow || frameId !== null: return
  coalesce into one rAF (setTimeout fallback)

onScroll()
  distance = scrollHeight - scrollTop - clientHeight   // bottom - scrollTop
  shrank   = scrollHeight < lastScrollHeight           // ANY trim, incl. 1 px
  movedUp  = scrollTop < lastScrollTop - EPS
  movedDown= scrollTop > lastScrollTop + EPS
  echo     = programmaticScroll; programmaticScroll = false
  echoConsistent = echo && |scrollTop - lastScrollTop| <= THRESHOLD

  if distance <= EPS                                    -> upwardIntent = false; follow = true
  else if echoConsistent && follow                       -> scheduleScroll()   // late echo, re-pin
  else if !shrank && distance > THRESHOLD && (upwardIntent || movedUp)
                                                        -> upwardIntent = true; follow = false; cancel
  else if upwardIntent                                   -> re-arm only if movedDown && distance <= THRESHOLD
  else if distance <= THRESHOLD                          -> follow = true
  else if follow && lastScrollHeight > 0                 -> scheduleScroll()   // passive growth / trim
  else                                                   -> follow = false; cancel
  lastScrollTop = scrollTop; lastScrollHeight = scrollHeight

onWheel(event)
  deltaY < 0 && scrollable -> upwardIntent = true; follow = false; programmaticScroll = false; cancel
  deltaY > 0               -> upwardIntent = false    // returning toward the tail

jumpToLatest() -> upwardIntent = false; follow = true; scrollToBottom(); scheduleScroll()

ResizeObserver
  syncResizeObserver(): attach when active && follow (observe viewerEl once),
                        then reconcile .log-table UNCONDITIONALLY:
                          if content !== observedContent:
                            unobserve(observedContent) if any
                            observedContent = content          // may be null
                            observe(content) if content
                        else disconnect; onResize -> scheduleScroll()
  watch([active, follow, lines.length], sync, { flush: 'post' })
  onMounted(sync) / onUnmounted(disconnect, cancel, endResize)
```

## Why this shape

- The suppression flag is *consumed by exactly one* `scroll` event (the echo of our write) and only
  re-pins when the observed offset is within `FOLLOW_THRESHOLD` of the offset we wrote, so the flag
  cannot mask a genuine scroll-away (QC-002). Wheel-up/wheel-down disarm it immediately.
- Write elision compares against the reachable bottom `max(0, scrollHeight - clientHeight)`, so an
  already-pinned viewport is never re-written and never arms a phantom echo (QC-001).
- `shrank` compares raw heights, so even a 1 px trim preserves follow; only explicit upward intent
  disengages (QC-002).
- `upwardIntent` latches wheel-up through in-dead-band scroll events, so a brief wheel-up is not
  instantly reversed by proximity alone (QC-003).
- `syncResizeObserver` reconciles the table target unconditionally, releasing a detached table even
  when the list empties and no replacement exists (QC-004).
- Epsilon comparison (`movedUp`, bottom distance, write elision) removes CSS transform/sub-pixel
  jitter false positives.
- The existing `frameId` guard already coalesces writes; ResizeObserver and appends share it, which
  guarantees a single scroll per frame and no observer/scroll feedback loop.

## Changes

### `web/src/components/LogTable.vue`
- Add `FOLLOW_EPSILON`, `programmaticScroll` and `upwardIntent` state; rewrite `scrollToBottom`,
  `onScroll` (clamp-aware elision, echo precedence, shrink tolerance, intent latch).
- Add `onWheel` and bind `@wheel.passive` on the viewer.
- Add `ResizeObserver` lifecycle (`syncResizeObserver`, `onResized`) guarded for environments
  without the API (jsdom default) and skipped when `!active || !follow`.
- Keep template/DOM contract, `windowSize`/`visibleCount` virtualization and the `↓ Latest` pill
  unchanged.

### `web/src/components/LogTable.spec.ts`
- Add a new `describe('LogTable follow engine hardening (issue #29)')` block with the six
  regression scenarios (a)–(f). Reuse `line`, `waitForFrame`; add local helpers:
  - mutable per-element viewport metrics (`scrollHeight`/`clientHeight`) so `scrollHeight` can grow
    or shrink between passive events.
  - `FakeResizeObserver` recording instances, observed and unobserved targets, plus `fire()`.
  - `clampedScrollTop(el, metrics)` replacing the `scrollTop` accessor with a browser-like clamp to
    `max(0, scrollHeight - clientHeight)` and counting every write.

## Test plan (Red → Green → Refactor)

| # | Test | Expected red reason on `HEAD` |
| --- | --- | --- |
| a | burst appends keep follow | sub-pixel `scrollTop` jitter is read as upward scroll → pill appears |
| b | distinguishable echo vs. genuine scroll-away | move-up branch precedes the echo flag → late echo disarms follow |
| b2 | browser-clamped no-op writes (QC-001) | elision compares `scrollHeight`, so pinned 900/1000 re-writes every frame |
| c | wheel-up + in-dead-band scroll, `Latest` re-arms | dead band re-arms immediately after wheel-up (QC-003) |
| d | window trimming keeps follow, incl. 1 px | `> EPS` shrink test misclassifies a 1 px trim (QC-002) |
| e | ResizeObserver growth re-pins | no ResizeObserver attached → `scrollTop` stays stale |
| e2 | table removal/re-observation (QC-004) | null content skips `unobserve`, stale detached target kept |
| e3 | active-unmount disconnects | observer left connected after unmount while following |
| f | coalesced observer + appends, no loop | redundant writes / no shared frame with observer callbacks |

## Verification

```bash
cd web
npx vitest run src/components/LogTable.spec.ts   # red first, then green
npm run typecheck
npx vitest run
npm run build
```

Evidence is recorded in `tasks.md` and `/.sofa/artifacts/summary.md`.

## Complexity Tracking

No exception required: one SFC and its spec, no new dependency, no cross-cutting concern.
