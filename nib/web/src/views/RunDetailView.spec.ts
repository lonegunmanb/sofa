import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { defineComponent, h, nextTick } from 'vue'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import type { ExecutorSchema, GetTaskResp, RunTopologyResponse, TaskEvent, WSEvent } from '../api/types'
import RunDagCanvas from '../components/RunDagCanvas.vue'
import TaskInspectorDrawer from '../components/TaskInspectorDrawer.vue'
import { currentRoute, navigate } from '../router'
import RunDetailView from './RunDetailView.vue'

const stamp = '2026-01-02T00:00:00Z'
const catalogEntry: ExecutorSchema = { service: 'render', executor: 'local', display_name: 'Local runner', task_kinds: [] }
const graph: RunTopologyResponse = {
  run: { run_id: 'r1', namespace: 'team-a', service: 'render', run_kind: 'batch', display_name: 'Render run',
    status: 'RUNNING', task_counts: { RUNNING: 1, PLANNED: 1 }, created_at: stamp, updated_at: stamp },
  nodes: [
    { task_id: 't1', planned: false, status: 'RUNNING', executor: 'local' },
    { task_id: 't2', planned: true, status: 'PLANNED', executor: 'local' },
  ],
  edges: [{ from: 't1', to: 't2', edge_kind: 'scheduling', condition: 'on_ready' }],
}

const failure = (status: number, message: string) => Response.json({ code: `HTTP_${status}`, message }, { status })
const logs = 'nib.task.logs'
const events = 'nib.task.events'
const frame = (topic: string, fields: Partial<WSEvent> = {}): WSEvent => ({ topic, timestamp: stamp, payload: {}, ...fields })
const refreshEvent = frame(events, { type: 'task_dispatched', run_id: 'r1' })
function deferred() {
  let resolve!: (response: Response) => void
  const promise = new Promise<Response>((done) => { resolve = done })
  return { promise, resolve }
}

function fakeIO() {
  const sockets: Socket[] = []
  class Socket {
    onmessage?: (event: MessageEvent) => void
    close = vi.fn()
    constructor(readonly url: string) { sockets.push(this) }
    sendFrame(event: WSEvent) { this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(event) })) }
  }
  vi.stubGlobal('WebSocket', Socket)
  const topology = vi.fn((runId: string): Response | Promise<Response> => Response.json({ ...graph, run: { ...graph.run, run_id: runId } }))
  const catalog = vi.fn<() => Response | Promise<Response>>(() => Response.json({ schemas: [catalogEntry] }))
  vi.stubGlobal('fetch', async (path: string) => {
    const { pathname } = new URL(path, location.href)
    if (pathname === '/api/v1/catalog') return catalog()
    const match = /^[/]api[/]v1[/]runs[/]([^/]+)[/]topology$/.exec(pathname)
    if (match) return topology(decodeURIComponent(match[1]))
    const taskMatch = /^[/]api[/]v1[/]tasks[/]([^/]+)$/.exec(pathname)
    if (taskMatch) {
      const taskId = decodeURIComponent(taskMatch[1])
      const node = graph.nodes.find((item) => item.task_id === taskId)
      return node
        ? Response.json({ found: true, generation: 1, status: node.status as GetTaskResp['status'] } satisfies GetTaskResp)
        : failure(404, 'Task not found')
    }
    throw new Error(`Unexpected request: ${path}`)
  })
  return { topology, catalog, sockets }
}
function cleanup(wrapper: VueWrapper) {
  let mounted = true
  const unmount = () => { if (mounted) { wrapper.unmount(); mounted = false } }
  onTestFinished(unmount)
  return unmount
}
function detail(props: { runId?: string; selectedTaskId?: string; authVersion?: number } = {}) {
  const wrapper = mount(RunDetailView, { props: { runId: 'r1', authVersion: 0, ...props } })
  return { wrapper, unmount: cleanup(wrapper) }
}
async function loadedDetail(props?: Parameters<typeof detail>[0]) {
  const mounted = detail(props)
  await flushPromises()
  return mounted
}
async function routedDetail() {
  const wrapper = mount(defineComponent({ setup: () => () => {
    const route = currentRoute.value
    return route.name === 'run-detail' ? h(RunDetailView, { runId: route.runId, selectedTaskId: route.taskId, authVersion: 0 }) : null
  } }))
  cleanup(wrapper)
  await flushPromises()
  return wrapper
}
function button(wrapper: VueWrapper | ReturnType<VueWrapper['get']>, label: RegExp) {
  const found = wrapper.findAll('button').find((el) => label.test(el.attributes('aria-label') ?? el.text().trim()))
  expect(found, String(label)).toBeDefined()
  return found!
}

