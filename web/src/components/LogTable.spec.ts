import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import LogTable from './LogTable.vue'
import type { FormattedLogLine } from '../lib/logStream'

// jsdom computes no layout, so the flex scroll contract is asserted against the SFC stylesheet,
// imported as raw text through Vite (the repo has no Node type definitions for `node:fs`).
const logTableSource =
  (Object.values(
    import.meta.glob('./LogTable.vue', { query: '?raw', import: 'default', eager: true }) as Record<
      string,
      string
    >
  )[0] ?? '')

function line(index: number, overrides: Partial<FormattedLogLine> = {}): FormattedLogLine {
  return {
    key: `stream#${index}`,
    streamKey: 'stream',
    prefix: `[e1 · worker · assistant_message_delta]`,
    text: `message ${index}`,
    epoch: 1,
    kind: 'assistant_message_delta',
    role: 'worker',
    ...overrides
  }
}

function colWidth(wrapper: ReturnType<typeof mount>, selector: string): number {
  const style = wrapper.find(selector).attributes('style') ?? ''
  const match = style.match(/width:\s*(\d+(?:\.\d+)?)px/)
  return match ? Number(match[1]) : Number.NaN
}

// JSDOM ships no `PointerEvent`; an `Event` carrying `clientX` is enough for the resizer handlers.
function pointer(target: EventTarget, type: string, clientX: number): void {
  const event = new Event(type, { bubbles: true, cancelable: true })
  Object.defineProperty(event, 'clientX', { value: clientX })
  Object.defineProperty(event, 'pointerId', { value: 1 })
  target.dispatchEvent(event)
}

function waitForFrame(): Promise<void> {
  return new Promise((resolve) => {
    if (typeof window.requestAnimationFrame === 'function') {
      window.requestAnimationFrame(() => resolve())
      return
    }
    setTimeout(resolve, 5)
  })
}

describe('LogTable rendering', () => {
  it('renders table.log-table with one tbody row per line and exact tool text', () => {
    const lines = [
      line(0, { toolName: 'bash', text: '{"command":"ls"}' }),
      line(1, { toolName: 'sofa_checkpoint', text: '{"completed":[]}' }),
      line(2, { text: 'plain assistant text' })
    ]
    const wrapper = mount(LogTable, { props: { lines } })

    expect(wrapper.find('table.log-table').exists()).toBe(true)
    expect(wrapper.findAll('tbody tr')).toHaveLength(3)

    const tools = wrapper.findAll('.log-tool')
    expect(tools.map((cell) => cell.text())).toEqual(['bash', 'sofa_checkpoint', ''])
    expect(tools[0].text()).toBe('bash')
    expect(tools[1].text()).toBe('sofa_checkpoint')

    expect(wrapper.findAll('.log-prefix')).toHaveLength(3)
    expect(wrapper.findAll('.log-message')[2].text()).toBe('plain assistant text')
    expect(wrapper.find('[data-testid="node-log-viewer"]').classes()).toContain('custom-scroll')

    // The frozen DOM contract declares these three cells as test ids, not only CSS classes.
    const ids = wrapper.findAll('[data-testid="log-tool"]')
    expect(ids).toHaveLength(3)
    expect(ids[0].text()).toBe('bash')
    expect(ids[1].text()).toBe('sofa_checkpoint')
    expect(wrapper.findAll('[data-testid="log-prefix"]')).toHaveLength(3)
    expect(wrapper.find('[data-testid="log-prefix"]').text()).toBe(
      '[e1 · worker · assistant_message_delta]'
    )
    expect(wrapper.findAll('[data-testid="log-message"]')[2].text()).toBe('plain assistant text')
  })

  it('shows the empty state when no lines are available', () => {
    const wrapper = mount(LogTable, { props: { lines: [] } })
    expect(wrapper.text()).toContain('No log events yet.')
    expect(wrapper.find('table.log-table').exists()).toBe(false)
  })

  it('keeps the DOM bounded for 2000 lines and expands on demand', async () => {
    const lines = Array.from({ length: 2000 }, (_, i) => line(i))
    const wrapper = mount(LogTable, { props: { lines } })

    const initialRows = wrapper.findAll('tbody tr').length
    expect(initialRows).toBeLessThanOrEqual(301)
    expect(initialRows).toBe(301)
    expect(wrapper.find('[data-testid="log-load-older"]').text()).toContain('1700 hidden')

    await wrapper.find('[data-testid="log-load-older"]').trigger('click')
    const expandedRows = wrapper.findAll('tbody tr').length
    expect(expandedRows).toBeGreaterThan(initialRows)
    expect(expandedRows).toBe(801)
  })
})

