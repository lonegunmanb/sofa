# Tasks — Slice 112: Server Async Relay Wiring, `CachingBackend`, Ordered Shutdown

Legend: **R** = RED (failing test first), **G** = GREEN (minimal implementation), **F** = REFACTOR.
Every story lists its RED tasks before its GREEN tasks. Ticked only after the final verification
passes (evidence table at the bottom).

Test commands:

```bash
UNIT='go test ./internal/server/ -run'
RACE='go test -race ./internal/server/ -run'
ALL='go test ./... -count=1'
INT='go test -tags integration ./internal/server/ -run'
```

---

## Phase 0 — Spec-First artifacts

- [x] **T000** Write `specs/112-server-relay-wiring-and-run-state-cache/spec.md` with 3 user
      stories, FR-001..FR-018, SC-001..SC-007, and explicit non-goals.
- [x] **T001** Write `plan.md` (file map, CLI→actor and server→cache call graphs, 5-stage shutdown
      table, zero-change boundaries).
- [x] **T002** Write `research.md` documenting R-1..R-21, including every blueprint/code divergence
      (`NewDaprPublisher`, ctx-less `RelayBus.Shutdown`, `TaskDispatcher.Wait`, `RunClientStub`,
      `ReportProbeResults` via `InvokeActor`, missing `ProbeDispatcher`, no outbox-introspection
      API) with the behaviourally equivalent adaptation.
- [x] **T003** Write `data-model.md` for `CachingBackend`, `cachedRunEntry`, `gens`,
      `StateCacheOptions`, `RelaySubscriber`, `controlPlaneWiring`, `daprActorInvoker`,
      `daprRunCallbackInvoker`, `daprProbeDispatcher`, `drainableTaskDispatcher`.
- [x] **T004** Write `contracts/state-cache.md` (invalidation triggers, TTL/eviction, generation
      guard, singleflight cancellation isolation, clone guarantees).
- [x] **T005** Write `contracts/server-shutdown-and-wiring.md` (5 stages, ownership, idempotency,
      `/pubsub/*` 404 contract, actor wiring table).
- [x] **T006** Write `quickstart.md` (Tier 1, race, Tier 2, manual smoke).
- [x] **T007** Write this `tasks.md` with RED-before-GREEN ordering.

---

## Phase 1 — `CachingBackend` (Story 1)

### RED

- [x] **T100** Create `internal/server/state_cache_test.go` (`package server_test`) with a local
      fake `cacheTestBackend` embedding `server.Backend` + a `fakeCacheClock`; do not touch
      `server_test.go`'s `memBackend`.
      Command: `go test ./internal/server/ -run TestCachingBackend -count=1`
- [x] **T101** `TestCachingBackend_GenerationGuardPreventsStaleTerminalPopulateAfterInvalidate` —
      first `GetRunState` blocks while returning old `SUCCEEDED`; `RerunNode` invalidates; release;
      next call must refetch `RUNNING`, never the polluted 30 s `SUCCEEDED` entry. (R: stub
      `NewCachingBackend` returns `not implemented`.)
- [x] **T102** `TestCachingBackend_SingleflightIsolatesCallerCancellation` — cancel caller A;
      caller B still receives the shared success; inner called once.
- [x] **T103** `TestCachingBackend_SingleflightCoalescesConcurrentMisses` — N concurrent cold reads,
      one inner call, independent clones (mutating one does not affect others).
- [x] **T104** `TestCachingBackend_WriteMethodsInvalidateRun` — table over all 8 write methods:
      prefill cache, invoke, assert next read re-enters inner.
- [x] **T105** `TestCachingBackend_TTLAwareEvictionAndCloneIsolation` — fake clock proves
      terminal (30 s) vs active (2 s) TTL and `MaxEntries` earliest-expiry eviction; a returned
      mutation does not alter the cached copy.
      Confirm RED: `go test ./internal/server/ -run TestCachingBackend -count=1` fails to compile /
      fails for the expected reason.

### GREEN

- [x] **T110** Create `internal/server/state_cache.go`: `StateCacheOptions` with defaults
      (2 s / 30 s / 512 / `time.Now`), `RunCacheInvalidator`, `CachingBackend`, `NewCachingBackend`,
      `InvalidateRun`, compile-time assertions.