function expectInspector(wrapper: VueWrapper, taskId?: string, status?: string) {
  const drawer = wrapper.findComponent(TaskInspectorDrawer)
  expect(wrapper.find('[data-testid="task-inspector-placeholder"]').exists()).toBe(false)
  if (taskId === undefined) return expect(drawer.exists()).toBe(false)
  expect(drawer.exists()).toBe(true)
  expect(drawer.text()).toContain(taskId)
  if (status !== undefined) expect(drawer.text()).toContain(status)
}
async function closeInspector(wrapper: VueWrapper) {
  const drawer = wrapper.findComponent(TaskInspectorDrawer)
  expect(drawer.exists()).toBe(true)
  await button(drawer, /^close$/i).trigger('click')
  await nextTick()
  await flushPromises()
}
function expectDenied(wrapper: VueWrapper) {
  expect(wrapper.findComponent(RunDagCanvas).exists()).toBe(false)
  expectInspector(wrapper)
  expect(button(wrapper, /back to runs/i).isVisible()).toBe(true)
}
function setURL(url: string) {
  history.replaceState(null, '', url)
  window.dispatchEvent(new PopStateEvent('popstate'))
}
function travel(delta: number) {
  const moved = new Promise<void>((done) => window.addEventListener('popstate', () => done(), { once: true }))
  history.go(delta)
  return moved.then(async () => {
    await nextTick()
    await flushPromises()
    await nextTick()
    await flushPromises()
  })
}
async function advance(ms: number) {
  await vi.advanceTimersByTimeAsync(ms)
  await flushPromises()
}