describe('LogTable column resizers', () => {
  it('grows the tool column by the pointer delta and clamps at 80px', async () => {
    const wrapper = mount(LogTable, { props: { lines: [line(0)], attachTo: document.body } })
    expect(colWidth(wrapper, 'col.log-col-tool')).toBe(110)

    const handle = wrapper.find('[data-testid="log-col-resizer-tool"]')
    pointer(handle.element, 'pointerdown', 100)
    pointer(window, 'pointermove', 160)
    pointer(window, 'pointerup', 160)
    await nextTick()

    expect(colWidth(wrapper, 'col.log-col-tool')).toBe(170)

    pointer(handle.element, 'pointerdown', 300)
    pointer(window, 'pointermove', 0)
    pointer(window, 'pointerup', 0)
    await nextTick()

    const clamped = colWidth(wrapper, 'col.log-col-tool')
    expect(clamped).toBeGreaterThanOrEqual(80)
    expect(clamped).toBe(80)
    wrapper.unmount()
  })

  it('resizes the source column independently', async () => {
    const wrapper = mount(LogTable, { props: { lines: [line(0)], attachTo: document.body } })
    expect(colWidth(wrapper, 'col.log-col-prefix')).toBe(220)
    const handle = wrapper.find('[data-testid="log-col-resizer-prefix"]')
    pointer(handle.element, 'pointerdown', 500)
    pointer(window, 'pointermove', 540)
    pointer(window, 'pointerup', 540)
    await nextTick()
    expect(colWidth(wrapper, 'col.log-col-prefix')).toBe(260)
    wrapper.unmount()
  })
})

describe('LogTable auto-scroll', () => {
  it('pauses scroll measurement when active=false', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)], active: false },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 0

    await wrapper.setProps({ lines: [line(0), line(1), line(2)] })
    await nextTick()
    await waitForFrame()

    expect(viewer.scrollTop).toBe(0)
    wrapper.unmount()
  })

  it('follows a tail-only text growth that keeps the row count constant', async () => {
    const lines = [line(0), line(1)]
    const wrapper = mount(LogTable, {
      props: { lines },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 0

    // The open delta grows in place: same length, same keys, only the tail text changes.
    await wrapper.setProps({ lines: [line(0), line(1, { text: 'message 1 plus a longer chunk' })] })
    await nextTick()
    await waitForFrame()

    expect(viewer.scrollTop).toBe(1000)
    wrapper.unmount()
  })

  it('pauses inside the 32px dead band and resumes only within the threshold', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)] },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })

    viewer.scrollTop = 500
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    await wrapper.setProps({ lines: [line(0), line(1)] })
    await nextTick()
    await waitForFrame()
    expect(viewer.scrollTop).toBe(500)

    // Within 32px of the bottom the table is still considered "following".
    viewer.scrollTop = 880
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    await wrapper.setProps({ lines: [line(0), line(1), line(2)] })
    await nextTick()
    await waitForFrame()
    expect(viewer.scrollTop).toBe(1000)
    wrapper.unmount()
  })

  it('cancels a queued frame when the table becomes inactive before it runs', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)], active: true },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 0

    await wrapper.setProps({ lines: [line(0), line(1)] })
    await nextTick()
    await wrapper.setProps({ active: false })
    await waitForFrame()
    await waitForFrame()

    expect(viewer.scrollTop).toBe(0)
    wrapper.unmount()
  })

  it('does not move a paused viewport on a queued frame after the operator scrolls away', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)] },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 1000

    await wrapper.setProps({ lines: [line(0), line(1)] })
    await nextTick()

    // The operator scrolls up while the follow frame is still queued.
    viewer.scrollTop = 200
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    await waitForFrame()

    expect(viewer.scrollTop).toBe(200)
    wrapper.unmount()
  })

  it('ignores scroll measurement while inactive so a paused table stays paused', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)], active: false },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 1000

    // A scroll event while inactive must not re-arm following.
    viewer.scrollTop = 0
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    await wrapper.setProps({ lines: [line(0), line(1)] })
    await nextTick()
    await waitForFrame()
    expect(viewer.scrollTop).toBe(0)

    await wrapper.setProps({ active: true })
    await waitForFrame()
    expect(viewer.scrollTop).toBe(1000)
    wrapper.unmount()
  })

  it('scrolls to the bottom when active', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)], active: true },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 0

    await wrapper.setProps({ lines: [line(0), line(1)] })
    await nextTick()
    await waitForFrame()

    expect(viewer.scrollTop).toBe(1000)
    wrapper.unmount()
  })
})

