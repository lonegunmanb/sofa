# Feature Specification: Web UI Worker Taints Display, Filter and Inline Editor

Feature branch: `151-web-ui-workers-taints-display-filter-and-editor`
Blueprint: `docs/stage9/151-web-ui-workers-taints-display-filter-and-editor.md`
Depends on: `148` (`GET /api/v1/workers` projects `taints` and `last_rejections.tainted`;
`PUT` / `PATCH /api/v1/workers/{process_id}/taints` write endpoints)

## Summary

Slice 151 is a pure frontend slice: it exposes the worker taint model shipped by slice 148 in the
Vue 3 `WorkersView` console. Operators must be able to see at a glance which machines are cordoned,
whether a cordoned machine has already drained its running tasks, and to add, remove or clear taints
inline without leaving the fleet view.

No Go file is touched. The existing runtime pills (`.runtime-pill` /
`data-testid="runtime-pills"`) and the Track D `nested-virt-filter` / `.virt-pill` surfaces (when
that slice exists) stay untouched: taints use a private `.taint-pill` class and their own
`data-testid` markers.

## User Stories

### US1 — Read taints and drain readiness on each worker card (P1)

As an operator I can tell which machines are cordoned and whether they are safe to take offline.

- Every worker card renders a `data-testid="worker-taints"` region.
- No taints → soft `Untainted` hint plus a `+ Taint` button (`data-testid="open-add-taint"`).
- One or more taints → one amber `.taint-pill` per normalized token.
- A live tainted worker with shutdown-safe idle capacity (`resources.active_slots === 0` and
  `status !== 'DEAD'`) additionally renders a cyan/green
  `data-testid="worker-drained-badge"` whose text is `Drained`.
- A tainted worker with `resources.active_slots > 0` renders `Draining (N active)`.
- A `DEAD` worker renders its historical taints read-only: no `open-add-taint`, no
  `remove-taint-<token>` and no `clear-worker-taints`.

### US2 — Add, remove and clear taints inline (P1)

As an operator I can cordon, adjust and release a machine without leaving the console.

- A taint pill on a live worker carries a `×` button `data-testid="remove-taint-<token>"` that calls
  `patchWorkerTaints(processId, { remove: [token] })`.
- `+ Taint` expands an inline `data-testid="add-taint-input"`:
  - comma-separated entry, `Enter` submits, `Escape` cancels;
  - every trimmed token must match `^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`;
  - empty segments (e.g. `a,,b`) are rejected before any network call;
  - the accepted tokens are de-duplicated and lexicographically sorted, then submitted with
    `patchWorkerTaints(processId, { add: sortedTokens })`.
- When `taints.length >= 1` a `Clear Taints` button (`data-testid="clear-worker-taints"`) calls
  `putWorkerTaints(processId, [])`.
- Buttons for a card are disabled while its write is in flight; a failed write surfaces a readable
  error on that card.

### US3 — Never let an in-flight poll revert a fresh taint write (P1)

As an operator I must trust the card right after I submit: a background `load()` that started
before my write, and whose payload still carries the old taint set, must not roll the card back.

- After a successful `patchWorkerTaints` / `putWorkerTaints`, the response `taints` are written into
  the matching `fleet.workers` entry immediately (optimistic authoritative update).
- If `inFlight === true`, a `pendingReload` flag is raised instead of silently dropping the refresh;
  the running `load()` re-fetches once from its `finally` block.
- The eventual snapshot is rendered, and a stale in-flight payload can never win the race.

### US4 — Filter the fleet and read the tainted rejection funnel (P2)

As an operator I can isolate tainted, untainted or fully drained machines and see how many queued
tasks the scheduler blocked because of taints.

- A `data-testid="taint-filter"` select offers exactly four states:
  `''` → `All Taint States`, `'tainted'` → `Tainted Only`,
  `'untainted'` → `Untainted Only`, `'drained'` → `Drained (Tainted & Idle)`.
- `'drained'` matches only live workers with at least one taint and zero active slots.
- The keyword search also matches any taint token.
- The pending-claim funnel renders a seventh `Tainted` dimension badge per claim, and the funnel
  header summarizes the aggregate `Tainted` count across queued claims.

## Functional Requirements

- FR-1: `WorkerView.taints?: string[]` and `PlacementRejectionsView.tainted?: number` mirror the
  REST projection; absent fields degrade to `[]` / `0` without breaking older servers.
- FR-2: `patchWorkerTaints` issues `PATCH /api/v1/workers/{id}/taints` with `{ add?, remove? }`;
  `putWorkerTaints` issues `PUT /api/v1/workers/{id}/taints` with `{ taints }`; both return
  `WorkerTaintsResponse`.
- FR-3: taint tokens are normalized (dedupe + ascending) on the client before they are sent.
- FR-4: `.taint-pill` is used only by the taint region; `.runtime-pill` semantics are unchanged.
- FR-5: the filter, keyword haystack and funnel are pure projections of `fleet` — no extra fetch.
- FR-6: the taint editor never issues a request for an invalid token list.

## Out of Scope

- Any Go backend change (REST/MCP/CLI/actor work belongs to slices `143`–`150`).
- Stage 7 Track A (`082`–`093`) IM gateway types and any `MCPEventJournalActor` /
  `ConfigActor` / `wontonsched` change.
- Re-implementing golden HCL planning/decoding behavior.
