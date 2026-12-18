# Research: Slice 214b QC Rework

## Confirmed Defects

1. **QC-001 — MCP capacity bypasses `nib/client`**
   - `internal/server.Config.Workers` remains the local `daprControlPlaneAdapter` in both
     embedded and external constructors.
   - `MCPWorkerCapacity` and `EventIngestor.StartCapacitySampler` call `cfg.Workers.ListProcesses`,
     which resolves to the local registry actor stub and fails in external mode.
   - Fix: when a `nib/client` is configured, wrap it in a `WorkerLister` adapter backed by
     `nib/client.ListWorkers` and inject it as `Config.Workers` (and keep the local adapter only
     when no nib client is configured).

2. **QC-002 — Embedded worker loses `--runtime-bin` / `--temp-dir`**
   - `prepareDevEnvironment` resolves `runtimeBin` and `tempDir` and builds a Podman/Dispatch
     engine, but `newEmbeddedNibWorker` creates `&runner.SofaWorkerExecutor{}` with only
     `LookupEnv` set.
   - `SofaWorkerExecutor.baseSandboxEngine` then creates an unconfigured Podman engine, and
     `nib_task_bridge` does not forward `TempRoot` into the worker payload.
   - Fix: wire the resolved sandbox engine, runtime binary, and temp/scratch root into the live
     built-in executor path and payload (`NodeExecutionRequest.TempRoot` or equivalent) while
     preserving host/container dispatch.

3. **QC-003 — Embedded secret resolver conflates namespaces and self-authorizes**
   - `configBackedSecretResolver` passes `owner.Namespace` (`"sofa"` from the task owner) to
     `ConfigActor.ResolveForNode`, and constructs `NamespacePolicy` with
     `AllowedNamespaces: []string{owner.Namespace}` and `SharedSources: keys` for every request.
   - The run configuration namespace is `req.Namespace` (e.g. `"dev"`), independent of the
     scheduler owner namespace.
   - Fix: recover the trusted run configuration namespace from run metadata (or the run
     namespace carried alongside the task), evaluate an independently configured authorization
     policy before lookup, resolve config values using that namespace, and keep environment
     fallback inside the authorized source set.

4. **QC-004 — Duplicate embedded worker registration / silent start failure**
   - `nibWorkPlane.start` calls `RegisterOnce` and then launches `worker.Start` in a goroutine
     while discarding its error. `TaskWorker.Start` calls `RegisterOnce` again.
   - Fix: use one supervised startup path that registers once, propagates startup failure before
     the public server becomes ready, and surfaces unexpected worker exit.

## Verification Plan

- Unit tests in `internal/cli/server_cmd_test.go` covering:
  - external MCP capacity reads via `nib/client` with no local registry;
  - embedded executor receives non-default runtime/temp settings;
  - embedded secret resolver uses run namespace and rejects unauthorized sources;
  - embedded worker registration failure prevents readiness and unexpected exit is observed.
- Run `go test ./internal/cli/... -run TestServer`, `go run ./cmd/nibboundary ./nib/...`,
  `go vet ./...`, and `go run ./scripts/check-go-quality.go`.

## Concrete Rework Decisions

- **QC-001**: Add a `nibWorkerLister` consumer-side adapter in `internal/cli/server_cmd.go`
  implementing `server.WorkerLister` by calling `nibclient.Client.ListWorkers`. Inject it as
  `server.Config.Workers` in both `newDevServer` and `newDistributedServer` whenever a nib client
  is present, while retaining `daprControlPlaneAdapter` only as the legacy fallback.
- **QC-002**: Configure the embedded `SofaWorkerExecutor` with the resolved `devEnvironment.eng`
  dispatch engine so both host and container execution retain the selected runtime binary and
  TLS temp root. Inject the resolved scratch directory through a thin `TaskExecutor` wrapper that
  decodes/rewrites the sofa worker payload `TempRoot` before delegating to the live executor.
- **QC-003**: Resolve the run's trusted namespace from RunActor metadata rather than
  `owner.Namespace`; build the `NamespacePolicy` independently from server configuration and
  never add request keys to `SharedSources`; authorize every ref before any config/env lookup,
  and keep environment fallback constrained to the same authorized owner namespace.
- **QC-004**: Remove the pre-registration call from `nibWorkPlane.start`. Give the worker a
  registry observer/decorator that records the result of `TaskWorker.Start`'s single
  `RegisterOnce` call, wait synchronously for startup registration before exposing the public
  server, and supervise the worker loop so unexpected exit is surfaced and cannot leave a ready
  server without a worker.
