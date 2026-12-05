# Feature Specification: Server Async Relay Wiring, Generation-Fenced CachingBackend, and Ordered Shutdown

**Feature Branch**: `112-server-relay-wiring-and-run-state-cache`
**Created**: 2026-12-05
**Status**: Implemented
**Input**: Stage 7 blueprint `docs/stage7/112-server-relay-wiring-and-run-state-cache.md` and
`docs/stage7/actor-async-messaging-and-lock-free-reads-design.md`

## Problem Statement

Slices `106`–`111` moved actor-to-actor communication onto detached outbox/wake buses and moved
Git/after-step/trap-poll work onto a detached task dispatcher, but nothing in `internal/cli` or
`internal/server` actually constructs those components in production. Two consequences remain:

- Every `GET /api/v1/runs/{id}` still performs a synchronous `RunActor.GetRunState` RPC inside the
  Dapr turn lock (H5 read starvation). A dashboard polling during a streaming run serialises behind
  the actor's turn and can take seconds.
- A single REST read racing a `RerunNode` can cache the old `SUCCEEDED` projection for 30 seconds
  (cache-aside stale terminal backfill), and a PubSub delivery delay can produce a false `404` when
  a just-expanded node or artifact is requested.
- Shutdown currently stops the internal Dapr callback service and the public listener together, so
  in-flight Git/probe/outbox callbacks can be cut off mid-flight, and `/pubsub/*` would be reachable
  on the public listener if a UI handler is mounted.

## User Scenarios & Testing

### US1 — Fast, stale-free run reads (P1-5, P2-3)

An operator opens the dashboard while a run is streaming. `GET /api/v1/runs/{id}` and every
subsequent node view are answered from an in-process projection cache (a cache hit must stay well
under 5 ms) without entering the RunActor turn. A `RerunNode` or a `sofa.run.events` PubSub delivery
invalidates the projection immediately; a concurrent read that started before the write can never
write its stale terminal snapshot back into the cache. A just-expanded child node or a
freshly-published artifact is never reported as missing merely because the cache had not observed
the event yet.

**Acceptance**
1. Concurrent identical misses coalesce into exactly one inner `GetRunState` call and every caller
   receives an independent deep copy.
2. Cancelling one caller's context does not cancel the shared fetch for the other callers.
3. A terminal snapshot fetched before `InvalidateRun` is never stored after it; the next read sees
   the post-invalidation state.
4. `sofa.run.events` invalidates the affected run; `sofa-events` (high-frequency tool logs) never
   does.
5. `handleGetNode`, `handlePostBoardMessage` and the artifact preview-ticket path retry exactly once
   after `InvalidateRun` when the target is absent, yielding zero false `404`s.

### US2 — Ordered, lossless shutdown

On Ctrl-C the operator expects every in-flight callback to be durably recorded. The server closes the
public listener first, drains the embedded worker, joins the task and probe dispatchers while the
internal Dapr callback service is still alive, then stops the internal service and finally the
sidecar. Repeating the public stage is harmless.

**Acceptance**
1. `Server.StopPublic` is idempotent and does not touch the internal listener.
2. The five stages run in order with context-bounded drains and `errors.Join`ed errors.
3. A late `OnGitTaskResult` / `AckOutbox` / `ReportProbeResults` still lands before the internal
   service stops.

### US3 — Relay routes are internal-only

`/pubsub/sofa-actor-bus` and `/pubsub/sofa-actor-wake` are served strictly by the internal Dapr
callback listener. The public listener answers `404` for them even when a UI handler is configured,
so an untrusted browser can never inject or observe an outbox/wake envelope.

**Acceptance**
1. `PublicHandler()` returns `404` for both routes.
2. The internal service subscribes `protocol.TopicActorBus` → `/pubsub/sofa-actor-bus` and
   `protocol.TopicActorWake` → `/pubsub/sofa-actor-wake` only when `Config.RelayBus != nil`.

