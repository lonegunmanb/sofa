import { describe, it, expect, beforeEach, vi } from 'vitest'
import { nextTick } from 'vue'
import {
  parsePath,
  navigateTo,
  replaceRunNodeQuery,
  buildRunNodeShareUrl,
  replaceDecisionUrl,
  buildDecisionShareUrl,
  currentRoute
} from './router'

describe('router.ts — ?node= deep-link parsing', () => {
  beforeEach(() => {
    window.history.replaceState({}, '', '/')
    navigateTo('/')
  })

  it('parses a plain dotted node address for a run detail path', () => {
    expect(parsePath('/runs/run-99', '?node=module.webui.worker.dag_canvas_view')).toEqual({
      name: 'run-detail',
      runId: 'run-99',
      nodeAddr: 'module.webui.worker.dag_canvas_view'
    })
  })

  it('decodes a percent-encoded quoted dynamic-instance address exactly once', () => {
    const parsed = parsePath('/runs/run-99', '?node=dynamic_worker.s%5B%2201%22%5D')
    expect(parsed.name).toBe('run-detail')
    expect(parsed.runId).toBe('run-99')
    expect(parsed.nodeAddr).toBe('dynamic_worker.s["01"]')
  })

  it('keeps every legacy single-argument route unchanged', () => {
    expect(parsePath('/runs/run-1')).toEqual({ name: 'run-detail', runId: 'run-1' })
    expect(parsePath('/runs')).toEqual({ name: 'runs' })
    expect(parsePath('/decisions')).toEqual({ name: 'decisions' })
    expect(parsePath('/settings')).toEqual({ name: 'settings' })
    expect(parsePath('/')).toEqual({ name: 'runs' })
    expect(parsePath('/runs/run-1').nodeAddr).toBeUndefined()
  })

  it('ignores a blank or absent node query', () => {
    expect(parsePath('/runs/run-1', '?node=')).toEqual({ name: 'run-detail', runId: 'run-1' })
    expect(parsePath('/runs/run-1', '?node=%20%20')).toEqual({
      name: 'run-detail',
      runId: 'run-1'
    })
    expect(parsePath('/runs/run-1', '?other=1')).toEqual({ name: 'run-detail', runId: 'run-1' })
  })

  it('does not attach a node address to non run-detail routes', () => {
    expect(parsePath('/decisions', '?node=worker.a')).toEqual({ name: 'decisions' })
    expect(parsePath('/settings', '?node=worker.a')).toEqual({ name: 'settings' })
  })
})

describe('router.ts — in-app focus mutations', () => {
  beforeEach(() => {
    window.history.replaceState({}, '', '/')
    navigateTo('/')
  })

  it('replaceRunNodeQuery updates the address bar without growing history', () => {
    const historyBefore = window.history.length

    replaceRunNodeQuery('run-1', 'worker.a')

    expect(window.location.pathname).toBe('/runs/run-1')
    expect(window.location.search).toBe('?node=worker.a')
    expect(window.history.length).toBe(historyBefore)
    expect(currentRoute.value.name).toBe('run-detail')
    expect(currentRoute.value.runId).toBe('run-1')
    expect(currentRoute.value.nodeAddr).toBe('worker.a')
  })

  it('replaceRunNodeQuery percent-encodes bracketed instance addresses', () => {
    replaceRunNodeQuery('run-1', 'dynamic_worker.s["01"]')

    expect(window.location.search).toBe(
      `?node=${encodeURIComponent('dynamic_worker.s["01"]')}`
    )
    expect(currentRoute.value.nodeAddr).toBe('dynamic_worker.s["01"]')
  })

  it('replaceRunNodeQuery clears the node query when the address is blank', () => {
    replaceRunNodeQuery('run-1', 'worker.a')
    expect(window.location.search).toBe('?node=worker.a')

    replaceRunNodeQuery('run-1')
    expect(window.location.pathname).toBe('/runs/run-1')
    expect(window.location.search).toBe('')
    expect(currentRoute.value.nodeAddr).toBeUndefined()

    replaceRunNodeQuery('run-1', '   ')
    expect(window.location.search).toBe('')
    expect(currentRoute.value.nodeAddr).toBeUndefined()
  })

  it('resynchronizes currentRoute from a popstate event', async () => {
    window.history.pushState({}, '', '/runs/run-7?node=merge.gate')
    window.dispatchEvent(new PopStateEvent('popstate'))
    await nextTick()

    expect(currentRoute.value.name).toBe('run-detail')
    expect(currentRoute.value.runId).toBe('run-7')
    expect(currentRoute.value.nodeAddr).toBe('merge.gate')
  })

  it('navigateTo keeps the query and is idempotent for the current href', () => {
    navigateTo('/runs/run-3?node=worker.b')
    const historyAfterPush = window.history.length
    expect(currentRoute.value.nodeAddr).toBe('worker.b')

    navigateTo('/runs/run-3?node=worker.b')
    expect(window.history.length).toBe(historyAfterPush)
    expect(currentRoute.value.nodeAddr).toBe('worker.b')
  })
})

