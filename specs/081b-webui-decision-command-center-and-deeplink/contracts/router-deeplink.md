# Contract — router decision deep link

## 1. `parsePath(pathname, search = '')`

| Input `pathname` | `search` | Result |
|---|---|---|
| `/` | `''` | `{ name: 'runs' }` |
| `/runs` | `''` | `{ name: 'runs' }` |
| `/runs/run-9` | `''` | `{ name: 'run-detail', runId: 'run-9' }` |
| `/runs/run-9` | `?node=worker.a` | `{ name: 'run-detail', runId: 'run-9', nodeAddr: 'worker.a' }` |
| `/runs/run-9` | `?node=` / `?node=%20%20` | `{ name: 'run-detail', runId: 'run-9' }` |
| `/decisions` | `''` | `{ name: 'decisions' }` |
| `/decisions` | `?node=worker.a` | `{ name: 'decisions' }` (legacy: query ignored) |
| `/decisions/` | `''` | `{ name: 'decisions' }` (blank id) |
| `/decisions/dec-1` | `''` | `{ name: 'decisions', decisionId: 'dec-1' }` |
| `/decisions/dec-1` | `?run=run-9&node=worker.s3_presigner` | `{ name: 'decisions', decisionId: 'dec-1', runId: 'run-9', nodeAddr: 'worker.s3_presigner' }` |
| `/decisions/dec-1` | `?run_id=run-9&node_addr=worker.a` | alias accepted → same fields |
| `/decisions/dec%2D1` | `?run=` | `{ name: 'decisions', decisionId: 'dec-1' }` (decode once, blank run omitted) |
| `/decisions/bad%` | `''` | `{ name: 'decisions', decisionId: 'bad%' }` (never throws) |
| `/workers` | `''` | `{ name: 'workers' }` |
| `/settings` | `''` | `{ name: 'settings' }` |
| `/unknown` | — | `{ name: 'runs' }` |

Rules:
- A trailing `/` is stripped before matching; `/` stays `/`.
- `decodeURIComponent` is applied **exactly once** to the `/decisions/` segment (mirrors the `/runs/`
  branch: `URLSearchParams.get` already decodes queries).
- `runId` is read from `?run=` then `?run_id=`; `nodeAddr` from `?node=` then `?node_addr=`. Values are
  trimmed and omitted when blank.
- The bare `/decisions` branch is evaluated **before** the `/decisions/` prefix branch, so legacy
  results are byte-identical.

## 2. Canonical href builder

```
/decisions                                   (no card id)
/decisions/{encodeURIComponent(card_id)}     (card id, no run/node)
/decisions/{card_id}?run={run_id}            (run only)
/decisions/{card_id}?run={run_id}&node={node} (run + node)
/decisions/{card_id}?node={node}             (node without run)
```

`cardId`/`runId`/`nodeAddr` are trimmed; blank card id yields `/decisions`; blank run/node segments are
omitted. The `node` query is percent-encoded with `encodeURIComponent`, so
`dynamic_worker.slice["a/b"]` becomes `dynamic_worker.slice%5B%22a%2Fb%22%5D` and
`parsePath(pathname, search).nodeAddr` recovers the exact string.

## 3. `replaceDecisionUrl(cardId?: string, runId?: string, nodeAddr?: string): void`

- Guards `typeof window !== 'undefined'`.
- Calls `window.history.replaceState({}, '', target)` (never grows history).
- Assigns `currentHref.value = target` so `currentRoute` recomputes synchronously.
- No args ⇒ `/decisions` (clears the deep link).

## 4. `buildDecisionShareUrl(cardId: string, runId: string, nodeAddr?: string): string`

- Uses the same private builder as `replaceDecisionUrl`.
- Returns `${window.location.origin}${target}` when a window exists, otherwise `target`.
- Round-trip: `parsePath(new URL(url).pathname, new URL(url).search)` yields
  `{ name: 'decisions', decisionId, runId, nodeAddr? }`.

## 5. Legacy guarantees

`navigateTo`, `replaceRunNodeQuery`, `buildRunNodeShareUrl`, `parsePath` for `/runs…`, the realm
singleton key `__sofaRouterState__`, and the `popstate` listener are unchanged.