describe('RunDetailView', () => {
  it('loads topology and catalog concurrently and forwards mixed topology and the schema index', async () => {
    const io = fakeIO()
    const pending = deferred()
    io.topology.mockReturnValueOnce(pending.promise)
    const { wrapper } = detail()
    await nextTick()
    expect(io.topology).toHaveBeenCalledExactlyOnceWith('r1')
    expect(io.catalog).toHaveBeenCalledTimes(1)
    pending.resolve(Response.json(graph))
    await flushPromises()
    expect(wrapper.getComponent(RunDagCanvas).props()).toMatchObject({
      runId: 'r1', nodes: graph.nodes, edges: graph.edges, runService: 'render',
      catalogIndex: new Map([['render/local', catalogEntry]]),
    })
    for (const text of ['Render run', 'team-a', 'render', 'batch', 'RUNNING', 'PLANNED']) expect(wrapper.text()).toContain(text)
    setURL('/runs/r1?task=t1')
    await button(wrapper, /^Back to Runs$/i).trigger('click')
    expect(location.pathname).toBe('/runs')
    expect(currentRoute.value).toEqual({ name: 'runs' })
  })

  it('preserves topology when catalog loading fails and normalizes malformed topology collections', async () => {
    const io = fakeIO()
    io.catalog.mockResolvedValueOnce(failure(503, 'Catalog unavailable'))
    const { wrapper } = await loadedDetail()
    const canvas = wrapper.getComponent(RunDagCanvas)
    expect([canvas.props('nodes'), canvas.props('edges')]).toEqual([graph.nodes, graph.edges])
    expect(wrapper.text()).toContain('Render run')
    io.topology.mockResolvedValueOnce(Response.json({ ...graph, run: { ...graph.run, task_counts: null }, nodes: null, edges: { unexpected: true } }))
    await button(wrapper, /refresh/i).trigger('click')
    await flushPromises()
    expect(io.topology).toHaveBeenCalledTimes(2)
    expect(wrapper.getComponent(RunDagCanvas).props()).toMatchObject({ nodes: [], edges: [] })
    expect(wrapper.text()).toContain('Render run')
  })

  it('tracks real Back and Forward without rewriting query and only writes on selection changes', async () => {
    fakeIO()
    setURL('/runs/r1?task=t1')
    navigate({ name: 'run-detail', runId: 'r1', taskId: 't2' })
    navigate({ name: 'run-detail', runId: 'r1' })
    const wrapper = await routedDetail()
    const replace = vi.spyOn(history, 'replaceState')
    const push = vi.spyOn(history, 'pushState')
    const canvas = wrapper.getComponent(RunDagCanvas)
    expect(canvas.props('selectedTaskId')).toBeUndefined()
    for (const [delta, selected] of [[-1, 't2'], [-1, 't1'], [1, 't2'], [1, undefined]] as const) {
      await travel(delta)
      expect(canvas.props('selectedTaskId')).toBe(selected)
      expect(location.search).toBe(selected ? `?task=${selected}` : '')
      expectInspector(wrapper, selected, graph.nodes.find((node) => node.task_id === selected)?.status)
    }
    expect([replace.mock.calls, push.mock.calls]).toEqual([[], []])
    canvas.vm.$emit('select-task', 't1')
    await nextTick()
    await flushPromises()
    expect(location.search).toBe('?task=t1')
    expectInspector(wrapper, 't1', 'RUNNING')
    expect(replace).toHaveBeenCalledTimes(1)
    canvas.vm.$emit('select-task', 't1')
    await nextTick()
    expect(replace).toHaveBeenCalledTimes(1)
    await closeInspector(wrapper)
    expect(location.search).toBe('')
    expectInspector(wrapper)
    expect(replace).toHaveBeenCalledTimes(2)
    expect(push).not.toHaveBeenCalled()
  })

  it('displays and closes an unknown task deep link without clearing other query parameters', async () => {
    fakeIO()
    setURL('/runs/r1?task=missing%2F%E2%98%83&filter=keep#view')
    const wrapper = await routedDetail()
    const canvas = wrapper.getComponent(RunDagCanvas)
    expect(canvas.props('selectedTaskId')).toBe('missing/☃')
    expectInspector(wrapper, 'missing/☃')
    expect(wrapper.get('[data-testid="task-missing"]').text()).toMatch(/not found|missing/i)
    await closeInspector(wrapper)
    expect(`${location.search}${location.hash}`).toBe('?filter=keep#view')
    expect(canvas.props('selectedTaskId')).toBeUndefined()
    expectInspector(wrapper)
  })

  it('refreshes topology immediately on drawer mutation and forwards the updated node', async () => {
    const io = fakeIO()
    setURL('/runs/r1?task=t1')
    const { wrapper } = await loadedDetail({ selectedTaskId: 't1', authVersion: 7 })
    const drawer = wrapper.getComponent(TaskInspectorDrawer)
    expect(drawer.props()).toMatchObject({
      runId: 'r1', taskId: 't1', node: graph.nodes[0], runService: 'render', authVersion: 7,
      catalogIndex: new Map([['render/local', catalogEntry]]),
    })
    expect(io.topology).toHaveBeenCalledExactlyOnceWith('r1')
    const nodes = [{ ...graph.nodes[0], status: 'PAUSED' }, graph.nodes[1]]
    io.topology.mockReturnValueOnce(Response.json({ ...graph, nodes }))
    drawer.vm.$emit('mutated')
    expect(io.topology.mock.calls).toEqual([['r1'], ['r1']])
    await flushPromises()
    expect(wrapper.getComponent(TaskInspectorDrawer).props('node')).toEqual(nodes[0])
    expect(wrapper.getComponent(RunDagCanvas).props('nodes')).toEqual(nodes)
    expect(location.search).toBe('?task=t1')
  })
})

