# Slice 214b Summary — `sofa server` Dual-Mode Wiring and E2E

## Implemented

- **Dual-mode server wiring (`internal/cli/server_cmd.go`)**:
  - Added `--nib-endpoint` flag and `ResolveNibEndpoint` validation (absolute `http://`/`https://` URL with host; trailing slash trimmed; blank keeps embedded `--dev` mode).
  - Rejects `--nib-endpoint` combined with `--taint` as flag misuse before state directory work.
  - **Embedded `--dev` mode**: starts an embedded `nib/server` public listener + dispatcher, a co-located `nib/worker` `TaskWorker` with `sofa.worker.v1` + `sofa.merge.v1`, forwards `--plugin-dir` as `SOFA_PLUGIN_DIR`, mounts worker control handlers on the shared internal chi mux, and registers `TaskActor` + `ProcessRegistryActor` on the shared Dapr/relay stack.
  - **External `--nib-endpoint` mode**: pure control plane; constructs only `nib/client` connected to the external endpoint (no local `TaskActor`, `ProcessRegistryActor`, server, dispatcher or worker).
  - One `nib/client` instance is passed into `internal/server.Config.NibClient`, `run.RunOptions.NibClient`/`DecisionClient`, and `genmerge.Options.TaskClient` in both modes (Iron Rule #10: no in-memory shortcut).
  - Embedded `--dev` still constructs the legacy worker daemon only as a non-started validation shim; it is never started or registered.
- **QC-001 — MCP capacity uses the shared `nib/client`**:
  - Added `nibWorkerLister`, adapting `nib/client.ListWorkers` into `server.WorkerLister` (`Processes`, active `Leases`, `PendingQueue`, `ActiveDrain`).
  - Both `newDevServer` and `newDistributedServer` call `configuredWorkerLister`, so MCP `sofa_cluster_capacity` and the periodic capacity sampler read the shared nib cluster when configured, with the legacy Dapr adapter retained only as fallback.
- **QC-002 — embedded worker retains runtime and scratch settings**:
  - The active embedded `SofaWorkerExecutor` now receives the resolved `devEnvironment.eng` host/container `DispatchEngine` built from `--runtime-bin` and `--temp-dir`.
  - `embeddedTempRootExecutor` injects the resolved node scratch root into empty `SofaWorkerTaskPayload.TempRoot` values before delegating to the live executor, while preserving explicit per-task roots.
- **QC-003 — embedded secret resolution is namespace-scoped and fail-closed**:
  - The resolver fetches the trusted configuration namespace from RunActor metadata via `GetRunState` instead of using the scheduler owner namespace (`sofa`).
  - Owner identity, ref shape, known scope, and duplicate names are validated before any lookup; the owner namespace is fixed to the embedded `sofa` policy.
  - Host-environment fallback uses an independently configured `NamespacePolicy`; request-derived `SharedSources` are gone, so host environment fallback remains constrained to authorized sources.
- **QC-004 — single supervised embedded worker startup**:
  - Removed the duplicate pre-`Start` registration. `observedWorkerRegistry` marks the single `TaskWorker.Start` registration success, allowing `nibWorkPlane.start` to wait synchronously for registration or propagate failure before `StartPublic`.
  - `nibWorkPlane.start` detects an immediate post-registration exit, and `nibWorkPlane.wait` surfaces unexpected worker exit so `runDevServer` shuts down instead of remaining ready without a heartbeat loop.
- **QC-005 — configured logical keys resolve without host-prefix rejection**:
  - The embedded resolver now consults ConfigActor before applying the host-source prefix policy, so run/namespace-configured keys such as `GITHUB_TOKEN` resolve for their permitted scope even when unprefixed.
  - Config hits are accepted by the final `HostResolver` without imposing the host `SOFA_` prefix; config misses are delegated to the independent host-source policy before any environment lookup, so unconfigured unprefixed keys never reach the host environment.
  - Regression tests cover two runs with distinct configured `GITHUB_TOKEN` values resolving only their own `git_cred_helper` value, configured hits avoiding host lookup, unconfigured unprefixed miss rejection before host lookup, authorized `SOFA_` environment fallback, and invalid owner/scope/duplicate rejection before lookups.
- **Unit tests (`internal/cli/server_cmd_test.go`)**:
  - Help exposes `--nib-endpoint`; endpoint validation; `--taint` rejection; malformed endpoint rejected before startup.
  - External mode registers 0 local `TaskActor`/`ProcessRegistryActor` (with `RunActor`/`MergeActor` still registered); embedded mode registers both nib actors; external `newDevNibWorkPlane` builds a client only (`server`/`dispatcher`/`worker` nil).
  - QC regressions cover nib-backed MCP capacity, configured lister selection, non-default runtime/scratch propagation into the active executor, per-run configured secret resolution, unconfigured unprefixed source rejection before host lookup, authorized env fallback, owner/scope/duplicate rejection, single worker registration, registration failure propagation, and unexpected worker exit.
- **Dual-mode E2E (`tests/integration/sofa_dual_mode_test.go`)**:
  - Embedded `--dev` real Run: boots `sofa server --dev`, registers a scripted harness plugin, submits a plan through the API, and asserts `SUCCEEDED`, node `task_id`, outputs, and the `g1-a1` scoped artifact zip containing `payload`.
  - External `--nib-endpoint` real Run: standalone `nib server` + `nib worker --executor-plugin sofa-executor` + `sofa server --nib-endpoint`, submits and verifies a real Run to `SUCCEEDED` with artifacts.

## Verification Evidence

- `go test ./internal/cli/... -run TestServer -count=1` — PASS
- `go test ./internal/cli/... -count=1` — PASS (12.684s)
- `PATH=/tmp/sofa-dapr-bins/linux_amd64:$PATH go test ./tests/integration/... -run TestSofaDualMode -count=1 -v` — PASS (237.221s)
  - `TestSofaDualModeEmbeddedDevRealRun` — PASS (104.97s)
  - `TestSofaDualModeExternalNibEndpointRealRun` — PASS (132.24s)
- `go run ./scripts/check-go-quality.go` (affected-package scope: 1 direct, 2 affected packages) — PASS (`0 issues`; `cmd/sofa` and `internal/cli` tests green)
- `go run ./cmd/nibboundary ./nib/...` — PASS
- `go vet ./...` — PASS
- `gofmt -l internal/cli/server_cmd.go internal/cli/server_cmd_test.go tests/integration/sofa_dual_mode_test.go` — clean

## Host-Side / Environment Notes

- Real dual-mode E2E ran on the host using pinned Dapr v1.19.0 `daprd` and `scheduler` binaries staged in `/tmp/sofa-dapr-bins/linux_amd64` and bare local Git repositories; no external container daemon or nested container runtime was required for these tests.
- Full-repo `SOFA_FULL_QUALITY=1` scans the restored baseline and reports an existing unrelated gofmt difference in `plugins/sofa-harness-codex/internal/server/server.go`; no file outside the Slice 214b file list was modified.
- No `//go:build formal` or `//go:build chaos` tests were modified; no `contracts/actors/*.go` or TLA+ models changed, so TLC re-verification was not triggered.
