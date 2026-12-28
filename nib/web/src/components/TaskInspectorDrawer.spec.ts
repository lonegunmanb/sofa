import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import type { Decision, ExecutorSchema, GetTaskResp, TaskCapabilities, TopologyNode } from '../api/types'
import { indexCatalog } from '../lib/schemaLookup'
import JsonSchemaViewer from './JsonSchemaViewer.vue'
import TaskInspectorDrawer from './TaskInspectorDrawer.vue'
import TaskInteractPanel from './TaskInteractPanel.vue'
import TaskLogPanel from './TaskLogPanel.vue'

const stamp = '2026-01-02T00:00:00Z'
const taskId = 'task-a'
const owner = { namespace: 'team-a', kind: 'batch', id: 'owner-a' }
const capabilities: TaskCapabilities = { checkpoint: true, pause: true, decision: false, live_query: true, readiness: true }
const payloadSchema = { type: 'object', properties: { frames: { type: 'number' } } }
function catalog(overrides: Partial<TaskCapabilities> = {}) {
  const schema: ExecutorSchema = { service: 'render', executor: 'local', display_name: 'Local renderer', task_kinds: [{
    kind: 'image', display_name: 'Image render', payload_schema: payloadSchema,
    stages: [{ id: 'prepare', label: 'Prepare assets', color: '#123' }, { id: 'render', label: 'Render image' }],
    capabilities: { ...capabilities, ...overrides },
  }] }
  return indexCatalog([schema])
}
function detail(fields: Partial<GetTaskResp> = {}, id = taskId): GetTaskResp {
  return { found: true, status: 'RUNNING', generation: 3, attempt: 2, control_version: 8,
    process_id: 'process-visible', readiness_message: 'Renderer is ready',
    spec: { task_id: id, generation: 3, priority: 0, owner, executor: 'local', task_kind: 'image', resources: {}, payload: { frames: 2 } }, ...fields }
}
function decision(id = 'decision-a', fields: Partial<Decision> = {}): Decision {
  return { id, task_id: taskId, generation: 3, owner_ref: owner, status: 'PENDING', prompt: 'Choose render quality', ...fields }
}
const liveNode: TopologyNode = { task_id: taskId, planned: false, status: 'RUNNING', executor: 'local', task_kind: 'image' }
const timelineNode: TopologyNode = { ...liveNode, stage_snapshot: { task_id: taskId, generation: 3, attempt: 2, updated_at: stamp, stages: [
  { stage_id: 'prepare', status: 'SUCCEEDED', iteration: 1, summary: 'First asset pass', updated_at: stamp },
  { stage_id: 'prepare', status: 'SUCCEEDED', iteration: 2, summary: 'Second asset pass', updated_at: stamp },
  { stage_id: 'render', status: 'RUNNING', iteration: 1, summary: 'Rendering preview', updated_at: stamp },
] } }
const failure = (status: number, code: string, message: string) => Response.json({ code, message }, { status })
function deferred() {
  let resolve!: (response: Response) => void
  const promise = new Promise<Response>((done) => { resolve = done })
  return { resolve, promise }
}
function wire(initial = detail(), pending: Decision[] = []) {
  const task = vi.fn<(id: string) => Response | Promise<Response>>(() => Response.json(initial))
  const decisions = vi.fn<(url: URL) => Response | Promise<Response>>(() => Response.json({ decisions: pending }))
  const mutation = vi.fn<(path: string, body: unknown) => Response | Promise<Response>>(() => Response.json({ accepted: true, status: 'RUNNING' }))
  const events = vi.fn(() => Response.json({ task_id: taskId, events: [] }))
  class Socket { close() {} }
  const fetch = vi.fn(async (path: string, init: RequestInit) => {
    const url = new URL(path, location.href)
    const parts = url.pathname.split('/')
    if (init.method === 'POST') return mutation(url.pathname, JSON.parse(String(init.body)))
    if (url.pathname === '/api/v1/decisions') return decisions(url)
    if (parts[3] === 'tasks' && parts[5] === 'events') return events()
    if (parts[3] === 'tasks' && parts.length === 5) return task(decodeURIComponent(parts[4]))
    throw new Error(`Unexpected request: ${path}`)
  })
  vi.stubGlobal('fetch', fetch)
  vi.stubGlobal('WebSocket', Socket)
  return { task, decisions, mutation, events, fetch }
}
function drawer(overrides: { taskId?: string; node?: TopologyNode; authVersion?: number; catalogIndex?: ReadonlyMap<string, ExecutorSchema> } = {}) {
  const wrapper = mount(TaskInspectorDrawer, { props: { runId: 'run-a', taskId, runService: 'render', authVersion: 1, catalogIndex: catalog(), ...overrides } })
  onTestFinished(() => wrapper.unmount())
  return wrapper
}
function control(wrapper: VueWrapper, label: RegExp, required?: true) {
  const found = wrapper.findAll<HTMLButtonElement>('button, [role=tab]').find((item) => label.test(item.attributes('aria-label') ?? item.text().trim()))
  if (required) expect(found, `control: ${label}`).toBeDefined()
  return found
}
async function click(wrapper: VueWrapper, label: RegExp) { await control(wrapper, label, true)!.trigger('click') }
function decisionInput(wrapper: VueWrapper) { return wrapper.get<HTMLInputElement | HTMLTextAreaElement>('textarea, input[type=text]:not([readonly])') }