## Functional Requirements

- **FR-001** `CachingBackend` MUST implement all 21 `Backend` methods with compile-time assertions;
  only `GetRunState` is cached, the other methods delegate.
- **FR-002** `GetRunState` MUST use per-run monotonic generation fencing so a fetch that raced an
  invalidation cannot populate the cache.
- **FR-003** Concurrent cache misses for one run MUST coalesce through `singleflight` and MUST use a
  `context.WithoutCancel` fetch context bounded by `protocol.DefaultStepRPCTimeout`.
- **FR-004** Every returned and stored `GetRunStateResp` MUST be a deep clone; callers can never
  mutate cached state.
- **FR-005** Active runs MUST use a 2 s TTL, terminal (`SUCCEEDED|FAILED|DELETED`) runs a 30 s TTL,
  and the cache MUST be bounded to 512 entries with earliest-expiry eviction.
- **FR-006** `StartRun`, `PauseRun`, `ResumeRun`, `DeleteRun`, `RerunNode`, `EnqueueInterjection`,
  `SubmitDecision` and `DeleteRunScope` MUST invalidate the affected run, including on transport
  errors.
- **FR-007** `Server.HandlePubSubEvent` MUST invalidate the cache for `run.DefaultRunEventsTopic`
  before fanning the event out to WebSockets, and MUST NOT invalidate for `daemon.EventsTopic`.
- **FR-008** Node, board-message and artifact lookups MUST retry exactly once through
  `RunCacheInvalidator` when the first cached projection lacks the requested object.
- **FR-009** `Server.StopPublic(ctx)` MUST be idempotent, MUST close the hub and public HTTP server
  only, and MUST leave the internal Dapr service running.
- **FR-010** `isReservedPublicPrefix` MUST treat `/pubsub` as reserved so relay routes are `404` on
  the public listener.
- **FR-011** Both `sofa server --dev` and distributed `sofa server` MUST construct `RelayBus`,
  `TaskDispatcher`, `ProbeDispatcher` and the caching backend, and inject `RelayPublisher` into all
  five actor constructions plus `TaskDispatcher` into `RunActor` and `ProbeDispatcher` into
  `ProcessRegistryActor`.
- **FR-012** `daprProbeDispatcher` MUST return immediately from `dispatch` and perform pings off-turn;
  `drainableTaskDispatcher` MUST fence new dispatches after shutdown and join the inner dispatcher.
- **FR-013** Shutdown MUST follow the five stages: `StopPublic` → dev-only `wd.Stop` → dispatcher and
  relay drain → `Server.Stop` → sidecar teardown.
- **FR-014** The real-Dapr integration test MUST prove a `dynamic_worker` + `merge` run reaches
  `SUCCEEDED` while concurrent `/api/v1/runs/{id}` reads stay under 200 ms and cached reads stay
  under 5 ms median.

## Success Criteria

- **SC-001** `go test -race ./internal/server/ -run 'TestCachingBackend|TestServer_RunEventPubSub|TestServer_GetNodeAndArtifactRetry|TestServer_StopPublic|TestServer_PublicPubSub'`
  passes.
- **SC-002** The targeted integration test passes under a real `daprd` within a 10 minute timeout.
- **SC-003** `gofmt -l .` is empty, `go vet ./...` is clean and `go test ./... -count=1` is green.
- **SC-004** A run-level polling loop observes zero non-200 responses and zero reads slower than
  200 ms during merge.

## Non-Goals

- No changes to `web/`, actor packages (`relay`, `run`, `registry`, `node`, `merge`) or the `Backend`
  interface signature.
- No new public outbox-introspection API. The integration test observes quiescence through run
  success, dispatcher joins, captured relay errors and a quiet period.
- No dependency additions; `golang.org/x/sync/singleflight` is already vendored.
- No distributed-sidecar supervision changes beyond explicit `daprClient.Close()`.
