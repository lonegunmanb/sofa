import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { defineComponent, h, nextTick, ref } from 'vue'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import type { StageDefinition, TaskEvent } from '../api/types'
import TaskLogPanel from './TaskLogPanel.vue'

const stamp = '2026-01-02T00:00:00Z'
const topic = 'nib.task.logs'
const stages: StageDefinition[] = [{ id: 'prepare', label: 'Prepare assets' }, { id: 'render', label: 'Render image' }]
const props = { taskId: 'task-a', generation: 3, authVersion: 1, stages }
function line(payload: string, fields: Partial<TaskEvent> = {}): TaskEvent {
  return { event_id: `id-${payload}`, task_id: 'task-a', generation: 3, attempt: 1, type: 'log', created_at: stamp, payload, ...fields }
}
function snapshot(events: TaskEvent[] = [], truncated = false): Response {
  return Response.json({ task_id: 'task-a', generation: 3, events, truncated })
}
function wire() {
  const sockets: Socket[] = []
  const operations: string[] = []
  class Socket {
    onmessage?: (frame: MessageEvent) => void
    close = vi.fn()
    constructor(readonly url: string) { sockets.push(this); operations.push('subscribe') }
    deliver(payload: unknown, name = topic) {
      this.onmessage?.(new MessageEvent('message', { data: JSON.stringify({ topic: name, timestamp: stamp, payload }) }))
    }
  }
  let reply = (_path: string): Response | Promise<Response> => snapshot()
  const fetch = vi.fn(async (path: string) => { operations.push('snapshot'); return reply(path) })
  vi.stubGlobal('WebSocket', Socket)
  vi.stubGlobal('fetch', fetch)
  return { sockets, operations, fetch, reply: (fn: typeof reply) => { reply = fn } }
}
function deferred() {
  let resolve!: (response: Response) => void
  const promise = new Promise<Response>((done) => { resolve = done })
  return { resolve, promise }
}
function cleanup(wrapper: VueWrapper) {
  let mounted = true
  const unmount = () => { if (mounted) { mounted = false; wrapper.unmount() } }
  onTestFinished(unmount)
  return unmount
}
function panel() {
  const wrapper = mount(TaskLogPanel, { props })
  return { wrapper, unmount: cleanup(wrapper) }
}
function button(wrapper: VueWrapper, label: string) {
  const match = wrapper.findAll('button').find((item) => (item.attributes('aria-label') ?? item.text().trim()) === label)
  expect(match, `button: ${label}`).toBeDefined()
  return match!
}

