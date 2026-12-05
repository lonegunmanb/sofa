# Implementation Plan — Slice 112

## File Map

| File | Change | Purpose |
| --- | --- | --- |
| `internal/server/state_cache.go` | NEW | `StateCacheOptions`, `RunCacheInvalidator`, `CachingBackend` (21 methods), deep clone. |
| `internal/server/state_cache_test.go` | NEW (`package server_test`) | Unit + server-level RED tests for the cache, PubSub invalidation, retry, `StopPublic`, `/pubsub` 404. |
| `internal/server/server.go` | EDIT | `RelaySubscriber`, `Config.RelayBus`, `invalidateRunCache`, `HandlePubSubEvent` invalidation, `StopPublic`, `/pubsub` reserved prefix, `Stop` idempotency. |
| `internal/server/handlers.go` | EDIT | `getRunStateWithRetryOnMiss`, `findArtifactInState`, apply retry in 3 handlers. |
| `internal/server/ws_hub.go` | EDIT | Route existing topics through `Server.HandlePubSubEvent`; add relay subscriptions on the internal service. |
| `internal/cli/server_cmd.go` | EDIT | `daprActorInvoker`, `daprRunCallbackInvoker`, `daprProbeDispatcher`, `drainableTaskDispatcher`, `controlPlaneWiring`; wire both modes; 5-stage shutdown. |
| `internal/server/server_integration_test.go` | EDIT (`//go:build integration`) | Add `TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads` + narrow helpers. |
| `specs/112-server-relay-wiring-and-run-state-cache/**` | NEW | This Spec-First documentation set. |

## Call Graph

### CLI → actor options

```
runDevServer(ctx, cfg)
  daprControlPlaneAdapter        (unchanged)
  WorkerDaemon                   (merge executor + merge reporter, unchanged)
  cpClientProvider()             func() daprclient.Client
      |
      +-- relay.NewDaprRelayBus(func() relay.EventPublisher -> cpClient,
      |                         &daprActorInvoker{provider: cpClientProvider})
      |        -> relayBus  (relay.RelayBus, relay.Publisher, RelaySubscriber)
      +-- run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
      |        GitAdapter, NewDaprConfigManager, NewDaprWorkerActionDispatcher,
      |        NewDaprProcessLister, Callbacks: &daprRunCallbackInvoker{provider}})
      |        -> drainableTaskDispatcher{inner}  (run.TaskDispatcher)
      +-- &daprProbeDispatcher{provider, method: "ping"}  (registry probe hook)
      |
      +-> controlPlaneWiring{relayPublisher: relayBus,
                             taskDispatcher: drainable,
                             probeDispatcher: probe}
      |
      +-> server.Config{
             Backend:  server.NewCachingBackend(server.NewDaprBackend(cpClientProvider),
                                                server.StateCacheOptions{}),
             RelayBus: relayBus,
             RegisterInternal: func(svc) {
                 registerControlPlaneActors(svc, cpClientProvider, blobStore, cacheRoot,
                                            schedulerAlg, gitAdapter, wiring)
                 return wd.RegisterHandlers(svc)
             }}
```

`registerControlPlaneActors` injects:

| Actor factory | Injected fields |
| --- | --- |
| `registry.NewProcessRegistryActor` | `RelayPublisher`, `ProbeDispatcher` |
| `node.NewNodeActor` | `RelayPublisher` |
| `merge.NewMergeActor` | `RelayPublisher` |
| `run.NewOperatorActor` | `RelayPublisher` |
| `run.NewRunActor` | `RelayPublisher`, `TaskDispatcher` |

### Server → cache / relay

```
GET /api/v1/runs/{id}
  Server.handleGetRun -> cfg.Backend.GetRunState
      |
      +-- CachingBackend.GetRunState
             hit  -> deep clone (no Actor call)
             miss -> sf.DoChan(runID) -> fetchGen = gens[runID]
                       -> inner (daprBackend) GetRunState < 30 s
                       -> store iff gens[runID] == fetchGen, with TTL + eviction

Dapr PubSub "sofa-run-events"  -> internal POST /pubsub/sofa-run-events
  registerPubSubHandlers -> Server.HandlePubSubEvent(ctx, topic, raw)
      -> json {"run_id": ...} -> invalidateRunCache(runID)
           -> CachingBackend.InvalidateRun -> gens++ / delete / Forget
      -> hub.HandlePubSubEvent (WS fan-out)

Dapr PubSub "sofa-events" (daemon tool logs) -> hub only, never invalidates
```

## Relay Delivery Off the Publisher's Turn

```
daprd (pubsub.in-memory, synchronous)
  └─ POST /pubsub/sofa-actor-wake  ──► registerPubSubHandlers
        └─ Server.enqueueRelay(HandleWakeEvent, ctx, event)   [returns immediately]
              └─ relayQueue (cap 1024, FIFO; inline fallback when full)
                    └─ single serial worker ──► DaprRelayBus.HandleWakeEvent
                          └─ ActorInvoker.InvokeActor(target Actor)
```

Why: `RunActor.wakeReconcileAsync` publishes a self-addressed wake from inside its own turn. With
synchronous in-memory delivery the sidecar's subscription call would invoke the same Actor and wait
for the turn that is waiting for the publish — a self-deadlock bounded by
`protocol.DefaultRelayPublishTimeout` (2 s) that then drops the wake.

`stopRelay(ctx)` is invoked by `Stop` (all paths) **before** the internal Dapr app stops, so the
queue always drains into a live receiver.

## 5-Stage Shutdown Sequence

Triggered by `signal.NotifyContext` cancellation, wrapped in
`context.WithTimeout(context.Background(), 30*time.Second)`.

| Stage | Component | Owner action | Bounded by |
| --- | --- | --- | --- |
| 1 | Public HTTP + WS hub | `srv.StopPublic(shutCtx)` — stop accepting operator traffic, close the hub | 5 s `Shutdown` child ctx + 2 s `publicErr` wait |
| 2 | Dev workspace (dev mode only) | `wd.Stop(shutCtx)` | `shutCtx` |
| 3 | Async work | `taskDispatcher.Shutdown(shutCtx)`, `probeDispatcher.Shutdown(shutCtx)`, `relayBus.Shutdown()` (no ctx by design) | `shutCtx` for the two dispatchers |
| 4 | Internal Actor host | `srv.Stop(shutCtx)` — closes the internal callback service, Dapr can no longer deliver | `shutCtx` |
| 5 | Dapr runtime | dev: `mgr.Stop(shutCtx)`; distributed: `daprClient.Close()` | `shutCtx` |

`errors.Join` accumulates every stage error; earlier failures never skip later stages. The
existing `cleanup*` booleans are cleared before the explicit stop so `defer` paths do not double
stop, and `daprClient.Close()` is called exactly once.

## Zero-Change Boundaries

`internal/actor/**`, `web/**`, `internal/git/**` and all HCL/`golden` code are untouched. The
adapters live exclusively in `internal/cli/server_cmd.go` and consume existing exported APIs.

## Rollout / Compatibility

- `Config.RelayBus` is optional: when `nil` the server behaves exactly as before (no relay
  subscriptions), so existing tests and callers keep compiling and passing.
- `CachingBackend` is opt-in via `server.NewCachingBackend`; `NewDaprBackend` remains usable
  directly for tests that assert raw Actor call counts.
- `StopPublic` is additive; `Stop` keeps its contract and additionally tolerates an
  already-stopped public server.
