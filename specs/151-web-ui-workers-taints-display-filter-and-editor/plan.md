# Implementation Plan — Slice 151: Web UI Worker Taints Display, Filter and Inline Editor

Blueprint: `docs/stage9/151-web-ui-workers-taints-display-filter-and-editor.md`
Scope: exactly four frontend files under `web/`; no Go changes.

## 1. File map

| Action | Path | Change |
| :---: | :--- | :--- |
| Modify | `web/src/api/types.ts` | `WorkerView.taints?: string[]`, `PlacementRejectionsView.tainted?: number`, `WorkerTaintsResponse` |
| Modify | `web/src/api/client.ts` | `patchWorkerTaints(processId, { add?, remove? })`, `putWorkerTaints(processId, taints)` |
| Modify | `web/src/views/WorkersView.vue` | `.taint-pill` / `Drained` / `Draining` region, inline add / remove / clear editor, `taint-filter`, keyword taint matching, funnel `Tainted` summary + per-claim badge, `pendingReload` |
| Modify | `web/src/views/WorkersView.spec.ts` | Four new Vitest suites (rendering, inline CRUD, in-flight race, filter + funnel) |

## 2. Data contract

```ts
interface WorkerTaintsResponse {
  process_id: string
  status: WorkerStatus
  taints: string[]
  previous_taints: string[]
  active_slots: number
  max_concurrency: number
  drained: boolean
}
```

`patchWorkerTaints` → `PATCH /api/v1/workers/{id}/taints` with `{ add?, remove? }`.
`putWorkerTaints` → `PUT /api/v1/workers/{id}/taints` with `{ taints }`.
Both rely on `apiJSON`, which already injects the bearer token and `Content-Type: application/json`.

## 3. Component state

- `taintFilter = ref('')` — one of `'' | 'tainted' | 'untainted' | 'drained'`.
- `addingTaintFor = ref('')` — process id whose inline editor is open (single editor at a time).
- `addTaintInput = ref('')`, `addTaintError = ref('')` — draft value and local format error.
- `taintActionInFlight = ref<Record<string, boolean>>({})` — per-card write lock (disables buttons).
- `taintActionErrors = ref<Record<string, string>>({})` — per-card readable failure message.
- `pendingReload` — module-scoped boolean consumed by `load()`'s `finally` block.

## 4. Race-free reload protocol

1. `load()` keeps its `if (inFlight) return` guard.
2. `requestReload()`: if `inFlight`, set `pendingReload = true`; else call `load()`.
3. After a successful write: overwrite the matching `fleet.workers[*].taints` from
   `resp.taints`, then call `requestReload()`.
4. `load()`'s `finally` block: after clearing `inFlight`, if `pendingReload` is set, clear it and
   call `load()` once more.
5. Therefore a poll payload produced before the write is immediately superseded by a fresh GET and
   can never leave stale taints on screen.

## 5. Taint token parsing

```
split(',') → every raw part trimmed must be non-empty (empty segment = error)
          → every token must match /^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$/
          → new Set(tokens) → Array.from(...).sort()
```
Invalid input leaves the editor open, sets `addTaintError`, and performs **no** fetch.

## 6. Visibility predicates

- `isDead(worker)` → `worker.status === 'DEAD'`.
- `isDrained(worker)` → `!isDead && active_slots === 0 && taints.length > 0`.
- `isDraining(worker)` → `!isDead && active_slots > 0 && taints.length > 0`.
- Filter `'tainted'` → `taints.length > 0`; `'untainted'` → `taints.length === 0`;
  `'drained'` → `isDrained`.
- Keyword haystack gains every taint token.

## 7. TDD sequence

1. **Red** — add the four suites to `WorkersView.spec.ts` and observe them fail
   (`npm --prefix web test -- --run src/views/WorkersView.spec.ts`).
2. **Green** — add types and client methods, then wire `WorkersView.vue` until the suites pass.
3. **Refactor** — extract `workerTaints`, `parseTaintTokens`, `mutateTaints`, `requestReload`;
   keep the render helpers side-effect free.
4. **Verify** — `npm --prefix web test -- --run`, `npm --prefix web run typecheck`,
   `npm --prefix web run build`, plus `gofmt`/`go vet ./...`/`go test ./... -count=1` to prove the
   Go tree is untouched and still green.

## 8. Guardrails

- No `.go` file edited.
- No `.runtime-pill` / `data-testid="runtime-pills"` change; taints use `.taint-pill`.
- No `nested-virt-filter` / `.virt-pill` removal (Track D `142` is independent and absent from this
  branch; nothing to collide with).
- No `ConfigActor`, `MCPEventJournalActor`, `internal/third_party/wontonsched` or Stage 7 Track A
  (`082`–`093`) involvement.
