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

## R-15 — `daemon.Options.MergeReporter` is mandatory for merge convergence

`internal/worker/daemon/daemon.go` reports a merge outcome only when
`d.opts.MergeReporter != nil` (`runMergeTask`, ~L1276). With a nil reporter the task simply releases
its slot: the `MergeActor` ticket stays `IN_FLIGHT` forever with an empty `ErrorMessage`, the
`merge.integrate` node never completes, and the run never reaches `SUCCEEDED`. This is silent by
design (best-effort slot release), so it looks like a relay deadlock.

Production passes a reporter in both `internal/cli/server_cmd.go` and
`internal/cli/worker_cmd.go` (`daprControlPlaneAdapter.ReportCandidateResult` →
`merge.NewClientStub(...).ReportCandidateResult`). The integration harness must do the same, so the
new test defines `itMergeReporter` mirroring that adapter exactly. No production code changed: the
gap was purely in the test harness.

## R-16 — `pubsub.in-memory` is synchronous: the server must deliver relay envelopes off the
publisher's turn

`daprhost.WriteComponents` configures `pubsub.in-memory` named `sofa-pubsub`. An in-memory publish is
delivered **synchronously to the subscriber HTTP endpoint**, so a handler that invokes the target
Actor inline blocks the *publishing* Actor until that turn finishes.

`RunActor.wakeReconcileAsync` (~`run_actor.go:617`) publishes a self-addressed wake from inside its
own turn. With inline delivery the sidecar's POST to `/pubsub/sofa.actor.wake` invokes the same Run
Actor and waits for the current turn to end, which cannot happen until the publish returns: a
self-deadlock bounded only by `protocol.DefaultRelayPublishTimeout` (2 s), after which the wake is
dropped and the run stalls in `RUNNING`.

`Server` therefore owns a small serial delivery queue:

- `relayDispatchQueueCapacity = 1024` buffered jobs (`relayJob{ctx, event, handler}`);
- `enqueueRelay` starts a single worker via `sync.Once`, pushes the job, and returns to the sidecar
  immediately, preserving FIFO order;
- a *full* queue falls back to inline delivery — correctness (an envelope must reach its target)
  outranks latency under backpressure, and dropping a wake would lose work;
- `Stop` calls `stopRelay(ctx)` (cancel + bounded wait) *before* the internal Dapr app is stopped, so
  every queued envelope is still delivered to a live receiver.

This is behaviourally equivalent to the blueprint's intent (non-blocking, lossless relay delivery)
while being the only variant that works with `pubsub.in-memory`; it is a `Server` concern, so it
lives in `internal/server` and no actor/relay package was modified.

## R-17 — The integration harness must emulate sidecar-injected `DAPR_GRPC_PORT` /
`DAPR_API_TOKEN`

`go-sdk` `actor/manager.NewDefaultActorContainerContext` calls `dapr.NewClient(dialOpts...)` for
**every newly created Actor container, while holding the manager's container-map lock**, and
`NewClient` reads only the process environment (`DAPR_GRPC_PORT`, default `50001`;
`DAPR_API_TOKEN`; dial is `grpc.WithBlock()` with `clientDefaultTimeoutSeconds = 5`).

A `daprd`-hosted app always receives those variables from the sidecar; a Go test process that hosts
the Actor factories in-process does not. Without them the manager dialed the unused default port and
blocked **5 s per new Actor container inside a global lock**, which stalled every concurrent Actor
invocation — measured as two clusters of four simultaneous reads taking 5.00 s and 9.99 s (one and
two containers) and as `stop internal dapr service: context deadline exceeded` (an in-flight Actor
request exceeds the 5 s `http.Server.Shutdown` budget).

The test therefore sets both variables from the started manager (`mgr.GRPCPort()`,
`mgr.DaprAPIToken()`) with `t.Setenv`, guarded by "only if not already set". Afterwards the run
completes in seconds with zero slow reads. This is harness-only fidelity, not a production change.

## R-18 — `itSandboxEngine.StartNodeContainer` must return a usable handle

The pre-existing real-Dapr test registers a fake sandbox engine whose `StartNodeContainer` returned
"(node containers are not supported by the fake integration engine)". Since container-backed node
sandboxes are the default, the pre-existing test failed before reaching any assertion. The fake now
returns `sandboxruntime.NodeContainerHandle{ContainerName: spec.ContainerName}` — the same handle
shape the runtime expects — so the existing assertions run unchanged.

## R-19 — Host git `safe.bareRepository = explicit`

The workspace host sets `safe.bareRepository = explicit`, which makes `git --git-dir`-style access to
the test's bare repository fail ("not a git repository" / dubious ownership). Integration commands
must be run with

```bash
GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.bareRepository GIT_CONFIG_VALUE_0=all \
  go test -tags integration ./internal/server/ -run ... -count=1 -timeout 10m
```

This is an environment constraint, not a repository defect; `quickstart.md` records it.

## R-20 — `dynamic_worker` children lose their model-provider `api_key_ref`

`internal/actor/config/plan_refs.go` `collectWorkerRefs` treats a worker that sets `upstream` (or
`source_url`) as "explicitly configured", which suppresses the model-provider reference collection,
so a `dynamic_worker` child gets an empty `RequiredEnvKeys` and the node fails with
`api_key_ref environment variable "GEMINI_API_KEY" is not set`. The fixture therefore uses an inline
`api_key` on the model provider. The defect is out of this slice's file boundary and is recorded
here for a follow-up slice instead of being "worked around" in production code.

## R-21 — Read-latency and cache-hit evidence

With R-16 and R-17 in place the test observes:

- 80 concurrent `GET /api/v1/runs/{id}` reads during `RUNNING`, **every one < 200 ms** (previously
  8 of them exceeded 200 ms, up to 9.99 s);
- inner `GetRunState` calls ≈ 8 for 80 reads, i.e. most reads are served from the cache;
- after `SUCCEEDED`, 25 sequential reads add **zero** inner calls and their median latency stays
  under 5 ms (the terminal TTL is 30 s).

The 25-read batch is preceded by a 1 s settle so an in-flight terminal `sofa-run-events` delivery
cannot invalidate the entry mid-batch; this strengthens rather than weakens the evidence, because
the strict `beforeCalls == afterCalls` equality is kept.
