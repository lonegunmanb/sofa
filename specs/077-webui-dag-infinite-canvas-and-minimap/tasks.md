# Tasks: 077 `DagCanvas.vue` Infinite Canvas + Minimap

Legend: every story lists RED (failing test) tasks before GREEN (implementation) tasks.
Status: `[ ]` pending, `[x]` done.

## Story 1 — Layered bezier edges, cards, compound groups

- [x] T1.1 RED: `DagCanvas.spec.ts` — fan-out fixture renders `>= 1` `.dag-edges-static path`.
- [x] T1.2 RED: `>= 1` `.dag-edges-active path`, and the active path carries `.edge-running-flow`.
- [x] T1.3 RED: compound card text is `+ 8 个已完成并行切片`; `dag-compound-expand` emits
      `toggle-unfold-groups`.
- [x] T1.4 RED: every real card exposes `data-node-addr` + `data-testid="dag-node-card"` and its text
      contains kind/status/`e{epoch}` (including `e0`).
- [x] T1.5 Confirm RED: run the spec and record the failing assertion.
- [x] T1.6 GREEN: render layout nodes, split edges by live target status, bake `path`, card head,
      compound card + button.

## Story 2 — Cursor-anchored wheel zoom, `.custom-scroll` non-hijack, LOD

- [x] T2.1 RED: 6 coalesced `wheel(deltaY:120)` at `(480,300)` ⇒ `zoom < 0.46`, `.lod-far` mounted,
      transform string matches, cursor world point preserved.
- [x] T2.2 RED: continued wheel-down clamps at `0.18`; wheel-up clamps at `1.85`.
- [x] T2.3 RED: 6 synchronously dispatched events commit once per frame but compose exactly like 6
      individually awaited events (coalescing equivalence).
- [x] T2.4 RED: wheel over `.custom-scroll` without `ctrlKey` leaves `zoom` unchanged and is not
      default-prevented; with `ctrlKey` it zooms.
- [x] T2.5 Confirm RED.
- [x] T2.6 GREEN: non-passive wheel listener, `closest('.custom-scroll')` guard, anchored zoom,
      single-rAF commit with synchronous fallback.

## Story 3 — Causal spotlight never dims live nodes

- [x] T3.1 RED: unrelated `SUCCEEDED` + `PENDING` cards get `.is-dimmed-spotlight`.
- [x] T3.2 RED: unrelated `RUNNING`/`WAITING_HUMAN`/`FAILED` cards get `.is-hot-live` and never
      `.is-dimmed-spotlight`; connected cards get neither.
- [x] T3.3 RED: non-matching `searchQuery` adds `.is-dimmed-search` with precedence over spotlight.
- [x] T3.4 Confirm RED.
- [x] T3.5 GREEN: `causal` computed on `(layout, focusedNodeAddr, pathSpotlight)`, `dimClassOf`,
      `.is-hot-live` short-circuit.

## Story 4 — Minimap (collapse/drag/navigate) + `focusNode`

- [x] T4.1 RED: `focusNode('merge.main', false)` centres the box at `(480,300)` with `zoom >= 0.78`.
- [x] T4.2 RED: `dag-minimap` renders node rects + exactly one viewport rect, zero `<line>`/`<path>`.
- [x] T4.3 RED: minimap pointerdown changes `panX/panY` and never `zoom`.
- [x] T4.4 RED: drag handle clamps panel `left/top` to `[8,724] × [8,448]` and leaves the camera alone.
- [x] T4.5 RED: toggle unmounts/remounts the thumbnail SVG; `<768px` starts collapsed.
- [x] T4.6 Confirm RED.
- [x] T4.7 GREEN: `getViewportSize()` fallback, minimap viewBox/rects/viewport rect, ratio→pan math,
      header drag clamp on window listeners, `minimapCollapsed` init, `focusNode`/`fitGraph` with
      380 ms cubic rAF animation cancelled on unmount.

## Story 5 — Geometry cache across status/epoch churn + pinch zoom

- [x] T5.1 RED: `vi.mock('../lib/dagLayout', { spy: true })`; `QUEUED_SLOT -> RUNNING` + epoch
      `1 -> 2` updates the card text while `buildDagLayout` call count stays `1`
      (`buildDagGeometryKey` is the only recomputation trigger).
- [x] T5.2 RED: two-pointer pinch grows `zoom` by the distance ratio (clamped at `1.85`).
- [x] T5.3 RED: `pointercancel` both pointers, then a single-pointer drag changes `panX` only.
- [x] T5.4 Confirm RED.
- [x] T5.5 GREEN: `geometryKey` computed + `shallowRef` layout inside `watch`, `liveNodes` projection,
      `v-memo` on cards and static edges, pointer map keyed by `pointerId`, pinch anchored at the
      midpoint, one rAF commit.

## Gates