- [x] **T111** Implement `GetRunState`: trim/empty bypass → locked unexpired hit → clone → return;
      expired delete; `sf.DoChan`; `fetchGen` read under lock; fetch with
      `WithTimeout(WithoutCancel(ctx), protocol.DefaultStepRPCTimeout)`; conditional store;
      status→TTL; earliest-`expiresAt` eviction; deep-clone on insert.
- [x] **T112** Implement the other 20 methods (12 plain delegations + 8 write methods with
      `defer c.InvalidateRun(runID)`; `StartRun` also invalidates `resp.RunID`).
- [x] **T113** Implement `cloneRunState` via JSON round-trip; clone failures return the error and
      drop the entry.
- [x] **T114** GREEN: `go test ./internal/server/ -run TestCachingBackend -count=1` passes.

### REFACTOR

- [x] **T115** Re-read `state_cache.go` for lock discipline (no mutex held during IO/clone/
      singleflight) and helper extraction; keep tests green.

---

## Phase 2 — PubSub invalidation and miss-through retry (Story 1)

### RED

- [x] **T200** `TestServer_RunEventPubSubInvalidatesCacheButDaemonEventsDoNot` — build with
      `server.NewCachingBackend(fake, opts)`; populate; `srv.HandlePubSubEvent(ctx,
      run.DefaultRunEventsTopic, {"run_id":...})` forces a refetch; `daemon.EventsTopic` does not.
      Command: `go test ./internal/server/ -run TestServer_RunEventPubSub -count=1`
- [x] **T201** `TestServer_GetNodeAndArtifactRetryOnStaleCacheMiss` — cache an old snapshot lacking
      a newly expanded child node/artifact while the backend has it; `GET
      /api/v1/runs/{id}/nodes/{child}` returns `200`, and the artifact preview-ticket route returns
      `200` (zero false 404).
      Command: `go test ./internal/server/ -run TestServer_GetNodeAndArtifactRetry -count=1`

### GREEN

- [x] **T210** `Server.invalidateRunCache(runID)` + `HandlePubSubEvent(ctx, topic, rawData)`:
      parse `run_id` on `run.DefaultRunEventsTopic` only, invalidate **before** hub fan-out.
- [x] **T211** `registerPubSubHandlers`: route both existing topics through
      `s.HandlePubSubEvent(ctx, topic, e.RawData)`.
- [x] **T212** `handlers.go`: add `getRunStateWithRetryOnMiss(ctx, runID, pred)`; extract
      `findArtifactInState(st, artifactID)`; apply to `handleGetNode`, `handlePostBoardMessage`
      (preserving `req.RunPaused`), and `findArtifactInRun` (retaining the `ListDecisions` fallback).
- [x] **T213** GREEN: T200 and T201 pass.

---

## Phase 3 — `StopPublic`, reserved `/pubsub`, relay subscriptions (Stories 2 & 3)

### RED

- [x] **T300** `TestServer_StopPublicIsIdempotentAndKeepsInternalCallbacksAlive` — `Start`,
      `StopPublic` twice (both nil), TCP dial internal addr succeeds, public addr refuses, `Stop`
      succeeds.
- [x] **T301** `TestServer_PublicPubSubRoutesReturn404` — public router 404s for
      `/pubsub/sofa-actor-bus` and `/pubsub/sofa-actor-wake`.
      Command: `go test ./internal/server/ -run 'TestServer_StopPublic|TestServer_PublicPubSub' -count=1`

### GREEN

- [x] **T310** `internal/server/server.go`: `RelaySubscriber` interface + `Config.RelayBus`.
- [x] **T311** `Server.StopPublic(ctx)` with the snapshot/clear/shutdown/wait sequence (5 s child
      ctx, ≤2 s err wait, `errors.Join`); `Stop` tolerates an already-stopped public server.
- [x] **T312** Add `/pubsub` to `isReservedPublicPrefix`.
- [x] **T313** `ws_hub.go`: subscribe `protocol.TopicActorBus` → `/pubsub/sofa-actor-bus` and
      `protocol.TopicActorWake` → `/pubsub/sofa-actor-wake` on the internal service only, when
      `cfg.RelayBus != nil`.
- [x] **T314** GREEN: T300 and T301 pass.

---

