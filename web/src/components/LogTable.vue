<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import type { FormattedLogLine } from '../lib/logStream'

const props = withDefaults(
  defineProps<{
    lines: FormattedLogLine[]
    active?: boolean
    windowSize?: number
    /** Two-row block terminal for the 640px inline card; `false` keeps the resizable table. */
    compact?: boolean
    /**
     * Bumped by the parent after it replaces the whole row buffer (manual Refresh / full-archive
     * load). The replacement remounts rows with fresh keys, which can reset `scrollTop` without
     * changing the tail identity, so the table cannot detect it from the rows alone.
     */
    revision?: number
  }>(),
  { active: true, windowSize: 300, compact: false, revision: 0 }
)

const EXPAND_STEP = 500
const MIN_COL_WIDTH = 80
// A dead band to re-engage follow, plus an epsilon that absorbs sub-pixel rounding, CSS transform
// jitter and the browser clamping `scrollTop` to `scrollHeight - clientHeight`.
const FOLLOW_THRESHOLD = 32
const FOLLOW_EPSILON = 1

const prefixWidth = ref(220)
const toolWidth = ref(110)
const visibleCount = ref(0)
const follow = ref(true)
const viewerEl = ref<HTMLElement | null>(null)

const displayLines = computed<FormattedLogLine[]>(() => props.lines)

const hiddenCount = computed(() => Math.max(0, displayLines.value.length - visibleCount.value))

// Only the newest `visibleCount` rows are ever mounted, so a 5000-line buffer keeps a bounded DOM.
const visibleLines = computed<FormattedLogLine[]>(() => {
  const all = displayLines.value
  if (all.length <= visibleCount.value) return all
  return all.slice(all.length - visibleCount.value)
})

function clampVisibleCount(total: number) {
  const floor = Math.max(props.windowSize, EXPAND_STEP * 0)
  const target = visibleCount.value === 0 ? props.windowSize : visibleCount.value
  visibleCount.value = Math.min(Math.max(target, Math.min(floor, total)), Math.max(total, 0))
}

watch(
  () => props.windowSize,
  () => {
    visibleCount.value = Math.max(1, props.windowSize)
    clampVisibleCount(displayLines.value.length)
  },
  { immediate: true }
)

watch(
  () => displayLines.value.length,
  (total) => {
    if (visibleCount.value < props.windowSize) visibleCount.value = props.windowSize
    if (total < visibleCount.value) visibleCount.value = Math.max(props.windowSize, total)
  }
)

function showOlder() {
  visibleCount.value = Math.min(displayLines.value.length, visibleCount.value + EXPAND_STEP)
}

let frameId: number | null = null
let frameKind: 'raf' | 'timeout' = 'raf'

let lastScrollTop = 0
let lastScrollHeight = 0
// Armed by our own `scrollTop` write and consumed by the first resulting `scroll` event, so the
// echo of a programmatic jump can never be mistaken for a user scroll-away.
let programmaticScroll = false
// Latched on explicit upward intent (wheel-up or a genuine scroll-away). While latched, merely
// being inside the dead band does not re-arm follow: the operator must return to the tail (or click
// `Latest`), otherwise the next append would yank the viewport back down.
let upwardIntent = false
// Set when the rendered row window slid or the whole buffer was replaced under an active follower.
// Chrome's default scroll anchoring (disabled by `overflow-anchor: none`) may then pull `scrollTop`
// up even though the operator never scrolled; one such shift must not be classified as a pause.
let contentShifted = false
// Explicit drag intent (touch gesture or a pointer press on the scrollbar) held until release; a
// navigation key arms it for exactly one resulting `scroll` event.
let dragIntent = false
let keyIntent = false