- [x] T6.1 `cd web && npm ci`
- [x] T6.2 `cd web && npx vitest run src/components/DagCanvas.spec.ts`
- [x] T6.3 `cd web && npm test -- --run` (whole suite, legacy specs green)
- [x] T6.4 `cd web && npm run typecheck`
- [x] T6.5 `cd web && npm run build`
- [x] T6.6 `gofmt -l .` prints nothing
- [x] T6.7 `go vet ./...`
- [x] T6.8 `go test ./... -count=1`
- [x] T6.9 Confirm only the 2 new source files + this spec directory changed.

## RED → GREEN evidence log

RED run against the minimal stub (`DagCanvas.vue` = `.dag-viewport` + empty `.dag-world` +
no-op `focusNode`/`fitGraph`): `npx vitest run src/components/DagCanvas.spec.ts` →
`Tests 17 failed | 0 passed (17)`, `Test Files 1 failed (1)`.

| Story | RED failing assertion (stub) | GREEN (implementation) |
| --- | --- | --- |
| 1 — edges/cards/compound | `expected 0 to be greater than or equal to 1` (no `.dag-edges-static path`); expanded-slot test `expected false to be true` | `.dag-edges-static` ≥ 1 + `.dag-edges-active` ≥ 1 with `.edge-running-flow`; compound card `+ 8 个已完成并行切片`; folded children absent, `unfoldSucceededGroups` restores all 14 cards; 2/2 tests |
| 2 — wheel zoom / LOD / scroller | `expected 1 to be less than 0.46` (zoom never changed); scroller test `expected false to be true` (`defaultPrevented`) | `zoom` 1 → 0.34 after 6 × `deltaY:120` at (480,300), clamp 0.18 / 1.85, `.lod-far` under 0.46, `.custom-scroll` untouched unless Ctrl/Meta; 3/3 tests |
| 3 — causal spotlight | `expected a card for worker.other: expected undefined to be defined` (no cards at all) | unrelated `SUCCEEDED`/`PENDING` → `.is-dimmed-spotlight`, unrelated `RUNNING`/`WAITING_HUMAN`/`FAILED` → `.is-hot-live`, search dim wins; 2/2 tests |
| 4 — minimap + focusNode | `expected 1271 to be close to 480` (`focusNode` no-op); `expected 740 to be close to 480` (`fitGraph`); `Cannot call element on an empty DOMWrapper` (no thumbnail); panel style `false` | `focusNode('merge.main', false)` centres at (480,300) with `zoom` 0.78; thumbnail = 6 node rects + 1 viewport rect, zero `<line>`/`<path>`; drag clamps to `[8,724] × [8,448]`; toggle unmount/remount, `<768px` collapsed; 7/7 tests |
| 5 — geometry cache + pinch | `expected +0 to be 1` (`buildDagLayout` spy called 0 times); pinch `expected 1 to be close to 1.85`; drag handle missing | status/epoch churn projects through `liveNodes` with `buildDagLayout` still called once; pinch ratio 2 clamps to 1.85 then single-pointer drag changes `panX` only; chrome pointerdowns ignored; 3/3 tests |

| Gate | RED (before implementation) | GREEN (after) |
| --- | --- | --- |
| T6.1 `npm ci` | n/a | completed, exit 0 (`web/node_modules` installed) |
| T6.2 DagCanvas spec | 17 failed | `Tests 17 passed (17)`, exit 0 |
| T6.3 whole web suite | n/a | `Test Files 13 passed (13) — Tests 140 passed (140)` |
| T6.4 `npm run typecheck` | n/a | no output, exit 0 |
| T6.5 `npm run build` | n/a | `48 modules transformed`, `built in 2.06s` |
| T6.6 `gofmt -l .` | n/a | prints nothing |
| T6.7 `go vet ./...` | n/a | exit 0 |
| T6.8 `go test ./... -count=1` | n/a | all packages `ok`, exit 0 |
| T6.9 boundary | n/a | `git status --porcelain` = `specs/077-…/`, `web/src/components/DagCanvas.vue`, `web/src/components/DagCanvas.spec.ts` only |

## QC round 1 — accepted blockers and repairs (all `[x]`)

QC returned six accepted `spec_and_contracts` blockers. Each fix landed in `DagCanvas.vue` with a
regression test in `DagCanvas.spec.ts` (13 new tests, 30 total).

- [x] QC-001 STALE_DAG_GEOMETRY — `geometryVersion` bumped in `watch(geometryKey)`; card memo now
      keys `x/y/w/h` and `liveNode(item)`; edge memo now keys `edge.path`; minimap rect memo added.
      Tests: surviving card repaints to its new `left/top`, surviving edge `d` equals the new
      `layout.edges[].path`, and the `expanded` slot receives the new `commit_sha` at constant
      status/epoch.
