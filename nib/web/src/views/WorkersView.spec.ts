import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import type { WorkerView, WorkersResponse, WSEvent } from '../api/types'
import WorkersView from './WorkersView.vue'

const stamp = '2026-04-07T12:30:00Z'
const gib = 1024 ** 3
const worker: WorkerView = {
  process_id: 'pool/worker-a', app_id: 'compute-app', status: 'HEALTHY', arch: 'arm64',
  active_slots: 1, max_concurrency: 8, total_milli_cpu: 8000, allocatable_milli_cpu: 4000,
  total_memory_bytes: 16 * gib, allocatable_memory_bytes: 8 * gib,
  used_milli_cpu: 1000, used_memory_bytes: 4 * gib,
  allow_host_sandbox: true, supported_executors: ['container'], taints: ['pool:original'], active_leases: [],
  attributes: { 'zone.name': 'west', runtime: ' docker, ,gvisor, docker, nerdctl ', 'cpu.nested_virt': ' TrUe ', 'disk.class': 'fast' },
  devices: [{ vendor: 'ExampleVendor', type: 'gpu', model: 'ExampleCard', attributes: null, instances: [
    { id: 'gpu-a', healthy: true }, { id: 'gpu-b', healthy: false, health_desc: 'Device maintenance' },
    { id: 'gpu-c', healthy: true },
  ] }],
}

function inventory(...workers: WorkerView[]): WorkersResponse {
  return { workers, pending_queue_depth: 0, pending_claims: [] }
}

const ownLease = { owner_namespace: 'painting-team', lease_key: 'own-lease', milli_cpu: 250, memory_bytes: gib, device_ids: ['gpu-a'] }
const otherVisibleLease = { ...ownLease, lease_key: 'second-lease', milli_cpu: 750, memory_bytes: 2 * gib, device_ids: ['gpu-c'] }
const ownClaim = {
  owner_namespace: 'painting-team', lease_key: 'own-claim', milli_cpu: 500, memory_bytes: gib,
  requested_gpu_count: 1, require_host_sandbox: false, attempts: 1, last_rejections: {
    unhealthy_or_dead: 0, host_disabled: 0, constraint: 0, cpu_memory: 0, device: 0, active_drain: 0, tainted: 0,
  },
}
const drain = { ...ownClaim, lease_key: 'drain-lease' }
const scopedInventory = {
  workers: [{ ...worker, active_slots: 4, active_leases: [ownLease, otherVisibleLease], reserved_for_drain: drain }],
  pending_queue_depth: 3, pending_claims: [ownClaim],
  active_drain: { ...drain, target_process_id: worker.process_id },
} satisfies WorkersResponse

function taintsReply(processId: string, taints: readonly string[] | null) {
  return Response.json({ process_id: processId, taints, tainted: Boolean(taints?.length), updated: true })
}

function deferred() {
  let resolve!: (response: Response) => void
  const promise = new Promise<Response>((done) => { resolve = done })
  return { promise, resolve }
}

function sandbox(initial: unknown = inventory(worker)) {
  const sockets: Socket[] = []
  class Socket {
    onmessage?: (event: MessageEvent) => void
    close = vi.fn()
    constructor(readonly url: string) { sockets.push(this) }
    workerEvent() {
      const event: WSEvent = { topic: 'nib.worker.events', type: 'liveness_changed', timestamp: stamp, payload: {} }
      this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(event) }))
    }
  }
  const list = vi.fn<() => Response | Promise<Response>>().mockImplementation(() => Response.json(initial))
  const mutate = vi.fn<(url: URL, init: RequestInit) => Response | Promise<Response>>()
    .mockImplementation(() => { throw new Error('Unexpected taint mutation') })
  const fetch = vi.fn((path: string, init: RequestInit) => {
    const url = new URL(path, location.href)
    if (url.pathname === '/api/v1/workers') return list()
    if (url.pathname.startsWith('/api/v1/workers/') && url.pathname.endsWith('/taints')) return mutate(url, init)
    throw new Error(`Unexpected request: ${path}`)
  })
  vi.stubGlobal('fetch', fetch)
  vi.stubGlobal('WebSocket', Socket)
  const wrapper = mount(WorkersView, { props: { authVersion: 0 } })
  let mounted = true
  function unmount() {
    if (mounted) { wrapper.unmount(); mounted = false }
  }
  onTestFinished(unmount)
  return { wrapper, list, mutate, sockets, unmount, queries: () => fetch.mock.calls
    .map(([path]) => new URL(path, location.href))
    .filter((url) => url.pathname === '/api/v1/workers').map((url) => url.searchParams) }
}