describe('LogTable flex scroll chain (issue #17)', () => {
  it('opts into the panel scroll contract instead of an independent scroller', () => {
    const wrapper = mount(LogTable, { props: { lines: [line(1)] } })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]')

    expect(viewer.classes()).toContain('log-viewer')
    // The panel's wheel guard keys off `.custom-scroll`, so the viewer must keep the opt-in class.
    expect(viewer.classes()).toContain('custom-scroll')
  })

  it('lets the viewer shrink inside a flex column while keeping its standalone cap', () => {
    const css = logTableSource.slice(logTableSource.indexOf('.log-viewer {'))
    const body = css.slice(0, css.indexOf('}'))

    expect(body).toContain('flex: 1 1 auto')
    expect(body).toContain('min-height: 0')
    expect(body).toContain('max-height: var(--log-viewer-max-height, 420px)')
    expect(body).toContain('overflow-y: auto')
  })

  it('keeps the virtualization window and existing testids intact', async () => {
    const lines = Array.from({ length: 40 }, (_, index) => line(index))
    const wrapper = mount(LogTable, { props: { lines, windowSize: 5 } })
    await nextTick()

    expect(wrapper.findAll('.log-row')).toHaveLength(5)
    expect(wrapper.find('[data-testid="log-load-older"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="log-message"]').exists()).toBe(true)
  })
})

interface StyleRule {
  selector: string
  body: string
  inMedia: boolean
}

// Minimal stylesheet splitter: enough for the flat single-level `@media` blocks used here.
function styleRules(): StyleRule[] {
  const start = logTableSource.indexOf('<style')
  const bodyStart = logTableSource.indexOf('>', start) + 1
  const css = logTableSource.slice(bodyStart, logTableSource.lastIndexOf('</style>'))
  const rules: StyleRule[] = []
  let mediaDepth = 0
  let buffer = ''
  let index = 0
  while (index < css.length) {
    const char = css[index]
    if (char === '{') {
      const header = buffer.trim()
      buffer = ''
      if (header.startsWith('@media')) {
        mediaDepth += 1
        index += 1
        continue
      }
      let cursor = index + 1
      let body = ''
      while (cursor < css.length && css[cursor] !== '}') {
        body += css[cursor]
        cursor += 1
      }
      rules.push({ selector: header, body, inMedia: mediaDepth > 0 })
      index = cursor + 1
      continue
    }
    if (char === '}') {
      mediaDepth = Math.max(0, mediaDepth - 1)
      buffer = ''
      index += 1
      continue
    }
    buffer += char
    index += 1
  }
  return rules
}

function installViewportMetrics(scrollHeight: number, clientHeight: number): () => void {
  const proto = HTMLElement.prototype
  Object.defineProperty(proto, 'scrollHeight', { configurable: true, get: () => scrollHeight })
  Object.defineProperty(proto, 'clientHeight', { configurable: true, get: () => clientHeight })
  return () => {
    delete (proto as unknown as Record<string, unknown>).scrollHeight
    delete (proto as unknown as Record<string, unknown>).clientHeight
  }
}