function scrollToBottom() {
  const el = viewerEl.value
  if (!el) return
  // Browsers clamp `scrollTop` to `scrollHeight - clientHeight`, so that clamped offset is the
  // reachable bottom. Comparing against it keeps an already-pinned viewport from re-writing (and
  // from arming an echo that browser clamping means will never fire).
  const bottom = Math.max(0, el.scrollHeight - el.clientHeight)
  if (Math.abs(el.scrollTop - bottom) > FOLLOW_EPSILON) {
    const before = el.scrollTop
    el.scrollTop = el.scrollHeight
    if (el.scrollTop !== before) programmaticScroll = true
  }
  lastScrollTop = el.scrollTop
  lastScrollHeight = el.scrollHeight
}

// The follow decision is re-checked when the frame runs, not only when it is scheduled: a pending
// frame queued while the table was live must never move the viewport after the table was paused or
// the operator scrolled away in the meantime.
function runScheduledScroll() {
  frameId = null
  // The shift has been handled by this frame (a pending browser `scroll` event reports the pinned
  // offset), so a later user scroll must never inherit the passive-shift exemption.
  contentShifted = false
  if (!props.active || !follow.value) return
  scrollToBottom()
}

function scheduleScroll() {
  if (!props.active || !follow.value || frameId !== null) return
  if (typeof window.requestAnimationFrame === 'function') {
    frameKind = 'raf'
    frameId = window.requestAnimationFrame(runScheduledScroll)
  } else {
    frameKind = 'timeout'
    frameId = window.setTimeout(runScheduledScroll, 0)
  }
}

function cancelScheduledScroll() {
  if (frameId === null) return
  if (frameKind === 'raf' && typeof window.cancelAnimationFrame === 'function') {
    window.cancelAnimationFrame(frameId)
  } else {
    window.clearTimeout(frameId)
  }
  frameId = null
}

function onScroll() {
  if (!props.active) return
  const el = viewerEl.value
  if (!el) return
  const scrollTop = el.scrollTop
  const scrollHeight = el.scrollHeight
  const distanceFromBottom = scrollHeight - scrollTop - el.clientHeight
  // Trimming old rows off the top shrinks the content, which must never count as a scroll-away --
  // not even a single-pixel trim.
  const shrank = scrollHeight < lastScrollHeight
  const movedUp = scrollTop < lastScrollTop - FOLLOW_EPSILON
  const movedDown = scrollTop > lastScrollTop + FOLLOW_EPSILON
  // Drag/touch/keyboard motion is genuine intent even while rows are sliding; a passive `scrollTop`
  // shift caused by windowed eviction or a full-list replacement is not. The latch is consumed by
  // this event so it cannot classify a later, unrelated shift.
  const explicitIntent = dragIntent || keyIntent
  keyIntent = false
  const passiveShift = contentShifted
  // Keep the exemption armed while the viewport still sits at the tail; consume it on the first
  // event that reports a shifted position.
  if (distanceFromBottom > FOLLOW_EPSILON) contentShifted = false
  const echo = programmaticScroll
  programmaticScroll = false
  // Our own write can be reported late, after the layout grew. Only a displacement close to the
  // offset we wrote is treated as that echo, so a real scroll-away still falls through and wins.
  const echoConsistent = echo && Math.abs(scrollTop - lastScrollTop) <= FOLLOW_THRESHOLD

  if (distanceFromBottom <= FOLLOW_EPSILON) {
    upwardIntent = false
    follow.value = true
  } else if (echoConsistent && follow.value) {
    // The layout shifted after our own jump: re-pin instead of treating the echo as a pause.
    scheduleScroll()
  } else if (
    !shrank &&
    (!passiveShift || explicitIntent) &&
    distanceFromBottom > FOLLOW_THRESHOLD &&
    (upwardIntent || movedUp)
  ) {
    // Only upward intent away from the tail is a user pause; a passive shift or sub-pixel jitter is
    // not. A slide or replacement re-pins through the branches below instead.
    upwardIntent = true
    follow.value = false
    cancelScheduledScroll()
  } else if (upwardIntent) {
    // Latched upward intent survives the dead band; only a genuine downward return re-arms here
    // (a full return to the bottom is handled by the first branch).
    if (movedDown && distanceFromBottom <= FOLLOW_THRESHOLD) {
      upwardIntent = false
      follow.value = true
    }
  } else if (distanceFromBottom <= FOLLOW_THRESHOLD) {
    follow.value = true
  } else if (follow.value && lastScrollHeight > 0) {
    // The tail grew or the window slid before the queued follow frame ran: this is a passive
    // scroll, keep following.
    scheduleScroll()
  } else {
    follow.value = false
    cancelScheduledScroll()
  }
  lastScrollTop = scrollTop
  lastScrollHeight = scrollHeight
}

