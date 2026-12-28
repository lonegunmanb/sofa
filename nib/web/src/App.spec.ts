import { flushPromises, mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import { beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest'
import App from './App.vue'
import appSource from './App.vue?raw'
import styleSource from './style.css?raw'
import * as api from './api/client'
import CatalogView from './views/CatalogView.vue'
import RunDetailView from './views/RunDetailView.vue'
import RunsView from './views/RunsView.vue'
import WorkersView from './views/WorkersView.vue'

const routes = [
  { label: 'Runs', path: '/runs', endpoint: '/api/v1/runs', component: RunsView },
  { label: 'Catalog', path: '/catalog', endpoint: '/api/v1/catalog', component: CatalogView },
  { label: 'Workers', path: '/workers', endpoint: '/api/v1/workers', component: WorkersView },
] as const

function stubViewIO() {
  const fetch = vi.fn((path: string, _init?: RequestInit) => {
    const pathname = new URL(path, location.href).pathname
    switch (pathname) {
      case '/api/v1/runs/r1/topology':
      case '/api/v1/runs/detail-id/topology':
        return Promise.resolve(Response.json({
          run: { run_id: pathname.split('/')[4], namespace: 'team', status: 'PLANNED', created_at: '', updated_at: '' },
          nodes: [], edges: [],
        }))
      case '/api/v1/runs': return Promise.resolve(Response.json({ runs: [] }))
      case '/api/v1/catalog': return Promise.resolve(Response.json({ schemas: [] }))
      case '/api/v1/workers': return Promise.resolve(Response.json({ workers: [], pending_queue_depth: 0, pending_claims: [] }))
      default: return Promise.reject(new Error(`Unexpected request: ${path}`))
    }
  })
  vi.stubGlobal('fetch', fetch)
  vi.stubGlobal('WebSocket', class { close() {} })
  return fetch
}

function clickButton(wrapper: ReturnType<typeof mountApp>, label: string, selector = 'button') {
  const control = wrapper.findAll(selector).find((element) => element.text().trim() === label)
  expect(control, label).toBeDefined()
  return control!.trigger('click')
}

function mountApp() {
  const wrapper = mount(App, { attachTo: document.body })
  onTestFinished(() => { if (wrapper.exists()) wrapper.unmount() })
  return wrapper
}

function parseColor(raw: string): [number, number, number] {
  const value = raw.trim()
  const hex = /^#([0-9a-f]{6})$/i.exec(value)
  if (hex !== null) {
    const digits = hex[1]
    return [parseInt(digits.slice(0, 2), 16), parseInt(digits.slice(2, 4), 16), parseInt(digits.slice(4, 6), 16)]
  }
  const rgb = /^rgba?\((\d+),\s*(\d+),\s*(\d+)/i.exec(value)
  if (rgb !== null) return [Number(rgb[1]), Number(rgb[2]), Number(rgb[3])]
  throw new Error(`unexpected color value: ${raw}`)
}

function resolveColor(raw: string): string {
  const value = raw.trim()
  const variable = /^var\((--[^,\s)]+)(?:,\s*([^)]+))?\)$/.exec(value)
  if (variable === null) return value
  const token = getComputedStyle(document.documentElement).getPropertyValue(variable[1]).trim()
  return token !== '' ? token : (variable[2] ?? '').trim()
}

function relativeLuminance([red, green, blue]: [number, number, number]): number {
  const channel = (component: number): number => {
    const scaled = component / 255
    return scaled <= 0.03928 ? scaled / 12.92 : ((scaled + 0.055) / 1.055) ** 2.4
  }
  return 0.2126 * channel(red) + 0.7152 * channel(green) + 0.0722 * channel(blue)
}

function contrastRatio(foreground: Element, background: Element): number {
  const fg = parseColor(resolveColor(getComputedStyle(foreground).color))
  const bg = parseColor(resolveColor(getComputedStyle(background).backgroundColor))
  const [lighter, darker] = [relativeLuminance(fg), relativeLuminance(bg)].sort((a, b) => b - a)
  return (lighter + 0.05) / (darker + 0.05)
}

function injectProductionCSS(): void {
  const scoped = [...appSource.matchAll(/<style[^>]*>([\s\S]*?)<\/style>/g)].map((match) => match[1]).join('\n')
  const style = document.createElement('style')
  style.textContent = `${styleSource}\n${scoped}`
  document.head.appendChild(style)
  onTestFinished(() => style.remove())
}

beforeEach(() => {
  stubViewIO()
  history.replaceState(null, '', '/')
  window.dispatchEvent(new PopStateEvent('popstate'))
  const theme = document.documentElement.getAttribute('data-theme')
  onTestFinished(() => {
    if (theme === null) document.documentElement.removeAttribute('data-theme')
    else document.documentElement.setAttribute('data-theme', theme)
  })
})

describe('App shell', () => {
  it('mounts the Vue SFC', () => {
    const wrapper = mountApp()
    expect(wrapper.exists()).toBe(true)
    expect(wrapper.text()).toContain('nib')
  })

  it('shows navigation and updates the active view', async () => {
    const wrapper = mountApp()
    expect(wrapper.get('nav').text()).toContain('Runs')
    expect(wrapper.find('[data-testid="runs-view"]').exists()).toBe(true)
    for (const [label, path, id] of [
      ['Catalog', '/catalog', 'catalog-view'], ['Workers', '/workers', 'workers-view'], ['Runs', '/runs', 'runs-view'],
    ]) {
      const control = wrapper.findAll('nav a, nav button').find((el) => el.text().trim() === label)
      expect(control).toBeDefined()
      await control!.trigger('click')
      expect(location.pathname).toBe(path)
      expect(wrapper.find(`[data-testid="${id}"]`).exists()).toBe(true)
    }
    history.replaceState(null, '', '/runs/r1')
    window.dispatchEvent(new PopStateEvent('popstate'))
    await nextTick()
    expect(wrapper.find('[data-testid="run-detail-view"]').exists()).toBe(true)
  })

  it('toggles between both document themes', async () => {
    const wrapper = mountApp()
    const themeButton = wrapper.findAll('button').find((button) =>
      /theme|light|dark/i.test(`${button.text()} ${button.attributes('aria-label') ?? ''}`),
    )
    expect(themeButton).toBeDefined()
    await themeButton!.trigger('click')
    const first = document.documentElement.dataset.theme
    expect(['light', 'dark']).toContain(first)
    await themeButton!.trigger('click')
    expect(document.documentElement.dataset.theme).toBe(first === 'light' ? 'dark' : 'light')
  })

  it('opens a non-blocking password input after a 401', async () => {
    const wrapper = mountApp()
    await flushPromises()
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(Response.json({ code: 'UNAUTHORIZED', message: 'Sign in' }, { status: 401 })))
    expect(wrapper.find('input[type="password"]').exists()).toBe(false)
    await expect(api.listRuns()).rejects.toBeInstanceOf(api.ApiError)
    await nextTick()
    expect(wrapper.get('input[type="password"]').attributes('autocomplete')).toBe('off')
    expect(wrapper.get('nav').isVisible()).toBe(true)
  })

  it('sets and clears the token using only sessionStorage', async () => {
    const wrapper = mountApp()
    const saveToStorage = vi.spyOn(Object.getPrototypeOf(window.sessionStorage), 'setItem')
    const token = wrapper.findAll('button').find((button) => button.text().trim() === 'Token')
    expect(token).toBeDefined()
    await token!.trigger('click')
    await wrapper.get('input[type="password"]').setValue('fixture-token')
    const save = wrapper.findAll('button').find((button) => /^save(?: token)?$/i.test(button.text().trim()))
    expect(save).toBeDefined()
    await save!.trigger('click')
    expect(saveToStorage.mock.contexts).toContain(window.sessionStorage)
    expect(saveToStorage.mock.contexts).not.toContain(window.localStorage)
    expect(window.sessionStorage.getItem('nib_api_token')).toBe('fixture-token')
    expect(window.localStorage?.getItem?.('nib_api_token') ?? null).toBeNull()
    expect(document.cookie).not.toContain('fixture-token')
    expect(location.href).not.toContain('fixture-token')
    if (!wrapper.find('input[type="password"]').exists()) await token!.trigger('click')
    const clear = wrapper.findAll('button').find((button) => /^clear(?: token)?$/i.test(button.text().trim()))
    expect(clear).toBeDefined()
    await clear!.trigger('click')
    expect(window.sessionStorage.getItem('nib_api_token')).toBeNull()
  })

  it('unsubscribes its unauthorized listener on unmount', () => {
    const unsubscribe = vi.fn()
    const subscribe = vi.spyOn(api, 'onUnauthorized').mockReturnValue(unsubscribe)
    const wrapper = mount(App)
    try {
      expect(subscribe).toHaveBeenCalledExactlyOnceWith(expect.any(Function))
      expect(unsubscribe).not.toHaveBeenCalled()
    } finally {
      wrapper.unmount()
    }
    expect(unsubscribe).toHaveBeenCalledTimes(1)
  })

  it.each(['light', 'dark'] as const)('keeps navigation and auth controls legible in %s mode', async (theme) => {
    injectProductionCSS()
    document.documentElement.dataset.theme = theme
    const wrapper = mountApp()
    const tokenButton = wrapper.findAll('button').find((button) => button.text().trim() === 'Token')
    expect(tokenButton).toBeDefined()
    await tokenButton!.trigger('click')
    const catalogButton = wrapper.findAll('nav button').find((button) => button.text().trim() === 'Catalog')
    expect(catalogButton).toBeDefined()
    const authBar = wrapper.get('.auth-bar')
    const authLabel = authBar.get('label')
    const saveButton = authBar.findAll('button').find((button) => /^save(?: token)?$/i.test(button.text().trim()))
    expect(saveButton).toBeDefined()

    expect(contrastRatio(catalogButton!.element, catalogButton!.element)).toBeGreaterThanOrEqual(4.5)
    expect(contrastRatio(tokenButton!.element, tokenButton!.element)).toBeGreaterThanOrEqual(4.5)
    expect(contrastRatio(authLabel.element, authBar.element)).toBeGreaterThanOrEqual(4.5)
    expect(contrastRatio(saveButton!.element, saveButton!.element)).toBeGreaterThanOrEqual(4.5)
  })
})