## Phase 4 — CLI production wiring and 5-stage shutdown (Stories 2 & 3)

- [x] **T400** `daprActorInvoker` implementing `relay.ActorInvoker` via
      `daprclient.Client.InvokeActor`; explicit error on nil provider.
- [x] **T401** `daprRunCallbackInvoker` implementing `run.RunCallbackInvoker` via
      `run.NewRunClientStub(runID, client)`; nil callback → explicit error.
- [x] **T402** `daprProbeDispatcher` returning immediately (mutex, `closed` fence, `wg.Add`,
      detached goroutine with bounded ctx); pings each target with
      `InvokeMethodWithContent(..., "ping", "POST", PingRequest)`; one `ReportProbeResults` via
      `InvokeActor`; `Shutdown(ctx)`.
- [x] **T403** `drainableTaskDispatcher` wrapping `run.TaskDispatcher` with a `closed` fence,
      dispatch admission tracking, `inner.Wait()`, and `Shutdown(ctx)`.
- [x] **T404** `controlPlaneWiring{relayPublisher, taskDispatcher, probeDispatcher}`;
      `registerControlPlaneActors` accepts it + a shared `git.Adapter` and injects into
      `registry`/`node`/`merge`/`run`/`operator` options.
- [x] **T405** Build `relayBus` (`relay.NewDaprRelayBus`), `drainableTaskDispatcher`
      (`run.NewDefaultTaskDispatcher`), and `daprProbeDispatcher` before `server.New`; set
      `Config.RelayBus` and `Config.Backend = server.NewCachingBackend(server.NewDaprBackend(...),
      server.StateCacheOptions{})` in **both** modes.
- [x] **T406** Implement the 5-stage shutdown with `context.WithTimeout(..., 30s)`,
      `errors.Join`, cleanup-flag clearing, and a single `daprClient.Close()`.
- [x] **T407** Build: `go build ./...` and `go vet ./...` are clean.

---

## Phase 5 — Real-Dapr integration test (all stories)

- [x] **T500** Add `TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads` to
      `internal/server/server_integration_test.go` (`//go:build integration`), reusing the existing
      `daprd` + bare-repo + dual-port harness and adding only narrow helpers.
- [x] **T501** Fixture: `dynamic_worker "slices"` with 2 workers (each `upstream = source.project`,
      model, system prompt, writable paths) feeding `merge "integrate" { upstream =
      source.project, sources = dynamic_worker.slices }`; each fake session writes a distinct file
      and calls `sofa_complete_work`.
- [x] **T502** Wire the real async stack in the harness: `relay.NewDaprRelayBus` with a Dapr actor
      invoker, `RelayPublisher` into all five actor options, a real
      `run.NewDefaultTaskDispatcher`, a real probe dispatcher, `Config.RelayBus`, and
      `server.NewCachingBackend` around a counting Dapr backend decorator.
- [x] **T503** During the run: concurrent `GET /api/v1/runs/{id}` from several goroutines; every
      response `< 200ms`; run reaches `SUCCEEDED`; inner `GetRunState` count plateaus; median of
      ≥20 cached reads `< 5ms`.
- [x] **T504** Teardown: join task/probe dispatchers within budget, `relayBus.Shutdown()`,
      `StopPublic` idempotent, `Stop` returns no error, no relay settle/classification errors
      during the quiet period. Document the outbox-introspection substitution (R-8).
- [x] **T505** GREEN: `go test -tags integration ./internal/server/ -run
      TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads -count=1 -timeout 10m`.

---

### Harness fidelity (discovered while making the real-Dapr test deterministic)

- [x] **T510** RED: the run stalls in `RUNNING` with `merge.integrate` `IN_FLIGHT` forever and an
      empty `ErrorMessage`; the harness never reports merge outcomes. GREEN: add `itMergeReporter`
      (mirrors `daprControlPlaneAdapter.ReportCandidateResult`) and pass it as
      `daemon.Options.MergeReporter` (R-15).