- [x] QC-002 PINCH_ANCHOR_DRIFT — pinch midpoint converted to viewport-local coordinates via
      `getBoundingClientRect()`; lift handoff rebases on the logical (`pending ?? committed`) camera.
      Tests: world point under the fingers invariant with a 100 px viewport offset; lift-then-drag
      inside one un-flushed frame produces no jump.
- [x] QC-003 FRAME_COMMIT_LIMIT — replaced the closure job queue with a single `pendingCamera`
      accumulator published once per frame; `cameraCommitCount` exposed; every manual input calls
      `cancelCameraAnimation()`. Tests: a burst of distinct pan + pinch moves in one frame yields
      exactly 1 commit; a wheel event cancels a running 380 ms animation.
- [x] QC-004 PAN_TAP_SUPPRESSION — `dragMoved` latches once movement reaches `TAP_SLOP_PX` and is
      only cleared on the next `pointerdown`. Tests: out-and-back drag emits neither `focus-node`
      nor `toggle-expand`; a true tap still emits both.
- [x] QC-005 MINIMAP_RESIZE_AND_VIEWPORT — reactive `viewportWidth/viewportHeight`,
      `resize` + `ResizeObserver` re-clamp the stored panel `left/top`; the viewport rect is the
      camera-window ∩ world intersection (hidden when empty). Tests: post-drag shrink re-clamps the
      panel to `[8, 724] x [8, 448]`; world margins clip the rect to the exact visible extents;
      thumbnail press-then-pointermove navigates the camera.
- [x] QC-006 CAMERA_FRAME_RENDER_WORK — camera state is published imperatively (`publishCamera()`:
      world transform, `lod-far`/`interacting`, zoom label, minimap rect); the render function never
      reads `panX/panY/zoom`. Tests: a wheel burst, a pan and `fitGraph()` leave the component
      `subTree` identity untouched while the imperative outputs still update.

### QC RED evidence (source mutation, then restore)

Each regression was proven to fail against the pre-fix behaviour by temporarily reverting one fix at
a time in `DagCanvas.vue`:

| Blocker | Mutation | Failing assertion observed |
| --- | --- | --- |
| QC-001 | drop `x/y/w/h/liveNode` from the card memo | `expected '788px' to be '986px'`; `expected 'sha-one' to be 'sha-two'` |
| QC-001 | drop `edge.path` from the edge memo | `expected [ ...(3) ] to deeply equal [ ...(3) ]` |
| QC-002 | anchor the pinch on raw `clientX/clientY` | `expected 195.94 to be close to 150`; handoff `expected 107.5 to be close to 30` |
| QC-003 | restore the per-input closure queue | `expected 8 to be 1` (commits in one frame); `expected 1 to be less than 1` (animation not cancelled) |
| QC-004 | overwrite `panDistance` instead of latching | out-and-back drag emitted `[['worker.source']]` |
| QC-005 | clamp only during drag; unclipped viewport rect | `expected '724px' to be '364px'`; `expected 960 to be close to 860` |
| QC-006 | read the camera in the render function (`:data-zoom="zoom"`) | `a camera-only wheel burst must not re-render the graph: expected false to be true`; `fitGraph must not re-render the graph: expected false to be true` |

The QC-006 assertion compares `subTree` identity as a boolean on purpose: `toBe` on two full vnode
trees made Vitest diff gigabytes and OOM the worker instead of reporting the failure.

### QC round 1 gates

| Gate | Result |
| --- | --- |
| `cd web && npx vitest run src/components/DagCanvas.spec.ts` | `Tests 30 passed (30)` |
| `cd web && npm test -- --run` | `Test Files 13 passed (13)`, `Tests 153 passed (153)` |
| `cd web && npm run typecheck` | exit 0, no output |
| `cd web && npm run build` | `built in 2.58s` |
| `gofmt -l .` | prints nothing |
| `go vet ./...` | exit 0 |
| `go test ./... -count=1` | all packages `ok`, exit 0 |
## QC round 2 — accepted blocker QC-007

- [x] QC-007 CAMERA_ANIMATION_INTERACTION_WINDOW — the compositor promotion is now tracked for
      programmatic camera animations separately from the 180 ms pointer-idle timer.
      `animatingCamera` is set when the 380 ms `focusNode`/`fitGraph` ease starts and cleared only
      when it completes or when `cancelCameraAnimation()` interrupts it (so manual input demotes
      immediately); `publishCamera()` writes the published `interacting` class from
      `isInteracting || animatingCamera`, keeping the class the single owner of
      `will-change: transform` and keeping the O(1) camera path from QC-006 intact.
      `requestAnimationFrame(step)` also no longer depends on the rAF timestamp epoch — progress is
      measured with the same clock that produced `startedAt`, so the ease cannot stall.
      Tests (`QC-007`): `.dag-world.interacting` is still present at 240 ms (past the 180 ms idle
      window, inside the 380 ms ease) and gone at 500 ms; a mid-ease wheel immediately cancels the
      animation and the class is gone afterwards.