describe('Stage 17 global routes', () => {
  it('mounts the real view for each route and forwards the run-detail route props', async () => {
    const wrapper = mountApp()
    expect(wrapper.findComponent(RunsView).exists()).toBe(true)
    for (const target of [routes[1], routes[2], routes[0]]) {
      await clickButton(wrapper, target.label, 'nav button')
      expect(location.pathname).toBe(target.path)
      expect(wrapper.findComponent(target.component).exists()).toBe(true)
      for (const other of routes.filter((route) => route !== target)) {
        expect(wrapper.findComponent(other.component).exists()).toBe(false)
      }
    }
    history.pushState(null, '', '/runs/detail-id?task=task-id')
    window.dispatchEvent(new PopStateEvent('popstate'))
    await nextTick()
    expect(wrapper.getComponent(RunDetailView).props()).toMatchObject({
      runId: 'detail-id', selectedTaskId: 'task-id', authVersion: 0,
    })
    for (const { component } of routes) expect(wrapper.findComponent(component).exists()).toBe(false)
  })

  for (const { label, path, endpoint, component } of routes) {
    it(`propagates save and clear to the mounted ${label} view and its next requests`, async () => {
      history.replaceState(null, '', path)
      window.dispatchEvent(new PopStateEvent('popstate'))
      const fetch = stubViewIO()
      const wrapper = mountApp()
      await flushPromises()
      const view = wrapper.getComponent(component)
      const initialVersion = view.props('authVersion')
      expect(initialVersion).toEqual(expect.any(Number))
      const authorizations = () => fetch.mock.calls
        .filter(([url]) => new URL(url, location.href).pathname === endpoint)
        .map(([, init]) => new Headers(init?.headers).get('Authorization'))
      expect(authorizations()).toEqual([null])

      await clickButton(wrapper, 'Token')
      await wrapper.get('input[type="password"]').setValue('fixture-token')
      await clickButton(wrapper, 'Save token')
      await flushPromises()
      expect(wrapper.getComponent(component).vm).toBe(view.vm)
      expect(view.props('authVersion')).toBe(initialVersion! + 1)
      expect(authorizations()).toEqual([null, 'Bearer fixture-token'])

      if (!wrapper.find('input[type="password"]').exists()) await clickButton(wrapper, 'Token')
      await clickButton(wrapper, 'Clear token')
      await flushPromises()
      expect(wrapper.getComponent(component).vm).toBe(view.vm)
      expect(view.props('authVersion')).toBe(initialVersion! + 2)
      expect(authorizations()).toEqual([null, 'Bearer fixture-token', null])
    })
  }
})


