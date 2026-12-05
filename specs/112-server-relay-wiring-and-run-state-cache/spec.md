# Feature Specification: Server Async Relay Wiring, Generation-Fenced `CachingBackend`, and Ordered Shutdown

**Feature Branch**: `112-server-relay-wiring-and-run-state-cache`
**Slice**: Stage 7 Track B Batch 20
**Status**: Implemented
**Input**: `docs/stage7/112-server-relay-wiring-and-run-state-cache.md`

## Summary

Slice 111 removed the blocking Git I/O and raw Actor-mutating goroutines from `RunActor` by
moving work onto `RelayBus`, `TaskDispatcher`, and `ProbeDispatcher`. Those interfaces exist but
are **not wired in production**, and every REST handler still reads `GET /api/v1/runs/{id}`
straight through `daprBackend.GetRunState`, so a dashboard poll from N tabs becomes N Actor
turns on the same `RunActor`. This slice closes both gaps:

1. A 21-method, generation-fenced, singleflight-coalescing `CachingBackend` that serves fast
   reads while never resurrecting stale terminal state after an invalidation.
2. Full production wiring of `RelayBus`, `TaskDispatcher`, and a new `ProbeDispatcher` in both
   `sofa server --dev` and distributed server modes.
3. A 5-stage, lossless graceful shutdown anchored by the new idempotent `Server.StopPublic(ctx)`.
4. Public-port isolation: `/pubsub/*` is never reachable on the operator-facing port.
5. A real-Dapr integration test proving async actor-bus streaming, merge convergence, fast
   concurrent REST reads, and clean shutdown.

## User Scenarios & Testing

### User Story 1 — Fast, stale-free run reads (P1)

As a dashboard operator, I poll `GET /api/v1/runs/{id}` from several browser tabs while a run is
executing. Every response must be fast (sub-200 ms, cached sub-5 ms) and must never show a stale
snapshot left over from before a state transition.

**Why this priority**: without it, the Stage 7 non-blocking actor work is invisible to users and
polling remains the dominant Actor load.

**Independent test**: `TestCachingBackend_GenerationGuardPreventsStaleTerminalPopulateAfterInvalidate`,
`TestCachingBackend_SingleflightIsolatesCallerCancellation`,
`TestCachingBackend_SingleflightCoalescesConcurrentMisses`,
`TestCachingBackend_WriteMethodsInvalidateRun`,
`TestCachingBackend_TTLAwareEvictionAndCloneIsolation`,
`TestServer_RunEventPubSubInvalidatesCacheButDaemonEventsDoNot`,
`TestServer_GetNodeAndArtifactRetryOnStaleCacheMiss`.

**Acceptance scenarios**

1. Given a cached `SUCCEEDED` snapshot, when `RerunNode` invalidates the run while the old fetch is
   still in flight, then the stale fetch must not populate the cache, and the next read must
   observe `RUNNING` from the backend.
2. Given N concurrent cold reads for the same run, when the backend is called, then the backend is
   called exactly once and every caller receives an independent deep copy.
3. Given one of two concurrent singleflight callers cancels its HTTP request, then the surviving
   caller still receives the shared successful result.
4. Given a cached run state, when a `sofa-run-events` PubSub event for that run arrives, then the
   next read refetches; when only a `sofa-events` (daemon tool log) event arrives, the cache is
   retained.
5. Given a cached snapshot that predates a newly expanded child node or artifact, when the node or
   artifact preview route is requested, then the server retries once after invalidation instead of
   returning a false `404`.

### User Story 2 — Ordered, lossless shutdown (P1)

As an operator sending `SIGINT` to `sofa server`, I expect in-flight async work (git tasks, probe
rounds, relay events, public requests) to drain before the Actor/Dapr runtime disappears, and I
expect the process to exit without panics or `context canceled` noise.

**Independent test**: `TestServer_StopPublicIsIdempotentAndKeepsInternalCallbacksAlive` plus the
real-Dapr integration test's teardown assertions.

