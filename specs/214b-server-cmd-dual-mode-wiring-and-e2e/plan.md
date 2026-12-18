# Plan: Slice 214b — `sofa server` Dual-Mode Wiring and E2E

## 1. Current State (Baseline Findings)

- `internal/cli/server_cmd.go`:
  - `--dev` boots embedded `daprhost.Manager`, `server.Server` with
    `registerControlPlaneActors`, and a legacy co-located `daemon.WorkerDaemon`.
  - Non-dev `runDistributedServer` connects to an external Dapr sidecar and still
    registers a local `genregistry.NewProcessRegistryActor` in
    `registerControlPlaneActors`.
  - No `--nib-endpoint` flag.
- `internal/server` (Slice 214a) exposes `Config.NibClient` and
  `NewNibClient(baseURL, token)`; when set, Workers / Decisions / Task state go
  through `nib/client`.
- `internal/actor/run` (Slices 213b–213d) exposes `RunOptions.NibClient`
  (`NibTaskClient`) and auto-detects `NibDecisionClient`; `DecisionClient` covers
  taskless human traps.
- `internal/actor/gen/merge` (Slice 213a) exposes `Options.TaskClient` /
  `TaskEndpoint` + `TaskToken`, and `internal/actor/merge` provides
  `NewNibTaskClient(baseURL, token, httpClient)`.
- `nib/server` provides the standalone work-plane HTTP/WS server, actor host
  (`ActorHostConfig` registering `TaskActor` + `ProcessRegistryActor`) and
  `Dispatcher`.
- `nib/worker` provides `TaskWorker` with `executor.ExecutorRegistry`;
  `internal/worker/runner.NewSofaBuiltinExecutors()` registers `sofa.worker.v1` and
  `sofa.merge.v1` in a `BuiltinExecutor`.
- `cmd/nib` has `nib server` and `nib worker` commands; `cmd/sofa-executor` exports
  the same executors as a process plugin.

## 2. Technical Design

### 2.1 Unified `nib/client` construction

- Add `nibEndpoint string` to `serverCommandConfig` and register
  `--nib-endpoint` on `sofa server`.
- Build one `*nibclient.Client` (or `internal/server.NibClient`) via a helper, then
  pass it to:
  - `server.Config.NibClient`,
  - `run.RunOptions.NibClient`,
  - `genmerge.Options.TaskClient` (via the same client).
- In embedded `--dev` mode, construct `server.NewNibClient(embeddedNibURL, token)`
  once the embedded nib public listener is bound.
- In external mode, construct `server.NewNibClient(cfg.nibEndpoint, nibToken)`.

### 2.2 Embedded `--dev` mode

In-process composition (single embedded `daprd`):
1. Start an embedded `nib/server.Server` sharing the process's Dapr callback/client
   provider and `blob.Store`, registering `TaskActor` + `ProcessRegistryActor`
   (`nib/server.RegisterActors`) and the dispatcher loop.
2. Start a co-located `nib/worker.TaskWorker` with
   `runner.NewSofaBuiltinExecutors()` (`sofa.worker.v1`, `sofa.merge.v1`), using
   Dapr-backed registry/task clients, and serve its control endpoints on a loopback
   listener.
3. Start the `sofa` control plane `server.Server` with `NibClient` pointing at the
   embedded nib public URL, so `RunActor` / `MergeActor` / `internal/server` use
   `nib/client`.
4. Keep the legacy `daemon.WorkerDaemon` out of the embedded nib path if it is replaced
   by the co-located `nib/worker`; preserve required sofa-only worker behaviors via
   `sofa.worker.v1` / `sofa.merge.v1` executors.
5. Preserve the `--dev` zero-config defaults (`state-dir`, `--allow-host-sandbox`,
   taints, scheduler alg, blob store, etc.).

### 2.3 External `--nib-endpoint` mode

- Pure control plane: connect to external Dapr sidecar (or embedded daprd when
  `--dev` is combined) for `sofa` control-plane actors only.
- Do NOT register `TaskActor`, `ProcessRegistryActor`, or any local worker.
- `internal/server`, `RunActor`, `MergeActor` receive the `nib/client` bound to
  `--nib-endpoint`.
- Validate the endpoint URL at startup before any daemon/state work.

### 2.4 End-to-end tests

- `tests/integration/sofa_dual_mode_test.go`:
  - Embedded `--dev`: start the all-in-one process (or in-process harness), submit a
    real plan/run through the REST API, wait for `SUCCEEDED`, verify checkpoint/artifact.
  - External `--nib-endpoint`: start standalone `nib server` + `nib worker` with
    `cmd/sofa-executor` plugin + `sofa server --nib-endpoint`, submit a real plan/run,
    wait for `SUCCEEDED`.
- `internal/cli/server_cmd_test.go`:
  - Flag discoverability (`--nib-endpoint` in help).
  - Endpoint validation (invalid URL rejected before daemon/state work).
  - External mode registers 0 local `TaskActor`, 0 `ProcessRegistryActor`, 0 workers.
  - `--dev` still works with zero config.

## 3. Verification

- `gofmt`, `go vet ./...`
- `go test ./internal/cli/... -run TestServer`
- `go test ./tests/integration/... -run TestSofaDualMode`
- `go run ./cmd/nibboundary ./nib/...`
- `go run ./scripts/check-go-quality.go`
