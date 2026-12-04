# Contract: `web/src/router.ts`

## Exports

```ts
export type RouteName = 'runs' | 'run-detail' | 'decisions' | 'settings'

export interface ParsedRoute {
  name: RouteName
  runId?: string
  nodeAddr?: string
}

export function parsePath(pathname: string, search = ''): ParsedRoute
export function navigateTo(pathWithOptionalQuery: string): void
export function replaceRunNodeQuery(runId: string, nodeAddr?: string): void
export function buildRunNodeShareUrl(runId: string, nodeAddr?: string): string
export const currentRoute: ComputedRef<ParsedRoute>
```

## `parsePath(pathname, search = '')`

| Input | Output |
|---|---|
| `('/', '')` | `{ name: 'runs' }` |
| `('/runs', '')` | `{ name: 'runs' }` |
| `('/runs/run-1', '')` | `{ name: 'run-detail', runId: 'run-1' }` |
| `('/runs/run-1', '?node=worker.a')` | `{ name: 'run-detail', runId: 'run-1', nodeAddr: 'worker.a' }` |
| `('/runs/run-1', '?node=%20%20')` | `{ name: 'run-detail', runId: 'run-1' }` (blank node) |
| `('/runs/run-99', '?node=dynamic_worker.s%5B%2201%22%5D')` | `nodeAddr === 'dynamic_worker.s["01"]'` |
| `('/decisions', '')` | `{ name: 'decisions' }` |
| `('/settings', '')` | `{ name: 'settings' }` |

Invariants:

- Trailing slashes are stripped before matching (`/runs/` → `/runs`).
- `nodeAddr` is only produced for `run-detail`.
- `URLSearchParams.get` performs the only decode; `decodeURIComponent` is never re-applied to it.
- `search` defaults to `''` so legacy single-argument calls are unaffected.

## `navigateTo(pathWithOptionalQuery)`

- If `window` is undefined: only updates the reactive href.
- Otherwise: when `pathWithOptionalQuery !== window.location.pathname + window.location.search`,
  `window.history.pushState({}, '', pathWithOptionalQuery)`; a no-op target pushes nothing.
- In both cases `currentHref` becomes `pathWithOptionalQuery`.

## `replaceRunNodeQuery(runId, nodeAddr?)`

Target: `/runs/${encodeURIComponent(runId)}` plus `?node=${encodeURIComponent(trimmed)}` iff
`nodeAddr?.trim()` is non-empty.

- Calls `window.history.replaceState({}, '', target)` (history length unchanged).
- Updates `currentHref` for immediate reactivity.

## `buildRunNodeShareUrl(runId, nodeAddr?)`

- Same target construction.
- Returns `${window.location.origin}${target}` when `window` exists, else the relative target.
- A blank/whitespace address omits `?node=`.

## Reactivity

- `currentHref` is a realm singleton (`globalThis.__sofaRouterState__`) seeded from
  `window.location.pathname + window.location.search`.
- `currentRoute = computed(() => parseRunHref(currentHref.value))`, where `parseRunHref` splits on
  the first `?`.
- Exactly one `popstate` listener per realm; it copies `window.location.pathname + search` into
  `currentHref`.
