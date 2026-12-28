import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { defineComponent, h, ref } from 'vue'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import { currentRoute } from '../router'
import type { CatalogResponse, RunSummary, WSEvent } from '../api/types'
import RunsView from './RunsView.vue'

const statuses = ['PLANNED', 'RUNNING', 'WAITING_HUMAN', 'PAUSED', 'SUCCEEDED', 'FAILED', 'CANCELED']
const stamp = '2026-04-07T12:30:00Z'
const visible: RunSummary = {
  run_id: 'run/模型 %2F', display_name: 'Visible run', namespace: 'tenant-a',
  service: 'render', run_kind: 'batch', status: 'WAITING_HUMAN',
  task_counts: { RUNNING: 2, SUCCEEDED: 17 }, created_at: '2026-04-06T09:00:00Z', updated_at: stamp,
}

function deferred() {
  let resolve!: (response: Response) => void
  const promise = new Promise<Response>((done) => { resolve = done })
  return { promise, resolve }
}

function catalogReply(service: string) {
  return Response.json({ schemas: [{ service, executor: 'container', display_name: `${service} executor`, task_kinds: [] }] })
}

function sandbox(catalogStatus = 200, initialList?: Promise<Response>, initialCatalog?: Promise<Response>) {
  const sockets: Socket[] = []
  class Socket {
    onmessage?: (event: MessageEvent) => void
    close = vi.fn()
    constructor(readonly url: string) { sockets.push(this) }
    taskEvent() {
      const event: WSEvent = { topic: 'nib.task.events', type: 'task_dispatched', timestamp: stamp, payload: {} }
      this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(event) }))
    }
  }
  const runs = vi.fn<() => Response | Promise<Response>>()
    .mockImplementation(() => Response.json({ runs: [visible] }))
  if (initialList) runs.mockReturnValueOnce(initialList)
  const catalog = vi.fn<() => Response | Promise<Response>>().mockImplementation(() => catalogStatus === 200
    ? catalogReply('imagery')
    : Response.json({ code: 'UNAVAILABLE', message: 'Catalog temporarily unavailable' }, { status: catalogStatus }))
  if (initialCatalog) catalog.mockReturnValueOnce(initialCatalog)
  const fetch = vi.fn((path: string) => {
    const url = new URL(path, location.href)
    if (url.pathname === '/api/v1/runs') return runs()
    if (url.pathname === '/api/v1/catalog') return catalog()
    throw new Error(`Unexpected request: ${path}`)
  })
  vi.stubGlobal('fetch', fetch)
  vi.stubGlobal('WebSocket', Socket)
  history.replaceState(null, '', '/runs')
  window.dispatchEvent(new PopStateEvent('popstate'))
  const wrapper = mount(RunsView, { props: { authVersion: 0 } })
  let mounted = true
  function unmount() {
    if (mounted) { wrapper.unmount(); mounted = false }
  }
  onTestFinished(unmount)
  return { wrapper, runs, catalog, sockets, unmount, queries: () => fetch.mock.calls
    .map(([path]) => new URL(path, location.href))
    .filter((url) => url.pathname === '/api/v1/runs').map((url) => url.searchParams) }
}

function filter(wrapper: VueWrapper, name: string) {
  return wrapper.get<HTMLInputElement | HTMLSelectElement>(`[data-testid="runs-${name}"]`)
}

function serviceOptions(wrapper: VueWrapper) {
  const { element } = filter(wrapper, 'service')
  if (element instanceof HTMLSelectElement) return Array.from(element.options, (option) => option.value)
  const listId = element.getAttribute('list')
  if (!listId) return []
  // jsdom cannot resolve input.list when the view is mounted off-document.
  const datalist = wrapper.findAll<HTMLDataListElement>('datalist').find(({ element }) => element.id === listId)
  return Array.from(datalist?.element.options ?? [], (option) => option.value)
}

function button(wrapper: VueWrapper, label: RegExp) {
  const control = wrapper.findAll('button').find((item) => label.test(item.text().trim()))
  expect(control, String(label)).toBeDefined()
  return control!
}