describe('LogTable compact two-row terminal (issue #17b)', () => {
  it('marks the viewer compact while keeping the table DOM contract', () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0, { toolName: 'bash' })], compact: true }
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]')

    expect(viewer.classes()).toContain('is-compact')
    expect(wrapper.find('table.log-table').exists()).toBe(true)
    expect(wrapper.find('tbody').exists()).toBe(true)
    expect(wrapper.findAll('tr.log-row')).toHaveLength(1)
    expect(wrapper.find('td.log-prefix[data-testid="log-prefix"]').exists()).toBe(true)
    expect(wrapper.find('td.log-tool[data-testid="log-tool"]').exists()).toBe(true)
    expect(wrapper.find('td.log-message[data-testid="log-message"]').exists()).toBe(true)
  })

  it('does not mark the viewer compact by default', () => {
    const wrapper = mount(LogTable, { props: { lines: [line(0)] } })
    expect(wrapper.find('[data-testid="node-log-viewer"]').classes()).not.toContain('is-compact')
  })

  it('never overrides .log-table display outside the compact scope or a media query', () => {
    const offenders = styleRules()
      .filter((rule) => !rule.inMedia && !/\bis-compact\b/.test(rule.selector))
      .filter((rule) => /\.log-table\b/.test(rule.selector))
      .filter((rule) => /(^|[;{\s])display\s*:/.test(rule.body))

    expect(offenders.map((rule) => rule.selector)).toEqual([])
  })

  it('ships compact block rules for the two-row terminal', () => {
    const compactRules = styleRules().filter((rule) => /\.log-viewer\.is-compact\b/.test(rule.selector))
    expect(compactRules.length).toBeGreaterThan(0)
    expect(compactRules.some((rule) => /display\s*:\s*block/.test(rule.body))).toBe(true)
    expect(compactRules.some((rule) => /\.log-row\b/.test(rule.selector) && /flex-wrap\s*:\s*wrap/.test(rule.body))).toBe(true)
    expect(compactRules.some((rule) => /\.log-message\b/.test(rule.selector) && /flex\s*:\s*0 0 100%/.test(rule.body))).toBe(true)
  })
})

describe('LogTable follow engine (issue #17b)', () => {
  it('mounts already pinned to the newest row', () => {
    const restore = installViewportMetrics(1000, 100)
    try {
      const wrapper = mount(LogTable, {
        props: { lines: [line(0), line(1), line(2)], active: true },
        attachTo: document.body
      })
      const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
      expect(viewer.scrollTop).toBe(1000)
      wrapper.unmount()
    } finally {
      restore()
    }
  })

  it('keeps following when a burst grows scrollHeight before the follow frame runs', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)] },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    let scrollHeight = 1000
    Object.defineProperty(viewer, 'scrollHeight', { configurable: true, get: () => scrollHeight })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 1000
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')

    // The burst lands while the queued rAF has not run yet: content grew, the viewport did not move.
    scrollHeight = 2600
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(wrapper.find('[data-testid="log-jump-latest"]').exists()).toBe(false)

    await waitForFrame()
    expect(viewer.scrollTop).toBe(2600)

    await wrapper.setProps({ lines: [line(0), line(1), line(2)] })
    await nextTick()
    await waitForFrame()
    expect(viewer.scrollTop).toBe(2600)
    expect(wrapper.find('[data-testid="log-jump-latest"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('pauses on a manual scroll-up, shows the pill and stops forcing the viewport down', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)], active: true },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 2000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 2000
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(wrapper.find('[data-testid="log-jump-latest"]').exists()).toBe(false)

    viewer.scrollTop = 600
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(wrapper.find('[data-testid="log-jump-latest"]').exists()).toBe(true)

    await wrapper.setProps({ lines: [line(0), line(1), line(2)] })
    await nextTick()
    await waitForFrame()
    expect(viewer.scrollTop).toBe(600)
    wrapper.unmount()
  })

  it('resumes following once the operator pulls back inside the dead band', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)], active: true },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 2000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 600
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(wrapper.find('[data-testid="log-jump-latest"]').exists()).toBe(true)

    viewer.scrollTop = 1980
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(wrapper.find('[data-testid="log-jump-latest"]').exists()).toBe(false)

    await wrapper.setProps({ lines: [line(0), line(1), line(2)] })
    await nextTick()
    await waitForFrame()
    expect(viewer.scrollTop).toBe(2000)
    wrapper.unmount()
  })

  it('resumes and hides the pill when it is clicked', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)], active: true },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 2000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 200
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')

    const pill = wrapper.find('[data-testid="log-jump-latest"]')
    expect(pill.exists()).toBe(true)
    await pill.trigger('click')

    expect(wrapper.find('[data-testid="log-jump-latest"]').exists()).toBe(false)
    expect(viewer.scrollTop).toBe(2000)

    await wrapper.setProps({ lines: [line(0), line(1)] })
    await nextTick()
    await waitForFrame()
    expect(viewer.scrollTop).toBe(2000)
    wrapper.unmount()
  })
})