**Acceptance scenarios**

1. Given a started server, when `StopPublic(ctx)` is called twice, then both calls return `nil`,
   the public port refuses new connections, and the internal Dapr callback port still accepts
   connections.
2. Given `StopPublic` already ran, when `Stop(ctx)` runs, then it succeeds and does not
   double-close the public HTTP server.
3. Given a run in flight, when the signal arrives, then the 5 stages execute in order
   (public → dev workspace → dispatchers/relay → internal Actor host → Dapr runtime) and all
   stage errors are joined into one returned error.

### User Story 3 — Internal-only relay routes (P1)

As a security reviewer, I require that the Dapr PubSub ingress used for relay outbox/wake traffic
is only reachable on the internal callback port, never on the operator-facing public port.

**Independent test**: `TestServer_PublicPubSubRoutesReturn404`.

**Acceptance scenarios**

1. Given a running server with a `RelayBus` configured, then `/pubsub/sofa-actor-bus` and
   `/pubsub/sofa-actor-wake` are subscribed on the internal Dapr service only.
2. Given any public request to `/pubsub/...`, then the public router answers `404`.
3. Given a relay outbox or wake event on the internal port, then it is dispatched to
   `RelaySubscriber.HandleOutboxEvent` / `HandleWakeEvent` respectively.

### Edge Cases

- Empty/whitespace `runID`: `GetRunState` must bypass the cache entirely (no key collisions).
- `nil` response or error from the backend: never cached.
- Cache at `MaxEntries`: evict the entry with the earliest `expiresAt` before inserting.
- Backend that does not implement `RunCacheInvalidator`: invalidation becomes a no-op; retry-on-miss
  performs exactly one refetch attempt with no second miss.
- Cancelled HTTP request whose `DoChan` closure already completed: the value is still stored, and
  the cancelled caller simply returns its context error.
- Shutdown before any start: `StopPublic` on a never-started server must be a no-op, `Stop` too.
- Relay event for an unknown `run_id`, or a malformed payload: ignored, never fatal.

## Requirements

### Functional Requirements

- **FR-001**: `internal/server` MUST expose a `CachingBackend` implementing all 21 `Backend`
  methods, with compile-time assertions for `Backend` and `RunCacheInvalidator`.
- **FR-002**: `CachingBackend.GetRunState` MUST cache only successful, non-nil responses.
- **FR-003**: Cached entries MUST carry a generation taken at fetch start; a store is skipped when
  the generation changed (invalidation happened during the fetch).
- **FR-004**: `InvalidateRun` MUST bump the generation, delete the entry, and `Forget` the
  singleflight key.
- **FR-005**: Concurrent misses for the same run MUST coalesce into one backend call via
  `singleflight.DoChan`; a caller cancelling its own context MUST NOT abort the shared fetch.
- **FR-006**: Every returned snapshot MUST be a deep copy; caller mutation must never be visible to
  later readers or to the cache.
- **FR-007**: TTL MUST be `ActiveTTL` (default 2 s) for active runs and `TerminalTTL` (default 30 s)
  for `SUCCEEDED` / `FAILED` / `DELETED`; `MaxEntries` (default 512) MUST bound the map by evicting
  the earliest expiry.
- **FR-008**: All eight write methods (`StartRun`, `PauseRun`, `ResumeRun`, `DeleteRun`,
  `RerunNode`, `EnqueueInterjection`, `SubmitDecision`, `DeleteRunScope`) MUST invalidate the
  affected run even when the underlying call errors.
- **FR-009**: `Server.HandlePubSubEvent` MUST invalidate the cache for `run.DefaultRunEventsTopic`
  payloads carrying `run_id`, and MUST NOT invalidate for `daemon.EventsTopic`.