describe('Runs service option test fixture', () => {
  it('reads the options from a native select', () => {
    const wrapper = mount({ render: () => h('select', { 'data-testid': 'runs-service' }, [
      h('option', { value: 'tenant-new' }),
    ]) })
    onTestFinished(() => wrapper.unmount())
    expect(serviceOptions(wrapper)).toEqual(['tenant-new'])
  })

  it('reads only the linked datalist when an earlier Catalog reply arrives after auth changes', async () => {
    const oldCatalog = deferred()
    const earlierOptions = ref<string[]>([])
    const oldReply = oldCatalog.promise.then(async (response) => {
      const { schemas } = await response.json() as CatalogResponse
      earlierOptions.value = schemas.map(({ service }) => service)
    })
    const wrapper = mount(defineComponent({
      props: { authVersion: { type: Number, required: true } },
      setup: (props) => () => h('section', [
        h('input', { list: 'services', 'data-testid': 'runs-service' }),
        // Put the late reply in a separate list to verify the reader follows input[list].
        h('datalist', { id: 'earlier-services' }, earlierOptions.value.map((value) => h('option', { value }))),
        h('datalist', { id: 'services' }, props.authVersion === 1 ? [h('option', { value: 'tenant-new' })] : []),
      ]),
    }), { props: { authVersion: 0 } })
    onTestFinished(() => wrapper.unmount())

    await wrapper.setProps({ authVersion: 1 })
    expect(serviceOptions(wrapper)).toEqual(['tenant-new'])
    oldCatalog.resolve(catalogReply('tenant-old'))
    await oldReply
    await flushPromises()
    expect(wrapper.get<HTMLOptionElement>('#earlier-services option').element.value).toBe('tenant-old')
    expect(serviceOptions(wrapper)).toEqual(['tenant-new'])
  })
})

