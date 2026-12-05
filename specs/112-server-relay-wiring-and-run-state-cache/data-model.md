# Data Model — Slice 112

## `StateCacheOptions`

```go
type StateCacheOptions struct {
    ActiveTTL   time.Duration // default 2s  — RUNNING / PAUSED / WAITING_HUMAN / PENDING
    TerminalTTL time.Duration // default 30s — SUCCEEDED / FAILED / DELETED
    MaxEntries  int           // default 512 — hard bound on entries
    Clock       func() time.Time // default time.Now; injectable for tests
}
```

Validation: non-positive `ActiveTTL`/`TerminalTTL` fall back to the default; non-positive
`MaxEntries` falls back to 512; nil `Clock` falls back to `time.Now`.

## `RunCacheInvalidator`

```go
type RunCacheInvalidator interface {
    InvalidateRun(runID string)
}
```

Consumed by `Server.invalidateRunCache` and by `getRunStateWithRetryOnMiss` through a type
assertion on `s.cfg.Backend`, so a non-caching backend degrades to a single refetch.

## `cachedRunEntry`

| Field | Type | Meaning |
| --- | --- | --- |
| `resp` | `*run.GetRunStateResp` | private deep copy owned by the cache |
| `expiresAt` | `time.Time` | `insertedAt + TTL(status)` |

Invariants: `resp` is never handed out directly; it is cloned on every read.

## `CachingBackend`

| Field | Type | Purpose |
| --- | --- | --- |
| `inner` | `Backend` | source of truth (normally `*daprBackend`) |
| `mu` | `sync.Mutex` | guards `entries` and `gens` |
| `entries` | `map[string]cachedRunEntry` | runID → cached snapshot |
| `gens` | `map[string]uint64` | runID → invalidation generation |
| `sf` | `singleflight.Group` | per-runID miss coalescing |
| `opts` | `StateCacheOptions` | resolved TTLs / capacity / clock |

Generation semantics:

- `gens[runID]` is read at fetch start (`fetchGen`) and compared under `mu` before storing.
- `InvalidateRun` does `gens[runID]++`, `delete(entries, runID)`, then `sf.Forget(runID)`.
- A store whose `fetchGen` no longer matches is discarded, so a slow stale fetch can never
  resurrect terminal state that a write has already superseded.

`gens` is intentionally never pruned: a monotonic counter per run ID is a few bytes, and deleting
it would allow an ABA race where a late fetch of the same generation stores stale data.

## Status → TTL mapping

| `Status` | TTL |
| --- | --- |
| `SUCCEEDED`, `FAILED`, `DELETED` | `TerminalTTL` (30 s) |
| anything else (incl. unknown/empty) | `ActiveTTL` (2 s) |

## `RelaySubscriber`

```go
type RelaySubscriber interface {
    HandleOutboxEvent(context.Context, *common.TopicEvent) (bool, error)
    HandleWakeEvent(context.Context, *common.TopicEvent) (bool, error)
}
```

`*relay.DaprRelayBus` satisfies it. `Config.RelayBus` is optional (`nil` disables the relay
subscriptions).

## `controlPlaneWiring`

| Field | Type | Injected into |
| --- | --- | --- |
| `relayPublisher` | `relay.Publisher` | `registry.Options.RelayPublisher`, `node.Options.RelayPublisher`, `merge.Options.RelayPublisher`, `run.RunOptions.RelayPublisher`, `run.OperatorOptions.RelayPublisher` |
| `taskDispatcher` | `run.TaskDispatcher` | `run.RunOptions.TaskDispatcher` |
| `probeDispatcher` | `func([]registry.ProbeTargetSnapshot)` | `registry.Options.ProbeDispatcher` |

## `daprActorInvoker`

| Field | Type | Meaning |
| --- | --- | --- |
| `provider` | `func() daprclient.Client` | lazy Dapr client accessor |

`InvokeActor(ctx, actorType, actorID, method string, payload any) ([]byte, error)` marshals the
payload and calls `daprclient.Client.InvokeActor`; a nil provider yields
`errors.New("cli: dapr client is not ready")` rather than a nil-pointer panic.

