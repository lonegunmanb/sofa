# Plan: Slice 215c — Delete `internal/legacy` Stack and Transitional Aliases

## 1. Baseline Findings

- `internal/legacy/node`, `internal/legacy/worker/daemon`, and
  `internal/legacy/worker/executor` still exist and are reachable through transitional
  files even after 215b moved shared DTOs to canonical packages.
- Remaining legacy bridges/importers before this slice:
  - `internal/cli/alias_nib.go` → used by `internal/cli/worker_cmd.go` and
    `internal/cli/server_cmd.go`.
  - `internal/examples/minimal_domain/alias_nib.go` → used by its `runtime.go`/components.
  - `internal/legacybridge/alias_nib.go` → used by tests under `internal/actor/run`,
    `internal/server`, and `internal/worker/runner`.
  - `internal/server/alias_nib.go` → documentation-only placeholder.
- `sofa worker` (`internal/cli/worker_cmd.go:141-195`) still constructs the legacy
  `WorkerDaemon`; `sofa server --dev` (`internal/cli/server_cmd.go:588-597,1193-1230`)
  constructs a legacy daemon only to validate options and registers a legacy
  `NodeActor` factory in `registerControlPlaneActors` (`server_cmd.go:1774-1790`).
- The new `nib` stack already provides the replacement surfaces:
  - `nib/worker.TaskWorker` (`nib/worker/worker.go:19`, `nib/worker/types.go:74`)
  - `nib/worker/executor.BuiltinExecutor`
  - `internal/worker/runner.SofaWorkerExecutor` / `SofaMergeTaskExecutor` and
    `runner.NewSofaBuiltinExecutorsWith`
  - embedded wiring in `internal/cli/server_cmd.go:713-865`.

## Old-Path Parity Table