describe('router.ts — shareable deep link', () => {
  it('builds an absolute URL with an encoded node query', () => {
    const url = buildRunNodeShareUrl('run-1', 'worker.a')

    expect(url.startsWith(`${window.location.origin}/runs/run-1?node=`)).toBe(true)
    const parsed = new URL(url)
    expect(parsed.origin).toBe(window.location.origin)
    expect(parsed.pathname).toBe('/runs/run-1')
    expect(parsed.searchParams.get('node')).toBe('worker.a')
    expect(url).toBe(`${window.location.origin}/runs/run-1?node=worker.a`)
  })

  it('omits the query for a blank address', () => {
    expect(buildRunNodeShareUrl('run-1')).toBe(`${window.location.origin}/runs/run-1`)
    expect(buildRunNodeShareUrl('run-1', '   ')).toBe(`${window.location.origin}/runs/run-1`)
  })

  it('encodes run ids and bracketed addresses', () => {
    const url = buildRunNodeShareUrl('run 1', 'dynamic_worker.s["01"]')
    const parsed = new URL(url)
    expect(parsed.pathname).toBe('/runs/run%201')
    expect(parsed.searchParams.get('node')).toBe('dynamic_worker.s["01"]')
  })
})

describe('router.ts — initial address-bar deep link', () => {
  const clearRouterSingleton = () => {
    delete (globalThis as unknown as Record<string, unknown>).__sofaRouterState__
  }

  it('seeds currentRoute from a ?node= query already present at import time', async () => {
    vi.resetModules()
    clearRouterSingleton()
    window.history.replaceState({}, '', '/runs/run-3?node=worker.a')

    const fresh = await import('./router')

    expect(fresh.currentRoute.value).toEqual({
      name: 'run-detail',
      runId: 'run-3',
      nodeAddr: 'worker.a'
    })
  })

  it('seeds currentRoute without a nodeAddr when the address bar has no query', async () => {
    vi.resetModules()
    clearRouterSingleton()
    window.history.replaceState({}, '', '/runs/run-4')

    const fresh = await import('./router')

    expect(fresh.currentRoute.value).toEqual({ name: 'run-detail', runId: 'run-4' })
  })
})

describe('router.ts — workers route', () => {
  it('maps /workers (with or without a trailing slash) to the workers page', () => {
    expect(parsePath('/workers')).toEqual({ name: 'workers' })
    expect(parsePath('/workers/')).toEqual({ name: 'workers' })
  })

  it('does not attach run or node state to the workers page', () => {
    expect(parsePath('/workers', '?include_dead=true')).toEqual({ name: 'workers' })
    expect(parsePath('/workers', '?node=worker.a')).toEqual({ name: 'workers' })
  })
})

