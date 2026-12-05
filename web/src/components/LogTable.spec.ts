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
