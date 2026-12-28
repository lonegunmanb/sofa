import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import type { ExecutorSchema } from '../api/types'
import JsonSchemaViewer from '../components/JsonSchemaViewer.vue'
import { currentRoute } from '../router'
import CatalogView from './CatalogView.vue'

const payload = { type: 'object', properties: { size: { type: 'integer' } } }
const icon = '<em data-fixture="catalog-icon">symbol</em>'
const builtin: ExecutorSchema = {
  service: 'nib', executor: 'container', display_name: 'Container executor', version: '1.4.2',
  updated_at: '2026-04-07T12:30:00Z',
  task_kinds: [{
    kind: 'render-frame', display_name: 'Rasterize', description: 'Produces ultraviolet pixels', icon, payload_schema: payload,
    capabilities: { checkpoint: true, pause: true, decision: true, live_query: true, readiness: false },
    stages: [
      { id: 'prepare', label: 'Prepare', color: '#aB3' },
      { id: 'render', label: 'Render', color: '#1aB2C3' },
      { id: 'fallback', label: 'Fallback' },
      ...['red', '#abcd', '#11223344', '#g12', ' #abc', 'rgb(1, 2, 3)'].map((color, index) => ({
        id: `invalid-${index}`, label: `Invalid stage ${index}`, color,
      })),
    ],
  }],
}
const custom: ExecutorSchema = {
  ...builtin, service: 'graphics', executor: builtin.executor, display_name: 'Custom renderer',
  task_kinds: [{
    ...builtin.task_kinds[0], kind: 'compress', display_name: '', description: 'Shrinks output',
    capabilities: { checkpoint: false, pause: false, decision: false, live_query: false, readiness: true },
  }],
}

function changeLocation(path: string) {
  history.pushState(null, '', path)
  window.dispatchEvent(new PopStateEvent('popstate'))
}

function deferred() {
  let resolve!: (response: Response) => void
  const promise = new Promise<Response>((done) => { resolve = done })
  return { promise, resolve }
}

function sandbox(path = '/catalog', schemas = [builtin, custom], initial?: Promise<Response>) {
  history.replaceState(null, '', path)
  window.dispatchEvent(new PopStateEvent('popstate'))
  const fetch = vi.fn<(path: string) => Response | Promise<Response>>().mockImplementation((url) => {
    expect(new URL(url, location.href).pathname).toBe('/api/v1/catalog')
    return Response.json({ schemas })
  })
  if (initial) fetch.mockReturnValueOnce(initial)
  vi.stubGlobal('fetch', fetch)
  const wrapper = mount(CatalogView, { props: { authVersion: 0 } })
  onTestFinished(() => wrapper.unmount())
  const query = () => Object.fromEntries(new URL(fetch.mock.calls.at(-1)![0], location.href).searchParams)
  return { wrapper, fetch, query }
}

function filter(wrapper: VueWrapper, name: string) {
  return wrapper.get<HTMLInputElement>(`[data-testid="catalog-${name}"]`)
}

function button(wrapper: VueWrapper, text: RegExp) {
  const control = wrapper.findAll('button').find((item) => text.test(item.text().trim()))
  expect(control, String(text)).toBeDefined()
  return control!
}