function card(wrapper: VueWrapper, id = worker.process_id) {
  const match = wrapper.findAll('[data-testid="worker-card"]').find((item) => item.text().includes(id))
  expect(match, id).toBeDefined()
  return match!
}

async function openEditor(wrapper: VueWrapper, id = worker.process_id) {
  const node = card(wrapper, id)
  const input = '[data-testid="worker-taint-input"]'
  const existing = node.find(input)
  if (!existing.exists() || !existing.isVisible()) {
    await node.get('[data-testid="worker-edit-taints"]').trigger('click')
  }
  return {
    node,
    input: node.get<HTMLInputElement | HTMLTextAreaElement>(input),
    action: (mode: 'add' | 'remove' | 'set') => node.get<HTMLButtonElement>(`[data-testid="worker-taint-${mode}"]`),
  }
}

const taintPills = (node: ReturnType<typeof card>) => node.findAll('[data-testid="worker-taint"]').map((pill) => pill.text())

describe('WorkersView', () => {
  it('normalizes null workers and all nested nullable collections from JSON', async () => {
    const { wrapper, list } = sandbox({ workers: null, pending_queue_depth: 0, pending_claims: null })
    const logged = vi.spyOn(console, 'error').mockImplementation(() => {})
    await flushPromises()
    expect(wrapper.findAll('[data-testid="worker-card"]')).toHaveLength(0)
    expect(wrapper.get('[data-testid="workers-empty"]').isVisible()).toBe(true)
    list.mockImplementationOnce(() => Response.json({
      workers: [
        { ...worker, supported_executors: null, taints: null, devices: null, active_leases: null, active_slots: 0 },
        { ...worker, process_id: 'worker-null-instances', devices: [{ ...worker.devices![0], instances: null }] },
      ], pending_queue_depth: 0, pending_claims: null,
    }))
    await wrapper.setProps({ authVersion: 1 })
    await flushPromises()
    const withoutLists = card(wrapper)
    for (const type of ['executor', 'taint', 'device', 'lease']) {
      expect(withoutLists.findAll(`[data-testid="worker-${type}"]`)).toHaveLength(0)
    }
    expect(card(wrapper, 'worker-null-instances').get('[data-testid="worker-device"]').text()).toMatch(/0 *(?:[/]|of) *0/i)
    expect(logged).not.toHaveBeenCalled()
  })

  it('shows 0% for zero and negative capacity and uses allocatable capacity for normal meters', async () => {
    const { wrapper } = sandbox(inventory(worker, ...[0, -100].map((capacity) => ({
      ...worker, process_id: `capacity-${capacity}`, allocatable_milli_cpu: capacity, allocatable_memory_bytes: capacity,
    }))))
    await flushPromises()
    for (const id of ['capacity-0', 'capacity--100']) {
      for (const resource of ['cpu', 'memory']) {
        const meter = card(wrapper, id).get(`[data-testid="worker-${resource}-usage"]`)
        expect(meter.attributes('aria-valuenow')).toBe('0')
      }
    }
    expect(card(wrapper).get('[data-testid="worker-cpu-usage"]').attributes('aria-valuenow')).toBe('25')
    expect(card(wrapper).get('[data-testid="worker-memory-usage"]').attributes('aria-valuenow')).toBe('50')
    expect(wrapper.html()).not.toMatch(/NaN|Infinity/)
  })

  it('renders actual device health and normalizes runtime and nested virtualization attributes', async () => {
    const { wrapper } = sandbox(inventory(worker, {
      ...worker, process_id: 'without-virt', attributes: { 'cpu.nested_virt': ' false ' },
    }))
    await flushPromises()
    const node = card(wrapper)
    const device = node.get('[data-testid="worker-device"]')
    for (const value of ['ExampleVendor', 'gpu', 'ExampleCard', 'Device maintenance']) expect(device.text()).toContain(value)
    expect(device.text()).toMatch(/2 *(?:healthy *)?(?:[/]|of) *3/i)
    expect(node.findAll('[data-testid="worker-runtime"]').map((pill) => pill.text()).sort()).toEqual(['docker', 'gvisor', 'nerdctl'])
    expect(node.text()).toContain('Nested Virt')
    expect(card(wrapper, 'without-virt').text()).not.toContain('Nested Virt')
    expect(node.text()).toMatch(/disk[.]class.*zone[.]name/s)
    expect(node.text()).toMatch(/host sandbox/i)
  })

  it('projects cluster health counts and uses cores and binary memory units in its totals', async () => {
    const { wrapper } = sandbox(inventory(
      worker,
      { ...worker, process_id: 'worker-suspect', status: 'SUSPECT' },
      { ...worker, process_id: 'worker-dead', status: 'DEAD' },
    ))
    await flushPromises()
    const summary = wrapper.get('[data-testid="workers-summary"]')
    for (const [id, count] of [['healthy', '1'], ['suspect', '1'], ['dead', '1']]) {
      expect(summary.get(`[data-testid="workers-count-${id}"]`).text()).toContain(count)
    }
    expect(summary.get('[data-testid="workers-cpu-summary"]').text()).toMatch(/(?:3.*24|24.*3)/s)
    expect(summary.get('[data-testid="workers-memory-summary"]').text()).toMatch(/(?:12.*48|48.*12)/s)
    expect(summary.get('[data-testid="workers-memory-summary"]').text()).toMatch(/GiB/i)
  })

  it('combines executor, taint, and keyword filters locally and forwards Include Dead', async () => {
    const extra = { ...worker, process_id: 'other-worker', app_id: 'other-app', supported_executors: ['batch'], taints: ['pool:batch'] }
    const { wrapper, list, queries } = sandbox(inventory(worker, extra))
    await flushPromises()
    expect(wrapper.findAll('[data-testid="worker-card"]')).toHaveLength(2)
    expect(queries().at(-1)?.has('include_dead')).toBe(false)
    const executor = wrapper.get('[data-testid="workers-executor"]')
    const taint = wrapper.get('[data-testid="workers-taint"]')
    const search = wrapper.get('[data-testid="workers-search"]')
    const before = list.mock.calls.length
    await executor.setValue('container')
    expect(wrapper.findAll('[data-testid="worker-card"]')).toHaveLength(1)
    await taint.setValue('pool:batch')
    expect(wrapper.findAll('[data-testid="worker-card"]')).toHaveLength(0)
    await taint.setValue('pool:original')
    for (const term of ['pool/worker-a', 'compute-app', 'arm64', 'west', 'missing']) {
      await search.setValue(term)
      expect(wrapper.findAll('[data-testid="worker-card"]')).toHaveLength(term === 'missing' ? 0 : 1)
    }
    expect(list).toHaveBeenCalledTimes(before)
    await wrapper.get('[data-testid="workers-include-dead"]').setValue(true)
    await flushPromises()
    expect(queries().at(-1)?.get('include_dead')).toBe('true')
    expect(list).toHaveBeenCalledTimes(before + 1)
  })

  it('disables or hides taint editing for a dead worker', async () => {
    const { wrapper, mutate, list } = sandbox()
    await flushPromises()
    list.mockImplementationOnce(() => Response.json(inventory({ ...worker, status: 'DEAD' })))
    await wrapper.get('[data-testid="workers-include-dead"]').setValue(true)
    await flushPromises()
    const node = card(wrapper)
    expect(node.text()).toContain('DEAD')
    const editor = node.find<HTMLButtonElement>('[data-testid="worker-edit-taints"]')
    if (editor.exists() && editor.isVisible()) {
      expect(editor.element.disabled || editor.attributes('aria-disabled') === 'true').toBe(true)
      await editor.trigger('click')
    }
    expect(node.find('[data-testid="worker-taint-input"]').exists()).toBe(false)
    expect(mutate).not.toHaveBeenCalled()
  })

  // Probe 1: Stream timers, auth changes, teardown and taint writes overlap reads.
  // Probe 2: Enforce the 64-token bound and lock edits per worker rather than globally.
  // Probe 3: Use emitted HTTP bodies, socket counts, and rendered pills as oracles.
  // Probe 4: Failed writes leave committed taints intact; stale reads cannot undo success.
  // Probe 5: Real client serializes mutations and decodes null slices and WS frames.
  describe('Adversarial', () => {
    it('shows separate redaction notices only when aggregates exceed visible namespace details', async () => {
      const { wrapper, list } = sandbox(scopedInventory)
      await flushPromises()
      const queueNotice = '[data-testid="workers-queue-redaction"]'
      const slotsNotice = '[data-testid="worker-slots-redaction"]'
      expect(wrapper.get(queueNotice).text()).toMatch(/other.*namespace/is)
      expect(card(wrapper).get(slotsNotice).text()).toMatch(/other.*namespace/is)
      const queueDepth = () => wrapper.get('[data-testid="workers-summary"] [data-testid="workers-queue-depth"]').text()
      expect(queueDepth()).toMatch(/(?<![0-9.])3(?![0-9.])/)
      const leases = card(wrapper).findAll('[data-testid="worker-lease"]')
      expect(leases).toHaveLength(2)
      for (const [fixture, cpu, memory] of [
        [ownLease, /(?<![0-9.])(?:250\s*m(?:CPU|illicores?)?|0?\.250*(?:\s*(?:CPU|cores?))?)\b/i, /(?<![0-9.])(?:1(?:\.0+)?\s*GiB|1,?024\s*MiB|1,?073,?741,?824\s*(?:B|bytes?))\b/i],
        [otherVisibleLease, /(?<![0-9.])(?:750\s*m(?:CPU|illicores?)?|0?\.750*(?:\s*(?:CPU|cores?))?)\b/i, /(?<![0-9.])(?:2(?:\.0+)?\s*GiB|2,?048\s*MiB|2,?147,?483,?648\s*(?:B|bytes?))\b/i],
      ] as const) {
        const lease = leases.find((item) => item.text().includes(fixture.lease_key))
        expect(lease, fixture.lease_key).toBeDefined()
        expect(lease!.text()).toContain(fixture.owner_namespace)
        expect(lease!.text()).toContain(fixture.device_ids[0])
        expect(lease!.text()).toMatch(cpu)
        expect(lease!.text()).toMatch(memory)
      }
      const drain = wrapper.get('[data-testid="workers-active-drain"]')
      for (const value of ['drain-lease', 'painting-team', worker.process_id]) expect(drain.text()).toContain(value)
      expect(card(wrapper).get('[data-testid="worker-drain-reservation"]').text()).toContain('drain-lease')
      list.mockImplementationOnce(() => Response.json({
        ...scopedInventory, pending_queue_depth: 1, workers: [{ ...scopedInventory.workers[0], active_slots: 2 }],
      }))
      await wrapper.setProps({ authVersion: 1 })
      await flushPromises()
      expect(queueDepth()).toMatch(/(?<![0-9.])1(?![0-9.])/)
      expect(wrapper.find(queueNotice).exists()).toBe(false)
      expect(card(wrapper).find(slotsNotice).exists()).toBe(false)
    })

    for (const [mode, text, verb, body, taints] of [
      ['add', 'pool:new, pool:new', 'PATCH', { mode: 'add', add: ['pool:new'] }, ['pool:new', 'pool:original']],
      ['remove', 'pool:original', 'PATCH', { mode: 'remove', remove: ['pool:original'] }, null],
      ['set', 'pool:replace', 'PUT', { mode: 'set', taints: ['pool:replace'] }, ['pool:replace']],
      ['set', '', 'PUT', { mode: 'set', taints: [] }, null],
    ] as const) {
      it(`sends exact ${mode} ${verb} JSON for ${text || 'clearing all taints'}`, async () => {
        const { wrapper, list, mutate } = sandbox()
        await flushPromises()
        expect(taintPills(card(wrapper))).toEqual(['pool:original'])
        const followUp = deferred()
        list.mockReturnValueOnce(followUp.promise)
        mutate.mockImplementationOnce(() => taintsReply(worker.process_id, taints))
        const editor = await openEditor(wrapper)
        await editor.input.setValue(text)
        await editor.action(mode).trigger('click')
        await flushPromises()
        expect(mutate).toHaveBeenCalledTimes(1)
        const [url, request] = mutate.mock.calls[0]
        expect(url.pathname).toBe('/api/v1/workers/pool%2Fworker-a/taints')
        expect(request.method).toBe(verb)
        expect(new Headers(request.headers).get('Content-Type')).toBe('application/json')
        expect(JSON.parse(String(request.body))).toEqual(body)
        expect(list).toHaveBeenCalledTimes(2)
        expect(card(wrapper).isVisible()).toBe(true)
        expect(taintPills(card(wrapper)).sort()).toEqual(taints ?? [])
        expect(wrapper.find('[role="alert"]').exists()).toBe(false)
        followUp.resolve(Response.json(inventory({ ...worker, taints: taints === null ? null : [...taints] })))
        await flushPromises()
      })
    }

    it('rejects empty Add or Remove, malformed tokens, and 65 entries before a request; accepts 64', async () => {
      const { wrapper, mutate } = sandbox()
      await flushPromises()
      const editor = await openEditor(wrapper)
      for (const mode of ['add', 'remove'] as const) {
        await editor.input.setValue('')
        await editor.action(mode).trigger('click')
        expect(mutate).not.toHaveBeenCalled()
      }
      const allowed = ['A' + 'x'.repeat(127), 'A0._:/-z', ...Array.from({ length: 62 }, (_, i) => `pool:t-${i}`)]
      for (const invalid of ['.leading', 'bad@char', 'a'.repeat(129), [...allowed, 'pool:overflow'].join(', ')]) {
        await editor.input.setValue(invalid)
        await editor.action('set').trigger('click')
        await flushPromises()
        expect(mutate).not.toHaveBeenCalled()
        expect(editor.node.get('[role="alert"]').text()).not.toBe('')
      }
      mutate.mockImplementationOnce(() => taintsReply(worker.process_id, allowed))
      await editor.input.setValue([...allowed, allowed[0]].join(', '))
      await editor.action('set').trigger('click')
      await flushPromises()
      expect(mutate).toHaveBeenCalledTimes(1)
      const body = JSON.parse(String(mutate.mock.calls[0][1].body))
      expect(body.taints.sort()).toEqual([...allowed].sort())
    })

    for (const [status, code, mapped] of [
      [403, 'FORBIDDEN_ROLE', /cluster admin/i],
      [400, 'INVALID_TAINT', /invalid taint|taint.*invalid/i],
      [409, 'WORKER_DEAD', /worker.*dead|dead worker/i],
      [404, 'WORKER_NOT_FOUND', /worker.*(?:not found|no longer exists)/i],
    ] as const) {
      it(`maps ${status} ${code} and preserves the committed taints`, async () => {
        const { wrapper, list, mutate } = sandbox()
        await flushPromises()
        mutate.mockImplementationOnce(() => Response.json({ code, message: 'Request rejected' }, { status }))
        const editor = await openEditor(wrapper)
        await editor.input.setValue('pool:uncommitted')
        await editor.action('add').trigger('click')
        await flushPromises()
        expect(mutate).toHaveBeenCalledTimes(1)
        expect(card(wrapper).get('[role="alert"]').text()).toMatch(mapped)
        expect(taintPills(card(wrapper))).toEqual(['pool:original'])

        if (code === 'INVALID_TAINT') {
          const taints = ['pool:corrected', 'pool:original']
          list.mockImplementation(() => Response.json(inventory({ ...worker, taints })))
          mutate.mockImplementationOnce(() => taintsReply(worker.process_id, taints))
          const retry = await openEditor(wrapper)
          await retry.input.setValue('pool:corrected')
          await retry.action('add').trigger('click')
          await flushPromises()
          expect(mutate).toHaveBeenCalledTimes(2)
          const [url, request] = mutate.mock.calls[1]
          expect(url.pathname).toBe('/api/v1/workers/pool%2Fworker-a/taints')
          expect(request.method).toBe('PATCH')
          expect(JSON.parse(String(request.body))).toEqual({ mode: 'add', add: ['pool:corrected'] })
        }
      })
    }

    it('locks duplicate writes for one process while another worker remains editable, then releases the lock', async () => {
      const sibling = { ...worker, process_id: 'sibling-worker' }
      const { wrapper, list, mutate } = sandbox(inventory(worker, sibling))
      await flushPromises()
      const pending = deferred()
      mutate.mockReturnValueOnce(pending.promise)
      const first = await openEditor(wrapper)
      await first.input.setValue('pool:first')
      await first.action('add').trigger('click')
      const duplicate = card(wrapper).find('[data-testid="worker-taint-add"]')
      if (duplicate.exists() && duplicate.isVisible()) await duplicate.trigger('click')
      expect(mutate).toHaveBeenCalledTimes(1)
      const second = await openEditor(wrapper, sibling.process_id)
      await second.input.setValue('pool:second')
      const changedSibling = { ...sibling, taints: ['pool:original', 'pool:second'] }
      list.mockImplementation(() => Response.json(inventory(worker, changedSibling)))
      mutate.mockImplementationOnce(() => taintsReply(sibling.process_id, changedSibling.taints))
      await second.action('add').trigger('click')
      await flushPromises()
      expect(mutate).toHaveBeenCalledTimes(2)
      expect(mutate.mock.calls[1][0].pathname).toBe('/api/v1/workers/sibling-worker/taints')

      const changedFirst = { ...worker, taints: ['pool:first', 'pool:original'] }
      list.mockImplementation(() => Response.json(inventory(changedFirst, changedSibling)))
      pending.resolve(taintsReply(worker.process_id, changedFirst.taints))
      await flushPromises()
      const next = await openEditor(wrapper)
      await next.input.setValue('pool:again')
      const finalTaints = ['pool:again', ...changedFirst.taints]
      list.mockImplementation(() => Response.json(inventory({ ...worker, taints: finalTaints }, changedSibling)))
      mutate.mockImplementationOnce(() => taintsReply(worker.process_id, finalTaints))
      await next.action('add').trigger('click')
      await flushPromises()
      expect(mutate).toHaveBeenCalledTimes(3)
      const [url, request] = mutate.mock.calls[2]
      expect(url.pathname).toBe('/api/v1/workers/pool%2Fworker-a/taints')
      expect(request.method).toBe('PATCH')
      expect(JSON.parse(String(request.body))).toEqual({ mode: 'add', add: ['pool:again'] })
    })

    it('uses the server taints immediately and rejects an older list while the follow-up is still pending', async () => {
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
      const { wrapper, list, mutate, sockets } = sandbox()
      await flushPromises()
      expect(taintPills(card(wrapper))).toEqual(['pool:original'])
      const earlier = deferred()
      const followUp = deferred()
      list.mockReturnValueOnce(earlier.promise).mockReturnValueOnce(followUp.promise)
      sockets[0].workerEvent()
      await vi.advanceTimersByTimeAsync(300)
      expect(list).toHaveBeenCalledTimes(2)

      const authoritative = ['pool:client-input', 'pool:original', 'pool:server']
      mutate.mockImplementationOnce(() => taintsReply(worker.process_id, authoritative))
      const editor = await openEditor(wrapper)
      await editor.input.setValue('pool:client-input')
      await editor.action('add').trigger('click')
      await flushPromises()
      expect(mutate).toHaveBeenCalledTimes(1)
      expect(list).toHaveBeenCalledTimes(3)
      expect(taintPills(card(wrapper)).sort()).toEqual(authoritative)
      earlier.resolve(Response.json(inventory(worker)))
      await flushPromises()
      expect(taintPills(card(wrapper)).sort()).toEqual(authoritative)
      const refreshed = [...authoritative, 'pool:refreshed'].sort()
      followUp.resolve(Response.json(inventory({ ...worker, taints: refreshed })))
      await flushPromises()
      expect(taintPills(card(wrapper)).sort()).toEqual(refreshed)
    })

    it('uses only the worker event topic and refreshes silently 300ms after the last frame', async () => {
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
      const { wrapper, list, sockets } = sandbox()
      await flushPromises()
      expect(sockets).toHaveLength(1)
      expect(new URL(sockets[0].url).searchParams.get('topics')).toBe('nib.worker.events')
      sockets[0].workerEvent()
      await vi.advanceTimersByTimeAsync(200)
      sockets[0].workerEvent()
      await vi.advanceTimersByTimeAsync(299)
      expect(list).toHaveBeenCalledTimes(1)
      const refreshed = deferred()
      list.mockReturnValueOnce(refreshed.promise)
      await vi.advanceTimersByTimeAsync(1)
      expect(list).toHaveBeenCalledTimes(2)
      expect(card(wrapper).isVisible()).toBe(true)
      refreshed.resolve(Response.json(inventory(worker)))
      await flushPromises()
    })

    it('auth changes reconnect, refetch, clear pending timers and reject stale worker data', async () => {
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
      const { wrapper, list, sockets } = sandbox()
      await flushPromises()
      const old = deferred()
      list.mockReturnValueOnce(old.promise)
      sockets[0].workerEvent()
      await vi.advanceTimersByTimeAsync(300)
      expect(list).toHaveBeenCalledTimes(2)
      sockets[0].workerEvent()
      list.mockImplementationOnce(() => Response.json(inventory({ ...worker, taints: ['pool:current'] })))
      await wrapper.setProps({ authVersion: 1 })
      await flushPromises()
      expect(sockets).toHaveLength(2)
      expect(sockets[0].close).toHaveBeenCalledTimes(1)
      expect(new URL(sockets[1].url).searchParams.get('topics')).toBe('nib.worker.events')
      expect(list).toHaveBeenCalledTimes(3)
      old.resolve(Response.json(inventory(worker)))
      sockets[0].workerEvent()
      await vi.advanceTimersByTimeAsync(300)
      await flushPromises()
      expect(list).toHaveBeenCalledTimes(3)
      expect(taintPills(card(wrapper))).toEqual(['pool:current'])
    })

    it('clears prior-token leases, drains and aggregates while the scoped worker request is pending', async () => {
      const teamALease = {
        owner_namespace: 'team-a',
        lease_key: 'team-a-lease',
        milli_cpu: 500,
        memory_bytes: gib,
        device_ids: ['gpu-a'],
      }
      const teamADrain = {
        ...drain,
        owner_namespace: 'team-a',
        lease_key: 'team-a-drain',
        target_process_id: worker.process_id,
      }
      const wildcard = {
        workers: [{
          ...worker,
          active_slots: 3,
          active_leases: [teamALease],
          reserved_for_drain: teamADrain,
        }],
        pending_queue_depth: 5,
        pending_claims: [ownClaim, { ...ownClaim, owner_namespace: 'team-a', lease_key: 'team-a-claim' }],
        active_drain: teamADrain,
      } satisfies WorkersResponse
      const { wrapper, list } = sandbox(wildcard)
      await flushPromises()
      expect(card(wrapper).get('[data-testid="worker-lease"]').text()).toContain('team-a-lease')
      expect(wrapper.get('[data-testid="workers-active-drain"]').text()).toContain('team-a-drain')
      expect(wrapper.get('[data-testid="workers-queue-depth"]').text()).toMatch(/(?<![0-9.])5(?![0-9.])/)

      const scoped = deferred()
      list.mockReturnValueOnce(scoped.promise)
      await wrapper.setProps({ authVersion: 1 })
      await flushPromises()
      expect(wrapper.text()).not.toContain('team-a')
      expect(wrapper.find('[data-testid="worker-card"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="worker-lease"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="workers-active-drain"]').exists()).toBe(false)
      expect(wrapper.get('[data-testid="workers-queue-depth"]').text()).toMatch(/(?<![0-9.])0(?![0-9.])/)

      scoped.resolve(Response.json({
        workers: [{ ...worker, active_slots: 2, active_leases: [ownLease], reserved_for_drain: drain }],
        pending_queue_depth: 3,
        pending_claims: [ownClaim],
        active_drain: { ...drain, target_process_id: worker.process_id },
      } satisfies WorkersResponse))
      await flushPromises()
      expect(card(wrapper).get('[data-testid="worker-lease"]').text()).toContain(ownLease.lease_key)
      expect(wrapper.get('[data-testid="workers-active-drain"]').text()).toContain(drain.lease_key)
      expect(wrapper.text()).not.toContain('team-a')
      expect(wrapper.get('[data-testid="workers-queue-depth"]').text()).toMatch(/(?<![0-9.])3(?![0-9.])/)
      expect(wrapper.get('[data-testid="workers-queue-redaction"]').text()).toMatch(/2 queued items/)
      expect(card(wrapper).get('[data-testid="worker-slots-redaction"]').text()).toMatch(/1 active slots/)
      expect(wrapper.get('[data-testid="workers-summary"]').text()).toContain('1 node')
      expect(wrapper.get('[data-testid="workers-count-healthy"]').text()).toBe('1')
    })

    it('fences a pre-switch taint success and preserves a newer request lock for the same worker', async () => {
      const { wrapper, list, mutate } = sandbox()
      await flushPromises()
      const priorWrite = deferred()
      mutate.mockReturnValueOnce(priorWrite.promise)
      const first = await openEditor(wrapper)
      await first.input.setValue('pool:a')
      await first.action('add').trigger('click')
      expect(mutate).toHaveBeenCalledTimes(1)

      list.mockReturnValueOnce(Response.json(inventory({ ...worker, taints: ['pool:b'] })))
      await wrapper.setProps({ authVersion: 1 })
      await flushPromises()
      expect(taintPills(card(wrapper))).toEqual(['pool:b'])
      expect(list).toHaveBeenCalledTimes(2)

      const currentWrite = deferred()
      mutate.mockReturnValueOnce(currentWrite.promise)
      const second = await openEditor(wrapper)
      await second.input.setValue('pool:new')
      await second.action('add').trigger('click')
      expect(mutate).toHaveBeenCalledTimes(2)

      priorWrite.resolve(taintsReply(worker.process_id, ['pool:stale']))
      await flushPromises()
      expect(taintPills(card(wrapper))).toEqual(['pool:b'])
      expect(wrapper.find('[role="alert"]').exists()).toBe(false)
      expect(list).toHaveBeenCalledTimes(2)
      const duplicate = card(wrapper).get('[data-testid="worker-taint-add"]')
      expect(duplicate.attributes('disabled')).toBeDefined()
      await duplicate.trigger('click')
      await flushPromises()
      expect(mutate).toHaveBeenCalledTimes(2)

      const finalTaints = ['pool:new', 'pool:b']
      const followUp = deferred()
      list.mockReturnValueOnce(followUp.promise)
      currentWrite.resolve(taintsReply(worker.process_id, finalTaints))
      await flushPromises()
      expect(taintPills(card(wrapper)).sort()).toEqual([...finalTaints].sort())
      expect(list).toHaveBeenCalledTimes(3)
      followUp.resolve(Response.json(inventory({ ...worker, taints: finalTaints })))
      await flushPromises()
    })

    it('drops a pre-switch taint 403 without changing current taints, errors or list requests', async () => {
      const { wrapper, list, mutate } = sandbox()
      await flushPromises()
      const priorWrite = deferred()
      mutate.mockReturnValueOnce(priorWrite.promise)
      const first = await openEditor(wrapper)
      await first.input.setValue('pool:a')
      await first.action('add').trigger('click')

      list.mockReturnValueOnce(Response.json(inventory({ ...worker, taints: ['pool:b'] })))
      await wrapper.setProps({ authVersion: 1 })
      await flushPromises()
      expect(taintPills(card(wrapper))).toEqual(['pool:b'])
      expect(list).toHaveBeenCalledTimes(2)

      priorWrite.resolve(Response.json({ code: 'FORBIDDEN_ROLE', message: 'Only admin' }, { status: 403 }))
      await flushPromises()
      expect(taintPills(card(wrapper))).toEqual(['pool:b'])
      expect(wrapper.find('[role="alert"]').exists()).toBe(false)
      expect(list).toHaveBeenCalledTimes(2)
    })

    it('treats constructor as a literal process ID with a closed editor and empty Clear draft', async () => {
      const processId = 'constructor'
      const constructorWorker = { ...worker, process_id: processId, app_id: 'worker-pool', taints: ['pool:old'] }
      const { wrapper, list, mutate } = sandbox(inventory(constructorWorker))
      await flushPromises()
      expect(card(wrapper, processId).get('[data-testid="worker-process-id"]').text()).toBe(processId)
      expect(wrapper.find('[data-testid="worker-taint-input"]').exists()).toBe(false)

      const cleared = { ...constructorWorker, taints: null }
      list.mockReturnValueOnce(Response.json(inventory(cleared)))
      mutate.mockImplementationOnce(() => Response.json({ process_id: processId, taints: null, updated: true }))
      const editor = await openEditor(wrapper, processId)
      await editor.input.setValue('')
      await editor.action('set').trigger('click')
      await flushPromises()
      expect(mutate).toHaveBeenCalledTimes(1)
      const [url, request] = mutate.mock.calls[0]
      expect(url.pathname).toBe('/api/v1/workers/constructor/taints')
      expect(request.method).toBe('PUT')
      expect(JSON.parse(String(request.body))).toEqual({ mode: 'set', taints: [] })
    })

    it('clears workers, namespace leases and drain data after current 401 and 502 list failures', async () => {
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
      const { wrapper, list, sockets } = sandbox(scopedInventory)
      function expectSnapshot() {
        expect(card(wrapper).isVisible()).toBe(true)
        expect(card(wrapper).findAll('[data-testid="worker-lease"]')[0].text()).toContain(ownLease.lease_key)
        expect(wrapper.get('[data-testid="workers-active-drain"]').text()).toContain(drain.lease_key)
      }
      function expectCleared() {
        for (const hook of ['worker-card', 'worker-lease', 'workers-active-drain', 'worker-drain-reservation']) {
          expect(wrapper.find(`[data-testid="${hook}"]`).exists()).toBe(false)
        }
        expect(wrapper.text()).not.toContain(ownLease.lease_key)
        expect(wrapper.text()).not.toContain(drain.lease_key)
        expect(wrapper.text()).not.toContain(ownLease.owner_namespace)
      }
      await flushPromises()
      expectSnapshot()
      list.mockImplementationOnce(() => Response.json({ code: 'UNAUTHORIZED', message: 'Unauthorized' }, { status: 401 }))
      await wrapper.setProps({ authVersion: 1 })
      await flushPromises()
      expect(list).toHaveBeenCalledTimes(2)
      expectCleared()

      await wrapper.setProps({ authVersion: 2 })
      await flushPromises()
      expect(list).toHaveBeenCalledTimes(3)
      expectSnapshot()
      list.mockImplementationOnce(() => Response.json({
        code: 'REGISTRY_SERVICE_ERROR', message: 'Registry unavailable',
      }, { status: 502 }))
      sockets.at(-1)!.workerEvent()
      await vi.advanceTimersByTimeAsync(300)
      await flushPromises()
      expect(list).toHaveBeenCalledTimes(4)
      expectCleared()
    })

    it('unmount closes the live socket and cancels the pending refresh', async () => {
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
      const { list, sockets, unmount } = sandbox()
      await flushPromises()
      sockets[0].workerEvent()
      expect(vi.getTimerCount()).toBe(1)
      unmount()
      expect(sockets[0].close).toHaveBeenCalledTimes(1)
      expect(vi.getTimerCount()).toBe(0)
      sockets[0].workerEvent()
      await vi.advanceTimersByTimeAsync(300)
      expect(list).toHaveBeenCalledTimes(1)
    })
  })
})
