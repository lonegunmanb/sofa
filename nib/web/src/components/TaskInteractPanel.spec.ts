import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { nextTick } from 'vue'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import type { InteractEvent } from '../api/types'
import TaskInteractPanel from './TaskInteractPanel.vue'

const props = { taskId: 'task-a', generation: 3, status: 'RUNNING', enabled: true, authVersion: 1 }
function panel(overrides: Partial<typeof props> = {}) {
  const wrapper = mount(TaskInteractPanel, { props: { ...props, ...overrides } })
  let mounted = true
  const unmount = () => { if (mounted) { mounted = false; wrapper.unmount() } }
  onTestFinished(unmount)
  return { wrapper, unmount }
}
function action(wrapper: VueWrapper, name: RegExp, required?: true) {
  const match = wrapper.findAll('button').find((button) => name.test(button.attributes('aria-label') ?? button.text().trim()))
  if (required) expect(match, `button: ${name}`).toBeDefined()
  return match
}
function send(wrapper: VueWrapper) { return action(wrapper, /^Send$/i, true)! }
function field(wrapper: VueWrapper, name: RegExp) {
  const found = wrapper.findAll<HTMLInputElement | HTMLTextAreaElement>('input, textarea').find((item) => {
    const element = item.element
    return name.test([element.name, element.getAttribute('aria-label'), ...Array.from(element.labels ?? [], (label) => label.textContent)].join(' '))
  })
  expect(found, `field: ${name}`).toBeDefined()
  return found!
}
async function rawMode(wrapper: VueWrapper) {
  for (const select of wrapper.findAll<HTMLSelectElement>('select')) {
    const raw = Array.from(select.element.options).find((opt) => /Raw JSON/i.test(opt.text))
    if (raw) { await select.setValue(raw.value); return }
  }
  const radio = wrapper.findAll<HTMLInputElement>('input[type=radio]').find((item) => Array.from(item.element.labels ?? []).some((label) => /Raw JSON/i.test(label.textContent ?? '')))
  if (radio) await radio.setValue(true)
  else await action(wrapper, /^Raw JSON$/i, true)!.trigger('click')
}
function streamResponse(signal?: AbortSignal | null) {
  let output!: ReadableStreamDefaultController<Uint8Array>
  let closed = false
  const body = new ReadableStream<Uint8Array>({ start(controller) {
    output = controller
    signal?.addEventListener('abort', () => {
      if (!closed) { closed = true; controller.error(new DOMException('operator canceled stream', 'AbortError')) }
    }, { once: true })
  }, cancel() { closed = true } })
  const emit = (event: InteractEvent) => output.enqueue(new TextEncoder().encode(`event: interact
data: ${JSON.stringify(event)}

`))
  const finish = () => { if (!closed) { closed = true; output.close() } }
  const response = new Response(body, { headers: { 'Content-Type': 'text/event-stream' } })
  return { emit, finish, response }
}
function stream() {
  const turns: ReturnType<typeof streamResponse>[] = []
  const fetch = vi.fn(async (_path: string, init: RequestInit): Promise<Response> => {
    const turn = streamResponse(init.signal)
    turns.push(turn)
    return turn.response
  })
  onTestFinished(() => { for (const turn of turns) turn.finish() })
  vi.stubGlobal('fetch', fetch)
  return { fetch, turns }
}
const delta = (message: string, id = 'turn-1'): InteractEvent => ({ interaction_id: id, event_type: 'delta', payload: { message } })
function complete(turn: ReturnType<typeof streamResponse>, id = 'turn-1') {
  turn.emit({ interaction_id: id, event_type: 'completed', terminal: true })
  turn.finish()
}
const httpError = (status: number, code: string, message: string) => Response.json({ code, message }, { status })