// Issue #29: the follow engine keeps dropping out during streaming because passive/programmatic
// scroll echoes, sub-pixel jitter and top-window trimming are misread as user scroll-aways.
interface ViewportMetrics {
  scrollHeight: number
  clientHeight: number
}

function viewport(el: HTMLElement, metrics: ViewportMetrics): ViewportMetrics {
  const state = { ...metrics }
  Object.defineProperty(el, 'scrollHeight', { configurable: true, get: () => state.scrollHeight })
  Object.defineProperty(el, 'clientHeight', { configurable: true, get: () => state.clientHeight })
  return state
}

// A browser-like `scrollTop`: every write clamps to max(0, scrollHeight - clientHeight) and is
// counted, so a no-op write on an already-pinned viewport is observable.
function clampedScrollTop(
  el: HTMLElement,
  metrics: ViewportMetrics
): { writes: () => number; top: () => number } {
  let writes = 0
  let top = 0
  Object.defineProperty(el, 'scrollTop', {
    configurable: true,
    get: () => top,
    set: (value: number) => {
      writes += 1
      top = Math.max(0, Math.min(value, Math.max(0, metrics.scrollHeight - metrics.clientHeight)))
    }
  })
  return { writes: () => writes, top: () => top }
}

class FakeResizeObserver {
  static instances: FakeResizeObserver[] = []

  readonly observed: Element[] = []
  readonly unobserved: Element[] = []
  disconnected = false

  constructor(readonly callback: ResizeObserverCallback) {
    FakeResizeObserver.instances.push(this)
  }

  observe(target: Element): void {
    this.observed.push(target)
  }

  unobserve(target: Element): void {
    this.unobserved.push(target)
  }

  disconnect(): void {
    this.disconnected = true
  }

  fire(): void {
    this.callback([], this as unknown as ResizeObserver)
  }
}

function installResizeObserver(): () => void {
  const original = (globalThis as { ResizeObserver?: typeof ResizeObserver }).ResizeObserver
  FakeResizeObserver.instances = []
  ;(globalThis as { ResizeObserver?: unknown }).ResizeObserver = FakeResizeObserver
  return () => {
    if (original) (globalThis as { ResizeObserver?: unknown }).ResizeObserver = original
    else delete (globalThis as { ResizeObserver?: unknown }).ResizeObserver
    FakeResizeObserver.instances = []
  }
}

function wheel(target: EventTarget, deltaY: number): void {
  target.dispatchEvent(new WheelEvent('wheel', { deltaY, bubbles: true, cancelable: true }))
}

function pill(wrapper: ReturnType<typeof mount>) {
  return wrapper.find('[data-testid="log-jump-latest"]')
}

