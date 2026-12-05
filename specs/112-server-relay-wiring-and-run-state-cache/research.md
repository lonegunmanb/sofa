# Research — Slice 112

All findings below were verified against the real source **before** writing production code, per
`AGENTS.md` §2. Where the blueprint
(`docs/stage7/112-server-relay-wiring-and-run-state-cache.md`) and the code disagree, the
implementation follows the code; every divergence is recorded here with the behaviourally
equivalent adaptation.

## R-1 — `Backend` interface shape

`internal/server/handlers.go` declares exactly 21 methods:

```
ListRuns, StartRun, GetRunState, PauseRun, ResumeRun, DeleteRun, RerunNode,
ListDecisions, ListNodeTrapDecisions, GetNodeState, EnqueueInterjection,
SubmitDecision, PreflightCheck, UpsertConfig, DeleteConfig, ListConfig,
DeleteRunScope, ListVars, UpsertVars, DeleteVar, ResolveVarsForPlan
```

`CachingBackend` embeds `Backend` (so future additions fail to compile until reviewed) and
overrides `GetRunState`, the eight write methods, and delegates the remaining twelve explicitly.
Compile-time assertions `var _ Backend = (*CachingBackend)(nil)` and
`var _ RunCacheInvalidator = (*CachingBackend)(nil)` lock the contract.

## R-2 — Blueprint divergence: no `relay.NewDaprPublisher`

The blueprint sketches `relay.NewDaprPublisher(...)` to build a publisher. No such symbol exists.
The real constructor is:

```go
func NewDaprRelayBus(
    clientProvider func() EventPublisher,
    invoker ActorInvoker,
    opts ...RelayBusOption,
) (*DaprRelayBus, error)
```

`*DaprRelayBus` embeds `*RelayBus` and therefore satisfies `relay.Publisher`
(`PublishOutbox`/`PublishWake`), `relay.WakeHandler`, and the PubSub entry points. The adaptation
is behaviourally equivalent *and* strictly better: one object is both the publisher injected into
actor options and the subscriber the server routes PubSub events to, so no duplicate bus state
exists.

## R-3 — Blueprint divergence: `RelayBus.Shutdown()` takes no context

`internal/actor/relay/bus.go`:

```go
// Shutdown stops all future wake reruns. In-flight invocations finish with their
// own deadline.
func (b *RelayBus) Shutdown()
```

The blueprint's `relayBus.Shutdown(ctx)` does not compile. Stage 3 therefore calls
`relayBus.Shutdown()` without a context. Losslessness is preserved because `Shutdown` only stops
*new* wake reruns; in-flight invocations already carry their own deadlines and finish naturally,
while stages 3's dispatcher drains (which have contexts) run before the internal service closes in
stage 4. No unbounded blocking is introduced because `Shutdown` returns immediately.

## R-4 — Blueprint divergence: `TaskDispatcher` has no `Shutdown(ctx)`

Real API in `internal/actor/run/task_dispatcher.go`:

```go
type TaskDispatcher interface {
    DispatchGitOp(ctx context.Context, req GitTaskRequest)
    DispatchAfterStep(ctx context.Context, req AfterStepRequest)
    DispatchTrapPoll(ctx context.Context, req TrapPollRequest)
}
func NewDefaultTaskDispatcher(opts TaskDispatcherOptions) *DefaultTaskDispatcher
func (d *DefaultTaskDispatcher) Wait()
```

There is no `Shutdown(ctx)` and the `internal/actor/**` packages are outside this slice's write
boundary. Adaptation: a `drainableTaskDispatcher` wrapper in `internal/cli/server_cmd.go` owns an
`atomic.Bool closed`, a `sync.RWMutex` + `sync.WaitGroup` admitting in-flight dispatches, and exposes
`Shutdown(ctx) error` that (a) fences new dispatches, (b) waits for admitted dispatches on a
watchdog goroutine, then (c) calls `inner.Wait()`. Behaviourally equivalent to the blueprint's
`TaskDispatcher.Shutdown(ctx)`: no new work after stage 3, in-flight work drains, and the wait is
context-bounded.

## R-5 — Blueprint divergence: `RunClientStub` construction

The blueprint assumes callback fields can be assigned directly. In `run/types.go` the stub is
built by:

```go
func NewRunClientStub(runID string, client daprclient.Client) *RunClientStub
```

which populates `OnGitTaskResult`, `OnAfterStepResult`, `OnTrapPollResult` and the rest through
`ImplActorClientStub`. The adapter `daprRunCallbackInvoker` therefore calls
`run.NewRunClientStub(runID, client)` per invocation, guards every callback field for nil, and
returns an explicit error (never a panic) when the provider is nil or the callback is missing.

## R-6 — Blueprint divergence: `registry.ClientStub` has no `ReportProbeResults`

`internal/actor/registry/actor.go` defines `ClientStub` with `RegisterProcess`, `Heartbeat`,
`ReleaseSlot`, `ListProcesses`, `ClaimSlot`, ... but **no** `ReportProbeResults`. The actor does
expose the RPC: `Method: "ReportProbeResults"` on `ProcessRegistryActor/global`.

Adaptation: the dispatcher calls

```go
client.InvokeActor(ctx, &daprclient.InvokeActorRequest{
    ActorType: registry.ActorType,     // "ProcessRegistryActor"
    ActorID:   registry.GlobalActorID, // "global"
    Method:    "ReportProbeResults",
    Data:      payload,
})
```