// Probe 1: Rapid double send, active abort, and teardown share one stream.
// Probe 2: Reuse interaction IDs across contexts and check frame capacity.
// Probe 3: Inspect actual requests, incremental DOM, and AbortSignal independently.
// Probe 4: Exercise HTTP/terminal failures and late completion across context changes.
// Probe 5: Use real SSE bytes, request JSON, and ApiError parsing.
describe('TaskInteractPanel: adversarial streaming form', () => {
  it('hides disabled capability and prevents non-RUNNING tasks from sending', async () => {
    const io = stream()
    const { wrapper } = panel({ status: 'PAUSED', enabled: false })
    expect(action(wrapper, /^Send$/i)).toBeUndefined()
    await wrapper.setProps({ enabled: true })
    expect(wrapper.text()).toMatch(/paused|running/i)
    expect(send(wrapper).element.disabled).toBe(true)
    await send(wrapper).trigger('click')
    expect(io.fetch).not.toHaveBeenCalled()
    await wrapper.setProps({ status: 'RUNNING' })
    expect(send(wrapper).element.disabled).toBe(false)
  })

  for (const raw of [false, true]) {
    it(`omits blank channel and ${raw ? 'Raw JSON' : 'Text'} payload from the request`, async () => {
      const io = stream()
      const { wrapper } = panel()
      if (raw) await rawMode(wrapper)
      await field(wrapper, /method/i).setValue('  get  ')
      await field(wrapper, /channel/i).setValue('   ')
      await wrapper.get('textarea').setValue('  \n  ')
      await send(wrapper).trigger('click')
      expect(io.fetch).toHaveBeenCalledTimes(1)
      const [path, request] = io.fetch.mock.calls[0]
      expect(path).toBe('/api/v1/tasks/task-a/interact')
      expect(request.method).toBe('POST')
      expect(new Headers(request.headers).get('Accept')).toBe('text/event-stream')
      expect(JSON.parse(String(request.body))).toEqual({ method: 'get', generation: 3 })
      io.turns[0].finish()
      await flushPromises()
    })
  }

  it('locks rapid Send clicks and renders separate SSE frames before EOF', async () => {
    const io = stream()
    const { wrapper } = panel()
    await field(wrapper, /channel/i).setValue('console')
    await wrapper.get('textarea').setValue('Render a preview?')
    const button = send(wrapper)
    await Promise.all([button.trigger('click'), button.trigger('click')])
    expect(io.fetch).toHaveBeenCalledTimes(1)
    expect(JSON.parse(String(io.fetch.mock.calls[0][1].body))).toEqual({
      method: 'ask', generation: 3, channel: 'console', payload: { prompt: 'Render a preview?' },
    })
    io.turns[0].emit(delta('preview-frame-one'))
    await flushPromises()
    expect(wrapper.text()).toContain('preview-frame-one')
    expect(wrapper.text()).not.toContain('preview-frame-two')
    expect(send(wrapper).element.disabled).toBe(true)
    io.turns[0].emit(delta('preview-frame-two'))
    await flushPromises()
    expect(wrapper.text().match(/preview-frame-(one|two)/g)).toEqual(['preview-frame-one', 'preview-frame-two'])
    complete(io.turns[0])
    await flushPromises()
    expect(send(wrapper).element.disabled).toBe(false)
  })

  it('rejects a blank method and invalid Raw JSON, then sends valid JSON as a value', async () => {
    const io = stream()
    const { wrapper } = panel()
    await field(wrapper, /method/i).setValue('  ')
    await send(wrapper).trigger('click')
    expect(io.fetch).not.toHaveBeenCalled()
    await field(wrapper, /method/i).setValue('inspect')
    await rawMode(wrapper)
    await wrapper.get('textarea').setValue('{invalid-json')
    await send(wrapper).trigger('click')
    expect(io.fetch).not.toHaveBeenCalled()
    expect(wrapper.text()).toMatch(/invalid.*json|json.*invalid|parse/i)
    await wrapper.get('textarea').setValue(JSON.stringify({ limit: 2, exact: false }))
    await send(wrapper).trigger('click')
    expect(io.fetch).toHaveBeenCalledTimes(1)
    expect(JSON.parse(String(io.fetch.mock.calls[0][1].body))).toEqual({
      method: 'inspect', generation: 3, payload: { limit: 2, exact: false },
    })
    io.turns[0].finish()
    await flushPromises()
  })

  it('marks the active turn Aborted on AbortError without presenting a failure', async () => {
    const io = stream()
    const { wrapper } = panel()
    await send(wrapper).trigger('click')
    io.turns[0].emit(delta('partial-answer'))
    await flushPromises()
    const signal = io.fetch.mock.calls[0][1].signal
    expect(signal?.aborted).toBe(false)
    await action(wrapper, /^Abort$/i, true)!.trigger('click')
    await flushPromises()
    expect(signal?.aborted).toBe(true)
    expect(wrapper.text()).toContain('Aborted')
    expect(wrapper.text()).toContain('partial-answer')
    expect(wrapper.text()).not.toMatch(/AbortError|operator canceled stream|failed/i)
    expect(wrapper.text()).not.toMatch(/Completed|Interrupted/i)
    expect(wrapper.find('[role=alert]').exists()).toBe(false)
    expect(send(wrapper).element.disabled).toBe(false)
  })

  it('marks a turn Interrupted when EOF follows nonterminal progress', async () => {
    const io = stream()
    const { wrapper } = panel()
    await send(wrapper).trigger('click')
    io.turns[0].emit({
      interaction_id: 'turn-1', event_type: 'delta', terminal: false, payload: { message: 'partial output' },
    })
    io.turns[0].finish()
    await flushPromises()
    expect(wrapper.text()).toContain('partial output')
    expect(wrapper.text()).toMatch(/interrupted|incomplete|terminal/i)
    expect(wrapper.text()).not.toContain('Completed')
    expect(send(wrapper).element.disabled).toBe(false)
  })

  it('reports Completed only for a terminal success or a valid empty response', async () => {
    const io = stream()
    const { wrapper } = panel()
    await send(wrapper).trigger('click')
    io.turns[0].emit(delta('terminal-success'))
    complete(io.turns[0])
    await flushPromises()
    expect(wrapper.text()).toContain('terminal-success')
    expect(wrapper.text().match(/Completed/g)).toHaveLength(1)
    expect(wrapper.text()).not.toMatch(/Interrupted/i)
    await send(wrapper).trigger('click')
    io.turns[1].finish()
    await flushPromises()
    expect(wrapper.text().match(/Completed/g)).toHaveLength(2)
    expect(wrapper.text()).not.toMatch(/Interrupted/i)
    expect(send(wrapper).element.disabled).toBe(false)
  })

  it('renders a synthetic terminal failure code and message after a successful SSE response', async () => {
    const io = stream()
    const { wrapper } = panel()
    await send(wrapper).trigger('click')
    io.turns[0].emit(delta('partial-before-failure'))
    io.turns[0].emit({ interaction_id: 'turn-1', event_type: 'failed', terminal: true,
      error_code: 'WORKER_UNAVAILABLE', error_message: 'Worker disconnected during render' })
    io.turns[0].finish()
    await flushPromises()
    expect(wrapper.text()).toContain('partial-before-failure')
    expect(wrapper.text()).toContain('WORKER_UNAVAILABLE')
    expect(wrapper.text()).toContain('Worker disconnected during render')
    expect(wrapper.text()).not.toMatch(/Completed|Interrupted/i)
    expect(send(wrapper).element.disabled).toBe(false)
  })

  for (const [status, code, diagnostic] of [
    [403, 'FORBIDDEN_ROLE', /forbidden.role|role|permission/i],
    [403, 'FORBIDDEN_NAMESPACE', /forbidden.namespace|namespace/i],
    [409, 'TASK_NOT_RUNNING', /task.not.running|not running/i],
    [409, 'INTERACT_BUSY', /interact.busy|busy|already in progress/i],
    [422, 'UNSUPPORTED_CAPABILITY', /unsupported|not supported/i],
    [503, 'WORKER_UNAVAILABLE', /worker.unavailable|worker.*unavailable/i],
    [504, 'INTERACT_TIMEOUT', /504|timed out|timeout/i],
  ] as const) {
    it(`maps HTTP ${status} ${code} and releases Send for retry`, async () => {
      const io = stream()
      io.fetch.mockResolvedValueOnce(httpError(status, code, 'Transport rejected request'))
      const { wrapper } = panel()
      await send(wrapper).trigger('click')
      await flushPromises()
      expect(io.fetch).toHaveBeenCalledTimes(1)
      expect(wrapper.text()).toMatch(diagnostic)
      expect(wrapper.text()).not.toContain('Aborted')
      expect(send(wrapper).element.disabled).toBe(false)
      await send(wrapper).trigger('click')
      expect(io.fetch).toHaveBeenCalledTimes(2)
    })
  }

  for (const [prop, change] of [['taskId', { taskId: 'task-b' }], ['authVersion', { authVersion: 2 }]] as const) {
    it(`clears an existing INTERACT_BUSY error when ${prop} changes without another Send`, async () => {
      const io = stream()
      io.fetch.mockResolvedValueOnce(httpError(409, 'INTERACT_BUSY', 'Previous turn rejected'))
      const { wrapper } = panel()
      const busy = /busy|previous turn rejected|already in progress/i
      await send(wrapper).trigger('click')
      await flushPromises()
      expect(wrapper.text()).toMatch(busy)
      await wrapper.setProps(change)
      expect(wrapper.text()).not.toMatch(busy)
      expect(io.fetch).toHaveBeenCalledTimes(1)
    })

    it(`aborts and clears the visible turn when ${prop} changes before any replacement Send`, async () => {
      const io = stream()
      const { wrapper } = panel()
      await send(wrapper).trigger('click')
      io.turns[0].emit(delta('old-context-answer'))
      await flushPromises()
      expect(wrapper.text()).toContain('old-context-answer')
      const oldSignal = io.fetch.mock.calls[0][1].signal
      expect(oldSignal?.aborted).toBe(false)
      await wrapper.setProps(change)
      expect(oldSignal?.aborted).toBe(true)
      expect(wrapper.text()).not.toMatch(/old-context-answer|Aborted/i)
      await flushPromises() // Let the canceled stream's rejection reach the panel before sending again.
      expect(wrapper.text()).not.toMatch(/old-context-answer|Aborted/i)
      expect(io.fetch).toHaveBeenCalledTimes(1)
      expect(send(wrapper).element.disabled).toBe(false)
      await send(wrapper).trigger('click')
      const nextTask = 'taskId' in change ? change.taskId : props.taskId
      expect(io.fetch.mock.calls[1][0]).toBe(`/api/v1/tasks/${nextTask}/interact`)
      io.turns[1].emit(delta('new-context-answer'))
      await flushPromises()
      expect(wrapper.text()).toContain('new-context-answer')
      expect(wrapper.text()).not.toMatch(/old-context-answer|Aborted/i)
      expect(send(wrapper).element.disabled).toBe(true)
      complete(io.turns[1])
      await flushPromises()
      expect(send(wrapper).element.disabled).toBe(false)
    })
  }

  it('aborts the request when the component unmounts', async () => {
    const io = stream()
    const { wrapper, unmount } = panel()
    await send(wrapper).trigger('click')
    const signal = io.fetch.mock.calls[0][1].signal
    expect(signal?.aborted).toBe(false)
    unmount()
    await flushPromises()
    expect(signal?.aborted).toBe(true)
  })

  it('retains at most 500 events per turn and 50 turns', async () => {
    const io = stream()
    const { wrapper } = panel()
    const frameMarker = (i: number) => `frame-${i}-marker`
    const frames = (first: number) => Array.from({ length: 500 }, (_, i) => frameMarker(first + i))
    await send(wrapper).trigger('click')
    const firstTurn = io.turns[0]
    for (const marker of frames(0)) firstTurn.emit(delta(marker))
    await flushPromises()
    expect(wrapper.text().match(/frame-[0-9]+-marker/g)).toEqual(frames(0))
    firstTurn.emit(delta(frameMarker(500)))
    await flushPromises()
    expect(wrapper.text().match(/frame-[0-9]+-marker/g)).toEqual(frames(1))
    expect(send(wrapper).element.disabled).toBe(true)
    complete(firstTurn)
    await flushPromises()

    const turnMarker = (i: number) => `turn-${i}-marker`
    async function completeTurn(i: number) {
      await send(wrapper).trigger('click')
      const turn = io.turns[i - 1]
      const id = `interaction-${i}`
      turn.emit(delta(turnMarker(i), id))
      complete(turn, id)
      await flushPromises()
    }
    for (let i = 2; i <= 50; i += 1) await completeTurn(i)
    expect(io.fetch).toHaveBeenCalledTimes(50)
    expect(wrapper.text()).toContain(frameMarker(500))
    expect(wrapper.text().match(/turn-[0-9]+-marker/g)?.sort()).toEqual(
      Array.from({ length: 49 }, (_, i) => turnMarker(i + 2)).sort(),
    )
    await completeTurn(51)
    expect(io.fetch).toHaveBeenCalledTimes(51)
    expect(wrapper.text()).not.toMatch(/frame-[0-9]+-marker/)
    expect(wrapper.text().match(/turn-[0-9]+-marker/g)?.sort()).toEqual(
      Array.from({ length: 50 }, (_, i) => turnMarker(i + 2)).sort(),
    )
  })
})