// Probe 1: Tabs, stage timeline, and mutations interleave with refreshes.
// Probe 2: Decisions share a task but span generations; grant and secret fields are independent.
// Probe 3: Check request bodies, call counts, child props and presented DOM.
// Probe 4: Deferred replies, denied auth, decision outage, and version conflict.
// Probe 5: Real client wire bytes, schema lookup, and mounted production components.
describe('TaskInspectorDrawer: adversarial lifecycle and data isolation', () => {
  it('keeps a planned node RPC-free and fetches when the same node becomes real', async () => {
    const io = wire()
    const wrapper = drawer({ node: { ...liveNode, status: 'PLANNED', planned: true } })
    await flushPromises()
    expect(wrapper.text()).toContain('PLANNED')
    expect(io.task).not.toHaveBeenCalled()
    expect(io.decisions).not.toHaveBeenCalled()
    expect(io.events).not.toHaveBeenCalled()
    await click(wrapper, /Schema.*Payload/i)
    expect(wrapper.getComponent(JsonSchemaViewer).props('schema')).toEqual(payloadSchema)
    for (const label of [/^Logs$/i, /^Checkpoints$/i, /^Interact$/i]) {
      const item = control(wrapper, label)
      if (item) expect(item.element.disabled || item.attributes('aria-disabled') === 'true').toBe(true)
    }
    await wrapper.setProps({ node: liveNode })
    await flushPromises()
    expect(io.task).toHaveBeenCalledExactlyOnceWith(taskId)
    await click(wrapper, /Overview.*Stages/i)
    expect(wrapper.text()).toContain('process-visible')
    expect(wrapper.text()).not.toContain('PLANNED')
  })

  it('selects Overview when a schema update removes the active Interact tab', async () => {
    wire()
    const wrapper = drawer({ node: liveNode })
    await flushPromises()
    await click(wrapper, /^Interact$/i)
    expect(wrapper.getComponent(TaskInteractPanel).props()).toMatchObject({ taskId, generation: 3, status: 'RUNNING', enabled: true, authVersion: 1 })
    await wrapper.setProps({ catalogIndex: catalog({ live_query: false }) })
    await flushPromises()
    expect(control(wrapper, /^Interact$/i)).toBeUndefined()
    expect(wrapper.findComponent(TaskInteractPanel).exists()).toBe(false)
    expect(wrapper.text()).toContain('process-visible')
  })

  it('selects Overview when a real node becomes planned while Logs is active', async () => {
    const io = wire()
    const wrapper = drawer({ node: liveNode })
    await flushPromises()
    await click(wrapper, /^Logs$/i)
    expect(wrapper.findComponent(TaskLogPanel).exists()).toBe(true)
    await wrapper.setProps({ node: { ...liveNode, planned: true, status: 'PLANNED' } })
    await flushPromises()
    expect(wrapper.text()).toContain('PLANNED')
    expect(wrapper.findComponent(TaskLogPanel).exists()).toBe(false)
    expect(io.task).toHaveBeenCalledTimes(1)
  })

  it('falls back when Checkpoints is disabled and no checkpoint exists', async () => {
    wire()
    const wrapper = drawer({ node: liveNode })
    await flushPromises()
    await click(wrapper, /^Checkpoints$/i)
    await wrapper.setProps({ catalogIndex: catalog({ checkpoint: false }) })
    await flushPromises()
    expect(control(wrapper, /^Checkpoints$/i)).toBeUndefined()
    expect(wrapper.text()).toContain('process-visible')
  })

  it('clears the tab, stage filter, cancel confirmation and decision draft when switching tasks', async () => {
    const first = decision()
    const second = decision('decision-b', { task_id: 'task-b', prompt: 'Choose output size' })
    const io = wire(detail({ status: 'WAITING_HUMAN', pending_decision_id: first.id }), [first])
    const wrapper = drawer({ node: timelineNode })
    await flushPromises()
    await decisionInput(wrapper).setValue('draft for previous task')
    await click(wrapper, /^Cancel$/i)
    expect(control(wrapper, /confirm.*cancel|yes.*cancel/i)).toBeDefined()
    expect(io.mutation).not.toHaveBeenCalled()
    await click(wrapper, /Render image/i)
    expect(wrapper.getComponent(TaskLogPanel).props('stageFilter')).toBe('render')
    io.task.mockImplementationOnce((id) => Response.json(detail({ status: 'WAITING_HUMAN', pending_decision_id: second.id, process_id: 'new-process' }, id)))
    io.decisions.mockReturnValueOnce(Response.json({ decisions: [second] }))
    await wrapper.setProps({ taskId: 'task-b', node: { ...liveNode, task_id: 'task-b', status: 'WAITING_HUMAN' } })
    await flushPromises()
    expect(io.task.mock.calls).toEqual([[taskId], ['task-b']])
    expect(wrapper.text()).toContain('new-process')
    expect(wrapper.text()).toContain('Choose output size')
    expect(wrapper.text()).not.toMatch(/Choose render quality|process-visible|draft for previous task/i)
    expect(wrapper.findComponent(TaskLogPanel).exists()).toBe(false)
    expect(control(wrapper, /confirm.*cancel|yes.*cancel/i)).toBeUndefined()
    expect(decisionInput(wrapper).element.value).toBe('')
    await click(wrapper, /^Logs$/i)
    expect(wrapper.getComponent(TaskLogPanel).props()).toMatchObject({ taskId: 'task-b', stageFilter: '' })
  })

  it('clears old task detail and controls while the next task is still loading', async () => {
    const io = wire()
    const wrapper = drawer()
    await flushPromises()
    const oldControl = /^(Pause|Cancel)$/i
    expect(wrapper.text()).toContain('process-visible')
    expect(control(wrapper, /^Pause$/i)).toBeDefined()
    expect(control(wrapper, /^Cancel$/i)).toBeDefined()
    const replacement = deferred()
    io.task.mockReturnValueOnce(replacement.promise)
    await wrapper.setProps({ taskId: 'task-b' })
    await flushPromises()
    expect(io.task.mock.calls).toEqual([[taskId], ['task-b']])
    expect(wrapper.text()).not.toContain('process-visible')
    expect(control(wrapper, oldControl)).toBeUndefined()
    replacement.resolve(Response.json(detail({ process_id: 'replacement-process' }, 'task-b')))
    await flushPromises()
    expect(wrapper.text()).toContain('replacement-process')
    expect(control(wrapper, /^Pause$/i)).toBeDefined()
  })

  for (const [context, change] of [['task', { taskId: 'task-b' }], ['auth', { authVersion: 2 }]] as const) {
    it(`clears action and decision errors while the replacement ${context} request is pending`, async () => {
      const io = wire(detail({ status: 'WAITING_HUMAN', pending_decision_id: 'decision-a' }))
      io.decisions.mockReturnValueOnce(failure(503, 'DECISION_STORE_UNAVAILABLE', 'Decision store unavailable'))
      io.mutation.mockReturnValueOnce(failure(403, 'FORBIDDEN_ROLE', 'Role cannot cancel this task'))
      const wrapper = drawer()
      await flushPromises()
      const decisionError = /decision.*unavailable|unable to load decisions|failed to load decisions/i
      const actionError = /forbidden.role|role cannot cancel|insufficient permission/i
      await click(wrapper, /^Cancel$/i)
      await click(wrapper, /confirm.*cancel|yes.*cancel/i)
      await flushPromises()
      expect(io.mutation).toHaveBeenCalledExactlyOnceWith('/api/v1/tasks/task-a/cancel', expect.objectContaining({ generation: 3, control_version: 9 }))
      expect(wrapper.text()).toMatch(decisionError)
      expect(wrapper.text()).toMatch(actionError)
      const replacement = deferred()
      const nextId = 'taskId' in change ? change.taskId : taskId
      io.task.mockReturnValueOnce(replacement.promise)
      await wrapper.setProps(change)
      await flushPromises()
      expect(io.task.mock.calls).toEqual([[taskId], [nextId]])
      expect(wrapper.text()).not.toMatch(decisionError)
      expect(wrapper.text()).not.toMatch(actionError)
      replacement.resolve(Response.json(detail({ status: 'WAITING_HUMAN', process_id: 'clean-process' }, nextId)))
      await flushPromises()
      expect(wrapper.text()).toContain('clean-process')
      expect(wrapper.text()).not.toMatch(decisionError)
      expect(wrapper.text()).not.toMatch(actionError)
    })
  }

  it('ignores an old task detail that arrives after the replacement task', async () => {
    const io = wire()
    const previous = deferred()
    io.task.mockReturnValueOnce(previous.promise)
    const wrapper = drawer()
    io.task.mockReturnValueOnce(Response.json(detail({ process_id: 'replacement-process' }, 'task-b')))
    await wrapper.setProps({ taskId: 'task-b' })
    await flushPromises()
    expect(wrapper.text()).toContain('replacement-process')
    previous.resolve(Response.json(detail({ process_id: 'superseded-process' })))
    await flushPromises()
    expect(wrapper.text()).toContain('replacement-process')
    expect(wrapper.text()).not.toContain('superseded-process')
  })

  for (const [status, code, message] of [
    [401, 'UNAUTHORIZED', 'Session expired'],
    [403, 'FORBIDDEN_NAMESPACE', 'Namespace access denied'],
    [404, 'TASK_NOT_FOUND', 'Task no longer exists'],
  ] as const) {
    it(`refetches on auth changes and clears old detail, drafts and decisions after HTTP ${status}`, async () => {
      const io = wire(detail({ status: 'WAITING_HUMAN', pending_decision_id: 'decision-a' }), [decision()])
      const wrapper = drawer()
      await flushPromises()
      expect(wrapper.text()).toContain('process-visible')
      expect(wrapper.text()).toContain('Choose render quality')
      await decisionInput(wrapper).setValue('private draft for old auth')
      const replacement = deferred()
      io.task.mockReturnValueOnce(replacement.promise)
      await wrapper.setProps({ authVersion: 2 })
      expect(io.task.mock.calls).toEqual([[taskId], [taskId]])
      expect(wrapper.text()).not.toContain('Choose render quality')
      replacement.resolve(failure(status, code, message))
      await flushPromises()
      expect(wrapper.text()).not.toMatch(/process-visible|choose render quality|private draft for old auth/i)
      expect(wrapper.find('textarea').exists()).toBe(false)
      expect(control(wrapper, /^Cancel$/i)).toBeUndefined()
      io.task.mockReturnValueOnce(Response.json(detail({ status: 'WAITING_HUMAN', pending_decision_id: 'decision-new', process_id: 'new-auth-process' })))
      io.decisions.mockReturnValueOnce(Response.json({ decisions: [decision('decision-new', { prompt: 'Current prompt' })] }))
      await wrapper.setProps({ authVersion: 3 })
      await flushPromises()
      expect(wrapper.text()).toContain('new-auth-process')
      expect(wrapper.text()).toContain('Current prompt')
      expect(decisionInput(wrapper).element.value).toBe('')
    })
  }

  it('fences an in-flight decision lookup across auth versions', async () => {
    const previous = decision()
    const current = decision('decision-new', { prompt: 'Confirm the preview size' })
    const io = wire(detail({ status: 'WAITING_HUMAN', pending_decision_id: previous.id }))
    const old = deferred()
    io.decisions.mockReturnValueOnce(old.promise)
    const wrapper = drawer()
    await flushPromises()
    expect(io.decisions).toHaveBeenCalledTimes(1)
    expect(wrapper.text()).toContain('process-visible')
    io.task.mockReturnValueOnce(Response.json(detail({ status: 'WAITING_HUMAN', pending_decision_id: current.id, process_id: 'authorized-process' })))
    io.decisions.mockReturnValueOnce(Response.json({ decisions: [current] }))
    await wrapper.setProps({ authVersion: 2 })
    await flushPromises()
    expect(io.task.mock.calls).toEqual([[taskId], [taskId]])
    expect(io.decisions).toHaveBeenCalledTimes(2)
    expect(wrapper.text()).toContain('authorized-process')
    expect(wrapper.text()).toContain(current.id)
    expect(wrapper.text()).toContain(current.prompt)
    old.resolve(Response.json({ decisions: [previous] }))
    await flushPromises()
    expect(wrapper.text()).toContain('authorized-process')
    expect(wrapper.text()).toContain(current.id)
    expect(wrapper.text()).toContain(current.prompt)
    expect(wrapper.text()).not.toContain(previous.id)
    expect(wrapper.text()).not.toContain(previous.prompt)
    expect(wrapper.text()).not.toContain('process-visible')
  })

  it('loads pending decisions when decision capability arrives after task detail', async () => {
    const queued = decision('decision-late', { prompt: 'Pick output size' })
    const io = wire(detail({ status: 'PAUSED' }), [queued])
    const wrapper = drawer({
      node: { ...liveNode, status: 'PAUSED' },
      catalogIndex: new Map<string, ExecutorSchema>(),
    })
    await flushPromises()
    expect(io.task).toHaveBeenCalledExactlyOnceWith(taskId)
    expect(io.decisions).not.toHaveBeenCalled()
    await wrapper.setProps({ catalogIndex: catalog({ decision: true }) })
    await flushPromises()
    expect(io.decisions).toHaveBeenCalledTimes(1)
    expect(Object.fromEntries(io.decisions.mock.calls[0][0].searchParams)).toEqual({ task_id: taskId, status: 'PENDING' })
    expect(wrapper.text()).toContain('Pick output size')
  })

  it('refreshes the open drawer on a live status transition and resumes with its decision ID', async () => {
    const io = wire(detail({ status: 'WAITING_HUMAN', pending_decision_id: 'decision-live', decision_answer: null }))
    const wrapper = drawer({
      node: { ...liveNode, status: 'WAITING_HUMAN' },
      catalogIndex: catalog({ pause: false, decision: true }),
    })
    await flushPromises()
    expect(control(wrapper, /^Resume$/i)).toBeUndefined()
    await click(wrapper, /Schema.*Payload/i)
    io.task.mockReturnValueOnce(Response.json(detail({
      status: 'DECISION_ANSWERED',
      pending_decision_id: 'decision-live',
      decision_answer: 'continue',
      control_version: 7,
    })))
    await wrapper.setProps({ node: { ...liveNode, status: 'DECISION_ANSWERED' } })
    await flushPromises()
    expect(control(wrapper, /Schema.*Payload/i, true)!.attributes('aria-selected')).toBe('true')
    expect(control(wrapper, /^Resume$/i, true)!.element.disabled).toBe(false)
    await click(wrapper, /^Resume$/i)
    await flushPromises()
    expect(io.mutation).toHaveBeenCalledExactlyOnceWith('/api/v1/tasks/task-a/resume', {
      generation: 3,
      control_version: 8,
      decision_id: 'decision-live',
    })
  })

  it('allows DECISION_ANSWERED to Resume with its decision ID even when pause is disabled', async () => {
    const io = wire(detail({ status: 'DECISION_ANSWERED', pending_decision_id: 'decision-a', decision_answer: 'continue' }))
    const wrapper = drawer({ catalogIndex: catalog({ pause: false, decision: true }) })
    await flushPromises()
    expect(control(wrapper, /^Pause$/i)).toBeUndefined()
    expect(control(wrapper, /^Resume$/i, true)!.element.disabled).toBe(false)
    io.task.mockReturnValueOnce(Response.json(detail({ control_version: 9, process_id: 'resumed-process' })))
    await click(wrapper, /^Resume$/i)
    await flushPromises()
    expect(io.mutation).toHaveBeenCalledExactlyOnceWith('/api/v1/tasks/task-a/resume', { generation: 3, control_version: 9, decision_id: 'decision-a' })
    expect(io.task).toHaveBeenCalledTimes(2)
    expect(wrapper.text()).toContain('resumed-process')
    expect(wrapper.emitted('mutated')).toHaveLength(1)
  })

  it('orders matching pending decisions first and sends a Plain Text answer through one JSON encoding', async () => {
    const current = decision('decision-current')
    const unversioned = decision('unversioned', { generation: undefined, prompt: 'Unversioned prompt' })
    const stale = decision('older-generation', { generation: 2, prompt: 'Stale generation prompt' })
    const io = wire(detail({ status: 'WAITING_HUMAN', pending_decision_id: current.id }), [unversioned, stale, current])
    const wrapper = drawer()
    await flushPromises()
    expect(io.decisions).toHaveBeenCalledTimes(1)
    expect(Object.fromEntries(io.decisions.mock.calls[0][0].searchParams)).toEqual({ task_id: taskId, status: 'PENDING' })
    const text = wrapper.text()
    expect(text).not.toContain('Stale generation prompt')
    expect(text).toContain('Choose render quality')
    expect(text).toContain('Unversioned prompt')
    expect(text.indexOf('Choose render quality')).toBeLessThan(text.indexOf('Unversioned prompt'))
    const answer = `Use ${JSON.stringify('high')} quality
第二行`
    await decisionInput(wrapper).setValue(answer)
    io.mutation.mockReturnValueOnce(Response.json({ accepted: true, decision: { ...current, status: 'ANSWERED', answer } }))
    io.task.mockReturnValueOnce(Response.json(detail({ status: 'DECISION_ANSWERED', pending_decision_id: current.id, decision_answer: answer })))
    io.decisions.mockReturnValueOnce(Response.json({ decisions: [] }))
    await click(wrapper, /^(Submit( answer)?|Answer)$/i)
    await flushPromises()
    expect(io.mutation).toHaveBeenCalledExactlyOnceWith('/api/v1/decisions/decision-current/answer', { task_id: taskId, generation: 3, answer })
    expect(wrapper.emitted('mutated')).toHaveLength(1)
  })

  it('preserves loaded task detail when the pending decision store returns HTTP 503', async () => {
    const io = wire(detail({ status: 'WAITING_HUMAN', pending_decision_id: 'decision-a' }))
    io.decisions.mockReturnValueOnce(failure(503, 'DECISION_STORE_UNAVAILABLE', 'Decision store unavailable'))
    const wrapper = drawer()
    await flushPromises()
    expect(io.task).toHaveBeenCalledExactlyOnceWith(taskId)
    expect(io.decisions).toHaveBeenCalledTimes(1)
    expect(wrapper.text()).toMatch(/decision.*unavailable|unable to load decisions|failed to load decisions/i)
    expect(wrapper.text()).toContain('WAITING_HUMAN')
    expect(wrapper.text()).toContain('process-visible')
    expect(control(wrapper, /^Cancel$/i)).toBeDefined()
    await click(wrapper, /Schema.*Payload/i)
    expect(wrapper.getComponent(JsonSchemaViewer).props('schema')).toEqual(payloadSchema)
  })

  it('refetches on control-version conflict and uses the current version on retry', async () => {
    const io = wire()
    io.mutation.mockReturnValueOnce(failure(409, 'CONTROL_VERSION_STALE', 'Control version is stale'))
    io.task.mockReturnValueOnce(Response.json(detail())).mockReturnValueOnce(Response.json(detail({ control_version: 14 })))
    const wrapper = drawer()
    await flushPromises()
    await click(wrapper, /^Pause$/i)
    await flushPromises()
    expect(io.mutation).toHaveBeenCalledTimes(1)
    expect(io.mutation.mock.calls[0]).toEqual(['/api/v1/tasks/task-a/pause', expect.objectContaining({ generation: 3, control_version: 9 })])
    expect(io.task).toHaveBeenCalledTimes(2)
    expect(wrapper.emitted('mutated')).toBeUndefined()
    expect(wrapper.text()).toContain('HTTP 409 CONTROL_VERSION_STALE')
    await click(wrapper, /^Pause$/i)
    await flushPromises()
    expect(io.mutation).toHaveBeenCalledTimes(2)
    expect(io.mutation.mock.calls[1]).toEqual(['/api/v1/tasks/task-a/pause', expect.objectContaining({ generation: 3, control_version: 15 })])
    expect(wrapper.emitted('mutated')).toHaveLength(1)
    expect(wrapper.text()).not.toContain('HTTP 409 CONTROL_VERSION_STALE')
  })

  it('refreshes both task and decision list on a decision conflict without emitting mutated', async () => {
    const previous = decision()
    const current = decision('decision-current', { prompt: 'Fresh pending decision' })
    const io = wire(detail({ status: 'WAITING_HUMAN', pending_decision_id: previous.id }), [previous])
    const wrapper = drawer()
    await flushPromises()
    await decisionInput(wrapper).setValue('continue')
    io.mutation.mockReturnValueOnce(failure(409, 'DECISION_ALREADY_ANSWERED', 'Already answered'))
    io.task.mockReturnValueOnce(Response.json(detail({ status: 'WAITING_HUMAN', pending_decision_id: current.id })))
    io.decisions.mockReturnValueOnce(Response.json({ decisions: [current] }))
    await click(wrapper, /^(Submit( answer)?|Answer)$/i)
    await flushPromises()
    expect(io.mutation).toHaveBeenCalledTimes(1)
    expect(io.task).toHaveBeenCalledTimes(2)
    expect(io.decisions).toHaveBeenCalledTimes(2)
    expect(wrapper.text()).toContain('Fresh pending decision')
    expect(wrapper.text()).not.toContain('Choose render quality')
    expect(wrapper.emitted('mutated')).toBeUndefined()
    expect(wrapper.text()).toContain('HTTP 409 DECISION_ALREADY_ANSWERED')
  })

  it('keeps DECISION_ALREADY_ANSWERED feedback visible after an empty recovery list', async () => {
    const previous = decision()
    const io = wire(detail({ status: 'WAITING_HUMAN', pending_decision_id: previous.id }), [previous])
    const wrapper = drawer()
    await flushPromises()
    expect(wrapper.text()).toContain('Choose render quality')
    await decisionInput(wrapper).setValue('continue')
    io.mutation.mockReturnValueOnce(failure(409, 'DECISION_ALREADY_ANSWERED', 'Already answered'))
    io.task.mockReturnValueOnce(Response.json(detail({
      status: 'DECISION_ANSWERED',
      pending_decision_id: previous.id,
      decision_answer: 'continue',
    })))
    io.decisions.mockReturnValueOnce(Response.json({ decisions: [] }))
    await click(wrapper, /^(Submit( answer)?|Answer)$/i)
    await flushPromises()
    expect(io.mutation).toHaveBeenCalledTimes(1)
    expect(io.task).toHaveBeenCalledTimes(2)
    expect(io.decisions).toHaveBeenCalledTimes(2)
    expect(wrapper.text()).toContain('DECISION_ANSWERED')
    expect(wrapper.text()).toContain('HTTP 409 DECISION_ALREADY_ANSWERED')
    expect(wrapper.text()).not.toContain('Choose render quality')
    expect(wrapper.emitted('mutated')).toBeUndefined()
  })

  it('renders safe artifact metadata and only a boolean badge for each cross-namespace grant', async () => {
    const base = detail({ status: 'SUCCEEDED' })
    const inputSentinel = 'fixture-input-capability-marker'
    const outputSentinel = 'fixture-output-capability-marker'
    wire({ ...base, spec: { ...base.spec!, inputs: [
      { name: 'source-image', type: 'file', rel_path: 'inputs/render.png', blob_key: 'assets/source', digest: 'input-digest', size_bytes: 413, grant_token: inputSentinel },
      { name: 'same-namespace-image', blob_key: 'assets/local' },
    ] }, terminal: { task_id: taskId, generation: 3, status: 'SUCCEEDED', finished_at: stamp, artifact_refs: [
      { name: 'output-image', type: 'file', rel_path: 'output/render.png', blob_key: 'assets/output', digest: 'output-digest', size_bytes: 837, grant_token: outputSentinel },
    ] } })
    const wrapper = drawer()
    await flushPromises()
    for (const label of [/Overview.*Stages/i, /Schema.*Payload/i, /^Logs$/i, /^Checkpoints$/i, /^Interact$/i]) {
      await click(wrapper, label)
      expect(wrapper.html()).not.toContain(inputSentinel)
      expect(wrapper.html()).not.toContain(outputSentinel)
    }
    await click(wrapper, /Overview.*Stages/i)
    for (const value of ['output-image', 'file', 'output/render.png', 'assets/output', 'output-digest', '837']) {
      expect(wrapper.text()).toContain(value)
    }
    expect(wrapper.text().match(/Cross-NS Grant: attached/g)).toHaveLength(1)
    await click(wrapper, /Schema.*Payload/i)
    for (const value of ['source-image', 'file', 'inputs/render.png', 'assets/source', 'input-digest', '413', 'same-namespace-image']) {
      expect(wrapper.text()).toContain(value)
    }
    expect(wrapper.text().match(/Cross-NS Grant: attached/g)).toHaveLength(1)
  })

  it('shows only the name, source, and scope of a SecretRef even with extra wire fields', async () => {
    const base = detail()
    const ref = { name: 'render-license', source: 'key-provider', scope: 'executor', value: 'fixture-secret-value-marker', env_var: 'fixture-extra-field-marker' }
    wire({ ...base, spec: { ...base.spec!, secret_refs: [ref] } })
    const wrapper = drawer()
    await flushPromises()
    await click(wrapper, /Schema.*Payload/i)
    for (const value of [ref.name, ref.source, ref.scope]) expect(wrapper.text()).toContain(value)
    expect(wrapper.html()).not.toMatch(/fixture-secret-value-marker|fixture-extra-field-marker|env_var/i)
  })

  it('keeps distinct stage iterations and selects Logs with the clicked stage filter', async () => {
    wire()
    const wrapper = drawer({ node: timelineNode, authVersion: 7 })
    await flushPromises()
    expect(wrapper.text()).toContain('First asset pass')
    expect(wrapper.text()).toContain('Second asset pass')
    expect(wrapper.text().indexOf('First asset pass')).toBeLessThan(wrapper.text().indexOf('Second asset pass'))
    expect(wrapper.findComponent(TaskLogPanel).exists()).toBe(false)
    await click(wrapper, /Render image/i)
    expect(wrapper.getComponent(TaskLogPanel).props()).toMatchObject({ taskId, generation: 3, authVersion: 7, stageFilter: 'render' })
    expect(wrapper.text()).not.toContain('First asset pass')
  })
})
