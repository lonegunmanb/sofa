# Tasks: 112 Server Relay Wiring and Run State Cache

Legend: `[ ]` pending, `[x]` complete with evidence. Every story lists RED tests before GREEN
implementation.

## Story 1 — Fast, stale-free run reads

### RED

- [x] T1.1 Write `internal/server/state_cache_test.go` (package `server_test`) with a local fake
      backend embedding `server.Backend`, a fake clock helper and compile-only stubs.
- [x] T1.2 Add `TestCachingBackend_GenerationGuardPreventsStaleTerminalPopulateAfterInvalidate`.
- [x] T1.3 Add `TestCachingBackend_SingleflightIsolatesCallerCancellation`.
- [x] T1.4 Add `TestCachingBackend_SingleflightCoalescesConcurrentMisses`.
- [x] T1.5 Add `TestCachingBackend_WriteMethodsInvalidateRun`.
- [x] T1.6 Add `TestCachingBackend_TTLAwareEvictionAndCloneIsolation`.
- [x] T1.7 Run `go test ./internal/server/ -run TestCachingBackend -count=1` and confirm RED.

### GREEN

- [x] T1.8 Implement `StateCacheOptions`, `RunCacheInvalidator`, `CachingBackend` and
      `NewCachingBackend` in `internal/server/state_cache.go`.
- [x] T1.9 Implement `GetRunState` with generation fencing, `singleflight.DoChan`,
      `context.WithoutCancel` + `protocol.DefaultStepRPCTimeout`, TTL selection, earliest-expiry
      eviction and deep cloning.
- [x] T1.10 Implement `InvalidateRun` and the 20 delegating methods; add compile-time assertions.
- [x] T1.11 Invalidate on the 8 write methods with `defer c.InvalidateRun(...)`; `StartRun`
       invalidates both request and response run IDs.
- [x] T1.12 Re-run the unit tests until GREEN, then `go test -race` for the same selection.

## Story 2 — Event-driven invalidation and miss-through retry

### RED

- [x] T2.1 Add `TestServer_RunEventPubSubInvalidatesCacheButDaemonEventsDoNot`.
- [x] T2.2 Add `TestServer_GetNodeAndArtifactRetryOnStaleCacheMiss`.
- [x] T2.3 Run both and confirm RED.

### GREEN

- [x] T2.4 Add `Server.invalidateRunCache`.
- [x] T2.5 Centralise invalidation in `Server.HandlePubSubEvent` for
      `run.DefaultRunEventsTopic`, never for `daemon.EventsTopic`.
- [x] T2.6 Route both `registerPubSubHandlers` subscriptions through `s.HandlePubSubEvent`.
- [x] T2.7 Add `getRunStateWithRetryOnMiss` and `findArtifactInState`; apply the retry to
      `handleGetNode`, `handlePostBoardMessage` and `findArtifactInRun`.
- [x] T2.8 Re-run the tests until GREEN.

## Story 3 — `StopPublic`, reserved `/pubsub`, relay subscriptions

### RED

- [x] T3.1 Add `TestServer_StopPublicIsIdempotentAndKeepsInternalCallbacksAlive`.
- [x] T3.2 Add `TestServer_PublicPubSubRoutesReturn404`.
- [x] T3.3 Run both and confirm RED.

### GREEN

- [x] T3.4 Implement idempotent `Server.StopPublic(ctx)` that never touches the internal service.
- [x] T3.5 Add `/pubsub` to `isReservedPublicPrefix`.
- [x] T3.6 Add `RelaySubscriber`, `Config.RelayBus`, and relay topic subscriptions on the internal
       service only.
- [x] T3.7 Re-run the unit tests until GREEN, including after-`StopPublic` `Stop`.

## Story 4 — CLI production wiring and five-stage shutdown

### Compile gate

The slice's writable surface does not include a new `internal/cli` test file, so the CLI adapters are
verified through `go build ./...` and the real-Dapr integration test (Story 5), which constructs and
drains them.

- [x] T4.1 Confirm `go build ./...` fails for the missing adapters/wiring before implementation.

### GREEN

- [x] T4.4 Implement `daprActorInvoker` and `daprRunCallbackInvoker`.
- [x] T4.5 Implement `daprProbeDispatcher` with prompt dispatch, detached bounded batch and
       `Shutdown(ctx)`.
- [x] T4.6 Implement `drainableTaskDispatcher` and `controlPlaneWiring`.
- [x] T4.7 Extend `registerControlPlaneActors` to accept the wiring and shared `git.Adapter` and
       inject `RelayPublisher`, `TaskDispatcher`, `ProbeDispatcher`.
- [x] T4.8 Build `relayBus`, dispatchers and caching backend before `server.New` in both modes;
       set `Config.RelayBus`.
- [x] T4.9 Implement the five-stage shutdown with a 30 s budget, `errors.Join`, pre-set cleanup flags
       and a single Dapr client close.
- [x] T4.10 Re-run `go build ./...` and `go vet ./internal/cli/` until clean.

## Story 5 — Real-Dapr integration proof

### RED

- [x] T5.1 Add `TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads` with the
      `dynamic_worker` ×2 + `merge` fixture and the counting caching backend.
