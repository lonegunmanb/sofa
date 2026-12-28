import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import { beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest'
import App from './App.vue'
import appSource from './App.vue?raw'
import styleSource from './style.css?raw'
import * as api from './api/client'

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

  it('shows navigation and updates the route placeholder', async () => {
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
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(Response.json({ code: 'UNAUTHORIZED', message: 'Sign in' }, { status: 401 })))
    const wrapper = mountApp()
    expect(wrapper.find('input[type="password"]').exists()).toBe(false)
    await expect(api.listRuns()).rejects.toBeInstanceOf(api.ApiError)
    await nextTick()
    expect(wrapper.get('input[type="password"]').attributes('autocomplete')).toBe('off')
    expect(wrapper.get('nav').isVisible()).toBe(true)
  })

  it('sets and clears the token using only sessionStorage', async () => {
    const wrapper = mountApp()
    const saveToStorage = vi.spyOn(Storage.prototype, 'setItem')
    const token = wrapper.findAll('button').find((button) => button.text().trim() === 'Token')
    expect(token).toBeDefined()
    await token!.trigger('click')
    await wrapper.get('input[type="password"]').setValue('fixture-token')
    const save = wrapper.findAll('button').find((button) => /^save(?: token)?$/i.test(button.text().trim()))
    expect(save).toBeDefined()
    await save!.trigger('click')
    expect(saveToStorage.mock.contexts).toContain(window.sessionStorage)
    expect(saveToStorage.mock.contexts).not.toContain(window.localStorage)
    expect(sessionStorage.getItem('nib_api_token')).toBe('fixture-token')
    expect(localStorage.getItem('nib_api_token')).toBeNull()
    expect(document.cookie).not.toContain('fixture-token')
    expect(location.href).not.toContain('fixture-token')
    if (!wrapper.find('input[type="password"]').exists()) await token!.trigger('click')
    const clear = wrapper.findAll('button').find((button) => /^clear(?: token)?$/i.test(button.text().trim()))
    expect(clear).toBeDefined()
    await clear!.trigger('click')
    expect(sessionStorage.getItem('nib_api_token')).toBeNull()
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
