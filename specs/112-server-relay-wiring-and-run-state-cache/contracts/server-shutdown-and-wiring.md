# Contract — Server Shutdown, Relay Wiring, and Route Isolation

## Part A — `Server.StopPublic(ctx)`

```go
func (s *Server) StopPublic(ctx context.Context) error
```

Idempotent. Preconditions: any (works before `Start`, after `Start`, and after a previous
`StopPublic` or `Stop`).

Steps:

1. Lock `s.mu`; snapshot `publicHTTP`, `publicErr`; set `publicHTTP = nil`, `publicLn = nil`,
   `publicErr = nil`, `publicStarted = false`; unlock.
2. `s.hub.Close()`.
3. If the snapshot server is non-nil: `Shutdown` with a child context of 5 s; then wait up to 2 s
   for the snapshotted `publicErr` channel.
4. Return `errors.Join(shutdownErr, waitErr)`.

Guarantees:

- MUST NOT touch `internalSvc`, `internalErr`, `internalStarted`, or `started`.
- A second call sees nil public state and returns `nil`.
- `Stop(ctx)` afterwards still stops the internal service and does not double-close the public
  HTTP server.
- The internal Dapr callback port remains dialable after `StopPublic`.

## Part B — Route isolation

- `isReservedPublicPrefix` MUST include `/pubsub` in addition to `/api`, `/actors`, `/dapr`.
- The public router MUST answer `404` for `/pubsub/sofa-actor-bus`, `/pubsub/sofa-actor-wake`, and
  any other `/pubsub/*` path.
- The internal Dapr service (`s.internalSvc`) MUST be the only place these routes exist.

Public route contract:

| Path | Public port | Internal Dapr port |
| --- | --- | --- |
| `/api/v1/...` | served | not served |
| `/pubsub/sofa-events` | `404` | subscribed |
| `/pubsub/sofa-run-events` | `404` | subscribed |
| `/pubsub/sofa-actor-bus` | `404` | subscribed when `Config.RelayBus != nil` |
| `/pubsub/sofa-actor-wake` | `404` | subscribed when `Config.RelayBus != nil` |
| `/` (UI) | served | not served |

## Part C — Relay subscriptions

`registerPubSubHandlers` (internal service only):

| Topic constant | Route | Handler |
| --- | --- | --- |
| `daemon.EventsTopic` | `/pubsub/sofa-events` | `s.HandlePubSubEvent` (hub fan-out, **no** cache invalidation) |
| `run.DefaultRunEventsTopic` | `/pubsub/sofa-run-events` | `s.HandlePubSubEvent` (cache invalidation **then** hub) |
| `protocol.TopicActorBus` | `/pubsub/sofa-actor-bus` | `cfg.RelayBus.HandleOutboxEvent` (only if non-nil) |
| `protocol.TopicActorWake` | `/pubsub/sofa-actor-wake` | `cfg.RelayBus.HandleWakeEvent` (only if non-nil) |

`Server.HandlePubSubEvent(ctx, topic, raw)`:

1. If `topic == run.DefaultRunEventsTopic`, parse `{"run_id": "..."}`; on a non-empty id call
   `invalidateRunCache(id)`. Malformed payloads are ignored (never fatal).
2. Call `s.hub.HandlePubSubEvent(ctx, topic, raw)`.

`invalidateRunCache(runID)`: trim; if `s.cfg.Backend` implements `RunCacheInvalidator`, call
`InvalidateRun`. Otherwise no-op.

## Part C2 — Relay delivery worker (server-owned)

`pubsub.in-memory` delivers an in-memory publish **synchronously** to the subscriber endpoint, so
invoking the target Actor inside the subscription handler blocks the publishing Actor. `RunActor`
publishes self-addressed wakes from inside its own turn, which would self-deadlock for
`protocol.DefaultRelayPublishTimeout` (2 s) and then drop the wake.

Contract:

- `enqueueRelay(handler, ctx, event)` MUST return to the sidecar without waiting for the target
  Actor; delivery happens on a single serial worker so envelope order is preserved.
- The worker is started once (`sync.Once`) on first use.
- Queue capacity is 1024 jobs. A **full** queue falls back to inline delivery: losing an envelope
  is worse than paying latency under extreme backpressure.
- `handler == nil` or `event == nil` is a no-op.
- `stopRelay(ctx)` cancels the worker, drains queued jobs, and waits with a bounded context. It MUST
  run **before** the internal Dapr service stops, so queued envelopes still reach a live receiver.
- `Stop` calls `stopRelay(ctx)` on every path, including the "nothing started" early return.

## Part C3 — Integration-harness fidelity

The harness hosts the Actor factories in-process, so it must emulate the two variables the sidecar
injects into any hosted app:

| Variable | Value | Why |
| --- | --- | --- |
| `DAPR_GRPC_PORT` | `mgr.GRPCPort()` | `go-sdk` creates a Dapr client per new Actor container inside the manager's global lock; without it the client blocks 5 s dialing the unused default port `50001` and stalls every concurrent Actor call |
| `DAPR_API_TOKEN` | `mgr.DaprAPIToken()` | the client captures the token at creation; without it Actor state saves are rejected |

Both are set with `t.Setenv` only when not already present, and never in production code.

## Part D — 5-stage shutdown

Context: `context.WithTimeout(context.Background(), 30*time.Second)` created on signal
cancellation. All stage errors are collected and returned as `errors.Join`.

| Stage | Action | Modes | Idempotency |
| --- | --- | --- | --- |
| 1 | `srv.StopPublic(shutCtx)` | both | idempotent by internal snapshot/clear |
| 2 | `wd.Stop(shutCtx)` | dev only | existing daemon stop is idempotent |
| 3a | `taskDispatcher.Shutdown(shutCtx)` | both | fence + `Wait`, idempotent |
| 3b | `probeDispatcher.Shutdown(shutCtx)` | both | fence + wait, idempotent |
| 3c | `relayBus.Shutdown()` | both | no ctx by design; stops new wake reruns |
| 4 | `srv.Stop(shutCtx)` | both | tolerates an already-stopped public server |
| 5 | `mgr.Stop(shutCtx)` / `daprClient.Close()` | dev / distributed | exactly once |

Invariants:

- Stage ordering is mandatory: public traffic stops before work drains, work drains before the
  Actor host disappears, the Actor host stops before the Dapr runtime.
- Every stage runs even if an earlier stage errored.
- `defer` cleanups must not double-execute: clear the existing `cleanup*` flags immediately before
  the explicit stop.
- Distributed mode calls `daprClient.Close()` exactly once (no `defer` + explicit double close).

## Part E — Actor wiring

`registerControlPlaneActors(svc, cpClientProvider, blobStore, bundleCacheRoot, schedulerAlg,
gitAdapter, wiring)`:

| Factory | Fields set from `wiring` |
| --- | --- |
| `registry.NewProcessRegistryActor` | `RelayPublisher`, `ProbeDispatcher` |
| `node.NewNodeActor` | `RelayPublisher` |
| `merge.NewMergeActor` | `RelayPublisher` |
| `run.NewOperatorActor` | `RelayPublisher` |
| `run.NewRunActor` | `RelayPublisher`, `TaskDispatcher` |

Both `runDevServer` and `runDistributedServer` build the same `controlPlaneWiring` from one
`relayBus`, one `drainableTaskDispatcher`, and one `daprProbeDispatcher`; only the working-directory
stage and the Dapr teardown differ.