## `daprRunCallbackInvoker`

| Field | Type | Meaning |
| --- | --- | --- |
| `provider` | `func() daprclient.Client` | lazy Dapr client accessor |

Each `Invoke*` method builds `run.NewRunClientStub(runID, client)` and calls the matching closure
(`OnGitTaskResult`, `OnAfterStepResult`, `OnTrapPollResult`), returning an explicit error when the
provider is nil or the closure is absent.

## `daprProbeDispatcher`

| Field | Type | Meaning |
| --- | --- | --- |
| `provider` | `func() daprclient.Client` | lazy Dapr client accessor |
| `mu` | `sync.Mutex` | guards `closed` and `wg.Add` |
| `closed` | `bool` | fenced after `Shutdown` |
| `wg` | `sync.WaitGroup` | tracks detached dispatch goroutines |

`dispatch(targets []registry.ProbeTargetSnapshot)` returns immediately; the goroutine pings every
target (bounded 30 s context) and reports one `registry.ReportProbeResultsReq` with
`[]registry.ProbeResultItem{ProcessID, ProbeNonce, SnapshotHeartbeated, Healthy, ErrorMessage}`.
`Shutdown(ctx) error` fences and waits with the caller's context.

## `drainableTaskDispatcher`

| Field | Type | Meaning |
| --- | --- | --- |
| `inner` | `run.TaskDispatcher` | real `*run.DefaultTaskDispatcher` |
| `mu` | `sync.RWMutex` | guards `closed` + admission |
| `closed` | `bool` | fenced after `Shutdown` |
| `wg` | `sync.WaitGroup` | admitted-but-unfinished dispatches |

All three `Dispatch*` methods pass through unchanged when open and are dropped when closed.
`Shutdown(ctx)` fences, waits for admitted dispatches on a watchdog goroutine, then calls
`inner.Wait()`; the wait is bounded by `ctx`.

## `relayJob` (server-owned delivery unit)

| Field | Type | Meaning |
| --- | --- | --- |
| `ctx` | `context.Context` | the subscription request context, detached from the sidecar request lifetime by the worker |
| `event` | `*common.TopicEvent` | one `TopicActorBus` / `TopicActorWake` envelope |
| `handler` | `func(context.Context, *common.TopicEvent) (bool, error)` | `HandleOutboxEvent` or `HandleWakeEvent` |

`Server` gains `relayOnce sync.Once`, `relayMu sync.Mutex`, `relayCancel context.CancelFunc`,
`relayWG sync.WaitGroup`, and `relayQueue chan relayJob` (capacity
`relayDispatchQueueCapacity = 1024`). Invariants: single worker preserves envelope order; a full
queue falls back to inline delivery (never drop); `stopRelay(ctx)` fences new jobs, drains the queue,
and waits with a bounded context before the internal Dapr app stops.

## Test seams (integration harness only, not production API)

| Type | Role |
| --- | --- |
| `countingBackend` | decorates `server.NewDaprBackend` and counts `GetRunState` calls, proving a read was served by the cache |
| `recordingRelayBus` | wraps `relay.NewDaprRelayBus`, counts outbox/wake publishes and receipts, records settle/classification errors |
| `itMergeReporter` | mirrors `cli.daprControlPlaneAdapter.ReportCandidateResult`; satisfies `daemon.Options.MergeReporter` so merge outcomes reach the `MergeActor` |
| `itDrainableDispatcher` / `itProbeDispatcher` | joinable stand-ins for the CLI adapters so shutdown can be asserted within budget |
| `itSandboxEngine` | fake sandbox engine whose `StartNodeContainer` returns `sandboxruntime.NodeContainerHandle{ContainerName: spec.ContainerName}` |

Harness environment: `DAPR_GRPC_PORT` and `DAPR_API_TOKEN` are set from the started manager
(`t.Setenv`, only when unset) to emulate the variables a `daprd`-hosted app always receives.
