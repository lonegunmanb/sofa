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
| `internal/legacy/worker/daemon`: `normalizeWorkerIdentity` default App ID, `snapshotDevices`/`setDevices`/`refreshDeviceHealth`/`deviceHealthLoop` and heartbeat `Devices` snapshot | `nib/worker/worker.go`: `NewTaskWorker` keeps the nib library default `AppID = "nib-worker-" + processID` with explicit `AppID` override; the sofa CLI adapter `internal/cli/worker_cmd.go:newTaskWorkerFromRuntimeOptions` supplies the sofa compatibility default `"sofa-worker-" + processID`; `TaskWorker.Ready()` closed after successful registration, `devices` snapshot guarded by mutex, `deviceHealthLoop` started only when `DeviceProbe != nil` with partial-result `devicehealth.OverlayHealth` overlay, total-failure inventory retention, and heartbeat `Devices: snapshotDevices()`; `nib/worker/types.go` `Options.{DeviceProbe,DeviceHealthInterval,Warnf}` mapped by `internal/cli/worker_cmd.go:507` |
| `internal/legacy/worker/daemon` device health loop tick/timeout constants | `nib/worker/worker.go` `DefaultDeviceHealthInterval` (30s), `DefaultDeviceProbeTimeout` (10s), overridable via `Options.DeviceHealthInterval` |
| `internal/cli/worker_cmd.go` `workerStartup.toolCacheDir` previously passed to both legacy host/container launchers | `workerRuntimeOptions.ToolCacheDir` mapped from `startup.toolCacheDir` at `internal/cli/worker_cmd.go`; `buildSofaRuntimeExecutors` -> `newWorkerSessionLauncher` wires `runner.DispatchSessionLauncher{Host:&HostSessionLauncher{Installer,ToolCacheDir,StartTimeout}, Container:&ContainerSessionLauncher{Installer,ToolCacheDir,StartTimeout}}` on `runner.SofaWorkerExecutor.SessionLauncher` (matching `internal/cli/server_cmd.go:1845` `devSessionLauncher`) |
| `internal/legacy/worker/daemon` `/sidecar_ask`, `/sidecar_get`, `/sidecar_reset` handlers and `sidecar_manager` envelopes | `nib/worker/sidecar.go` wire DTOs + `SidecarManager` over canonical `executor.SessionRegistry` `RecordJSON`; mounted by `nib/worker/handlers.go` `MuxWithAppToken` behind existing app-token `401` and stale-process `409` middleware; `nib/worker/sidecar_lifecycle.go` reserves same-role claims before `Open` (`ErrSidecarBusy`), fences late opens across reset/cleanup/role-switch, arms the single-close idle timer, and dynamically scrubs task secrets with holdback streams plus history/terminal projections; `nib/worker/adapters.go` `DaprSidecarEventSink` publishes `sofa.node.sidecar` frames with `timestamp`/source/fork/turn identities and both `internal/cli/worker_cmd.go:179` standalone and `internal/cli/server_cmd.go:799` embedded factories wire it; host adapter `internal/worker/runner/sofa_sidecar_bridge.go` restores `SidecarOpenRecord` launch context; REST delegation at `internal/server/handlers.go:247` unchanged |
| `main` PR #113 `nib/worker/sidecar_handlers.go` duplicate `handleSidecar{Ask,Get,Reset}` stateless handlers vs 215c `nib/worker/handlers.go` `SidecarManager` handlers | Unified in `nib/worker/sidecar_handlers.go`: `TaskWorker.hasLiveSidecarOpener` dispatches to 215c `SidecarManager` (`Ask`/`Get`/`Reset` + `validateSidecarIdentity`/envelopes) when a live `SidecarOpener` is configured (production `internal/cli/worker_cmd.go:600` `buildWorkerSidecarOpener`), and to the PR #113 stateless registry projection (`statelessSidecarAsk/Get/Reset`, `sidecarRegistryFor` with exact `sidecarOwnerMatchesNode`) when no opener is configured; duplicate methods removed from `nib/worker/handlers.go` |
| `internal/worker/runner.ClosedSidecarOpener` (removed by main's deadcode pass, referenced by 215c `sofa_sidecar_bridge.go:42`) | Restored in `internal/worker/runner/sofa_sidecar_bridge.go` as fail-closed default returning `ErrSidecarUnsupported` |
| `scripts/deadcode-allowlist.txt` stale `internal/legacy/*` entries (28 lines from `main` merge) plus newly unreachable Stage-2 sofa runtimes under `main`'s deadcode gate | Removed all `internal/legacy` entries and updated header comment; appended justified `Stage-2 sofa runtime/API surface retained for tests and embedded callers` exceptions for the post-215c reachable set (619 total allowlisted unreachable functions); `check-go-quality.go` deadcode gate passes |
| `internal/gatequality/deadcode_test.go` fixture literals `internal/legacy/old.go` triggering repo-wide 215c scan | Replaced with neutral synthetic path `internal/oldpkg/old.go` preserving test semantics and zero legacy references |
| `internal/legacy/worker/daemon` durable node-log archive (`NodeLogBlobKey` NDJSON) | `nib/worker/node_log_archive.go` `EventSink` adapter serializing scrubbed `runner.LogEvent` NDJSON to `BlobStore` at `NodeLogBlobKey`, bounded to a 16 MiB primary spool plus 1 MiB structural-metadata reserve, 4 MiB reasoning sub-quota, explicit truncation markers and intact structural frames; finalized through `nib/worker/daemon.RetryPolicy.ArchiveSpool` so transient PUT errors retry and exhausted failures surface; wired through `nib/worker/task_event_sink.go` and `nib/worker/execute.go` task runtime finalization, including a task-scoped `TaskBlobStore` fallback when no global store is configured |
| `sofa worker` default Dapr App ID (`sofa-worker-<process_id>`, flag > `APP_ID` env > generated default) | `internal/cli/worker_cmd.go:157-169` `startStandaloneWorker` resolves one `processID := uuid.NewString()` and honors flag > `APP_ID` env > `sofa-worker-<processID>` default; passes both explicit `ProcessID` and `AppID` into `workerRuntimeOptions`; `internal/cli/worker_cmd.go:602-609` repeats the same single-ID derivation for direct factory callers while `nib/worker/worker.go:52-54` keeps the direct `nib.NewTaskWorker` default `nib-worker-<processID>` unchanged |
| Legacy worker zero-credential task-scoped presigned blob store (`TaskBlobStore` per `(run_id, node_addr, epoch)`) | `internal/cli/worker_task_blob.go:30` `newEnvTaskBlobStoreResolver` (standalone/fallback via `SOFA_SERVER_ADDR`/`SOFA_API_TOKEN`) and `:44` `newTaskBlobStoreResolver` (embedded nib HTTP client) build `:53` `newTaskScopedPresignedStore` with `taskScopedBlobMinter`: `:78` authorizes only the exact `runner.NodeLogBlobKey(runID,nodeAddr,epoch)` before `:100` `PresignBlob` GET/HEAD/PUT mint calls; wired through `internal/cli/worker_cmd.go:189,635` and `internal/cli/server_cmd.go:724-726,776-778,795`; `internal/cli/worker_cmd.go` `workerRuntimeOptions.TaskBlobStore` maps to `nibworker.Options.TaskBlobStore` (`nib/worker/execute.go` fallback when global `BlobStore` is nil); `nib/worker/node_log_archive.go:99-102` `Emit` no-ops without buffering when the resolved store is nil, preserving live event delivery |
| Removed legacy-bridge integration tests in `internal/server/server_integration_test.go`, `internal/actor/run/run_integration_test.go`, `self_host_pipeline_test.go` | Retained behaviors covered on canonical seams: real API preflight/write-only secret/WS fan-out/preview/delete with concurrent public reads during live streaming by `internal/server/canonical_api_qc_test.go` (`TestSlice215cCanonicalAPIEndToEndPreflightWSRunPreviewAndDelete`) plus `internal/server/server_test.go`, `state_cache_test.go`, `ws_hub_test.go`, `nib_task_events_test.go`; concurrent generated actor/read/stream coverage by `internal/actor/gen/merge/merge_test.go`, `merge_integration_test.go`, `internal/actor/run/run_test.go` (`TestRunActor_StaticToDynamicWithModuleParallelismStreamingMergeAndOutputs`), and `internal/server/state_cache_test.go`; wake refusal byte-identical state, failed-sibling target-only recovery and stale-epoch fencing by `internal/actor/run/real_node_wakeup_test.go` plus `internal/actor/run/run_test.go`; restart/epoch takeover by `publication_fault_test.go`, `publication_epoch_test.go`, `branch_sync_test.go`, `track3d_bare_repo_integration_test.go`, and `anchor_integration_test.go`; after-chain Git/pause/probe reminders by `serialized_git_integration_test.go` (`TestIntegration_SerializedWorkerSequentialGitChaining`), `serialized_worker_test.go`, `after_taints_test.go`, `pause_resume_queue_test.go`, `pause_single_test.go`, `pause_grace_test.go`, `nib_task_bridge_runactor_test.go`, `run_actor_test.go`, and `internal/action/runtime/git_push_handler_integration_test.go`; two-slice PR progression (slice-0 PR create/merge, rework update not reopen, downstream visibility, slice-1 create/merge, final tree) by `internal/action/runtime/two_slice_pr_progression_test.go` (`TestSlice215cTwoSlicePRProgression`) and `internal/action/runtime/github_pr_handler_test.go` (`TestGitHubPRActionCreatesThenUpdatesPR`); shared non-legacy `internal/actor/run` helpers retained in `run_integration_helpers_test.go` |
| QC-001 legacy sidecar fork diagnostic serialization | `nib/worker/sidecar_lifecycle.go` `forkClaimSession` scrubs opener diagnostics through `mapSidecarOpenError`/`scrubSidecarError` while preserving known business `code` (`UNSUPPORTED_CAPABILITY`, `SESSION_NOT_FOUND`, busy/reset); regression tests in `nib/worker/sidecar_qc_round3_test.go` |
| QC-002/QC-003/QC-004 legacy node-scoped blob mint (`TaskBlobURLMinter` / `RemoteNodeControlPlane.MintScopedBlobURL`) | `internal/cli/worker_task_blob.go` `newEnvTaskBlobStoreResolverWithProvider` / `newTaskBlobStoreResolverWithProvider` keep lazy credential-free Dapr scoped minting for unchanged Sofa worker deployments, add HTTP `POST /api/v1/blobs/presign` fallback through the canonical `internal/server/blob_routes.go` routes, enforce the full task allowlist (own node logs, own artifacts, own current-epoch checkpoint writes, own-run plan and assigned imports/checkpoints/prior checkpoints) and authoritative live assignment fence (`MintScopedBlobURL`/`GetState` epoch, active, manually paused/terminal) on every mint; wired by `internal/cli/worker_cmd.go:startStandaloneWorker` and `internal/cli/server_cmd.go:newEmbeddedNibWorker`; regression tests in `internal/cli/worker_task_blob_qc_test.go` |
| QC-005 legacy worker `TaskBlobStore`/node-log archive/SidecarManager adaptation inside generic nib `TaskWorker` | `nib/worker/types.go` `Options.SofaTaskAdapter` gates Sofa-only node-log archive and task adaptation; generic nib worker keeps stock executor event delivery with zero Sofa-shaped writes (`nib/worker/qc215c_task_adapter_test.go`); Sofa CLI/embedded factories opt in through `internal/cli/worker_cmd.go:newTaskWorkerFromRuntimeOptions`; removed out-of-scope `.qc_work_snapshot.tmp` |
| QC-006 deleted legacy-bridge integration fixtures | Ported canonical cross-component scenarios: `internal/actor/run/qc215c_canonical_coverage_test.go` (`TestQC215cCanonicalAfterChainGitPushPauseResume`, `TestQC215cCanonicalRestartRecoveryAcrossEpochTakeover`, `TestQC215cCanonicalProbeTrapWaitsThenSettlesAfterReminder`), `internal/actor/run/qc215c_self_host_run_test.go` (`TestQC215cCanonicalSelfHostTwoSliceRunProgression`), and `internal/server/qc215c_async_relay_test.go` (`TestQC215cCanonicalAsyncServerConcurrentReadsAndRepeatableDrain`); existing `internal/action/runtime/two_slice_pr_progression_test.go` retained |
| QC-007 active tooling reference to deleted `internal/legacy` path | `.agents/skills/slice-sizing/SKILL.md:47` example updated to `internal/cli`; historical `docs/**` and `specs/**` references remain documentation only |
| Legacy `WorkerDaemon` Dapr `execute_action`/`poll_trap` routes dropped with legacy deletion | Restored in `internal/cli/worker_one_shot_routes.go:36` `workerOneShotRoutes` (`register` at `:72`, handlers `:87`/`:238`, validation `:141`/`:297`); mounted on standalone `wd.MuxWithAppToken` by `internal/cli/worker_cmd.go:208` + `serveStandaloneWorker` `:282-284` and on embedded internal chi mux by `internal/cli/server_cmd.go:899` `newEmbeddedNibWorkerWithRoutes` + `:1240/1270` `mountNibWorkerHandlers`/`newDevServer` |
| Legacy `WorkerDaemon` one-shot container execution (`ActionContainerRunner`, `NewOneShotContainerRunner`, `defaultActionContainerExec`) | `internal/cli/worker_one_shot_container.go:24` `ActionContainerExecFunc`, `:28` `OneShotContainerRunner`, `:37` `NewOneShotContainerRunner`, `:44` `RunOnce`, `:124` `defaultActionContainerExec`; selected by `internal/cli/worker_one_shot_routes.go:215` `containerRunnerFor` via `ExecutionEnv.ContainerFor` |
| Legacy `WorkerDaemon` slot-lease device lookup for one-shot actions/probes (`resolveOneShotDevices`, `leaseKeyForNode`) | `internal/cli/worker_one_shot_devices.go:73` `resolveOneShotDevices` + `:61` `leaseKeyForNode` + `:26` `leaseListerFromRegistry`/`daprLeaseLister` (via `runner.ListSlotLeases`); wired at `internal/cli/worker_one_shot_routes.go:59` and used by action/poll env at `:176`/`:329` |
| Legacy `WorkerDaemon` `poll_trap` redaction (`pollTrapRedactor`, `[REDACTED]` min length 3, typed output redaction) | `internal/cli/worker_one_shot_redact.go:13` `pollTrapRedactor`, `:39` `redactValue`, `:63` `redactError` preserving `errors.Is`, `:89` `redactPollTrapDetails`; wired at `internal/cli/worker_one_shot_routes.go:260-286` |
| Legacy action/poll request secret ref resolution and validation env parity | `internal/cli/worker_one_shot_routes.go:376` `redactorForAction`/`actionSecretRefs`, `:394` `pollTrapSecretRefs`, `:413` `secretValues` (sorted/deduped, longest-first, `os.LookupEnv` fallback); action env `:167` excludes poll blob store and preserves host-gate validation |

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