// Wheel intent arrives before the matching `scroll` event, so it is resolved immediately instead of
// waiting for a geometry change.
function onWheel(event: Event) {
  if (!props.active) return
  const delta = (event as WheelEvent).deltaY
  if (typeof delta !== 'number' || delta === 0) return
  const el = viewerEl.value
  if (!el || el.scrollHeight <= el.clientHeight + FOLLOW_EPSILON) return
  programmaticScroll = false
  if (delta > 0) {
    // Scrolling down is the operator coming back toward the tail; the scroll events re-arm follow.
    upwardIntent = false
    return
  }
  upwardIntent = true
  follow.value = false
  cancelScheduledScroll()
}

function jumpToLatest() {
  upwardIntent = false
  follow.value = true
  scrollToBottom()
  scheduleScroll()
}

function clearDragIntent() {
  dragIntent = false
  window.removeEventListener('pointerup', clearDragIntent)
  window.removeEventListener('pointercancel', clearDragIntent)
  window.removeEventListener('touchend', clearDragIntent)
  window.removeEventListener('touchcancel', clearDragIntent)
}

// Only a press on the scrollbar gutter (or a touch gesture) is a drag; a plain press on a row is
// text selection and must never turn a passive eviction shift into a scroll-away.
function armDragIntent() {
  dragIntent = true
  window.addEventListener('pointerup', clearDragIntent)
  window.addEventListener('pointercancel', clearDragIntent)
  window.addEventListener('touchend', clearDragIntent)
  window.addEventListener('touchcancel', clearDragIntent)
}

function onPointerDown(event: Event) {
  if (!props.active) return
  const el = viewerEl.value
  if (!el) return
  if ((event.target as HTMLElement | null)?.closest?.('button, .col-resizer')) return
  const pointer = event as PointerEvent
  const onScrollbar =
    typeof pointer.offsetX === 'number' &&
    pointer.offsetX >= el.clientWidth - 1 &&
    el.scrollHeight > el.clientHeight + FOLLOW_EPSILON
  if (onScrollbar) armDragIntent()
}

function onTouchStart() {
  if (!props.active) return
  armDragIntent()
}

const UP_KEYS = new Set(['ArrowUp', 'PageUp', 'Home'])
const DOWN_KEYS = new Set(['ArrowDown', 'PageDown', 'End'])

function onKeydown(event: Event) {
  if (!props.active) return
  const key = (event as KeyboardEvent).key
  if (UP_KEYS.has(key)) {
    keyIntent = true
    return
  }
  if (DOWN_KEYS.has(key)) upwardIntent = false
}

// A growing delta or a capped buffer keeps the row count constant, so the follower tracks the
// rendered tail identity/text length rather than `lines.length` alone.
const tailSignature = computed(() => {
  const all = displayLines.value
  const last = all.length ? all[all.length - 1] : null
  return `${all.length}:${last?.key ?? ''}:${last?.text.length ?? 0}`
})

watch(tailSignature, scheduleScroll, { flush: 'post' })

// The first key and row count expose a sliding window: once `windowSize` rows are filled, each
// append evicts the oldest visible row, so the first key advances while the row count stays flat.
// That (and a parent-reported full replacement) can move `scrollTop` without any user input.
const windowSignature = computed(() => {
  const rows = visibleLines.value
  return `${rows.length}:${rows[0]?.key ?? ''}`
})