// Probe 1: Interleave snapshot, live deliveries, prop switches, and unmount.
// Probe 2: Replay overlap, foreign task/generation, and buffer capacity.
// Probe 3: Check network call order and rendered log content independently.
// Probe 4: Scoped HTTP failures and superseded snapshots must not publish rows.
// Probe 5: Real HTTP JSON and WebSocket decoding with malformed inner frames.
describe('TaskLogPanel: adversarial snapshot and live stream', () => {
  it.skip('subscribes before the 500-line snapshot and retains buffered and live frames in order', async () => {
    const io = wire()
    const pending = deferred()
    io.reply(() => pending.promise)
    const { wrapper } = panel()
    await nextTick()
    expect(io.operations).toEqual(['subscribe', 'snapshot'])
    expect(new URL(io.sockets[0].url).searchParams.get('topics')).toBe(topic)
    const url = new URL(io.fetch.mock.calls[0][0], location.href)
    expect(url.pathname).toBe('/api/v1/tasks/task-a/events')
    expect(Object.fromEntries(url.searchParams)).toEqual({ generation: '3', tail_lines: '500' })
    const overlap = line('overlap-frame', { event_id: 'common' })
    io.sockets[0].deliver(overlap)
    io.sockets[0].deliver(JSON.stringify(line('buffered-frame')))
    pending.resolve(snapshot([line('snapshot-frame'), overlap]))
    await flushPromises()
    io.sockets[0].deliver(line('subsequent-frame'))
    await nextTick()
    expect(wrapper.text().match(/snapshot-frame|overlap-frame|buffered-frame|subsequent-frame/g)).toEqual([
      'snapshot-frame', 'overlap-frame', 'buffered-frame', 'subsequent-frame',
    ])
  })

  it.skip('ignores foreign task, foreign generation, wrong topic, and malformed payloads', async () => {
    const io = wire()
    const { wrapper } = panel()
    await flushPromises()
    const [socket] = io.sockets
    socket.deliver(line('foreign-task', { task_id: 'task-b' }))
    socket.deliver(line('foreign-generation', { generation: 2 }))
    socket.deliver(line('wrong-topic'), 'nib.task.events')
    socket.deliver('{malformed-payload')
    socket.deliver(JSON.stringify(line('matching-frame')))
    await nextTick()
    expect(wrapper.text()).toContain('matching-frame')
    expect(wrapper.text()).not.toMatch(/foreign-task|foreign-generation|wrong-topic|malformed-payload/)
  })

  it.skip('keeps the parent stage filter and the stage capsules in sync in both directions', async () => {
    const io = wire()
    io.reply(() => snapshot([
      line('first', { payload: { stage_id: 'prepare', message: 'prepared-assets' } }),
      line('second', { payload: { stage_id: 'render', message: 'rendered-image' } }),
    ]))
    const filter = ref('')
    const wrapper = mount(defineComponent({ setup: () => () => h(TaskLogPanel, {
      ...props, stageFilter: filter.value, 'onUpdate:stageFilter': (stage) => { filter.value = stage },
    }) }))
    cleanup(wrapper)
    await flushPromises()
    expect(wrapper.text()).toContain('prepared-assets')
    expect(wrapper.text()).toContain('rendered-image')
    filter.value = 'render'
    await nextTick()
    expect(wrapper.text()).toContain('rendered-image')
    expect(wrapper.text()).not.toContain('prepared-assets')
    await button(wrapper, 'Prepare assets').trigger('click')
    expect(filter.value).toBe('prepare')
    expect(wrapper.text()).toContain('prepared-assets')
    expect(wrapper.text()).not.toContain('rendered-image')
    await button(wrapper, 'All').trigger('click')
    expect(filter.value).toBe('')
    expect(wrapper.text()).toContain('rendered-image')
    expect(io.fetch).toHaveBeenCalledTimes(1)
  })

  it.skip('shows a truncation notice when the server marks a short snapshot truncated', async () => {
    const io = wire()
    io.reply(() => snapshot([line('retained-tail')], true))
    const { wrapper } = panel()
    await flushPromises()
    expect(wrapper.text()).toContain('retained-tail')
    expect(wrapper.text()).toMatch(/truncat|older logs/i)
  })

  it.skip('shows an eviction notice even when the server did not truncate the snapshot', async () => {
    const io = wire()
    io.reply(() => snapshot(Array.from({ length: 500 }, (_, i) => line(`history-${i}`))))
    const { wrapper } = panel()
    await flushPromises()
    expect(wrapper.text()).not.toMatch(/truncat|evict|older logs/i)
    for (let i = 0; i < 1500; i += 1) io.sockets[0].deliver(line(`live-${i}`))
    await nextTick()
    expect(wrapper.text()).not.toMatch(/truncat|evict|older logs/i)
    io.sockets[0].deliver(line('just-over-capacity'))
    await nextTick()
    expect(wrapper.text()).toMatch(/truncat|evict|older logs/i)
  })

  for (const [status, code, message, diagnostic] of [
    [401, 'UNAUTHORIZED', 'Session expired', /401|unauthoriz|sign in|session expired/i],
    [403, 'FORBIDDEN_NAMESPACE', 'Namespace access denied', /403|forbid|denied/i],
    [404, 'TASK_NOT_FOUND', 'Task no longer exists', /404|not found|no longer exists/i],
  ] as const) {
    it.skip(`clears logs, disconnects, and rejects subsequent frames after HTTP ${status}`, async () => {
      const io = wire()
      io.reply(() => snapshot([line('prior-snapshot')]))
      const { wrapper } = panel()
      await flushPromises()
      expect(wrapper.text()).toContain('prior-snapshot')
      const pending = deferred()
      io.reply(() => pending.promise)
      await wrapper.setProps({ authVersion: 2 })
      expect(io.sockets[0].close).toHaveBeenCalledTimes(1)
      expect(io.sockets).toHaveLength(2)
      expect(io.fetch).toHaveBeenCalledTimes(2)
      const socket = io.sockets[1]
      socket.deliver(line('buffered-before-error'))
      pending.resolve(Response.json({ code, message }, { status }))
      await flushPromises()
      expect(socket.close).toHaveBeenCalledTimes(1)
      socket.deliver(line('late-after-error'))
      await nextTick()
      expect(wrapper.text()).toMatch(diagnostic)
      expect(wrapper.text()).not.toMatch(/prior-snapshot|buffered-before-error|late-after-error/)
    })
  }

  it.skip('resubscribes on generation and task changes and discards superseded snapshots', async () => {
    const io = wire()
    const old = deferred()
    const generation = deferred()
    io.fetch.mockReturnValueOnce(old.promise).mockReturnValueOnce(generation.promise)
    const { wrapper } = panel()
    await wrapper.setProps({ generation: 4 })
    expect(new URL(io.fetch.mock.calls[1][0], location.href).searchParams.get('generation')).toBe('4')
    io.reply(() => Response.json({ task_id: 'task-b', events: [line('current-task-line', { task_id: 'task-b', generation: 4 })] }))
    await wrapper.setProps({ taskId: 'task-b' })
    await flushPromises()
    expect(new URL(io.fetch.mock.calls[2][0], location.href).pathname).toBe('/api/v1/tasks/task-b/events')
    expect(io.sockets.map(({ close }) => close.mock.calls.length)).toEqual([1, 1, 0])
    old.resolve(snapshot([line('superseded-task-line')]))
    generation.resolve(snapshot([line('superseded-generation-line', { generation: 4 })]))
    await flushPromises()
    expect(wrapper.text()).toContain('current-task-line')
    expect(wrapper.text()).not.toMatch(/superseded-task-line|superseded-generation-line/)
  })

  it.skip('closes the socket on unmount while the initial snapshot is in flight', async () => {
    const io = wire()
    const pending = deferred()
    io.reply(() => pending.promise)
    const { unmount } = panel()
    await nextTick()
    expect(io.sockets).toHaveLength(1)
    expect(io.fetch).toHaveBeenCalledTimes(1)
    const socket = io.sockets[0]
    expect(socket.close).not.toHaveBeenCalled()
    unmount()
    socket.deliver(line('after-unmount'))
    pending.resolve(snapshot([line('late-snapshot')]))
    await flushPromises()
    expect(socket.close).toHaveBeenCalledTimes(1)
    expect(io.sockets).toHaveLength(1)
    expect(io.fetch).toHaveBeenCalledTimes(1)
  })
})