| Old flag / caller / field | New destination |
| :--- | :--- |
| `internal/cli/alias_nib.go`: `legacyNodeActor`, `legacyWorkerDaemon`, `newLegacyNodeActor`, `newLegacyWorkerDaemon` | Deleted; no CLI file imports legacy packages |
| `internal/cli/worker_cmd.go:162` `workerDaemonNew(legacyWorkerDaemonOptions{...})` (`sofa worker` startup) | `internal/cli/worker_cmd.go:156` `workerDaemonNew(workerRuntimeOptions{...})`; `internal/cli/worker_cmd.go:507` `newTaskWorkerFromRuntimeOptions` constructs `nib/worker.TaskWorker` with `runner.SofaWorkerExecutor`, `runner.SofaMergeTaskExecutor`, `nibworker.DaprRegistryClient` and `nibworker.DaprTaskClient` |
| `internal/cli/worker_cmd.go:253-283` `serveStandaloneWorker(... *legacyWorkerDaemon ...)` | `internal/cli/worker_cmd.go:198` `serveStandaloneWorker(... *nibworker.TaskWorker ...)` (called at `worker_cmd.go:186`): `wd.MuxWithAppToken(appToken)`, `wd.Start(ctx)`, banner with `ProcessID()/AppID()/SupportedExecutors()`, graceful `wd.Stop()` |
| `internal/cli/worker_cmd.go:582-584` `var workerDaemonNew = newLegacyWorkerDaemon` | `internal/cli/worker_cmd.go:570` `var workerDaemonNew = newTaskWorkerFromRuntimeOptions` (same injectable seam for startup tests, now typed on `workerRuntimeOptions`) |
| `legacyWorkerDaemonOptions.{AppID,DevMode,AllowHostSandbox,MaxConcurrency,Arch,InitialTaints,TotalMilliCPU,AllocatableMilliCPU,TotalMemoryBytes,AllocatableMemoryBytes,Attributes,Devices,DeviceProbe,DeviceHealthInterval,BlobStore,SandboxEngine,TempDir,PluginDir}` | `workerRuntimeOptions` maps to `nibworker.Options{AppID,Executors,Capacity{MaxConcurrency,Arch,TotalMilliCPU,AllocatableMilliCPU,TotalMemoryBytes,AllocatableMemoryBytes,Attributes,Devices,AllowHostSandbox},Taints,BlobStore}` plus `SofaWorkerExecutor{SandboxEngine,LookupEnv}` |
| `internal/cli/worker_cmd.go` legacy `ActionExecutor/TrapPoller/MergeExecutor/SidecarOpener/NodeExecutor` options | Removed; `nib/worker.TaskWorker` runtime + `BuiltinExecutor` registrations (`sofa.worker.v1`, `sofa.merge.v1`) replace the four-verb executor stack |
| `internal/cli/server_cmd.go:594` `newDevWorkerDaemon(...)` pre-validation call | Removed; `internal/cli/server_cmd.go:714` `newEmbeddedNibWorkPlane` (`:720` `newEmbeddedNibServer`, `:726` `newEmbeddedNibWorker`) and `:765` `newEmbeddedNibWorker` (`:775` `workerDaemonNew(workerRuntimeOptions{...})`) build embedded `nibworker.TaskWorker` through the same runtime-options seam |
| `internal/cli/server_cmd.go:1193-1230` `newDevWorkerDaemon`/`newDevNodeExecutor` legacy factories | Removed; replaced by `internal/cli/server_cmd.go:765` `newEmbeddedNibWorker` / `newEmbeddedSofaExecutors` configuration mapping |
| `internal/cli/server_cmd.go:1774-1790` `registerControlPlaneActors` legacy `NodeActor` factory (`newLegacyNodeActor`) | `internal/cli/server_cmd.go:1723` `registerEmbeddedNibActors` registers generated `nib` actors; `:1786` `newControlPlaneRunActorOptions` (`:1709` caller) wires `run.RunActor` nib dispatch only |
| `internal/cli/server_cmd_test.go` capture assertions (`TotalMilliCPU`, `AllocatableMilliCPU`, `TotalMemoryBytes`, `AllocatableMemoryBytes`, `Attributes`, `Devices`, `AllowHostSandbox`, `InitialTaints`, `DeviceProbe`, `DeviceHealthInterval`) | Preserved against `workerRuntimeOptions` populated by both standalone `sofa worker` and embedded `server --dev` |
| `internal/examples/minimal_domain/alias_nib.go` `nodeActor`/`workerDaemon` aliases | Deleted; `runtime.go:63` `newMiniNodeActor` -> `runtime.go:124`/`mini_node.go:53` `newLocalNodeActor`; `runtime.go:76` `newMiniWorkerDaemon` -> `mini_daemon.go:43` local canonical `workerDaemon` using `internal/actor/run` DTOs |
| `internal/legacybridge/alias_nib.go` `NewNodeActor`/`NewWorkerDaemon` for tests | Deleted; tests migrated to canonical new-stack seams (`nib/worker.TaskWorker`, `nib/actor/gen/task`, `run.RunActor` + fake/stub controller) and legacy-only compatibility scaffolding removed; shared non-legacy `internal/actor/run` integration helpers restored in `run_integration_helpers_test.go` |
| `internal/server/alias_nib.go` placeholder | Deleted |
| `internal/action/runtime/alias_nib.go`, `internal/git/alias_nib.go`, `internal/worker/runner/alias_nib.go` | Already deleted in 215b; verify absence remains |
| `internal/legacy/worker/daemon`: `normalizeWorkerIdentity` default App ID, `snapshotDevices`/`setDevices`/`refreshDeviceHealth`/`deviceHealthLoop` and heartbeat `Devices` snapshot | `nib/worker/worker.go`: `NewTaskWorker` default `AppID = "sofa-worker-" + processID` with explicit `AppID` override, `TaskWorker.Ready()` closed after successful registration, `devices` snapshot guarded by mutex, `deviceHealthLoop` started only when `DeviceProbe != nil` with partial-result `devicehealth.OverlayHealth` overlay, total-failure inventory retention, and heartbeat `Devices: snapshotDevices()`; `nib/worker/types.go` `Options.{DeviceProbe,DeviceHealthInterval,Warnf}` mapped by `internal/cli/worker_cmd.go:507` |
| `internal/legacy/worker/daemon` device health loop tick/timeout constants | `nib/worker/worker.go` `DefaultDeviceHealthInterval` (30s), `DefaultDeviceProbeTimeout` (10s), overridable via `Options.DeviceHealthInterval` |
| `internal/cli/worker_cmd.go` `workerStartup.toolCacheDir` previously passed to both legacy host/container launchers | `workerRuntimeOptions.ToolCacheDir` mapped from `startup.toolCacheDir` at `internal/cli/worker_cmd.go`; `buildSofaRuntimeExecutors` -> `newWorkerSessionLauncher` wires `runner.DispatchSessionLauncher{Host:&HostSessionLauncher{Installer,ToolCacheDir,StartTimeout}, Container:&ContainerSessionLauncher{Installer,ToolCacheDir,StartTimeout}}` on `runner.SofaWorkerExecutor.SessionLauncher` (matching `internal/cli/server_cmd.go:1845` `devSessionLauncher`) |
| `internal/legacy/worker/daemon` `/sidecar_ask`, `/sidecar_get`, `/sidecar_reset` handlers and `sidecar_manager` envelopes | `nib/worker/sidecar.go` wire DTOs + `SidecarManager` over canonical `executor.SessionRegistry` `RecordJSON`; mounted by `nib/worker/handlers.go` `MuxWithAppToken` behind existing app-token `401` and stale-process `409` middleware; host adapter `internal/worker/runner/sofa_sidecar_bridge.go` wired in `internal/cli/worker_cmd.go` factory; REST delegation at `internal/server/handlers.go:247` unchanged |
| `internal/legacy/worker/daemon` durable node-log archive (`NodeLogBlobKey` NDJSON) | `nib/worker/node_log_archive.go` `EventSink` adapter serializing scrubbed `runner.LogEvent` NDJSON to `BlobStore` at `NodeLogBlobKey`, wired through `nib/worker/task_event_sink.go` and `nib/worker/execute.go` task runtime finalization |
| Removed legacy-bridge integration tests in `internal/server/server_integration_test.go`, `internal/actor/run/run_integration_test.go`, `self_host_pipeline_test.go` | Retained behaviors covered on canonical seams by `internal/actor/run/real_node_wakeup_test.go` (`TestRunActor_WakeFailedNodeRefusalLeavesPersistedRunByteIdentical`, `TestRunActor_WakeFailedNodeRejectsDestructiveConversationClear`, `TestRunActor_WakeFailedNodeRejectsStaleEpochAfterWorkerRestart`), `internal/actor/run/serialized_git_integration_test.go` (`TestIntegration_SerializedWorkerSequentialGitChaining`), `internal/actor/run/issue106_nib_integration_test.go`, `internal/actor/run/serialized_worker_test.go`, `internal/actor/run/after_taints_test.go`, `internal/actor/run/orchestration_substrate_test.go`, `internal/actor/run/self_host_pipeline_test.go` (`TestIntegration_SelfHostPipelineFixturePlans`), `internal/server/server_test.go`, `internal/server/state_cache_test.go`, `internal/server/ws_hub_test.go`, and `tests/integration/sofa_dual_mode_test.go` |