let lastWindowRows = 0
let lastFirstKey: string | null = null

watch(
  windowSignature,
  () => {
    const rows = visibleLines.value
    const firstKey = rows.length ? rows[0].key : null
    const evicted =
      firstKey !== null &&
      lastFirstKey !== null &&
      firstKey !== lastFirstKey &&
      rows.length <= lastWindowRows
    lastWindowRows = rows.length
    lastFirstKey = firstKey
    if (!evicted || !props.active || !follow.value) return
    contentShifted = true
    scheduleScroll()
  },
  { flush: 'post', immediate: true }
)

watch(
  () => props.revision,
  () => {
    if (!props.active || !follow.value) return
    contentShifted = true
    scheduleScroll()
  },
  { flush: 'post' }
)

watch(follow, (value) => {
  if (!value) contentShifted = false
})

let resizeObserver: ResizeObserver | null = null
let observedContent: Element | null = null

function disconnectResizeObserver() {
  if (!resizeObserver) return
  resizeObserver.disconnect()
  resizeObserver = null
  observedContent = null
}

function onViewerResized() {
  if (!props.active || !follow.value) return
  scheduleScroll()
}

function syncResizeObserver() {
  if (!props.active || !follow.value || typeof ResizeObserver === 'undefined') {
    disconnectResizeObserver()
    return
  }
  const el = viewerEl.value
  if (!el) return
  if (!resizeObserver) {
    resizeObserver = new ResizeObserver(onViewerResized)
    resizeObserver.observe(el)
    observedContent = null
  }
  // The table only exists once there is at least one line. The comparison is unconditional so the
  // detached table is released even when no replacement exists (the list went empty).
  const content = el.querySelector('.log-table')
  if (content !== observedContent) {
    if (observedContent) resizeObserver.unobserve(observedContent)
    observedContent = content
    if (content) resizeObserver.observe(content)
  }
}

watch([() => props.active, follow, () => displayLines.value.length], syncResizeObserver, {
  flush: 'post'
})

watch(
  () => props.active,
  (active) => {
    if (active) {
      scheduleScroll()
      return
    }
    cancelScheduledScroll()
  },
  { flush: 'post' }
)

type ResizeKind = 'prefix' | 'tool'

let resize: { kind: ResizeKind; startX: number; startWidth: number } | null = null

function startResize(event: Event, kind: ResizeKind) {
  event.preventDefault()
  event.stopPropagation()
  resize = {
    kind,
    startX: (event as PointerEvent).clientX,
    startWidth: kind === 'prefix' ? prefixWidth.value : toolWidth.value
  }
  window.addEventListener('pointermove', onResizeMove)
  window.addEventListener('pointerup', endResize)
  window.addEventListener('pointercancel', endResize)
}

// `pointermove` is bound on `window` so the drag survives leaving the 6px handle, and it is
// stopped from propagating to keep the DAG canvas from panning underneath the table.
function onResizeMove(event: Event) {
  if (!resize) return
  event.stopPropagation()
  const delta = (event as PointerEvent).clientX - resize.startX
  const next = Math.max(MIN_COL_WIDTH, Math.round(resize.startWidth + delta))
  if (resize.kind === 'prefix') prefixWidth.value = next
  else toolWidth.value = next
}

function endResize() {
  resize = null
  window.removeEventListener('pointermove', onResizeMove)
  window.removeEventListener('pointerup', endResize)
  window.removeEventListener('pointercancel', endResize)
}

onMounted(() => {
  syncResizeObserver()
  // Opening the card or the fullscreen modal must land on the newest row on the very first frame.
  if (props.active && follow.value) {
    scrollToBottom()
    scheduleScroll()
  }
})

onUnmounted(() => {
  disconnectResizeObserver()
  cancelScheduledScroll()
  clearDragIntent()
  endResize()
})
</script>