- [x] T5.2 Run the integration test and observe it fail before the wiring exists (or, once wired, any
      latency/assertion failure).

### GREEN

- [x] T5.3 Wire the real relay bus, actor invoker, task dispatcher, probe dispatcher, relay
       subscriptions and caching backend inside the harness.
- [x] T5.4 Assert `SUCCEEDED`, zero failed/hung concurrent polls, `< 5ms` median cached read,
       `< 200ms` median and p95 of cache-served polls (singleflight joiners inherit the miss they
       coalesced onto, see `research.md` §9), bounded dispatcher joins, idempotent `StopPublic`,
       clean `Stop`, and no new relay settle/publish/wake errors after the drain.
- [x] T5.5 Re-run with `-timeout 10m` until GREEN.

## Verification

- [x] T6.1 `gofmt -l .` prints nothing.
- [x] T6.2 `go vet ./...` clean.
- [x] T6.3 `go build ./...` clean.
- [x] T6.4 `go test ./... -count=1` green.
- [x] T6.5 `go test -race ./internal/server/ -run 'TestCachingBackend|TestServer_RunEventPubSub|TestServer_GetNodeAndArtifactRetry|TestServer_StopPublic|TestServer_PublicPubSub' -count=1` green.
- [x] T6.6 `go test -tags integration ./internal/server/ -run TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads -count=1 -timeout 10m` green.
- [x] T6.7 `go run ./scripts/check-go-quality.go` green.
- [x] T6.8 Remove temporary files and debug logging.

## Evidence

| # | Command | Result |
|---|---------|--------|
| 1 | `go test ./internal/server/ -run TestCachingBackend -count=1` (RED, stub `CachingBackend`) | failed: 9 tests, all `not implemented` |
| 2 | `go test ./internal/server/ -run TestCachingBackend -count=1` (GREEN) | `ok github.com/lonegunmanb/sofa/internal/server 1.5s` (9/9 tests) |
| 3 | `go test ./internal/server/ -run 'TestServer_RunEventPubSub\|TestServer_GetNodeAndArtifactRetry\|TestServer_StopPublic\|TestServer_PublicPubSub' -count=1` | RED: missing `HandlePubSubEvent`/`StopPublic`/`/pubsub` guard. GREEN: `ok` |
| 4 | `go test -race ./internal/server/ -run 'TestCachingBackend\|TestServer_RunEventPubSub\|TestServer_GetNodeAndArtifactRetry\|TestServer_StopPublic\|TestServer_PublicPubSub' -count=1` | `ok github.com/lonegunmanb/sofa/internal/server 1.166s` |
| 5 | `go build ./...` (pre-wiring RED) | failed: `registerControlPlaneActors` signature / missing `controlPlaneWiring` |
| 6 | `gofmt -l .` | no output |
| 7 | `go vet ./...` | no output |
| 8 | `go build ./...` | `ok` |
| 9 | `go test ./... -count=1` | all packages `ok` (only `pkg/harnessplugin/v1` has no test files) |
| 10 | `go test -tags integration ./internal/server/ -run TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads -count=1 -timeout 10m` | `PASS` in `57.97s`; log: `during-run reads: 1189 cache-served, 35 backend miss`, `cache-served reads: median 856µs p95 1.5ms`, `cached reads: inner calls 11 -> 11, median latency 346µs`, `during run: 28 relay publishes, 18 publish errors, 2 wake delivery errors, 0 callback errors` (all during the hot run; zero new errors in the quiet period) |
| 11 | `go run ./scripts/check-go-quality.go` | exit 0 (whole repo `go test ./...`) |
| 12 | `go run ./scripts/check-go-quality.go` (post-review rerun #1) | exit 0; `ok internal/actor/node 1.263s`, `ok internal/server` |
| 13 | `go run ./scripts/check-go-quality.go` (post-review rerun #2) | exit 0 |
| 14 | `go test ./internal/actor/node -run TestNodeActor_AsyncRegisterBranchEnforcesProtectedSourcesAndPrefixWithoutUpwardRPC -count=3 -parallel 16` × 6 concurrent jobs | all exit 0 — the single 9.9 ms sample in one gate run is host-load timing noise in a slice-108b test outside this slice's write boundary (see `research.md` D11) |
| 15 | `gofmt -l .`, `go vet ./...`, `go build ./...`, targeted `-race` selection | all clean; `ok internal/server 1.165s` |
| 16 | `go test -tags integration -v ./internal/server/ -run TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads -count=1 -timeout 10m` (after re-provisioning `daprd`/`scheduler` 1.19.3 and the local copilot bundle) | `PASS` in `57.14s`; `during-run reads: 1181 cache-served, 37 backend miss`, `median 873.843µs p95 1.581659ms`, `cached reads: inner calls 11 -> 11, median latency 438.57µs`, `28 relay publishes, 18 publish errors, 2 wake delivery errors, 0 callback errors` (hot-run only; zero new errors in the quiet period) |
| 17 | `go run ./scripts/check-go-quality.go` (post-review rerun #3) | exit 0, no `FAIL` lines |