### QC-007 RED evidence

| Mutation | Failing assertion observed |
| --- | --- |
| drive the class only from the 180 ms `isInteracting` timer (no `animatingCamera`) | `expected false to be true` — `.interacting` already absent 240 ms into the 380 ms ease |

GREEN after the fix: `Tests 32 passed (32)`; whole web suite `13 files / 155 tests passed`.

## QC round 3 — accepted blockers QC-008…QC-011 (all `[x]`)

- [x] QC-008 CAMERA_CANCEL_RETAINS_ANIMATION_PROMOTION — `animatingCamera` alone owns the
      compositor promotion during a programmatic ease. `animateCameraTo()` no longer calls
      `markInteracting()`, so it cannot arm the 180 ms pointer-idle timer; `cancelCameraAnimation()`
      clears `animatingCamera` and the published class drops on the next flush, even when the
      interrupter moves no camera (minimap title-bar drag) or when the animation was non-animated.
      Tests (`QC-008`): a title-bar drag at ~120 ms into an ease leaves `.interacting` absent after
      `nextTick`, well before the 180 ms deadline; a real pan during an ease keeps the class while
      the finger is down and clears it after the idle timeout.
- [x] QC-009 CAMERA_FRAME_PUBLISHER_RACE — `cameraRaf` is the single frame publisher.
      `takePendingCamera()` cancels the queued `cameraRaf`, clears `pendingCamera` and returns the
      merged target; `animateCameraTo()` starts from that logical camera and drives every step
      through `commitCamera()`, so a queued move plus an animated focus in the same frame produces
      one commit and no stale-origin snap. Test (`QC-009`): queued `pointermove` followed by
      `focusNode(merge.main, true)` → `cameraCommitCount` delta is exactly `1` and `panX > 0`.
- [x] QC-010 MINIMAP_COLLAPSED_DOCK_POSITION — `panelHeight()` (28 collapsed / 144 expanded) feeds
      `panelPosition()`, `clampPanel()` and `minimapStyle`, so the dock, the drag origin and the
      clamp all track the current panel extent. Tests (`QC-010`): expanded dock `left 716 / top 440`,
      collapsed dock `top 556` after `dag-minimap-toggle`, and a 600 px viewport mounting collapsed
      and docked at `556`.
- [x] QC-011 REQUIRED_CANVAS_CONTRACT_TEST_GAPS — the previously undriven contract branches now have
      behavioural assertions in the `QC-011` describe block, and the `wheel()` helper accepts
      `metaKey`. Covered: per-card expand/collapse and `#URL` buttons plus compound expand (emits
      `toggle-expand`, `share-node-url`, `toggle-unfold-groups`); zoom bar `-`, `+`, `1:1`,
      `全图鸟瞰` (camera state and clamps after each); Meta-wheel over `.custom-scroll`; gestures and
      clicks inside `.dag-card-expanded-body` move no camera and emit nothing; a stubbed
      `document.visibilityState` toggles `.is-page-hidden`; unmount mid-ease leaves
      `cameraCommitCount` unchanged (rAF cancelled, listeners removed).

### QC round 3 RED evidence (source mutation, then restore)

| Issue | Mutation | Failing assertion observed |
| --- | --- | --- |
| QC-008 | clear only `animatingCamera` on cancel while `animateCameraTo()` still calls `markInteracting()` | `expected true to be false` — `.interacting` still present after the title-bar drag |
| QC-009 | skip `takePendingCamera()` so `flushCamera()` and the ease step both commit | `expected 2 to be 1` — two camera commits in one frame |
| QC-010 | dock from the constant 144 px panel height | `expected '440' to be '556'` (twice: collapse + narrow viewport) |
| QC-011 | no-op the `visibilitychange` body (`pageHidden.value = false`) | `expected [ 'dag-viewport' ] to include 'is-page-hidden'` |

Each mutation was applied to `DagCanvas.vue`, the targeted `-t "QC-0XX"` filter was run, and the
file was restored byte-for-byte from the known-good copy before the next mutation.

### QC round 3 gates

| Gate | Result |
| --- | --- |
| `cd web && npx vitest run src/components/DagCanvas.spec.ts` | `Tests 43 passed (43)` |
| `cd web && npm test -- --run` | `Test Files 13 passed (13)`, `Tests 166 passed (166)` |
| `cd web && npm run typecheck` | exit 0, no output |
| `cd web && npm run build` | `✓ built in 1.28s` |
| `gofmt -l .` | prints nothing |
| `go vet ./...` | exit 0 |
| `go test ./... -count=1` | all packages `ok`, exit 0 |