<template>
  <div
    ref="viewerEl"
    class="log-viewer custom-scroll"
    :class="{ 'is-compact': compact }"
    data-testid="node-log-viewer"
    tabindex="0"
    @scroll.passive="onScroll"
    @wheel.passive="onWheel"
    @pointerdown="onPointerDown"
    @touchstart.passive="onTouchStart"
    @keydown="onKeydown"
  >
    <p v-if="displayLines.length === 0" class="log-empty muted">No log events yet.</p>
    <table v-else class="log-table">
      <colgroup>
        <col class="log-col-prefix" :style="{ width: `${prefixWidth}px` }" />
        <col class="log-col-tool" :style="{ width: `${toolWidth}px` }" />
        <col class="log-col-message" />
      </colgroup>
      <thead>
        <tr>
          <th class="log-th">
            <span class="log-th-label">Source / Event</span>
            <span
              class="col-resizer"
              data-testid="log-col-resizer-prefix"
              role="separator"
              aria-orientation="vertical"
              @pointerdown="startResize($event, 'prefix')"
            />
          </th>
          <th class="log-th">
            <span class="log-th-label">Tool</span>
            <span
              class="col-resizer"
              data-testid="log-col-resizer-tool"
              role="separator"
              aria-orientation="vertical"
              @pointerdown="startResize($event, 'tool')"
            />
          </th>
          <th class="log-th"><span class="log-th-label">Message</span></th>
        </tr>
      </thead>
      <tbody>
        <tr v-if="hiddenCount > 0" class="log-banner-row">
          <td colspan="3">
            <button type="button" class="log-load-older" data-testid="log-load-older" @click="showOlder">
              Show older logs ({{ hiddenCount }} hidden)
            </button>
          </td>
        </tr>
        <tr v-for="entry in visibleLines" :key="entry.key" class="log-row">
          <td class="log-prefix" data-testid="log-prefix" :title="entry.prefix">{{ entry.prefix }}</td>
          <td class="log-tool" data-testid="log-tool" :title="entry.toolName || ''">
            {{ entry.toolName || '' }}
          </td>
          <td class="log-message" data-testid="log-message">{{ entry.text }}</td>
        </tr>
      </tbody>
    </table>
    <button
      v-if="!follow && displayLines.length > 0"
      type="button"
      class="log-jump-latest"
      data-testid="log-jump-latest"
      @click.stop="jumpToLatest"
    >
      ↓ Latest
    </button>
  </div>
</template>

<style scoped>
.log-viewer {
  position: relative;
  width: 100%;
  /* Inside a panel the viewer must shrink with its flex parent; standalone it keeps a 420px cap. */
  flex: 1 1 auto;
  min-height: 0;
  max-height: var(--log-viewer-max-height, 420px);
  overflow-y: auto;
  overflow-x: auto;
  /* Row eviction past `windowSize` removes nodes above the viewport; Chrome's scroll anchoring
     would otherwise pull `scrollTop` upward and look like an operator scroll-away. */
  overflow-anchor: none;
  font-size: 0.78rem;
  line-height: 1.45;
}

.log-empty {
  margin: 0;
  padding: 0.75rem;
}

.log-table {
  table-layout: fixed;
  width: 100%;
  border-collapse: collapse;
}

