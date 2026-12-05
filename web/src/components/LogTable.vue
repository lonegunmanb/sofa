<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import type { FormattedLogLine } from '../lib/logStream'

const props = withDefaults(
  defineProps<{
    lines: FormattedLogLine[]
    active?: boolean
    windowSize?: number
  }>(),
  { active: true, windowSize: 300 }
)

const EXPAND_STEP = 500
const MIN_COL_WIDTH = 80
const FOLLOW_THRESHOLD = 32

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

function scrollToBottom() {
  const el = viewerEl.value
  if (!el) return
  el.scrollTop = el.scrollHeight
}

// The follow decision is re-checked when the frame runs, not only when it is scheduled: a pending
// frame queued while the table was live must never move the viewport after the table was paused or
// the operator scrolled away in the meantime.
function runScheduledScroll() {
  frameId = null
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
  const distance = el.scrollHeight - el.scrollTop - el.clientHeight
  follow.value = distance <= FOLLOW_THRESHOLD
}

// A growing delta or a capped buffer keeps the row count constant, so the follower tracks the
// rendered tail identity/text length rather than `lines.length` alone.
const tailSignature = computed(() => {
  const all = displayLines.value
  const last = all.length ? all[all.length - 1] : null
  return `${all.length}:${last?.key ?? ''}:${last?.text.length ?? 0}`
})

watch(tailSignature, scheduleScroll)
watch(
  () => props.active,
  (active) => {
    if (active) {
      scheduleScroll()
      return
    }
    cancelScheduledScroll()
  }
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

onUnmounted(() => {
  cancelScheduledScroll()
  endResize()
})
</script>

<template>
  <div
    ref="viewerEl"
    class="log-viewer custom-scroll"
    data-testid="node-log-viewer"
    @scroll.passive="onScroll"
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
  </div>
</template>

<style scoped>
.log-viewer {
  width: 100%;
  /* Inside a panel the viewer must shrink with its flex parent; standalone it keeps a 420px cap. */
  flex: 1 1 auto;
  min-height: 0;
  max-height: var(--log-viewer-max-height, 420px);
  overflow-y: auto;
  overflow-x: auto;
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