describe('router.ts — single decision deep link (/decisions/{card_id})', () => {
  it('parses the canonical card id with run and node queries', () => {
    expect(parsePath('/decisions/dec-1', '?run=run-9&node=worker.s3_presigner')).toEqual({
      name: 'decisions',
      decisionId: 'dec-1',
      runId: 'run-9',
      nodeAddr: 'worker.s3_presigner'
    })
  })

  it('accepts the run_id / node_addr aliases and prefers the canonical keys', () => {
    expect(parsePath('/decisions/dec-2', '?run_id=run-3&node_addr=worker.a')).toEqual({
      name: 'decisions',
      decisionId: 'dec-2',
      runId: 'run-3',
      nodeAddr: 'worker.a'
    })
    expect(parsePath('/decisions/dec-2', '?run=run-1&run_id=run-2&node=x&node_addr=y')).toEqual({
      name: 'decisions',
      decisionId: 'dec-2',
      runId: 'run-1',
      nodeAddr: 'x'
    })
  })

  it('decodes the card id exactly once and tolerates stray percent sequences', () => {
    expect(parsePath('/decisions/dec%2D1')).toEqual({ name: 'decisions', decisionId: 'dec-1' })
    expect(() => parsePath('/decisions/bad%')).not.toThrow()
    expect(parsePath('/decisions/bad%').decisionId).toBe('bad%')
  })

  it('degrades a blank card id and blank query aliases to the plain decisions route', () => {
    expect(parsePath('/decisions/')).toEqual({ name: 'decisions' })
    expect(parsePath('/decisions/dec-1', '?run=%20%20&node=')).toEqual({
      name: 'decisions',
      decisionId: 'dec-1'
    })
  })

  it('keeps every legacy route byte-identical, including bare /decisions', () => {
    expect(parsePath('/decisions')).toEqual({ name: 'decisions' })
    expect(parsePath('/decisions', '?run=run-1&node=worker.a')).toEqual({ name: 'decisions' })
    expect(parsePath('/runs/run-9', '?node=worker.a')).toEqual({
      name: 'run-detail',
      runId: 'run-9',
      nodeAddr: 'worker.a'
    })
    expect(parsePath('/workers')).toEqual({ name: 'workers' })
    expect(parsePath('/settings')).toEqual({ name: 'settings' })
    expect(parsePath('/')).toEqual({ name: 'runs' })
    expect(parsePath('/nope')).toEqual({ name: 'runs' })
  })
})

describe('router.ts — decision URL mutation + share link', () => {
  beforeEach(() => {
    window.history.replaceState({}, '', '/')
    navigateTo('/')
  })

  it('replaceDecisionUrl writes the canonical path without growing history', () => {
    const historyBefore = window.history.length

    replaceDecisionUrl('dec-1', 'run-9', 'worker.a')

    expect(window.location.pathname).toBe('/decisions/dec-1')
    expect(window.location.search).toBe('?run=run-9&node=worker.a')
    expect(window.history.length).toBe(historyBefore)
    expect(currentRoute.value).toEqual({
      name: 'decisions',
      decisionId: 'dec-1',
      runId: 'run-9',
      nodeAddr: 'worker.a'
    })
  })

  it('replaceDecisionUrl clears back to the bare decisions path', () => {
    replaceDecisionUrl('dec-1', 'run-9', 'worker.a')
    replaceDecisionUrl()

    expect(window.location.pathname).toBe('/decisions')
    expect(window.location.search).toBe('')
    expect(currentRoute.value).toEqual({ name: 'decisions' })
  })

  it('replaceDecisionUrl percent-encodes bracketed dynamic node addresses', () => {
    replaceDecisionUrl('dec-1', 'run-9', 'dynamic_worker.slice["a/b"]')

    expect(window.location.search).toBe(
      `?run=run-9&node=${encodeURIComponent('dynamic_worker.slice["a/b"]')}`
    )
    expect(currentRoute.value.nodeAddr).toBe('dynamic_worker.slice["a/b"]')
  })

  it('buildDecisionShareUrl builds an absolute, encoded and round-trippable URL', () => {
    const url = buildDecisionShareUrl('dec-1', 'run-9', 'dynamic_worker.slice["a/b"]')

    expect(url.startsWith(`${window.location.origin}/decisions/dec-1?`)).toBe(true)
    const parsedUrl = new URL(url)
    expect(parsedUrl.pathname).toBe('/decisions/dec-1')
    expect(parsedUrl.searchParams.get('run')).toBe('run-9')
    expect(parsePath(parsedUrl.pathname, parsedUrl.search)).toEqual({
      name: 'decisions',
      decisionId: 'dec-1',
      runId: 'run-9',
      nodeAddr: 'dynamic_worker.slice["a/b"]'
    })
  })

  it('buildDecisionShareUrl omits blank segments and never throws on percent-like input', () => {
    expect(buildDecisionShareUrl('dec-1', 'run-9')).toBe(
      `${window.location.origin}/decisions/dec-1?run=run-9`
    )
    expect(buildDecisionShareUrl('dec-1', '   ', '  ')).toBe(
      `${window.location.origin}/decisions/dec-1`
    )
    expect(buildDecisionShareUrl('', 'run-9', 'worker.a')).toBe(
      `${window.location.origin}/decisions`
    )

    const odd = buildDecisionShareUrl('dec-1', 'run-9', 'node%zz')
    const parsedUrl = new URL(odd)
    expect(() => parsePath(parsedUrl.pathname, parsedUrl.search)).not.toThrow()
    expect(parsePath(parsedUrl.pathname, parsedUrl.search).nodeAddr).toBe('node%zz')
  })
})
