# Implementation Plan: 112 Server Relay Wiring and Run State Cache

**Feature**: `112-server-relay-wiring-and-run-state-cache`
**Blueprint**: `docs/stage7/112-server-relay-wiring-and-run-state-cache.md`

## File Map

| File | Change |
|------|--------|
| `internal/server/state_cache.go` (new) | `StateCacheOptions`, `RunCacheInvalidator`, `CachingBackend`, 21 delegating/caching methods, generation fence, singleflight, TTL/eviction, deep clone |
| `internal/server/state_cache_test.go` (new) | RED/GREEN unit tests for generation, singleflight, write invalidation, TTL/eviction, clone isolation, PubSub invalidation, retry-on-miss, `StopPublic`, public `/pubsub` 404 |
| `internal/server/server.go` | `Config.RelayBus`, `RelaySubscriber`, `StopPublic`, `invalidateRunCache`, `HandlePubSubEvent` invalidation, reserved `/pubsub` prefix |
| `internal/server/ws_hub.go` | route subscriptions through `s.HandlePubSubEvent`; register relay topic handlers on the internal service |
| `internal/server/handlers.go` | `getRunStateWithRetryOnMiss`, `findArtifactInState`, apply retry in `handleGetNode`, `handlePostBoardMessage`, `findArtifactInRun` |
| `internal/cli/server_cmd.go` | `daprActorInvoker`, `daprRunCallbackInvoker`, `daprProbeDispatcher`, `drainableTaskDispatcher`, `controlPlaneWiring`, both server modes, five-stage shutdown |
| `internal/server/server_integration_test.go` | real-Dapr async bus/merge/fast-reads/shutdown test |
| `specs/112-.../**` | this Spec-First package |

## Call Graph

```
cmd/sofa server --dev|distributed
  runDevServer / runDistributedServer
    cpClientProvider()
    relayBus = relay.NewDaprRelayBus(
        func() relay.EventPublisher { c := cpClientProvider(); ... },
        &daprActorInvoker{provider: cpClientProvider},
    )
    probeDispatcher = newDaprProbeDispatcher(cpClientProvider)
    taskDispatcher  = newDrainableTaskDispatcher(run.NewDefaultTaskDispatcher(
        run.TaskDispatcherOptions{GitAdapter, ConfigManager, ActionDispatcher, ProcessLister, Callbacks}))
    wiring = controlPlaneWiring{relayPublisher: relayBus, taskDispatcher, probeDispatcher}
    server.New(Config{
        Backend:  server.NewCachingBackend(server.NewDaprBackend(cpClientProvider), server.StateCacheOptions{}),
        RelayBus: relayBus,
        RegisterInternal: func(svc) {
            registerControlPlaneActors(svc, cpClientProvider, blobStore, cacheRoot, alg, wiring, gitAdapter)
            ...
        },
    })

server.Server
  publicRouter  --(no /pubsub)--> 404 when RelayBus mounted
  internalMux
    registerPubSubHandlers (ws_hub.go)
      daemon.EventsTopic              -> s.HandlePubSubEvent
      run.DefaultRunEventsTopic       -> s.HandlePubSubEvent
      protocol.TopicActorBus          -> relayBus.HandleOutboxEvent
      protocol.TopicActorWake         -> relayBus.HandleWakeEvent
  HandlePubSubEvent
    if topic == run events -> invalidateRunCache(runID) -> hub.HandlePubSubEvent
  handlers
    GetRunState -> CachingBackend -> singleflight -> Dapr RunActor
    write methods -> InvalidateRun (defer)
```

## CachingBackend State Machine

1. Trim `runID`; empty → inner call, no cache.
2. Hit: snapshot pointer under `mu`, unlock, deep-clone, return (never hold `mu` during clone/IO).
3. Expired: delete under `mu`.
4. Miss: `sf.DoChan(runID, fetch)`; fetch reads `fetchGen := gens[runID]`, then calls inner with
   `context.WithTimeout(context.WithoutCancel(ctx), DefaultStepRPCTimeout)`.
5. Store only when `gens[runID] == fetchGen`; TTL selection by terminal status; evict earliest
   `expiresAt` when full; store a deep-cloned value.
6. Errors and nil responses are never cached.
7. Outer select returns a fresh deep clone, or `ctx.Err()` if the caller cancels; the shared fetch
   survives because it does not inherit the caller's cancellation.

## Five-Stage Shutdown

| Stage | Owner | Action | Context |
|-------|-------|--------|---------|
| 1 | `Server` | `StopPublic(ctx)`: hub close + public `http.Server.Shutdown` | 5 s child |
| 2 | dev `WorkerDaemon` | `wd.Stop(ctx)` (dev only) | parent `shutCtx` |
| 3 | CLI wiring | `taskDispatcher.Shutdown(ctx)`, `probeDispatcher.Shutdown(ctx)`, `relayBus.Shutdown()` | parent `shutCtx` |
| 4 | `Server` | `Stop(ctx)`: internal Dapr service only | parent `shutCtx` |
| 5 | CLI | dev `mgr.Stop(ctx)`; distributed `daprClient.Close()` | parent `shutCtx` |

`shutCtx` is a 30 s `context.Background()` budget created when the signal cancels the root context.
All stage errors are collected with `errors.Join`. Existing deferred cleanups are disarmed by setting
their `cleanup*` flags immediately before the explicit stops so a failure in an earlier stage cannot
double-stop a component.

## Testing Strategy

- Tier 1 (`state_cache_test.go`): fake clock, fake inner backend embedding `server.Backend`, no
  external processes.
- Tier 2 (`server_integration_test.go`, `//go:build integration`): real `daprd`, real bare Git repo,
  real dual-port server, fake harness session, real relay bus/task dispatcher/probe dispatcher,
  counting caching backend.