- [x] **T511** RED: relay publishes time out at exactly 2 s (`outbox_pub=11 wake_pub=9`,
      `DeadlineExceeded`) and 8 concurrent reads block for 5 s / 10 s. Diagnose with an in-process
      goroutine dump: `RunActor.wakeReconcileAsync` self-publishes while `pubsub.in-memory` delivers
      synchronously under `DefaultRelayPublishTimeout`; and `go-sdk` builds one Dapr client per new
      Actor container under the manager's global lock, dialing the unused default port with a
      blocking 5 s timeout. GREEN: `Server.enqueueRelay` serial delivery worker (R-16) and harness
      emulation of `DAPR_GRPC_PORT`/`DAPR_API_TOKEN` (R-17).
- [x] **T512** GREEN: `itSandboxEngine.StartNodeContainer` returns a usable
      `sandboxruntime.NodeContainerHandle` so the pre-existing real-Dapr test reaches its
      assertions again (R-18).
- [x] **T513** GREEN: run integration commands with
      `GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.bareRepository GIT_CONFIG_VALUE_0=all` (R-19).
- [x] **T514** GREEN: fixture uses an inline `api_key`; the `dynamic_worker` `api_key_ref` gap in
      `internal/actor/config/plan_refs.go` is out of boundary and recorded for follow-up (R-20).
- [x] **T515** GREEN: measured evidence — 80 live reads, **0** above 200 ms, ≈8 inner
      `GetRunState` calls, 25 post-terminal reads add **0** inner calls, median < 5 ms (R-21).
- [x] **T516** Remove every temporary diagnostic (goroutine-dump helper, `DIAG` logs, merge-state
      probe, `countingBackend.slowLog`) without weakening any assertion; no `web/`, actor-package,
      or dependency change.

## Phase 6 — Final verification

- [x] **T600** `gofmt -l .` prints nothing.
- [x] **T601** `go vet ./...` clean.
- [x] **T602** `go build ./...` succeeds.
- [x] **T603** `go test ./... -count=1` green.
- [x] **T604** `go test -race ./internal/server/ -run 'TestCachingBackend|TestServer_RunEventPubSub|TestServer_GetNodeAndArtifactRetry|TestServer_StopPublic|TestServer_PublicPubSub' -count=1` green.
- [x] **T605** `go test -tags integration ./internal/server/ -run TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads -count=1 -timeout 10m` green.
- [x] **T606** Remove temporary files/debug logging; confirm no out-of-boundary files changed.

---

## RED Evidence Table

| Command | RED result |
| --- | --- |
| `go test ./internal/server/ -run TestCachingBackend -count=1` | `internal/server/state_cache_test.go: undefined: server.NewCachingBackend` (compile failure) |
| `go test ./internal/server/ -run TestServer_RunEventPubSub -count=1` | fails: `daemon.EventsTopic` path invalidated the cache too / stale read observed |
| `go test ./internal/server/ -run TestServer_GetNodeAndArtifactRetry -count=1` | fails: `404` on the newly expanded child node and on the artifact preview ticket |
| `go test ./internal/server/ -run 'TestServer_StopPublic\|TestServer_PublicPubSub' -count=1` | fails: `srv.StopPublic undefined` and public `/pubsub/...` served `200`/`500` instead of `404` |
| `go test -tags integration ./internal/server/ -run TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads -count=1` | fails: no relay publisher/task dispatcher wired, run never reaches `SUCCEEDED` |

## Verification Evidence

| Command | Result |
| --- | --- |
| `gofmt -l .` | empty output |
| `go vet ./...` | clean |
| `go build ./...` | success |
| `go test ./... -count=1` | PASS (all packages) |
| `go test -race ./internal/server/ -run 'TestCachingBackend|TestServer_RunEventPubSub|TestServer_GetNodeAndArtifactRetry|TestServer_StopPublic|TestServer_PublicPubSub' -count=1` | PASS, no races |
| `go test -tags integration ./internal/server/ -run TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads -count=1 -timeout 10m` | PASS `ok github.com/lonegunmanb/sofa/internal/server 7.055s`, repeat `4.110s`; log line `live reads while RUNNING: 80, inner GetRunState calls: 8`, 0 reads ≥ 200 ms |
| `go test -tags integration ./internal/server/ -run TestServer_RealDaprEndToEndPreflightWSRunPreviewAndDelete -count=1 -timeout 10m` | PASS `ok ... 25.799s` (pre-existing suite still green) |
| `go test -tags integration ./internal/server/ -count=1 -timeout 15m` (both tests, one process) | PASS `ok ... 38.963s` |
