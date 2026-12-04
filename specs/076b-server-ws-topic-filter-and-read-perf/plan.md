# Implementation Plan: 076b REST Read Pruning/Caching, WS `?topics=`, Static Asset Caching

**Blueprint**: `docs/stage6/076b-server-ws-topic-filter-and-read-perf.md`

**Depends on**: `specs/076a-actor-dag-topology-and-state-cache/` (landed)

## Technical Context

- **Backend**: Go (`github.com/lonegunmanb/sofa`), chi, `github.com/coder/websocket`,
  `golang.org/x/sync/errgroup` (already direct).
- **Touched packages**: `internal/server`, `internal/webui`.
- **New dependency**: none.
- **Test tiers**: Tier 1 only (no processes/network/Dapr sidecar). WebSocket end-to-end test uses
  `httptest` + `coder/websocket` loopback.
- **Out of scope**: `web/**`, `internal/actor/**`, `internal/blob/**`, `go.mod`/`go.sum`.

## Constitution Check

| Principle | Check |
|---|---|
| I. Spec-first delivery | `spec.md`, `plan.md`, `data-model.md`, `contracts/`, `quickstart.md`, `tasks.md` authored before production code. |
| II. Strict TDD | Every story lists RED tests first; each RED was executed and its failure reason recorded in `tasks.md`. |
| III. Pure core & real-dependency boundaries | Handler logic stays in `internal/server`/`internal/webui`; no new external coupling. The kernel-level `blob.Store` interface is consumed, not re-implemented. `golden` capabilities are untouched. |
| IV. Runtime enforcement | Sensitive `after_steps` masking is enforced server-side in the REST projection; no prompt trust. |
| V. Single-node/distributed parity | `Backend.ListDecisions` signature is shared by the Dapr adapter and the in-memory test backend; `daprBackend` forwards the same request the handler builds. |
| VI. Research-first & surgical sizing | Pre-verified findings in the blueprint were re-confirmed against the actual code (`blob.Store.Stat`, `run.ListDecisionsReq.Status`, existing `?tail_lines=`/trap merge); `exclude_widgets` deferred with a documented rationale. |

No architectural exceptions; `Complexity Tracking` records only the bounded FIFO cache.

## File List

| File | Change |
|---|---|
| `internal/server/handlers.go` | `Backend.ListDecisions` signature; `daprBackend` pass-through; pruned/`count_only` `handleListDecisions`; `handleGetRun` `AfterSteps` sanitization; `renderCtyValue` no round-trip. |
| `internal/server/session_runtime.go` | `sessionRuntimeDigest` bounded fingerprint cache; clone helpers; `readSessionRuntime` Stat-first. |
| `internal/server/ws_hub.go` | `defaultWSClientBuffer=512`; per-client topic set; delta-tolerant overflow; `?topics=` parsing. |
| `internal/server/server.go` | `Server.sessionRuntimeCache` field + lazy init (no public API change). |
| `internal/webui/handler.go` | asset-first dispatch; immutable `/assets/*`; ETag/304; gzip with per-file cache; `Vary`. |
| `internal/server/server_test.go` | RED/GREEN tests for stories 1–2. |
| `internal/server/ws_hub_test.go` (new, package `server`) | RED/GREEN tests for story 3. |
| `internal/server/session_runtime_test.go` | cache-bound unit test + `Stat` on the unreadable-store stub. |
| `internal/webui/handler_test.go` | RED/GREEN tests for story 4. |

## Design Decisions

1. **Decision listing pruning is in the handler, not the actor.** `RunActor.ListDecisions`
   (076a) already prunes per-node; the handler must stop calling it for terminal runs at all,
   because the badge request otherwise pays one `ListRuns` + N actor RPCs. Pruning keys off
   `run.RunSummary.Status`, and only when the caller is unscoped and asks for `PENDING`.
2. **`count_only` short-circuits the card slice.** The handler still needs the cards to count them;
   it must not allocate the aggregated output slice, and the response body is `{"count": n}`.
3. **Fingerprint cache, not TTL.** A blob that did not grow cannot have changed; `(SizeBytes,
   SHA256)` from `Stat` is authoritative and cheaper than a 16 MB `Get` + scanner. `Stat` errors
   other than `ErrNotFound` degrade to the legacy best-effort `Get`.
4. **Cache returns clones.** `runtimeDigest` contains a map and a usage pointer; returning the
   cached value directly would let a later handler mutate the cache. `clone()` deep-copies `roles`,
   each `usage` struct, and the map.
5. **Bounded FIFO, 512 entries.** Insertion order is tracked with a slice of keys; eviction removes
   the oldest key when full. A plain `map` + `[]string` is enough at this bound and avoids a
   dependency.
6. **Delta drop is a delivery concern.** The hub already collects slow clients under the read lock
   and cancels outside it; the delta rule only moves a streaming delta from `slow` to dropped.
7. **Gzip is decided per request but bytes are cached per filename.** `dist` is immutable for the
   process lifetime, so `sync.Map` keyed by clean path is safe; gzip and identity ETags differ by a
   `-gzip` suffix so a shared cache can never mix representations.

## Complexity Tracking

| Exception | Why | Mitigation |
|---|---|---|
| New bounded in-memory cache on `Server` | Avoid re-parsing ≤16 MB `.jsonl` per inspector open; no external cache service exists and adding one is out of scope. | Hard cap 512, FIFO eviction, fingerprint validation, cloned values, mutex never held across I/O. |
| gzip byte cache in `webui` | Compressing on every request wastes CPU on immutable assets. | Keyed by clean path only; `dist` is immutable; unbounded in practice by the number of built asset files. |