which is exactly what `ClientStub` would have done internally. Type identity is preserved because
the payload is `registry.ReportProbeResultsReq` JSON-encoded identically.

## R-7 — No production `ProbeDispatcher` exists

`registry.Options.ProbeDispatcher` is typed `func([]ProbeTargetSnapshot)`, optional, and the
registry calls it **after releasing its mutex**. A synchronous implementation would stall the
actor's message loop, so `daprProbeDispatcher.dispatch` must return promptly:

1. lock, reject if `closed`, `wg.Add(1)`, unlock;
2. spawn a detached goroutine (bounded 30 s context) that pings each target with
   `InvokeMethodWithContent(ctx, appID, "ping", "POST", &daprclient.DataContent{...})` carrying
   `registry.PingRequest{ProcessID}` and decodes `registry.PingResponse`;
3. assemble one `registry.ReportProbeResultsReq` and send it via the `InvokeActor` call from R-6.

`Shutdown(ctx)` fences new dispatches and waits on the `WaitGroup` with a context, so stage 3 can
never block forever.

## R-8 — No public outbox-introspection API

There is no exported way to read `OutboxEnvelope` queue depth, relay settlement counts, or
poison-pill state. The blueprint's "assert the outbox drained" therefore has no direct observation
point. The integration test substitutes **observable equivalents**, which is sufficient to prove
the same property (no lost or stuck work):

| Blueprint intent | Observable substitute asserted by the test |
| --- | --- |
| outbox drained | the run reaches `SUCCEEDED`, which requires every relayed git/step result to have been consumed |
| no stuck wake | `taskDispatcher.Shutdown(ctx)` and `probeDispatcher.Shutdown(ctx)` join within budget |
| no poison-pill accumulation | captured relay/settle error slices stay empty across a quiet period |
| no redelivery storm after success | inner `GetRunState` call count plateaus once the run is terminal and the cache is warm |

These are strictly stronger end-to-end signals than an internal queue-length counter: a stuck
outbox would prevent `SUCCEEDED` from ever being reported.

## R-9 — Cache cloning strategy

Every field of `run.GetRunStateResp` carries a JSON tag. A JSON marshal/unmarshal round-trip is
therefore an exhaustive, race-free deep copy that stays correct when fields are added (unknown
fields decode to zero rather than being silently shared). Explicit field copying was rejected: it
would silently drop new pointer/slice/map fields and violate the "never return shared pointers"
invariant. A clone failure returns the error and drops the entry, so callers never receive a
partially shared snapshot.

## R-10 — PubSub invalidation payload

`RunActor` publishes on `run.DefaultRunEventsTopic` (`sofa-run-events`). The existing
`registerPubSubHandlers` forwards the raw Dapr event to the WebSocket hub. The event body is a JSON
object; run-scoped events carry `run_id`. The server parses only that field (tolerant of extra
fields, ignores malformed payloads) and invalidates before fanning out to the hub, so the very
first WS-triggered refetch already sees fresh state.

`daemon.EventsTopic` (`sofa-events`) carries tool-log lines, not run-state transitions. Invalidating
on it would defeat the terminal 30 s TTL, so the implementation explicitly does not.

## R-11 — Existing test-double naming

`internal/server/server_test.go` is `package server_test` and already defines `memBackend`,
`newTestServer`, and several fakes. The new `state_cache_test.go` is in the same package, so its
fake is named `cacheTestBackend` (and the clock `fakeCacheClock`) to avoid redeclaration while
leaving `server_test.go` untouched.

## R-12 — Server public/internal split

`internal/server/server.go` holds `publicHTTP *http.Server`, `publicErr chan error`, `publicLn`,
`publicStarted`, `internalSvc` (Dapr service, no `*http.Server` field), `internalErr`,
`internalStarted`. `buildPublicRouter` answers reserved prefixes (`/api`, `/actors`, `/dapr` → plus
`/pubsub` now) with a JSON 404. `Stop` currently closes public + internal + hub together.
`StopPublic` therefore snapshots and clears only the public fields, closes the hub, shuts the public
HTTP server down with a 5 s child context, waits ≤2 s on `publicErr`, and leaves `internalSvc` /
`internalStarted` intact so stage 4 (`Stop`) still has work to do.

## R-13 — Integration harness reuse

`internal/server/server_integration_test.go` already boots a real `daprd` via
`daprhost.NewManager`, a bare git repo via `initBareRepoIT`, dual-port `server.New`, a fake sandbox
engine/launcher/session, and a `dynamicCPAdapter`. The new test reuses those helpers verbatim and
only adds narrowly scoped pieces: a `dynamic_worker` (2 workers) → `merge` fixture, relay-aware
actor registration, a caching backend wrapped in a counting decorator, and a merge reporter on the
adapter. No existing assertions are weakened. `daprd` must be on `PATH` or in `~/.dapr/bin`; when it
is absent the test fails at manager startup with the existing, explicit "not found" error.

## R-14 — Retry-on-miss semantics

A cached snapshot can legitimately lag a newly expanded child node or a freshly published artifact
(the node/artifact is written to the Actor/blob store before the run-event PubSub message is
consumed). One invalidation plus one refetch closes that window without masking a genuine absence:
if the second read also lacks the node/artifact, the handler returns its normal `404`. Only the
three read-through helpers are affected; no write path changes.
