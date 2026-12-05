import { computed, ref, type ComputedRef, type Ref } from 'vue'

export type RouteName = 'runs' | 'run-detail' | 'decisions' | 'workers' | 'settings'

export interface ParsedRoute {
  name: RouteName
  runId?: string
  nodeAddr?: string
}

export function parsePath(pathname: string, search = ''): ParsedRoute {
  const clean = pathname.replace(/\/+$/, '') || '/'
  if (clean === '/' || clean === '/runs') {
    return { name: 'runs' }
  }
  if (clean.startsWith('/runs/')) {
    const runId = decodeURIComponent(clean.slice('/runs/'.length))
    if (runId) {
      // URLSearchParams.get already percent-decodes; decoding again would corrupt bracketed
      // input such as dynamic_worker.s["01"] and throw on stray '%' sequences.
      const nodeAddr = new URLSearchParams(search).get('node')?.trim()
      if (nodeAddr) {
        return { name: 'run-detail', runId, nodeAddr }
      }
      return { name: 'run-detail', runId }
    }
    return { name: 'runs' }
  }
  if (clean === '/decisions') {
    return { name: 'decisions' }
  }
  if (clean === '/workers') {
    return { name: 'workers' }
  }
  if (clean === '/settings') {
    return { name: 'settings' }
  }
  return { name: 'runs' }
}

function parseRunHref(href: string): ParsedRoute {
  const queryAt = href.indexOf('?')
  if (queryAt < 0) {
    return parsePath(href, '')
  }
  return parsePath(href.slice(0, queryAt), href.slice(queryAt + 1))
}

interface RouterStore {
  href: Ref<string>
  bound: boolean
}

const ROUTER_STORE_KEY = '__sofaRouterState__'

/** Realm singleton so a re-import (HMR, `vi.resetModules`) neither resets the href nor re-binds popstate. */
function routerStore(): RouterStore {
  const host = globalThis as unknown as Record<string, RouterStore | undefined>
  const existing = host[ROUTER_STORE_KEY]
  if (existing) {
    return existing
  }
  const store: RouterStore = {
    href: ref(
      typeof window !== 'undefined' ? window.location.pathname + window.location.search : '/'
    ),
    bound: false
  }
  host[ROUTER_STORE_KEY] = store
  return store
}

const store = routerStore()
const currentHref = store.href

if (typeof window !== 'undefined' && !store.bound) {
  store.bound = true
  window.addEventListener('popstate', () => {
    currentHref.value = window.location.pathname + window.location.search
  })
}

export const currentRoute: ComputedRef<ParsedRoute> = computed(() => parseRunHref(currentHref.value))

export function navigateTo(pathWithOptionalQuery: string): void {
  if (typeof window !== 'undefined') {
    const existingHref = window.location.pathname + window.location.search
    if (existingHref !== pathWithOptionalQuery) {
      window.history.pushState({}, '', pathWithOptionalQuery)
    }
  }
  currentHref.value = pathWithOptionalQuery
}

function runNodeHref(runId: string, nodeAddr?: string): string {
  const base = `/runs/${encodeURIComponent(runId)}`
  const trimmed = nodeAddr?.trim() ?? ''
  return trimmed ? `${base}?node=${encodeURIComponent(trimmed)}` : base
}

export function replaceRunNodeQuery(runId: string, nodeAddr?: string): void {
  const target = runNodeHref(runId, nodeAddr)
  if (typeof window !== 'undefined') {
    window.history.replaceState({}, '', target)
  }
  currentHref.value = target
}

export function buildRunNodeShareUrl(runId: string, nodeAddr?: string): string {
  const target = runNodeHref(runId, nodeAddr)
  if (typeof window !== 'undefined') {
    return `${window.location.origin}${target}`
  }
  return target
}