describe('RunsView', () => {
  it('sends all four filters and offers exactly seven derived statuses plus an empty option', async () => {
    const { wrapper, queries, runs } = sandbox()
    await flushPromises()
    const status = filter(wrapper, 'status')
    expect(status.findAll<HTMLOptionElement>('option').map((item) => item.element.value).sort()).toEqual(['', ...statuses].sort())
    await filter(wrapper, 'namespace').setValue('tenant-a')
    await filter(wrapper, 'service').setValue('render')
    await filter(wrapper, 'run-kind').setValue('batch')
    await status.setValue('WAITING_HUMAN')
    const before = runs.mock.calls.length
    await button(wrapper, /^refresh$/i).trigger('click')
    await flushPromises()
    expect(runs).toHaveBeenCalledTimes(before + 1)
    const query = queries().at(-1)!
    expect(Object.fromEntries([...query].filter(([key]) => key !== 'limit'))).toEqual({
      namespace: 'tenant-a', service: 'render', run_kind: 'batch', status: 'WAITING_HUMAN',
    })
    if (query.has('limit')) expect(Number(query.get('limit'))).toBeGreaterThan(0)
  })

  it('shows each status, identity fallback, namespace, timestamp and counts in the correct rows', async () => {
    const { wrapper, runs } = sandbox()
    await flushPromises()
    runs.mockImplementation(() => Response.json({ runs: statuses.map((status) => ({
      ...visible, run_id: status === 'WAITING_HUMAN' ? visible.run_id : `fallback-${status}`,
      display_name: status === 'WAITING_HUMAN' ? visible.display_name : '', status,
      task_counts: status === 'WAITING_HUMAN' ? visible.task_counts : undefined,
    })) }))
    await button(wrapper, /^refresh$/i).trigger('click')
    await flushPromises()
    const rows = wrapper.findAll('[data-testid="run-row"]')
    expect(rows).toHaveLength(statuses.length)
    for (const status of statuses) {
      const identity = status === 'WAITING_HUMAN' ? 'Visible run' : `fallback-${status}`
      const row = rows.find((candidate) => candidate.text().includes(identity))!
      const badge = row.get('[data-testid="run-status"]')
      expect(badge.text()).toBe(status)
      if (status === 'WAITING_HUMAN') {
        expect(badge.attributes('data-tone')).toBe('warning')
        for (const text of ['tenant-a', 'render', 'batch']) expect(row.text()).toContain(text)
        expect(row.get('time').attributes('datetime')).toBe(stamp)
        const counts = row.get('[data-testid="run-task-counts"]').text()
        expect(counts).toMatch(/RUNNING[^0-9]*2(?![0-9])/i)
        expect(counts).toMatch(/SUCCEEDED[^0-9]*17(?![0-9])/i)
      }
    }
  })

  it('includes a registered service even when no loaded run uses it', async () => {
    const { wrapper, queries } = sandbox()
    await flushPromises()
    expect(serviceOptions(wrapper)).toContain('imagery')
    await filter(wrapper, 'service').setValue('imagery')
    await flushPromises()
    expect(queries().at(-1)?.get('service')).toBe('imagery')
  })

  it('keeps the run list usable when the catalog request fails', async () => {
    const { wrapper, catalog } = sandbox(503)
    await flushPromises()
    expect(catalog).toHaveBeenCalledTimes(1)
    expect(wrapper.get('[data-testid="run-row"]').text()).toContain('Visible run')
    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
  })

  it('routes the row or its run link with exactly one encoding pass', async () => {
    const { wrapper } = sandbox()
    await flushPromises()
    const row = wrapper.get('[data-testid="run-row"]')
    const link = row.findAll<HTMLAnchorElement>('a[href]').find(({ element }) => element.pathname.startsWith('/runs/'))
    await (link ?? row).trigger('click')
    expect(currentRoute.value).toEqual({ name: 'run-detail', runId: visible.run_id })
    expect(location.pathname).toBe(`/runs/${encodeURIComponent(visible.run_id)}`)
  })

  // Probe 1: Manual refresh, stream events, auth changes, and teardown interleave.
  // Probe 2: Reuse a run ID across namespace responses.
  // Probe 3: Assert rendered rows and actual request/socket counts.
  // Probe 4: Failed scopes clear rows; stale replies cannot restore them.
  // Probe 5: Real router, REST JSON, and decoded WS messages.
  describe('Adversarial', () => {
    it('drops an older success that resolves after the current namespace', async () => {
      const { wrapper, runs, queries } = sandbox()
      await flushPromises()
      const old = deferred()
      runs.mockReturnValueOnce(old.promise)
      await filter(wrapper, 'namespace').setValue('tenant-a')
      await flushPromises()
      expect(queries().at(-1)?.get('namespace')).toBe('tenant-a')
      runs.mockImplementationOnce(() => Response.json({ runs: [{ ...visible, namespace: 'tenant-b', display_name: 'New namespace run' }] }))
      await filter(wrapper, 'namespace').setValue('tenant-b')
      await flushPromises()
      expect(wrapper.text()).toContain('New namespace run')
      old.resolve(Response.json({ runs: [visible] }))
      await flushPromises()
      expect(wrapper.text()).toContain('New namespace run')
      expect(wrapper.text()).not.toContain('Visible run')
    })

    it('ignores a late 502 after the current namespace rows render', async () => {
      const { wrapper, runs, queries } = sandbox()
      await flushPromises()
      const old = deferred()
      runs.mockReturnValueOnce(old.promise)
      await filter(wrapper, 'namespace').setValue('tenant-a')
      await flushPromises()
      expect(queries().at(-1)?.get('namespace')).toBe('tenant-a')
      runs.mockImplementationOnce(() => Response.json({ runs: [{
        ...visible, namespace: 'tenant-b', display_name: 'New namespace run',
      }] }))
      await filter(wrapper, 'namespace').setValue('tenant-b')
      await flushPromises()
      expect(queries().at(-1)?.get('namespace')).toBe('tenant-b')
      expect(wrapper.get('[data-testid="run-row"]').text()).toContain('New namespace run')

      old.resolve(Response.json({ code: 'TASK_SERVICE_ERROR', message: 'Task lookup failed' }, { status: 502 }))
      await flushPromises()
      expect(wrapper.get('[data-testid="run-row"]').text()).toContain('New namespace run')
      expect(wrapper.find('[role="alert"]').exists()).toBe(false)
      expect(wrapper.findAll('button').some((item) => /retry/i.test(item.text()))).toBe(false)
    })

    it('clears stale rows after a 403 and another failure, and offers recovery', async () => {
      const { wrapper, runs, queries } = sandbox()
      await flushPromises()
      expect(wrapper.text()).toContain('Visible run')
      runs.mockImplementationOnce(() => Response.json({ code: 'FORBIDDEN_NAMESPACE', message: 'Namespace forbidden' }, { status: 403 }))
      await filter(wrapper, 'namespace').setValue('restricted')
      await flushPromises()
      expect(wrapper.find('[data-testid="run-row"]').exists()).toBe(false)
      expect(wrapper.get('[role="alert"]').text()).toMatch(/forbidden|namespace/i)
      await button(wrapper, /reset filters/i).trigger('click')
      await flushPromises()
      expect(queries().at(-1)?.has('namespace')).toBe(false)
      expect(wrapper.text()).toContain('Visible run')
      runs.mockRejectedValueOnce(new Error('Network unavailable'))
      await button(wrapper, /^refresh$/i).trigger('click')
      await flushPromises()
      expect(wrapper.find('[data-testid="run-row"]').exists()).toBe(false)
      await button(wrapper, /retry/i).trigger('click')
      await flushPromises()
      expect(wrapper.text()).toContain('Visible run')
    })

    it('shows initial loading before the empty state', async () => {
      const next = deferred()
      const { wrapper } = sandbox(200, next.promise)
      expect(wrapper.get('[data-testid="runs-loading"]').isVisible()).toBe(true)
      next.resolve(Response.json({ runs: [] }))
      await flushPromises()
      expect(wrapper.get('[data-testid="runs-empty"]').isVisible()).toBe(true)
      expect(wrapper.find('[data-testid="runs-loading"]').exists()).toBe(false)
    })

    it('subscribes only to task events and waits 300ms after the last frame', async () => {
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
      const { wrapper, runs, sockets } = sandbox()
      await flushPromises()
      expect(sockets).toHaveLength(1)
      expect(new URL(sockets[0].url).searchParams.get('topics')).toBe('nib.task.events')
      const before = runs.mock.calls.length
      sockets[0].taskEvent()
      await vi.advanceTimersByTimeAsync(200)
      sockets[0].taskEvent()
      await vi.advanceTimersByTimeAsync(299)
      expect(runs).toHaveBeenCalledTimes(before)
      const refresh = deferred()
      runs.mockReturnValueOnce(refresh.promise)
      await vi.advanceTimersByTimeAsync(1)
      expect(runs).toHaveBeenCalledTimes(before + 1)
      expect(wrapper.text()).toContain('Visible run')
      expect(wrapper.find('[data-testid="runs-loading"]').exists()).toBe(false)
      refresh.resolve(Response.json({ runs: [] }))
      await flushPromises()
    })

    it('auth changes refetch both sources, retire old replies and cancel old stream work', async () => {
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
      const old = deferred()
      const oldCatalog = deferred()
      const { wrapper, runs, catalog, sockets } = sandbox(200, old.promise, oldCatalog.promise)
      await flushPromises()
      expect(runs).toHaveBeenCalledTimes(1)
      expect(catalog).toHaveBeenCalledTimes(1)
      sockets[0].taskEvent()
      runs.mockImplementationOnce(() => Response.json({ runs: [{ ...visible, display_name: 'Current principal run' }] }))
      catalog.mockImplementationOnce(() => catalogReply('tenant-new'))
      await wrapper.setProps({ authVersion: 1 })
      await flushPromises()
      expect(runs).toHaveBeenCalledTimes(2)
      expect(catalog).toHaveBeenCalledTimes(2)
      expect(sockets).toHaveLength(2)
      expect(sockets[0].close).toHaveBeenCalledTimes(1)
      expect(new URL(sockets[1].url).searchParams.get('topics')).toBe('nib.task.events')
      expect(serviceOptions(wrapper)).toContain('tenant-new')
      expect(serviceOptions(wrapper)).not.toContain('tenant-old')
      oldCatalog.resolve(catalogReply('tenant-old'))
      old.resolve(Response.json({ runs: [visible] }))
      sockets[0].taskEvent()
      await vi.advanceTimersByTimeAsync(300)
      await flushPromises()
      expect(runs).toHaveBeenCalledTimes(2)
      expect(wrapper.text()).toContain('Current principal run')
      expect(wrapper.text()).not.toContain('Visible run')
      expect(serviceOptions(wrapper)).toContain('tenant-new')
      expect(serviceOptions(wrapper)).not.toContain('tenant-old')
    })

    it('clears prior-token rows and service suggestions while replacement auth replies are pending', async () => {
      const priorList = deferred()
      const priorCatalog = deferred()
      const { wrapper, runs, catalog } = sandbox(200, priorList.promise, priorCatalog.promise)
      priorList.resolve(Response.json({ runs: [visible] }))
      priorCatalog.resolve(catalogReply('tenant-a'))
      await flushPromises()
      expect(wrapper.text()).toContain('Visible run')
      expect(serviceOptions(wrapper)).toContain('tenant-a')

      const nextList = deferred()
      const nextCatalog = deferred()
      runs.mockReturnValueOnce(nextList.promise)
      catalog.mockReturnValueOnce(nextCatalog.promise)
      await wrapper.setProps({ authVersion: 1 })
      await flushPromises()
      expect(wrapper.find('[data-testid="run-row"]').exists()).toBe(false)
      expect(wrapper.text()).not.toContain('Visible run')
      expect(serviceOptions(wrapper)).toEqual([])

      nextList.resolve(Response.json({
        runs: [{
          ...visible,
          run_id: 'run-tenant-b',
          display_name: 'Tenant B run',
          namespace: 'tenant-b',
          service: 'tenant-b',
        }],
      }))
      nextCatalog.resolve(catalogReply('tenant-b'))
      await flushPromises()
      expect(wrapper.text()).toContain('Tenant B run')
      expect(wrapper.text()).not.toContain('Visible run')
      expect(serviceOptions(wrapper)).toContain('tenant-b')
      expect(serviceOptions(wrapper)).not.toContain('tenant-a')
    })

    it('keeps a pending catalog suggestion after a run-only refresh and drops prior-token catalog replies', async () => {
      const catalogDeferred = deferred()
      const { wrapper, runs, catalog } = sandbox(200, undefined, catalogDeferred.promise)
      await flushPromises()
      expect(catalog).toHaveBeenCalledTimes(1)
      await filter(wrapper, 'status').setValue('RUNNING')
      await flushPromises()
      expect(runs).toHaveBeenCalledTimes(2)
      catalogDeferred.resolve(catalogReply('catalog-only'))
      await flushPromises()
      expect(serviceOptions(wrapper)).toContain('catalog-only')

      const priorCatalog = deferred()
      const second = sandbox(200, undefined, priorCatalog.promise)
      await flushPromises()
      second.catalog.mockImplementationOnce(() => catalogReply('tenant-new'))
      await second.wrapper.setProps({ authVersion: 1 })
      await flushPromises()
      expect(serviceOptions(second.wrapper)).toContain('tenant-new')
      priorCatalog.resolve(catalogReply('tenant-old'))
      await flushPromises()
      expect(serviceOptions(second.wrapper)).toContain('tenant-new')
      expect(serviceOptions(second.wrapper)).not.toContain('tenant-old')
    })

    it('labels an unambiguous catalog service with its display name while filtering by the service ID', async () => {
      const catalogDeferred = deferred()
      const { wrapper, queries } = sandbox(200, undefined, catalogDeferred.promise)
      await flushPromises()
      catalogDeferred.resolve(Response.json({
        schemas: [{
          service: 'catalog-team',
          executor: 'renderer',
          display_name: 'Canvas Rendering',
          task_kinds: [],
        }],
      }))
      await flushPromises()
      const option = wrapper.get<HTMLOptionElement>('datalist#runs-service-options option[value="catalog-team"]')
      expect(option.element.label).toBe('Canvas Rendering')
      expect(option.text()).toContain('Canvas Rendering')
      await filter(wrapper, 'service').setValue('catalog-team')
      await flushPromises()
      expect(queries().at(-1)?.get('service')).toBe('catalog-team')
    })

    it('unmount cancels a pending stream refresh and closes the socket', async () => {
      vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
      const { runs, sockets, unmount } = sandbox()
      await flushPromises()
      sockets[0].taskEvent()
      expect(vi.getTimerCount()).toBe(1)
      const before = runs.mock.calls.length
      unmount()
      expect(sockets[0].close).toHaveBeenCalledTimes(1)
      expect(vi.getTimerCount()).toBe(0)
      sockets[0].taskEvent()
      await vi.advanceTimersByTimeAsync(300)
      expect(runs).toHaveBeenCalledTimes(before)
    })
  })
})