.log-table thead th {
  position: sticky;
  top: 0;
  z-index: 1;
  background: var(--panel-elevated, #111827);
  border-bottom: 1px solid var(--border, #1f2937);
  text-align: left;
  font-weight: 600;
  padding: 0.3rem 0.5rem;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.log-th {
  position: relative;
}

.col-resizer {
  position: absolute;
  top: 0;
  right: 0;
  width: 6px;
  height: 100%;
  cursor: col-resize;
  touch-action: none;
  user-select: none;
}

.log-table tbody td {
  padding: 0.2rem 0.5rem;
  vertical-align: top;
  border-bottom: 1px solid rgba(148, 163, 184, 0.08);
}

.log-prefix,
.log-tool {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.log-prefix {
  color: var(--muted, #94a3b8);
}

.log-tool {
  color: #7dd3fc;
}

.log-message {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  white-space: pre-wrap;
  word-break: break-word;
}

.log-banner-row td {
  text-align: center;
  padding: 0.35rem;
}

.log-load-older {
  font-size: 0.75rem;
  background: transparent;
  border: 1px solid var(--border, #1f2937);
  border-radius: 999px;
  color: inherit;
  cursor: pointer;
  padding: 0.2rem 0.7rem;
}

.log-jump-latest {
  position: sticky;
  bottom: 0.4rem;
  left: 50%;
  transform: translateX(-50%);
  display: block;
  margin: 0.25rem auto;
  padding: 0.16rem 0.6rem;
  font-size: 0.7rem;
  border-radius: 999px;
  background: rgba(14, 116, 144, 0.92);
  border: 1px solid #38bdf8;
  color: #f8fafc;
  box-shadow: 0 4px 12px rgba(2, 6, 23, 0.5);
  cursor: pointer;
  z-index: 2;
}

.log-viewer.is-compact {
  overflow-x: hidden;
}

.log-viewer.is-compact .col-resizer,
.log-viewer.is-compact .log-table thead {
  display: none;
}

.log-viewer.is-compact .log-table,
.log-viewer.is-compact .log-table colgroup,
.log-viewer.is-compact .log-table col,
.log-viewer.is-compact .log-table tbody {
  display: block;
  width: 100% !important;
}

.log-viewer.is-compact .log-banner-row,
.log-viewer.is-compact .log-banner-row td {
  display: block;
  width: 100%;
  text-align: center;
}

.log-viewer.is-compact .log-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  column-gap: 0.4rem;
  row-gap: 0.14rem;
  padding: 0.3rem 0.45rem;
  border-bottom: 1px solid rgba(148, 163, 184, 0.1);
}

.log-viewer.is-compact .log-table tbody td {
  border: 0;
  padding: 0;
}

.log-viewer.is-compact .log-prefix {
  font-size: 0.68rem;
  line-height: 1.25;
  color: #64748b;
  max-width: 72%;
}

.log-viewer.is-compact .log-tool {
  font-size: 0.66rem;
  line-height: 1.25;
  padding: 0.04rem 0.35rem;
  border-radius: 4px;
  background: rgba(56, 189, 248, 0.14);
  border: 1px solid rgba(56, 189, 248, 0.28);
  color: #7dd3fc;
  max-width: 26%;
}

.log-viewer.is-compact .log-tool:empty,
.log-viewer.is-compact .log-message:empty {
  display: none;
}

.log-viewer.is-compact .log-message {
  flex: 0 0 100%;
  width: 100%;
  min-width: 0;
  font-size: 0.76rem;
  line-height: 1.45;
}

@media (max-width: 639px) {
  .col-resizer {
    display: none;
  }

  .log-table,
  .log-table colgroup,
  .log-table col {
    width: auto !important;
  }

  .log-table thead {
    display: none;
  }

  .log-table,
  .log-table tbody,
  .log-table tr,
  .log-table td {
    display: block;
    width: auto;
  }

  .log-row {
    padding: 0.35rem 0.5rem;
    border-bottom: 1px solid rgba(148, 163, 184, 0.12);
  }

  .log-table tbody td {
    border: 0;
    padding: 0;
  }

  .log-prefix,
  .log-tool {
    display: inline-block;
    max-width: 60%;
    font-size: 0.7rem;
    opacity: 0.85;
  }

  .log-tool {
    max-width: 38%;
    margin-left: 0.35rem;
    padding: 0 0.3rem;
    border-radius: 4px;
    background: rgba(56, 189, 248, 0.12);
  }

  .log-message {
    display: block;
    width: 100%;
  }
}
</style>