describe('Stage 17 run detail route', () => {
  it('forwards /runs/r1?task=t2 and propagates authVersion on save and clear', async () => {
    history.replaceState(null, '', '/runs/r1?task=t2')
    window.dispatchEvent(new PopStateEvent('popstate'))
    const wrapper = mountApp()
    const view = wrapper.getComponent(RunDetailView)
    expect(view.props()).toMatchObject({ runId: 'r1', selectedTaskId: 't2', authVersion: 0 })

    await clickButton(wrapper, 'Token')
    await wrapper.get('input[type="password"]').setValue('fixture-token')
    await clickButton(wrapper, 'Save token')
    expect(wrapper.getComponent(RunDetailView).element === view.element).toBe(true)
    expect(view.props()).toMatchObject({ runId: 'r1', selectedTaskId: 't2', authVersion: 1 })

    if (!wrapper.find('input[type="password"]').exists()) await clickButton(wrapper, 'Token')
    await clickButton(wrapper, 'Clear token')
    expect(wrapper.getComponent(RunDetailView).element === view.element).toBe(true)
    expect(view.props()).toMatchObject({ runId: 'r1', selectedTaskId: 't2', authVersion: 2 })
  })
})

it('refetches the same run topology with the new authorization after Save and Clear', async () => {
  history.replaceState(null, '', '/runs/r1?task=t2')
  window.dispatchEvent(new PopStateEvent('popstate'))
  const fetch = stubViewIO()
  const wrapper = mountApp()
  const authorizations = () => fetch.mock.calls
    .filter(([url]) => new URL(url, location.href).pathname === '/api/v1/runs/r1/topology')
    .map(([, init]) => new Headers(init?.headers).get('Authorization'))
  await flushPromises()
  expect(authorizations()).toEqual([null])

  await clickButton(wrapper, 'Token')
  await wrapper.get('input[type="password"]').setValue('fixture-token')
  await clickButton(wrapper, 'Save token')
  await flushPromises()
  expect(authorizations()).toEqual([null, 'Bearer fixture-token'])
  if (!wrapper.find('input[type="password"]').exists()) await clickButton(wrapper, 'Token')
  await clickButton(wrapper, 'Clear token')
  await flushPromises()
  expect(authorizations()).toEqual([null, 'Bearer fixture-token', null])
  expect(location.search).toBe('?task=t2')
})