- **FR-010**: `handleGetNode`, `handlePostBoardMessage`, and `findArtifactInRun` MUST retry exactly
  once after a cache-miss-shaped `404`/absence, using `InvalidateRun` + a single refetch.
- **FR-011**: `Server.StopPublic(ctx)` MUST be idempotent, close only public state, and leave
  `internalSvc` / internal callbacks alive.
- **FR-012**: `/pubsub` MUST be a reserved public prefix returning `404`.
- **FR-013**: When `Config.RelayBus` is set, the internal Dapr service MUST subscribe
  `sofa.actor.bus` → `/pubsub/sofa-actor-bus` and `sofa.actor.wake` → `/pubsub/sofa-actor-wake`.
- **FR-014**: Both server modes MUST construct and inject `RelayPublisher` into the registry, node,
  merge, run, and operator actor options; inject `TaskDispatcher` into run options; inject
  `ProbeDispatcher` into registry options.
- **FR-015**: Both server modes MUST serve REST reads through
  `NewCachingBackend(NewDaprBackend(provider), StateCacheOptions{})`.
- **FR-016**: The `ProbeDispatcher` adapter MUST return promptly (detached goroutine), fence new
  dispatches after shutdown, and report a single `ReportProbeResults` Actor call.
- **FR-017**: Shutdown MUST run the 5 documented stages in order, bound by a 30 s context, and
  return `errors.Join` of all stage errors.
- **FR-018**: Relay envelopes MUST never be delivered on the publisher's Actor turn. When
  `pubsub.in-memory` delivers synchronously, the server MUST hand each `TopicActorBus` /
  `TopicActorWake` envelope to a serial delivery worker (FIFO), return to the sidecar immediately,
  fall back to inline delivery only when the bounded queue is full (never drop), and drain the
  worker before the internal Dapr app stops.

### Non-Goals

- No new Actor RPCs, no changes to `internal/actor/**` packages.
- No public outbox-introspection endpoint; the integration test uses observable equivalents.
- No cache coherency protocol across multiple server replicas (the cache is per-process).
- No `web/` changes, no new frontend behaviour.
- No change to the HCL contract, `golden` integration, or `sandbox`/`harness` semantics.
- No production behaviour change for `daemon.Options.MergeReporter`, the `dynamic_worker`
  `api_key_ref` gap (`internal/actor/config/plan_refs.go`), or `itSandboxEngine`; those are
  integration-harness defects fixed inside the test file (R-15, R-18, R-20).
- Emulating `DAPR_GRPC_PORT` / `DAPR_API_TOKEN` is a **test-harness fidelity** concern only: a
  `daprd`-hosted app always receives them from the sidecar (R-17).

## Success Criteria

- **SC-001**: `go test ./... -count=1` passes, including the 9 new unit tests in
  `internal/server/state_cache_test.go`.
- **SC-002**: `go test -race ./internal/server/ -run 'TestCachingBackend|TestServer_RunEventPubSub|TestServer_GetNodeAndArtifactRetry|TestServer_StopPublic|TestServer_PublicPubSub' -count=1`
  passes with no data races.
- **SC-003**: `go test -tags integration ./internal/server/ -run TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads -count=1 -timeout 10m`
  passes against a real `daprd`: the run reaches `SUCCEEDED`, concurrent `/api/v1/runs/{id}` reads
  each complete under 200 ms, the median cached read is under 5 ms, the inner backend call count
  plateaus (proving cache hits), and shutdown returns `nil`.
- **SC-004**: For any run in a live process, `GET /pubsub/sofa-actor-bus` on the public port
  returns `404`.
- **SC-005**: A cancelled dashboard request never cancels another caller's shared fetch and never
  leaves a poisoned cache entry.
- **SC-006**: `gofmt -l .` prints nothing and `go vet ./...` is clean.
- **SC-007**: With `pubsub.in-memory`, no relay publish blocks a publisher's Actor turn
  (`DefaultRelayPublishTimeout` never fires) and no wake envelope is dropped.
