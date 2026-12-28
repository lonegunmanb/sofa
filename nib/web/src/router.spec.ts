import { beforeEach, describe, expect, it, vi } from 'vitest'
import { buildPath, currentRoute, navigate, parsePath, replaceQuery } from './router'
import type { Route } from './router'

beforeEach(() => {
  history.replaceState(null, '', '/')
  window.dispatchEvent(new PopStateEvent('popstate'))
})

describe('History router', () => {
  it.skip.each<[string, string, Route]>([
    ['/', '', { name: 'runs' }],
    ['/runs', '', { name: 'runs' }],
    ['/runs/r%2F%E9%9B%AA%2520', '?task=t%2F%2520%2B', { name: 'run-detail', runId: 'r/雪%20', taskId: 't/%20+' }],
    ['/runs/r1', '', { name: 'run-detail', runId: 'r1' }],
    ['/catalog', '?service=image%20build&executor=swift%2Bgpu', {
      name: 'catalog', service: 'image build', executor: 'swift+gpu',
    }],
    ['/catalog', '', { name: 'catalog' }],
    ['/workers', '', { name: 'workers' }],
    ['/not-a-route', '?task=ignored', { name: 'runs' }],
  ])('parses %s %s without double decoding', (path, search, route) => {
    expect(parsePath(path, search)).toEqual(route)
  })

  it.skip('builds an encoded path for each route', () => {
    expect(buildPath({ name: 'runs' })).toBe('/runs')
    expect(buildPath({ name: 'workers' })).toBe('/workers')
    expect(buildPath({ name: 'run-detail', runId: 'r/雪%20' })).toBe('/runs/r%2F%E9%9B%AA%2520')
    const detail = new URL(buildPath({ name: 'run-detail', runId: 'r/雪%20', taskId: 't/%20+' }), location.origin)
    expect(detail.pathname).toBe('/runs/r%2F%E9%9B%AA%2520')
    expect(detail.searchParams.get('task')).toBe('t/%20+')
    const catalog = new URL(buildPath({ name: 'catalog', service: 'svc&one', executor: 'e=雪' }), location.origin)
    expect(catalog.pathname).toBe('/catalog')
    expect(Object.fromEntries(catalog.searchParams)).toEqual({ service: 'svc&one', executor: 'e=雪' })
  })

  it.skip('replaces query values in the same history entry and refreshes currentRoute', () => {
    navigate({ name: 'run-detail', runId: 'r/1', taskId: 'before' })
    const entryCount = history.length
    replaceQuery({ task: 't/%20+' })
    expect(location.pathname).toBe('/runs/r%2F1')
    expect(new URLSearchParams(location.search).get('task')).toBe('t/%20+')
    expect(currentRoute.value).toEqual({ name: 'run-detail', runId: 'r/1', taskId: 't/%20+' })
    replaceQuery({ task: undefined })
    expect(new URLSearchParams(location.search).has('task')).toBe(false)
    expect(currentRoute.value).toEqual({ name: 'run-detail', runId: 'r/1' })
    expect(history.length).toBe(entryCount)
  })

  it.skip('shares route state across reloads and observes popstate without duplicate listeners', async () => {
    const add = vi.spyOn(window, 'addEventListener')
    vi.resetModules()
    const reloaded = await import('./router')
    history.replaceState(null, '', '/workers')
    window.dispatchEvent(new PopStateEvent('popstate'))
    expect(reloaded.currentRoute).toBe(currentRoute)
    expect(currentRoute.value).toEqual({ name: 'workers' })
    expect(add.mock.calls.filter(([name]) => name === 'popstate')).toHaveLength(0)
  })
})
