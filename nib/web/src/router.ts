import { shallowRef, type ShallowRef } from 'vue'

export type Route =
  | { name: 'runs' }
  | { name: 'run-detail'; runId: string; taskId?: string }
  | { name: 'catalog'; service?: string; executor?: string }
  | { name: 'workers' }

interface RouterState {
  currentRoute: ShallowRef<Route>
  sync: () => void
}

declare global {
  interface Window {
    __nibRouterState__?: RouterState
  }
}

function safeDecode(value: string): string {
  try {
    return decodeURIComponent(value)
  } catch {
    return value
  }
}

function queryValue(params: URLSearchParams, key: string): string | undefined {
  const value = params.get(key)
  return value === null || value === '' ? undefined : value
}

function pathSegments(pathname: string): string[] {
  return pathname.split('/').filter((segment) => segment !== '')
}

export function parsePath(pathname: string, search = ''): Route {
  const segments = pathSegments(pathname)
  const params = new URLSearchParams(search)
  if (segments.length === 0 || (segments.length === 1 && segments[0] === 'runs')) {
    return { name: 'runs' }
  }
  if (segments[0] === 'runs' && segments.length === 2) {
    const runId = safeDecode(segments[1])
    const taskId = queryValue(params, 'task')
    return taskId === undefined
      ? { name: 'run-detail', runId }
      : { name: 'run-detail', runId, taskId }
  }
  if (segments.length === 1 && segments[0] === 'catalog') {
    const service = queryValue(params, 'service')
    const executor = queryValue(params, 'executor')
    const route: { name: 'catalog'; service?: string; executor?: string } = { name: 'catalog' }
    if (service !== undefined) route.service = service
    if (executor !== undefined) route.executor = executor
    return route
  }
  if (segments.length === 1 && segments[0] === 'workers') {
    return { name: 'workers' }
  }
  return { name: 'runs' }
}

function withQuery(pathname: string, params: URLSearchParams): string {
  const query = params.toString()
  return query === '' ? pathname : `${pathname}?${query}`
}

export function buildPath(route: Route): string {
  switch (route.name) {
    case 'runs':
      return '/runs'
    case 'workers':
      return '/workers'
    case 'catalog': {
      const params = new URLSearchParams()
      if (route.service !== undefined && route.service !== '') params.set('service', route.service)
      if (route.executor !== undefined && route.executor !== '') params.set('executor', route.executor)
      return withQuery('/catalog', params)
    }
    case 'run-detail': {
      const params = new URLSearchParams()
      if (route.taskId !== undefined && route.taskId !== '') params.set('task', route.taskId)
      return withQuery(`/runs/${encodeURIComponent(route.runId)}`, params)
    }
  }
}

function parseLocation(): Route {
  return parsePath(window.location.pathname, window.location.search)
}

function routerState(): RouterState {
  const existing = window.__nibRouterState__
  if (existing !== undefined) return existing
  const routeRef = shallowRef<Route>(parseLocation())
  const state: RouterState = {
    currentRoute: routeRef,
    sync: () => {
      routeRef.value = parseLocation()
    },
  }
  window.__nibRouterState__ = state
  window.addEventListener('popstate', state.sync)
  return state
}

export const currentRoute = routerState().currentRoute

export function navigate(route: Route): void {
  const state = routerState()
  window.history.pushState(null, '', buildPath(route))
  state.sync()
}

export function replaceQuery(params: Record<string, string | undefined>): void {
  const state = routerState()
  const next = new URLSearchParams(window.location.search)
  for (const [key, value] of Object.entries(params)) {
    if (value === undefined || value === '') next.delete(key)
    else next.set(key, value)
  }
  const query = next.toString()
  const target = `${window.location.pathname}${query === '' ? '' : `?${query}`}${window.location.hash}`
  window.history.replaceState(null, '', target)
  state.sync()
}