// Probe 1: Debounced events interleave with prop changes and unmount.
// Probe 2: Same namespace and foreign run IDs are tested independently.
// Probe 3: Fetch call counts and mounted DOM detect unwanted refreshes and stale commits.
// Probe 4: Hard and transient refresh failures plus delayed responses across context changes.
// Probe 5: The mounted view uses the real client and WebSocket decoder with serialized responses.
describe('RunDetailView: adversarial refresh and lifecycle', () => {
  const rejectedFrames = [
    frame(logs, { type: 'log', run_id: 'r1', payload: { task_id: 't1' } }),
    frame(logs, { type: 'nib.task.stage', run_id: 'other', namespace: 'team-a', payload: { task_id: 'foreign' } }),
    frame(logs, { type: 'task_started', namespace: 'team-a', payload: { task_id: 'foreign' } }),
    frame(events, { type: 'task_submitted', run_id: 'other', namespace: 'team-a', payload: { task_id: 'foreign' } }),
    frame(events, { type: 'task_dispatched', namespace: 'team-a', payload: { task_id: 'foreign' } }),
    frame(events, { type: 'task_submitted', namespace: 'team-b', payload: { task_id: 'foreign' } }),
    frame('nib.worker.events', { type: 'task_started', run_id: 'r1', payload: { task_id: 't1' } }),
  ]
  const acceptedFrames = [
    frame(logs, { type: 'nib.task.stage', run_id: 'r1' }),
    frame(logs, { type: 'task_started', payload: { task_id: 't1' } }),
    frame(logs, { type: 'nib.task.stage', payload: { task_id: 't2' } }),
    frame(logs, { type: 'task_started', run_id: 'r1' }),
    frame(events, { type: 'task_dispatched', run_id: 'r1' }),
    frame(events, { type: 'task_dispatched', payload: { task_id: 't2' } }),
    frame(events, { type: 'task_submitted', namespace: 'team-a', payload: { task_id: 'new-task' } }),
    frame(events, { type: 'task_submitted', namespace: 'team-a', payload: { task_ids: ['new-task'] } }),
  ]

  it('subscribes to both topics, rejects unrelated frames, and debounces each eligible frame for 300 ms', async () => {
    vi.useFakeTimers()
    const io = fakeIO()
    await loadedDetail()
    expect(io.sockets).toHaveLength(1)
    const socket = io.sockets[0]
    const url = new URL(socket.url)
    expect(url.pathname).toBe('/api/v1/ws')
    expect(url.searchParams.get('topics')?.split(',').sort()).toEqual([events, logs])
    expect(io.topology).toHaveBeenCalledTimes(1)
    for (const message of rejectedFrames) socket.sendFrame(message)
    await advance(300)
    expect(io.topology).toHaveBeenCalledTimes(1)
    for (const [i, message] of acceptedFrames.entries()) {
      socket.sendFrame(message)
      await advance(299)
      expect(io.topology, JSON.stringify(message)).toHaveBeenCalledTimes(i + 1)
      await advance(1)
      expect(io.topology, JSON.stringify(message)).toHaveBeenCalledTimes(i + 2)
    }
    socket.sendFrame(acceptedFrames[0])
    await advance(200)
    socket.sendFrame(acceptedFrames[2])
    await advance(299)
    expect(io.topology).toHaveBeenCalledTimes(acceptedFrames.length + 1)
    await advance(1)
    expect(io.topology).toHaveBeenCalledTimes(acceptedFrames.length + 2)
    await advance(300)
    expect(io.topology).toHaveBeenCalledTimes(acceptedFrames.length + 2)
  })

  it('uses refreshed task membership and accepts taskless decisions only in the run namespace', async () => {
    vi.useFakeTimers()
    const io = fakeIO()
    const { wrapper } = await loadedDetail()
    expect(io.topology).toHaveBeenCalledExactlyOnceWith('r1')
    expect(wrapper.getComponent(RunDagCanvas).props('nodes')).toEqual(graph.nodes)
    expect(io.sockets).toHaveLength(1)
    const socket = io.sockets[0]
    const updatedGraph: RunTopologyResponse = {
      run: { ...graph.run, task_counts: { RUNNING: 2 } },
      nodes: [graph.nodes[0], { task_id: 't3', planned: false, status: 'RUNNING', executor: 'local' }],
      edges: [{ ...graph.edges[0], to: 't3' }],
    }
    io.topology.mockImplementation(() => Response.json(updatedGraph))
    socket.sendFrame(refreshEvent)
    await advance(300)
    expect(io.topology).toHaveBeenCalledTimes(2)
    expect(wrapper.getComponent(RunDagCanvas).props('nodes')).toEqual(updatedGraph.nodes)
    expect(io.sockets).toHaveLength(1)
    expect(socket.close).not.toHaveBeenCalled()
    const stageFrame = (taskId: string) => frame(logs, {
      type: 'nib.task.stage', namespace: graph.run.namespace,
      payload: {
        task_id: taskId, generation: 1, type: 'nib.task.stage', created_at: stamp,
        payload: { stage_id: 'render', iteration: 1, status: 'RUNNING' },
      } satisfies TaskEvent,
    })
    socket.sendFrame(stageFrame('t2'))
    await advance(300)
    expect(io.topology).toHaveBeenCalledTimes(2)
    socket.sendFrame(stageFrame('t3'))
    await advance(299)
    expect(io.topology).toHaveBeenCalledTimes(2)
    await advance(1)
    expect(io.topology).toHaveBeenCalledTimes(3)
    const decisionFrame = (namespace: string) => frame(events, { type: 'decision_created', namespace,
      payload: { decision_id: 'd1', task_id: '', owner_ref: { namespace, kind: 'batch', id: 'b1' }, generation: 0 },
    })
    socket.sendFrame(decisionFrame(graph.run.namespace))
    await advance(299)
    expect(io.topology).toHaveBeenCalledTimes(3)
    await advance(1)
    expect(io.topology).toHaveBeenCalledTimes(4)
    socket.sendFrame(decisionFrame('team-b'))
    await advance(300)
    expect(io.topology.mock.calls).toEqual([['r1'], ['r1'], ['r1'], ['r1']])
    expect(io.sockets).toHaveLength(1)
    expect(socket.close).not.toHaveBeenCalled()
  })

  it('handles namespace-only events before topology exists and still accepts matching run events', async () => {
    vi.useFakeTimers()
    const io = fakeIO()
    const pending = deferred()
    io.topology.mockReturnValueOnce(pending.promise)
    const { wrapper } = await loadedDetail()
    const socket = io.sockets[0]
    socket.sendFrame(frame(events, { namespace: 'team-a', type: 'task_submitted' }))
    await advance(300)
    expect(io.topology).toHaveBeenCalledTimes(1)
    socket.sendFrame(refreshEvent)
    await advance(300)
    expect(io.topology).toHaveBeenCalledTimes(2)
    expect(wrapper.getComponent(RunDagCanvas).props('nodes')).toEqual(graph.nodes)
    pending.resolve(failure(403, 'Obsolete response'))
    await flushPromises()
    expect(wrapper.getComponent(RunDagCanvas).props('nodes')).toEqual(graph.nodes)
  })

  it.each([401, 403, 404])('clears stale topology and offers Retry after a silent %i', async (status) => {
    vi.useFakeTimers()
    const io = fakeIO()
    const { wrapper } = await loadedDetail({ selectedTaskId: 't1' })
    expect(wrapper.getComponent(RunDagCanvas).props('nodes')).toEqual(graph.nodes)
    expectInspector(wrapper, 't1', 'RUNNING')
    io.topology.mockResolvedValueOnce(failure(status, 'Run is unavailable'))
    io.sockets[0].sendFrame(refreshEvent)
    await advance(300)
    expect(io.topology).toHaveBeenCalledTimes(2)
    expectDenied(wrapper)
    expect(wrapper.text()).not.toContain('Render run')
    await button(wrapper, /^retry$/i).trigger('click')
    await flushPromises()
    expect(io.topology).toHaveBeenCalledTimes(3)
    expect(wrapper.getComponent(RunDagCanvas).props('nodes')).toEqual(graph.nodes)
  })

  it('clears topology when an overlapping older silent refresh is denied after a newer manual refresh fails', async () => {
    vi.useFakeTimers()
    const io = fakeIO()
    const { wrapper } = await loadedDetail({ selectedTaskId: 't1' })
    expect(wrapper.getComponent(RunDagCanvas).props('nodes')).toEqual(graph.nodes)
    expectInspector(wrapper, 't1', 'RUNNING')
    const [silent, manual] = [deferred(), deferred()]
    io.topology.mockReturnValueOnce(silent.promise).mockReturnValueOnce(manual.promise)
    io.sockets[0].sendFrame(refreshEvent)
    await advance(300)
    expect(io.topology).toHaveBeenCalledTimes(2)
    await button(wrapper, /^refresh$/i).trigger('click')
    expect(io.topology).toHaveBeenCalledTimes(3)
    manual.resolve(failure(503, 'Topology temporarily unavailable'))
    await flushPromises()
    expect(wrapper.getComponent(RunDagCanvas).props('nodes')).toEqual(graph.nodes)
    silent.resolve(failure(403, 'Run is unavailable'))
    await flushPromises()
    expectDenied(wrapper)
    expect(wrapper.get('[role="alert"]').text()).toContain('Run is unavailable')
    expect(button(wrapper, /^retry$/i).isVisible()).toBe(true)
  })

  it('shows the initial failure panel for 5xx and retries without stale data', async () => {
    const io = fakeIO()
    io.topology.mockResolvedValueOnce(failure(503, 'Topology unavailable'))
    const { wrapper } = await loadedDetail()
    expectDenied(wrapper)
    await button(wrapper, /^retry$/i).trigger('click')
    await flushPromises()
    expect(io.topology).toHaveBeenCalledTimes(2)
    expect(wrapper.getComponent(RunDagCanvas).props('nodes')).toEqual(graph.nodes)
  })

  it('keeps the canvas mounted while showing a transient silent refresh warning', async () => {
    vi.useFakeTimers()
    const io = fakeIO()
    const { wrapper } = await loadedDetail()
    const canvas = wrapper.getComponent(RunDagCanvas)
    const before = wrapper.text()
    io.topology.mockResolvedValueOnce(failure(503, 'Topology temporarily unavailable'))
    io.sockets[0].sendFrame(refreshEvent)
    await advance(300)
    expect(io.topology).toHaveBeenCalledTimes(2)
    expect(wrapper.getComponent(RunDagCanvas).element === canvas.element).toBe(true)
    expect(canvas.props('nodes')).toEqual(graph.nodes)
    expect(wrapper.text()).not.toBe(before)
    expect(wrapper.text()).toMatch(/refresh.+(?:fail|unavailable)|(?:fail|unavailable).+refresh|Topology temporarily unavailable/i)
  })

  it.each(['runId', 'authVersion'] as const)('clears topology, timers and old requests when %s changes', async (prop) => {
    vi.useFakeTimers()
    const io = fakeIO()
    const { wrapper } = await loadedDetail()
    expect(wrapper.getComponent(RunDagCanvas).props('nodes')).toEqual(graph.nodes)
    const oldResponse = deferred()
    io.topology.mockReturnValueOnce(oldResponse.promise)
    const first = io.sockets[0]
    first.sendFrame(refreshEvent)
    await advance(300)
    expect(io.topology).toHaveBeenCalledTimes(2)
    first.sendFrame(refreshEvent)
    const replacement = deferred()
    io.topology.mockReturnValueOnce(replacement.promise)
    const nextRun = prop === 'runId' ? 'r2' : 'r1'
    await wrapper.setProps(prop === 'runId' ? { runId: nextRun } : { authVersion: 1 })
    expect(wrapper.findComponent(RunDagCanvas).exists()).toBe(false)
    expect(wrapper.text()).not.toContain('Render run')
    expect(first.close).toHaveBeenCalledTimes(1)
    expect(io.sockets).toHaveLength(2)
    expect(io.topology.mock.calls).toEqual([['r1'], ['r1'], [nextRun]])
    oldResponse.resolve(Response.json(graph))
    first.sendFrame(refreshEvent)
    await advance(300)
    expect(io.topology).toHaveBeenCalledTimes(3)
    expect(wrapper.findComponent(RunDagCanvas).exists()).toBe(false)
    const newNodes = [{ ...graph.nodes[0], task_id: 'new-task' }]
    replacement.resolve(Response.json({ ...graph, run: { ...graph.run, run_id: nextRun, display_name: 'New context' }, nodes: newNodes, edges: [] }))
    await flushPromises()
    expect(wrapper.getComponent(RunDagCanvas).props()).toMatchObject({ runId: nextRun, nodes: newNodes })
    expect(wrapper.text()).toContain('New context')
  })

  it('refetches the catalog on auth changes and ignores a late response from the old context', async () => {
    const io = fakeIO()
    const oldCatalog = deferred()
    const replacementSchema: ExecutorSchema = { ...catalogEntry, display_name: 'Current runner' }
    const replacementNodes = [{ ...graph.nodes[0], task_id: 'new-task', schema_ref: 'render/local' }]
    io.catalog.mockReturnValueOnce(oldCatalog.promise)
    const { wrapper } = await loadedDetail()
    expect(io.catalog).toHaveBeenCalledTimes(1)
    expect(io.topology).toHaveBeenCalledExactlyOnceWith('r1')
    io.catalog.mockResolvedValueOnce(Response.json({ schemas: [replacementSchema] }))
    io.topology.mockResolvedValueOnce(Response.json({ ...graph, run: { ...graph.run, display_name: 'Current context', task_counts: { RUNNING: 1 } },
      nodes: replacementNodes, edges: [],
    }))
    await wrapper.setProps({ authVersion: 1 })
    await flushPromises()
    expect(io.catalog).toHaveBeenCalledTimes(2)
    expect(io.topology.mock.calls).toEqual([['r1'], ['r1']])
    const canvas = wrapper.getComponent(RunDagCanvas)
    const expected = [replacementNodes, new Map([['render/local', replacementSchema]])]
    expect([canvas.props('nodes'), canvas.props('catalogIndex')]).toEqual(expected)
    oldCatalog.resolve(Response.json({ schemas: [catalogEntry, { ...catalogEntry, service: 'old-only' }] }))
    await flushPromises()
    expect([canvas.props('nodes'), canvas.props('catalogIndex')]).toEqual(expected)
  })

  it('closes the stream on unmount and cancels pending refreshes and late work', async () => {
    vi.useFakeTimers()
    const io = fakeIO()
    const pending = deferred()
    io.topology.mockReturnValueOnce(pending.promise)
    const { unmount } = await loadedDetail()
    const socket = io.sockets[0]
    socket.sendFrame(refreshEvent)
    await advance(299)
    expect(io.topology).toHaveBeenCalledTimes(1)
    unmount()
    expect(socket.close).toHaveBeenCalledTimes(1)
    expect(vi.getTimerCount()).toBe(0)
    socket.sendFrame(refreshEvent)
    pending.resolve(Response.json(graph))
    await advance(600)
    expect(io.topology).toHaveBeenCalledTimes(1)
    expect(io.sockets).toHaveLength(1)
  })
})