describe('CatalogView', () => {
  it('filters cached cards locally by executor, display name and every task kind search field', async () => {
    const { wrapper, fetch } = sandbox()
    await flushPromises()
    expect(wrapper.findAll('[data-testid="catalog-card"]')).toHaveLength(2)
    const search = filter(wrapper, 'search')
    const before = fetch.mock.calls.length
    for (const term of [' CONTAINER ', 'container executor', 'render-frame', 'rasterize', 'ultraviolet']) {
      await search.setValue(term)
      await flushPromises()
      expect(wrapper.text()).toContain('Container executor')
      if (term.trim() !== 'CONTAINER') expect(wrapper.text()).not.toContain('Custom renderer')
    }
    await search.setValue('no-such-card')
    expect(wrapper.findAll('[data-testid="catalog-card"]')).toHaveLength(0)
    await search.setValue('')
    expect(wrapper.findAll('[data-testid="catalog-card"]')).toHaveLength(2)
    expect(fetch).toHaveBeenCalledTimes(before)
    expect(location.search).toBe('')
  })

  it('renders card metadata, the built-in badge, capability pills and the schema viewer for the chosen kind', async () => {
    const { wrapper } = sandbox()
    await flushPromises()
    const [first, second] = ['Container executor', 'Custom renderer'].map((name) =>
      wrapper.findAll('[data-testid="catalog-card"]').find((card) => card.text().includes(name))!)
    expect(first.text()).toContain('Built-in')
    expect(first.text()).toContain('container')
    expect(first.text()).toContain('1.4.2')
    expect(first.get('time').attributes('datetime')).toBe(builtin.updated_at)
    expect(second.text()).not.toContain('Built-in')
    expect(second.text()).toContain('compress')

    const task = first.get('[data-testid="catalog-task-kind"]')
    expect(task.text()).toContain('Rasterize')
    expect(task.text()).toContain('render-frame')
    expect(task.text()).toContain('Produces ultraviolet pixels')
    expect(task.text()).toContain(icon)
    expect(task.find('[data-fixture="catalog-icon"]').exists()).toBe(false)
    const capabilities = task.get('[data-testid="catalog-capabilities"]').text()
    for (const token of [/checkpoint/i, /pause/i, /decision/i, /live[ _-]query/i]) expect(capabilities).toMatch(token)
    expect(capabilities).not.toMatch(/readiness/i)
    const customCapabilities = second.get('[data-testid="catalog-capabilities"]').text()
    expect(customCapabilities).toMatch(/readiness/i)
    expect(customCapabilities).not.toMatch(/checkpoint|pause|decision|live[ _-]query/i)
    const details = task.get<HTMLDetailsElement>('details')
    expect(details.element.open).toBe(false)
    details.element.open = true
    await details.trigger('toggle')
    expect(details.getComponent(JsonSchemaViewer).props('schema')).toEqual(payload)
  })

  // Probe 1: URL changes and local filter changes use the same route watcher.
  // Probe 2: Two services share an executor ID while remaining distinct cards.
  // Probe 3: Observe history writes, requests, and the DOM color itself.
  // Probe 4: A forbidden filter and stale replies cannot leave old cards visible.
  // Probe 5: Real History events and serialized catalog responses.
  describe('Adversarial', () => {
    it('syncs filters with the real route in both directions without duplicate writes or requests', async () => {
      const replace = vi.spyOn(history, 'replaceState')
      const { wrapper, fetch, query } = sandbox('/catalog?service=nib&executor=container')
      await flushPromises()
      expect(fetch).toHaveBeenCalledTimes(1)
      expect(query()).toEqual({ service: 'nib', executor: 'container' })
      expect(filter(wrapper, 'service').element.value).toBe('nib')
      expect(filter(wrapper, 'executor').element.value).toBe('container')
      expect(replace).toHaveBeenCalledTimes(1) // The fixture set the initial URL.

      replace.mockClear()
      for (const [name, value] of [['service', ' nib '], ['executor', ' container ']]) {
        await filter(wrapper, name).setValue(value)
        await flushPromises()
        expect(replace).not.toHaveBeenCalled()
        expect(fetch).toHaveBeenCalledTimes(1)
        expect(currentRoute.value).toEqual({ name: 'catalog', service: 'nib', executor: 'container' })
        expect(query()).toEqual({ service: 'nib', executor: 'container' })
      }
      await filter(wrapper, 'executor').setValue('process')
      await flushPromises()
      expect(replace).toHaveBeenCalledTimes(1)
      expect(fetch).toHaveBeenCalledTimes(2)
      expect(currentRoute.value).toEqual({ name: 'catalog', service: 'nib', executor: 'process' })
      expect(query()).toEqual({ service: 'nib', executor: 'process' })

      await filter(wrapper, 'service').setValue('graphics')
      await flushPromises()
      expect(replace).toHaveBeenCalledTimes(2)
      expect(fetch).toHaveBeenCalledTimes(3)
      expect(currentRoute.value).toEqual({ name: 'catalog', service: 'graphics', executor: 'process' })
      expect(query()).toEqual({ service: 'graphics', executor: 'process' })

      for (const [path, params] of [
        ['/catalog?service=nib', { service: 'nib' }],
        ['/catalog?executor=container', { executor: 'container' }],
      ] as const) {
        const before = fetch.mock.calls.length
        changeLocation(path)
        await flushPromises()
        expect(fetch).toHaveBeenCalledTimes(before + 1)
        expect(query()).toEqual(params)
        expect(filter(wrapper, 'service').element.value).toBe('service' in params ? params.service : '')
        expect(filter(wrapper, 'executor').element.value).toBe('executor' in params ? params.executor : '')
        expect(replace).toHaveBeenCalledTimes(2)
      }
    })

    it('clears previously visible cards on forbidden namespace and recovers after Reset or Retry', async () => {
      const { wrapper, fetch, query } = sandbox()
      await flushPromises()
      expect(wrapper.text()).toContain('Custom renderer')
      fetch.mockImplementationOnce(() => Response.json({ code: 'FORBIDDEN_NAMESPACE', message: 'Namespace forbidden' }, { status: 403 }))
      await filter(wrapper, 'service').setValue('restricted')
      await flushPromises()
      expect(query()).toEqual({ service: 'restricted' })
      expect(wrapper.findAll('[data-testid="catalog-card"]')).toHaveLength(0)
      expect(wrapper.get('[role="alert"]').text()).toMatch(/forbidden|namespace/i)
      await button(wrapper, /^reset/i).trigger('click')
      await flushPromises()
      expect(query()).toEqual({})
      expect(wrapper.text()).toContain('Custom renderer')

      fetch.mockRejectedValueOnce(new Error('Catalog unavailable'))
      await wrapper.setProps({ authVersion: 1 })
      await flushPromises()
      expect(wrapper.findAll('[data-testid="catalog-card"]')).toHaveLength(0)
      await button(wrapper, /retry/i).trigger('click')
      await flushPromises()
      expect(wrapper.text()).toContain('Custom renderer')
    })

    it('ignores a late graphics success after a restricted popstate query fails with 403', async () => {
      const old = deferred()
      const { wrapper, fetch, query } = sandbox('/catalog?service=graphics', [builtin, custom], old.promise)
      await flushPromises()
      expect(fetch).toHaveBeenCalledTimes(1)
      expect(query()).toEqual({ service: 'graphics' })
      fetch.mockImplementationOnce(() => Response.json({
        code: 'FORBIDDEN_NAMESPACE', message: 'Namespace forbidden',
      }, { status: 403 }))
      changeLocation('/catalog?service=restricted')
      await flushPromises()
      expect(fetch).toHaveBeenCalledTimes(2)
      expect(query()).toEqual({ service: 'restricted' })
      const alert = wrapper.get('[role="alert"]').text()
      expect(alert).toMatch(/forbidden|namespace/i)
      expect(wrapper.findAll('[data-testid="catalog-card"]')).toHaveLength(0)

      old.resolve(Response.json({ schemas: [custom] }))
      await flushPromises()
      expect(wrapper.get('[role="alert"]').text()).toBe(alert)
      expect(wrapper.findAll('[data-testid="catalog-card"]')).toHaveLength(0)
      expect(wrapper.text()).not.toContain('Custom renderer')
    })

    it('keeps the current popstate cards when an older query returns 502', async () => {
      const old = deferred()
      const { wrapper, fetch, query } = sandbox('/catalog?service=graphics', [builtin], old.promise)
      await flushPromises()
      expect(fetch).toHaveBeenCalledTimes(1)
      expect(query()).toEqual({ service: 'graphics' })
      changeLocation('/catalog?service=nib')
      await flushPromises()
      expect(fetch).toHaveBeenCalledTimes(2)
      expect(query()).toEqual({ service: 'nib' })
      expect(wrapper.get('[data-testid="catalog-card"]').text()).toContain('Container executor')

      old.resolve(Response.json({ code: 'SCHEMA_STORE_ERROR', message: 'Schema store operation failed' }, { status: 502 }))
      await flushPromises()
      expect(wrapper.get('[data-testid="catalog-card"]').text()).toContain('Container executor')
      expect(wrapper.find('[role="alert"]').exists()).toBe(false)
    })

    it('refetches on auth change and ignores the earlier response for the same route', async () => {
      const { wrapper, fetch, query } = sandbox('/catalog?executor=container')
      await flushPromises()
      const old = deferred()
      fetch.mockReturnValueOnce(old.promise)
      await wrapper.setProps({ authVersion: 1 })
      expect(fetch).toHaveBeenCalledTimes(2)
      fetch.mockImplementationOnce(() => Response.json({ schemas: [builtin] }))
      await wrapper.setProps({ authVersion: 2 })
      await flushPromises()
      expect(fetch).toHaveBeenCalledTimes(3)
      expect(query()).toEqual({ executor: 'container' })
      old.resolve(Response.json({ schemas: [custom] }))
      await flushPromises()
      expect(wrapper.text()).toContain('Container executor')
      expect(wrapper.text()).not.toContain('Custom renderer')
    })

    it('clears prior-token cards and expanded payloads while the replacement catalog request is pending', async () => {
      const prior: ExecutorSchema = {
        ...builtin,
        service: 'team-a',
        executor: 'prior-executor',
        display_name: 'Prior Executor',
        task_kinds: [{
          ...builtin.task_kinds[0],
          payload_schema: {
            type: 'object',
            properties: { secret: { type: 'string', description: 'Team A payload' } },
          },
        }],
      }
      const next: ExecutorSchema = {
        ...builtin,
        service: 'team-b',
        executor: 'next-executor',
        display_name: 'Next Executor',
        task_kinds: [{
          ...builtin.task_kinds[0],
          payload_schema: {
            type: 'object',
            properties: { public: { type: 'integer', description: 'Team B payload' } },
          },
        }],
      }
      const { wrapper, fetch } = sandbox('/catalog', [prior])
      await flushPromises()
      const details = wrapper.get('details.payload-schema').element as HTMLDetailsElement
      details.open = true
      expect(wrapper.text()).toContain('Prior Executor')
      expect(wrapper.text()).toContain('Team A payload')

      const nextCatalog = deferred()
      fetch.mockReturnValueOnce(nextCatalog.promise)
      await wrapper.setProps({ authVersion: 1 })
      expect(fetch).toHaveBeenCalledTimes(2)
      expect(wrapper.findAll('[data-testid="catalog-card"]')).toHaveLength(0)
      expect(wrapper.text()).not.toContain('Prior Executor')
      expect(wrapper.text()).not.toContain('Team A payload')

      nextCatalog.resolve(Response.json({ schemas: [next] }))
      await flushPromises()
      expect(wrapper.text()).toContain('Next Executor')
      expect(wrapper.text()).toContain('Team B payload')
      expect(wrapper.text()).not.toContain('Prior Executor')
      expect(wrapper.text()).not.toContain('Team A payload')
    })

    it('applies only strict three or six digit hex colors and preserves stage order', async () => {
      const { wrapper } = sandbox('/catalog', [builtin])
      await flushPromises()
      const badges = wrapper.findAll('[data-testid="catalog-stage"]')
      expect(badges.map((badge) => badge.text())).toEqual(builtin.task_kinds[0].stages!.map(({ label }) => label))
      const colors = badges.map((badge) => badge.get<HTMLElement>('[data-testid="catalog-stage-dot"]').element.style.backgroundColor)
      expect(colors[0]).toBe('rgb(170, 187, 51)')
      expect(colors[1]).toBe('rgb(26, 178, 195)')
      expect(colors[2]).not.toBe(colors[0])
      expect(colors.slice(3)).toEqual(Array(6).fill(colors[2]))
    })
  })
})