describe('LogTable follow engine hardening (issue #29)', () => {
  it('keeps following across repeated bursty appends with sub-pixel scroll jitter', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)], active: true },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    const metrics = viewport(viewer, { scrollHeight: 1000, clientHeight: 100 })
    viewer.scrollTop = 1000
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(false)

    let lines = [line(0)]
    for (let burst = 1; burst <= 5; burst += 1) {
      lines = [...lines, line(burst)]
      await wrapper.setProps({ lines })
      await nextTick()

      // The burst lands before the queued frame, and the passive event reports a jittered offset.
      const previousTop = viewer.scrollTop
      metrics.scrollHeight += 300
      viewer.scrollTop = previousTop - 0.5
      await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
      expect(pill(wrapper).exists()).toBe(false)

      await waitForFrame()
      expect(viewer.scrollTop).toBe(metrics.scrollHeight)
      expect(pill(wrapper).exists()).toBe(false)
    }
    wrapper.unmount()
  })

  it('treats a late programmatic echo as our own write but still honours a real scroll-away', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)], active: true },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    const metrics = viewport(viewer, { scrollHeight: 1000, clientHeight: 100 })
    const counter = clampedScrollTop(viewer, metrics)
    viewer.scrollTop = 1000
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(counter.top()).toBe(900)
    expect(pill(wrapper).exists()).toBe(false)

    // The programmatic jump lands on the clamped bottom after the content grew.
    metrics.scrollHeight = 1300
    await wrapper.setProps({ lines: [line(0), line(1)] })
    await nextTick()
    await waitForFrame()
    expect(counter.top()).toBe(1200)

    // The layout expands after our write; the echo is 2 px below the offset we wrote, which is a
    // distinguishable displacement (beyond FOLLOW_EPSILON) but still consistent with our own jump.
    metrics.scrollHeight = 1700
    viewer.scrollTop = 1198
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(false)

    await waitForFrame()
    expect(counter.top()).toBe(1600)
    expect(pill(wrapper).exists()).toBe(false)

    // A displacement far from our written offset is genuine user movement and must disengage.
    viewer.scrollTop = 900
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(true)
    wrapper.unmount()
  })

  it('does not rewrite an already-pinned, browser-clamped viewport', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)], active: true },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    const metrics = viewport(viewer, { scrollHeight: 1000, clientHeight: 100 })
    const counter = clampedScrollTop(viewer, metrics)
    viewer.scrollTop = 1000
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    await waitForFrame()

    expect(counter.top()).toBe(900)
    const pinnedWrites = counter.writes()

    // A capped buffer keeps scrollHeight/row count stable: nothing to re-pin, so nothing is written.
    await wrapper.setProps({ lines: [line(1, { text: 'capped replacement' })] })
    await nextTick()
    await waitForFrame()
    expect(counter.writes()).toBe(pinnedWrites)
    expect(pill(wrapper).exists()).toBe(false)
    wrapper.unmount()
  })

  it('disengages on wheel-up and scroll-up, and Latest re-arms follow', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)], active: true },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    const metrics = viewport(viewer, { scrollHeight: 2000, clientHeight: 100 })
    viewer.scrollTop = 2000
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(false)

    // A wheel-up is explicit user intent even before the matching scroll event is delivered.
    wheel(viewer, -120)
    await nextTick()
    expect(pill(wrapper).exists()).toBe(true)

    // The matching upward scroll lands inside the 32 px dead band (1900 - 1884 = 16 px); the latched
    // wheel intent must keep follow off instead of re-arming on proximity alone.
    viewer.scrollTop = 1884
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(true)

    await wrapper.setProps({ lines: [line(0), line(1)] })
    await nextTick()
    await waitForFrame()
    expect(viewer.scrollTop).toBe(1884)
    expect(pill(wrapper).exists()).toBe(true)

    viewer.scrollTop = 1500
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    await wrapper.setProps({ lines: [line(0), line(1), line(2)] })
    await nextTick()
    await waitForFrame()
    expect(viewer.scrollTop).toBe(1500)
    expect(pill(wrapper).exists()).toBe(true)

    await pill(wrapper).trigger('click')
    expect(pill(wrapper).exists()).toBe(false)
    expect(viewer.scrollTop).toBe(metrics.scrollHeight)

    metrics.scrollHeight = 2300
    await wrapper.setProps({ lines: [line(0), line(1), line(2), line(3)] })
    await nextTick()
    await waitForFrame()
    expect(viewer.scrollTop).toBe(2300)
    expect(pill(wrapper).exists()).toBe(false)
    wrapper.unmount()
  })

  it('keeps following when top-window trimming shrinks scrollHeight and clamps scrollTop', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0)], active: true },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    const metrics = viewport(viewer, { scrollHeight: 2600, clientHeight: 100 })
    viewer.scrollTop = 2600
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(false)

    // Old rows leave the top window: the row count stays stable but the scroll height shrinks.
    metrics.scrollHeight = 1600
    viewer.scrollTop = 1400
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(false)

    await waitForFrame()
    expect(viewer.scrollTop).toBe(1600)
    expect(pill(wrapper).exists()).toBe(false)

    // Even a single-pixel trim must not be classified as a user scroll-away.
    metrics.scrollHeight = 1599
    viewer.scrollTop = 1440
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(false)

    await waitForFrame()
    expect(viewer.scrollTop).toBe(1599)
    expect(pill(wrapper).exists()).toBe(false)
    wrapper.unmount()
  })

  it('observes container and table resizes and re-pins while follow is engaged', async () => {
    const restore = installResizeObserver()
    try {
      const wrapper = mount(LogTable, {
        props: { lines: [line(0)], active: true },
        attachTo: document.body
      })
      const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
      const table = wrapper.find('table.log-table').element
      const metrics = viewport(viewer, { scrollHeight: 1000, clientHeight: 100 })
      const counter = clampedScrollTop(viewer, metrics)
      viewer.scrollTop = 1000
      await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')

      expect(FakeResizeObserver.instances).toHaveLength(1)
      const observer = FakeResizeObserver.instances[0]
      expect(observer.observed).toContain(viewer)
      expect(observer.observed).toContain(table)

      metrics.scrollHeight = 1500
      observer.fire()
      await nextTick()
      await waitForFrame()
      expect(counter.top()).toBe(1400)
      expect(pill(wrapper).exists()).toBe(false)

      // A genuine scroll-away disconnects the observer and later callbacks must not re-pin.
      metrics.scrollHeight = 2000
      viewer.scrollTop = 600
      await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
      expect(pill(wrapper).exists()).toBe(true)
      await nextTick()
      expect(observer.disconnected).toBe(true)

      const pausedWrites = counter.writes()
      observer.fire()
      await nextTick()
      await waitForFrame()
      expect(counter.writes()).toBe(pausedWrites)
      expect(counter.top()).toBe(600)

      // Latest re-arms follow and re-attaches a fresh observer.
      await pill(wrapper).trigger('click')
      await nextTick()
      expect(FakeResizeObserver.instances).toHaveLength(2)
      const rearmed = FakeResizeObserver.instances[1]
      expect(rearmed.disconnected).toBe(false)

      await wrapper.setProps({ active: false })
      await nextTick()
      expect(rearmed.disconnected).toBe(true)

      wrapper.unmount()
    } finally {
      restore()
    }
  })

  it('releases the observed table when the list empties and re-observes it when rows return', async () => {
    const restore = installResizeObserver()
    try {
      const wrapper = mount(LogTable, {
        props: { lines: [line(0)], active: true },
        attachTo: document.body
      })
      const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
      viewport(viewer, { scrollHeight: 1000, clientHeight: 100 })
      await nextTick()

      expect(FakeResizeObserver.instances).toHaveLength(1)
      const observer = FakeResizeObserver.instances[0]
      const firstTable = wrapper.find('table.log-table').element
      expect(observer.observed).toContain(firstTable)

      // The empty state drops table.log-table from the DOM: the stale target must be released even
      // though no replacement exists.
      await wrapper.setProps({ lines: [] })
      await nextTick()
      expect(wrapper.find('table.log-table').exists()).toBe(false)
      expect(observer.unobserved).toContain(firstTable)

      // Rows returning must be picked up again without creating a second observer.
      await wrapper.setProps({ lines: [line(1)] })
      await nextTick()
      const secondTable = wrapper.find('table.log-table').element
      expect(secondTable).not.toBe(firstTable)
      expect(observer.observed).toContain(secondTable)
      expect(FakeResizeObserver.instances).toHaveLength(1)

      wrapper.unmount()
    } finally {
      restore()
    }
  })

  it('disconnects the resize observer when unmounted while still following', async () => {
    const restore = installResizeObserver()
    try {
      const wrapper = mount(LogTable, {
        props: { lines: [line(0)], active: true },
        attachTo: document.body
      })
      const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
      viewport(viewer, { scrollHeight: 1000, clientHeight: 100 })
      await nextTick()

      expect(FakeResizeObserver.instances).toHaveLength(1)
      const observer = FakeResizeObserver.instances[0]
      expect(wrapper.find('[data-testid="log-jump-latest"]').exists()).toBe(false)

      wrapper.unmount()
      expect(observer.disconnected).toBe(true)
    } finally {
      restore()
    }
  })

  it('coalesces a resize callback and an append into one write per frame and never loops', async () => {
    const restore = installResizeObserver()
    try {
      const wrapper = mount(LogTable, {
        props: { lines: [line(0)], active: true },
        attachTo: document.body
      })
      const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
      const metrics = viewport(viewer, { scrollHeight: 1000, clientHeight: 100 })
      const counter = clampedScrollTop(viewer, metrics)
      viewer.scrollTop = 1000
      await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
      await waitForFrame()

      const observer = FakeResizeObserver.instances[0]
      const before = counter.writes()

      // The observer callback and several appends inside one tick must share a single scheduled
      // frame and therefore a single scrollTop write.
      metrics.scrollHeight = 1300
      observer.fire()
      wrapper.setProps({ lines: [line(0), line(1)] })
      wrapper.setProps({ lines: [line(0), line(1), line(2)] })
      wrapper.setProps({ lines: [line(0), line(1), line(2), line(3)] })
      await nextTick()
      await waitForFrame()
      expect(counter.writes()).toBe(before + 1)
      expect(counter.top()).toBe(1200)

      // Idle frames must not schedule or loop additional writes.
      observer.fire()
      await nextTick()
      await waitForFrame()
      expect(counter.writes()).toBe(before + 1)
      expect(pill(wrapper).exists()).toBe(false)
      wrapper.unmount()
    } finally {
      restore()
    }
  })
})