## 2. Migration Strategy (Structural-Only)

1. **Delete dead stack**: remove `internal/legacy/**`, `internal/legacybridge/**`, and
   all remaining `alias_nib.go` files.
2. **Migrate `sofa worker` and `server --dev`**: define `workerRuntimeOptions` in
   `internal/cli` (capturing all currently tested capacity/device/taint knobs), construct
   `nib/worker.TaskWorker` with builtin Sofa executors, and route both standalone and
   embedded dev workers through that seam. Keep all CLI flags, validation order, warnings,
   env precedence, and startup behavior unchanged.
3. **Migrate `minimal_domain` example**: rewrite its mini runtime components onto the new
   `nib` substrate/workers so its E2E test continues exercising the same human-in-the-loop
   flow without any legacy actor/daemon.
4. **Migrate or prune legacy-bridge tests**:
   - Keep and migrate all new-architecture behavior/compat tests to canonical packages.
   - Rewrite tests that used legacy only as a harness where feasible with new-stack
     in-process fakes (`nib/worker.TaskWorker` / `RunActor` stubs).
   - Remove only tests that exclusively assert deleted `internal/legacy` internals.
5. **Tighten boundary scan**: update `legacy_decouple_215b_test.go` so it asserts zero
   `internal/legacy` references anywhere in non-spec source/test files (constructing the
   forbidden substring dynamically so the test itself does not trigger a literal search).
6. **Snapshot/gate checks**: update architecture snapshot if the dependency graph test
   flags deleted packages.

## 3. Negative & Adversarial Tests

- `TestSlice215cNoLegacyReferences`: repo-wide scan asserting zero references to the
  deleted legacy path across Go files/tests, and `nib/**` zero `sofa/internal` imports.
- Existing negative CLI tests retained and migrated: invalid `--meta`, reserve,
  `--advertise-ip`, `--nested-virt`, `--taint` rejection before Dapr/side effects, and
  memory/GPU probe degradation with warnings.
- Existing rerun/idempotency and DTO compatibility tests retained
  (`*NodeActorIDEncodingNegativeAndRerun`, decision/interjection negative paths, JSON
  round-trip compat), migrated off legacy construction where they previously used the
  bridge.
- Existing backward-compat CLI/help tests (`--allow-host-sandbox`, `--disable-gpu`,
  `--advertise-ip`, `--nested-virt`, `--taint`, capacity/labels/devices) retained against
  the new `workerRuntimeOptions` seam.

## 4. Verification

- `gofmt -w` on all changed Go files
- `go build ./...`
- `go test ./internal/cli/... ./internal/actor/run/... ./internal/server/... ./internal/worker/runner/... ./internal/examples/minimal_domain/... -count=1`
- `go test ./... -count=1`
- `go run ./cmd/nibboundary ./nib/...`
- `go run ./cmd/hookspurity ./nib/...`
- `go run scripts/check-go-quality.go`
