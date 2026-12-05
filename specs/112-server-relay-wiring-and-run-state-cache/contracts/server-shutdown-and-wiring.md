# Contract: Server Shutdown, Public Isolation, and Relay Wiring

## `Server.StopPublic(ctx)`

**Owner**: `internal/server/server.go`.
**Idempotent**: yes. Safe to call any number of times, before `Start`, after `StartPublic` only, and
after `Stop`.

Algorithm:

1. `ctx == nil` → `context.Background()`.
2. Under `s.mu`: snapshot `publicHTTP` and `publicErr`; clear `publicHTTP`, `publicLn`, `publicErr`;
   set `publicStarted = false`. Do **not** clear `internalHTTP`, `internalSvc`,
   `internalStarted`, or `internalAddr`.
3. Unlock. `s.hub.Close()`.
4. If a public `http.Server` was snapshot: `Shutdown` under a 5 s child of `ctx`; then wait for
   `publicErr` up to 2 s. Cancel the child.
5. Return `errors.Join` of the shutdown/listener errors (nil when nothing was running).

`Stop(ctx)` MUST still work afterwards and skip the already-closed public server while stopping the
internal service.

## Public prefix isolation

`isReservedPublicPrefix` returns true for `/api`, `/actors`, `/dapr` and `/pubsub` (prefix or exact).
The public router's `NotFound` handler answers `404` with a JSON body for all reserved prefixes even
when `Config.UIHandler != nil`.

**Contract**: `GET`/`POST /pubsub/sofa-actor-bus` and `/pubsub/sofa-actor-wake` on the public
listener always return `404`. The relay subscribers exist only on the internal Dapr service.

## Internal relay subscriptions

Registered in `registerPubSubHandlers` only when `Config.RelayBus != nil`:

| Topic | Route | Handler |
|-------|-------|---------|
| `protocol.TopicActorBus` (`sofa.actor.bus`) | `/pubsub/sofa-actor-bus` | `RelaySubscriber.HandleOutboxEvent` |
| `protocol.TopicActorWake` (`sofa.actor.wake`) | `/pubsub/sofa-actor-wake` | `RelaySubscriber.HandleWakeEvent` |

Both use `daprhost.PubSubComponentName` and the internal service only.

## Five-stage shutdown (`runDevServer` / `runDistributedServer`)

Trigger: root `ctx.Done()`. Budget: `context.WithTimeout(context.Background(), 30*time.Second)`.

| Stage | Component | Operation | Dev | Distributed |
|-------|-----------|-----------|-----|-------------|
| 1 | `server.Server` | `StopPublic(shutCtx)` | yes | yes |
| 2 | `daemon.WorkerDaemon` | `wd.Stop(shutCtx)` | yes | n/a |
| 3 | CLI wiring | `taskDispatcher.Shutdown(shutCtx)`, `probeDispatcher.Shutdown(shutCtx)`, then `relayBus.Shutdown()` | yes | yes |
| 4 | `server.Server` | `Stop(shutCtx)` (internal callback service) | yes | yes |
| 5 | sidecar | `mgr.Stop(shutCtx)` | yes | n/a |
| 5' | sidecar | `daprClient.Close()` | n/a | yes |

Rules:

- Set the existing `cleanup*` flags for a component **before** calling its explicit stop so the
  deferred fallback cannot double-stop it.
- Stage 3 runs while the internal callback service is still listening, so late
  `OnGitTaskResult` / `AfterStepResult` / `TrapPollResult` / `ReportProbeResults` / `AckOutbox`
  calls can still land.
- `relayBus.Shutdown()` takes no context (real API) and is invoked after both drains.
- `errors.Join` every stage error into the returned error.
- Distributed mode removes the old `defer srv.Stop` and `defer daprClient.Close()`; the explicit
  stage 4/5 replaces them, so the Dapr client is closed exactly once.

## Wiring contract

Both modes MUST build, in this order:

1. `cpClientProvider`.
2. `relayBus = relay.NewDaprRelayBus(publisherProvider, &daprActorInvoker{provider})`.
3. `probeDispatcher = newDaprProbeDispatcher(cpClientProvider)`.
4. `taskDispatcher = newDrainableTaskDispatcher(run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{...}))`.
5. `wiring = controlPlaneWiring{relayPublisher: relayBus, taskDispatcher, probeDispatcher}`.
6. `server.New(Config{Backend: server.NewCachingBackend(server.NewDaprBackend(cpClientProvider), server.StateCacheOptions{}), RelayBus: relayBus, RegisterInternal: ... registerControlPlaneActors(..., wiring, gitAdapter)})`.

`registerControlPlaneActors` injects `wiring.relayPublisher` into `registry.Options`,
`node.Options`, `merge.Options`, `run.RunOptions`, `run.OperatorOptions`;
`wiring.taskDispatcher` into `run.RunOptions`; `wiring.probeDispatcher` into `registry.Options`; and
the shared `git.Adapter` into `run.RunOptions`.

## Probe dispatcher contract

- `dispatch(snapshots)` MUST return without network I/O, acquire the gate, fence after shutdown,
  and spawn one detached goroutine per batch.
- One `ping` invocation per snapshot: `InvokeMethodWithContent(ctx, AppID, "ping", "POST", DataContent{json: PingRequest{ProcessID}})`.
- Decode `PingResponse`; healthy iff `OK == true` and `ProcessID` matches.
- One `ReportProbeResults` actor call with all `ProbeResultItem`s, sent even when some pings failed.
- `Shutdown(ctx)` fences and joins, returning `ctx.Err()` if the deadline expires.

## Drainable task dispatcher contract

- `Dispatch*` holds `RLock`, returns immediately when `closed`, otherwise calls the inner dispatcher.
- `Shutdown(ctx)` takes `Lock`, sets `closed`, releases, then joins `inner.Wait()`, returning
  `ctx.Err()` on deadline.
- After `Shutdown`, no new inner dispatch can be admitted (the write lock has already returned).