// Issue #41: the compact inline terminal still dropped follow when the windowed rows slid past
// `windowSize` (Chrome scroll anchoring pulling `scrollTop` up) and when a manual Refresh replaced
// every row with fresh keys while the tail signature stayed identical.
describe('LogTable compact sliding-window and refresh follow (issue #41)', () => {
  it('disables browser scroll anchoring on the log viewer', () => {
    const start = logTableSource.indexOf('.log-viewer {')
    expect(start).toBeGreaterThanOrEqual(0)
    const css = logTableSource.slice(start, logTableSource.indexOf('}', start))
    expect(css).toContain('overflow-anchor: none')
  })

  it('keeps following when window eviction past windowSize pulls scrollTop up with H_new >= H_old', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0), line(1), line(2)], active: true, windowSize: 3, compact: true },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    const metrics = viewport(viewer, { scrollHeight: 1000, clientHeight: 100 })
    viewer.scrollTop = 1000
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(false)

    // A fourth line evicts line 0 from the three-row window; the row count stays flat while the
    // first key advances, and the content grows (H_new = 1200 >= H_old = 1000).
    await wrapper.setProps({ lines: [line(0), line(1), line(2), line(3)] })
    await nextTick()

    // Scroll anchoring pulls the offset up even though the operator never scrolled.
    metrics.scrollHeight = 1200
    viewer.scrollTop = 880
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(false)

    await waitForFrame()
    expect(viewer.scrollTop).toBe(1200)
    expect(pill(wrapper).exists()).toBe(false)
    wrapper.unmount()
  })

  it('treats an eviction shift as passive but still honours a real scroll-away afterwards', async () => {
    const wrapper = mount(LogTable, {
      props: { lines: [line(0), line(1), line(2)], active: true, windowSize: 3, compact: true },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    const metrics = viewport(viewer, { scrollHeight: 1000, clientHeight: 100 })
    viewer.scrollTop = 1000
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')

    await wrapper.setProps({ lines: [line(0), line(1), line(2), line(3)] })
    await nextTick()
    metrics.scrollHeight = 1200
    viewer.scrollTop = 880
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    await waitForFrame()
    expect(viewer.scrollTop).toBe(1200)

    // A second upward move with no content shift is genuine user intent and must pause follow.
    viewer.scrollTop = 600
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(true)
    wrapper.unmount()
  })

  it('re-pins to the latest line after a full replacement even when keys and tail signature match', async () => {
    const rows = [line(0), line(1)]
    const wrapper = mount(LogTable, {
      props: { lines: rows, active: true, revision: 0 },
      attachTo: document.body
    })
    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    const metrics = viewport(viewer, { scrollHeight: 1000, clientHeight: 100 })
    viewer.scrollTop = 1000
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(false)

    // Refresh hands back an equivalent array (same keys, same tail) and remounts the rows, which
    // resets the viewport to the top before any follow frame can observe the new tail.
    await wrapper.setProps({ lines: [line(0), line(1)], revision: 1 })
    await nextTick()
    viewer.scrollTop = 0
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(pill(wrapper).exists()).toBe(false)

    await waitForFrame()
    expect(viewer.scrollTop).toBe(metrics.scrollHeight)
    expect(pill(wrapper).exists()).toBe(false)

    // Following continues for subsequent appends.
    await wrapper.setProps({ lines: [line(0), line(1), line(2)], revision: 1 })
    metrics.scrollHeight = 1300
    await nextTick()
    await waitForFrame()
    expect(viewer.scrollTop).toBe(1300)
    expect(pill(wrapper).exists()).toBe(false)
    wrapper.unmount()
  })
})
