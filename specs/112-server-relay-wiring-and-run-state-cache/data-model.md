# Data Model: 112 Server Relay Wiring and Run State Cache

## `CachingBackend`

| Field | Type | Meaning |
|-------|------|---------|
| `inner` | `Backend` | Unmodified Dapr-backed backend. |
| `opts` | `StateCacheOptions` | Resolved TTLs, bound, clock. |
| `mu` | `sync.Mutex` | Guards `entries` and `gens`; never held during I/O or cloning. |
| `entries` | `map[string]cachedRunEntry` | Per-run cached projection. |
| `gens` | `map[string]uint64` | Monotonic invalidation generation per run. |
| `sf` | `singleflight.Group` | Coalesces concurrent misses per run. |

Compile-time assertions: `var _ Backend = (*CachingBackend)(nil)` and
`var _ RunCacheInvalidator = (*CachingBackend)(nil)`.

## `cachedRunEntry`

| Field | Type | Meaning |
|-------|------|---------|
| `resp` | `*run.GetRunStateResp` | Deep-cloned snapshot; never exposed directly. |
| `expiresAt` | `time.Time` | Absolute expiry computed from the clock at insertion. |

## `gens`

`map[string]uint64` incremented by `InvalidateRun`. A fetch captures `fetchGen` before calling the
inner backend and stores its result only if the generation is unchanged. It is never persisted.

## `StateCacheOptions`

| Field | Default | Meaning |
|-------|---------|---------|
| `ActiveTTL` | `2s` | TTL of a non-terminal run. |
| `TerminalTTL` | `30s` | TTL of `SUCCEEDED`, `FAILED`, `DELETED`. |
| `MaxEntries` | `512` | Bound; insert evicts the earliest `expiresAt`. |
| `Clock` | `time.Now().UTC` | Injectable clock for deterministic tests. |

Normalisation: non-positive TTLs and `MaxEntries` fall back to the defaults; a nil clock falls back to
UTC `time.Now`.

## `RunCacheInvalidator`

```go
type RunCacheInvalidator interface {
    InvalidateRun(runID string)
}
```

Optional interface; `Backend` signatures are unchanged so `memBackend` in `server_test.go` and every
other backend keep compiling. `Server.invalidateRunCache` type-asserts the configured backend.

## `RelaySubscriber`

```go
type RelaySubscriber interface {
    HandleOutboxEvent(context.Context, *common.TopicEvent) (bool, error)
    HandleWakeEvent(context.Context, *common.TopicEvent) (bool, error)
}
```

`Config.RelayBus RelaySubscriber` is optional: nil keeps the legacy single-topic internal service.
`*relay.DaprRelayBus` satisfies it.

## `controlPlaneWiring`

| Field | Type | Consumer |
|-------|------|----------|
| `relayPublisher` | `relay.Publisher` | `registry.Options`, `node.Options`, `merge.Options`, `run.RunOptions`, `run.OperatorOptions` |
| `taskDispatcher` | `run.TaskDispatcher` | `run.RunOptions` |
| `probeDispatcher` | `func([]registry.ProbeTargetSnapshot)` | `registry.Options` |

## `daprActorInvoker`

`{ provider func() daprclient.Client }`; implements `relay.ActorInvoker` by calling
`InvokeActor(ctx, &daprclient.InvokeActorRequest{ActorType, ActorID, Method, Data})`. Returns
`errors.New("cli: dapr client unavailable for actor invoke")` when the provider yields nil, so the
relay classifies the attempt as retryable instead of panicking.

## `daprRunCallbackInvoker`

`{ provider func() daprclient.Client }`; implements `run.RunCallbackInvoker`. Each method resolves
the client, builds `run.NewRunClientStub(runID, client)`, verifies the corresponding closure is
non-nil, and returns an explicit error otherwise.

## `daprProbeDispatcher`

| Field | Type | Meaning |
|-------|------|---------|
| `provider` | `func() daprclient.Client` | Sidecar client source. |
| `timeout` | `time.Duration` | Budget for one detached probe batch (`protocol.DefaultStepRPCTimeout`). |
| `mu` | `sync.Mutex` | Guards `closed`. |
| `closed` | `bool` | Fences dispatch after shutdown. |
| `wg` | `sync.WaitGroup` | Tracks detached batches for `Shutdown`. |

`dispatch` must return promptly: it copies the slice, checks `closed`, `wg.Add(1)`, and spawns the
work. Each batch pings every snapshot, builds `ProbeResultItem`s, and sends one
`ReportProbeResultsReq` to `(registry.ActorType, registry.GlobalActorID)`.

## `drainableTaskDispatcher`

| Field | Type | Meaning |
|-------|------|---------|
| `inner` | `run.TaskDispatcher` | Real `DefaultTaskDispatcher`. |
| `mu` | `sync.RWMutex` | Admission gate; `RLock` held for the duration of one inner dispatch call. |
| `closed` | `bool` | Set under `Lock` by `Shutdown`. |

`Dispatch*` returns immediately when closed; `Shutdown(ctx)` fences, then joins `inner.Wait()` with
the caller's deadline.
