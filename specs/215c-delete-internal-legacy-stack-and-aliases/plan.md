# Plan: Slice 215c — Delete `internal/legacy` Stack and Transitional Aliases

## 1. Baseline Findings

- `internal/legacy/node`, `internal/legacy/worker/daemon`, and `internal/legacy/worker/executor` were the remaining handwritten legacy stack, reachable only through transitional `alias_nib.go` / `internal/legacybridge` files.
- Production callers still constructing legacy surfaces before this slice:
  - `internal/cli/worker_cmd.go` (`sofa worker`) and `internal/cli/server_cmd.go` (`sofa server --dev`) constructed legacy `WorkerDaemon`/`NodeActor` through alias helpers.
  - `internal/examples/minimal_domain` used legacy `NodeActor`/`WorkerDaemon` aliases.
  - Integration tests in `internal/actor/run`, `internal/server`, and `internal/worker/runner` imported `legacybridge`.
- Canonical new-stack surfaces already exist and are the sole destinations:
  - `nib/worker.TaskWorker` (`nib/worker/worker.go`, `nib/worker/types.go`, `nib/worker/handlers.go`)
  - `nib/worker/executor.BuiltinExecutor` and `internal/worker/runner.SofaWorkerExecutor` / `SofaMergeTaskExecutor`
  - generated actors `nib/actor/gen/task`, `nib/actor/gen/registry`, `internal/actor/gen/merge` with `internal/actor/run.RunActor`
  - embedded control-plane wiring in `internal/cli/server_cmd.go` (`newEmbeddedNibWorkPlane`, `newEmbeddedNibWorker`, `mountNibWorkerHandlers`, `registerControlPlaneActors`).

## Old-Path Parity Table

| Old flag / caller / field | New destination |
| :--- | :--- |
| `internal/legacy/node/` (handwritten `NodeActor` + legacy tests) | Deleted. Canonical execution is `internal/actor/gen/merge.NewMergeActor` (`internal/cli/server_cmd.go:1755-1764`) + `run.RunActor` (`internal/cli/server_cmd.go:1782`) + `internal/worker/runner.SofaWorkerExecutor` (`internal/cli/worker_cmd.go:562-640`, `internal/cli/server_cmd.go:836-886`). |
| `internal/legacy/worker/daemon/` (legacy `WorkerDaemon`, heartbeat, routes, device-health loop, node-log archive) | Deleted. Replacement is `nib/worker.TaskWorker` constructed by `internal/cli/worker_cmd.go:562` `newTaskWorkerFromRuntimeOptions` (injectable seam `workerDaemonNew` at `:640`) for standalone `sofa worker`, and `internal/cli/server_cmd.go:836` `newEmbeddedNibWorker` for `server --dev`; worker invocation routes (`/ping`, `/start_task`, `/abort_task`, `/pause_task`, `/sidecar_*`) are mounted by `internal/cli/server_cmd.go:1224` `mountNibWorkerHandlers` via `TaskWorker.Mux()`. |
| `internal/legacy/worker/executor/` (legacy four-verb executor stack) | Deleted. Executors are `internal/worker/runner.SofaWorkerExecutor` and `SofaMergeTaskExecutor` registered through `nib/worker/executor.BuiltinExecutor` (`internal/cli/worker_cmd.go:611`, `internal/cli/server_cmd.go:887`, and canonical test builder `internal/server/server_integration_canonical_test.go:114`). |
| `internal/legacybridge/` (`NewNodeActor` / `NewWorkerDaemon` test bridges) | Deleted. Tests now use canonical actors/TaskWorker: `internal/actor/run/canonical_after_chain_harness_test.go`, `internal/actor/run/restart_recovery_integration_test.go`, `internal/server/server_integration_canonical_test.go`, `internal/server/server_integration_test.go`, and `internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go` (`TestAntiAmnesiaScenario06ReasoningFloodLogArchive` now drives `runner.SofaWorkerExecutor` and asserts emitted harness events, including the 4 MiB reasoning-gate marker). |
| `internal/cli/alias_nib.go` (`legacyNodeActor`, `legacyWorkerDaemon`, `newLegacyNodeActor`, `newLegacyWorkerDaemon`) | Deleted; CLI files have zero legacy imports. `internal/cli/worker_cmd.go:221` `serveStandaloneWorker` serves `*nibworker.TaskWorker` (`MuxWithAppToken`/`Start`/`Stop`); `internal/cli/server_cmd.go:1751` `registerControlPlaneActors` registers canonical `genmerge`/`genregistry`/`gentask` actors only. |
| `internal/examples/minimal_domain/alias_nib.go` (`nodeActor` / `workerDaemon` aliases) | Deleted; `internal/examples/minimal_domain/runtime.go:116` `newMiniNodeActor`, `internal/examples/minimal_domain/mini_node.go:20/61`, and `internal/examples/minimal_domain/mini_daemon.go:24/43` provide self-contained canonical local components integrating with `run.RunActor` (`runtime.go:127`) so `TestMinimalDomainEndToEnd` and slice 215c QC tests stay green. |
| `internal/server/alias_nib.go` and 215c-named aliases `internal/action/runtime/alias_nib.go`, `internal/git/alias_nib.go`, `internal/worker/runner/alias_nib.go` | Absent after deletion; boundary test `internal/actor/run/legacy_decouple_215b_test.go:31` `TestSlice215cNoLegacyStackOrAliases` asserts all removed dirs/files are absent and no Go file references the removed prefixes. |
| `internal/cli/server_cmd.go` legacy `WorkerDaemon` pre-validation and legacy `NodeActor` factory | Removed; `--dev` embedded control plane goes through `internal/cli/server_cmd.go:776` `newEmbeddedNibWorkPlane`, `:836` `newEmbeddedNibWorker`, `:886` `newEmbeddedSofaExecutors`, and `:1751` `registerControlPlaneActors`; `server.Config.NibClient` (`internal/server/server.go:89-92`) shares the canonical nib HTTP client (`internal/cli/server_cmd.go:1252-1270`, `:1561-1581`). |
| Legacy-bridge integration tests in `internal/server`, `internal/actor/run`, `internal/worker/runner` | Rewritten on canonical seams: `TestServer_RealDaprEndToEndPreflightWSRunPreviewAndDelete`, `TestDaprServer_AsyncActorBusStreamingMergeZeroDeadlockAndFastReads` (`internal/server/server_integration_test.go`), `TestOperatorAndRunActor_RealDaprRestartRecoveryAcrossEpochTakeover` (`internal/actor/run/restart_recovery_integration_test.go:90`), and `TestAntiAmnesiaScenario06ReasoningFloodLogArchive` (`internal/worker/runner/anti_amnesia_and_read_loop_integration_test.go:1167`). |
| `internal/gatequality/deadcode_test.go` legacy fixture path | Neutral synthetic fixture `internal/oldpkg/old.go` so the repo-wide scan test itself contains no legacy reference. |
| `.agents/skills/slice-sizing/SKILL.md` stale legacy example path | Updated example to `internal/cli`. |
| `scripts/deadcode-allowlist.txt` legacy entries and post-deletion reachability | Removed all `internal/legacy/*` entries and stale entries; appended justified `Stage-2 sofa runtime/API surface retained for tests and embedded callers` exceptions for the post-deletion reachable set (636 allowlisted unreachable functions), keeping `check-go-quality.go` green. |
| `tests/arch/testdata/nib_dependency_snapshot.json` | Updated via `go test ./tests/arch -run TestNibDependencyGraphSnapshot -update` to reflect deleted legacy packages and import graph. |

## 2. Migration Strategy (Structural-Only)

1. Delete `internal/legacy/**`, `internal/legacybridge/**`, and every remaining `alias_nib.go`.
2. Re-wire `sofa worker` and `server --dev` exclusively through `nib/worker.TaskWorker` + canonical executors while preserving existing CLI flags, validation order, env precedence, capacity/taint/device capture, and graceful shutdown.
3. Migrate `minimal_domain` example and all integration/QC test harnesses off legacy bridges onto canonical `TaskWorker`, generated actors, and `RunActor`/nib HTTP client seams.
4. Tighten `internal/actor/run/legacy_decouple_215b_test.go` into a repo-wide removal/boundary test (constructing search prefixes dynamically so the test file itself is clean), and refresh architecture snapshot/deadcode allowlist.
5. Keep all `nib` protocol types and semantics unchanged.

## 3. Negative & Adversarial Tests

- `TestSlice215cNoLegacyStackOrAliases` (`internal/actor/run/legacy_decouple_215b_test.go:31`): boundary negative scan asserting deleted legacy dirs and all `alias_nib.go` files do not exist, zero Go source references the removed stack, and `nib/` has zero `github.com/lonegunmanb/sofa/internal/` imports (`TestSlice215bNoNibInternalImports`).
- Migrated CLI negative/backward-compat matrix (`internal/cli/worker_cmd_test.go`): invalid `--meta`/reserve/GPU/taint/nested-virt flags fail closed before Dapr, probe degradation warnings preserved, capacity/labels/devices/health-probe capture preserved, Dapr env restoration preserved (`TestWorkerRejectsInvalidFlagsBeforeDapr`, `TestDevServerRejectsInvalidReserveFlags`, `TestWorkerRegistrationCarriesCapacityAndLabels`, `TestDevServerRegistrationCarriesCapacityAndLabels`, `TestServerDevRegistrationCarriesDeviceGroups`, `TestServerDevArmsDeviceHealthProbe`, `TestWorkerRestoresDaprEnvAfterConnectionError`).
- Canonical rerun/epoch/isolation coverage from QC rework: `TestSlice215cQCMatrixRerunAndRework`, `TestSlice215cQCMatrixCheckpointFencingAndBranches`, `TestSlice215cQCMatrixBootstrapInterjections`, `TestSlice215cQCMatrixDecisionValidation`, `TestSlice215cForcePauseFencesLateOutcome` (`internal/examples/minimal_domain/slice215c_qc_test.go`), `TestSlice215cTwoSlicePRProgression` (`internal/action/runtime/two_slice_pr_progression_test.go`).
- Real-Dapr integration tests skip cleanly when no daprd is available; compile-only check with `-tags=integration -run TestNothing` passes for all affected packages.

## 4. Verification

- `gofmt -w` on changed Go files
- `go build ./...`
- `go test ./... -count=1`
- `go test -tags=integration -run TestNothing ./internal/cli ./internal/actor/run ./internal/server ./internal/worker/runner -count=1`
- `go test -tags=integration -run TestAntiAmnesiaScenario06ReasoningFloodLogArchive ./internal/worker/runner -count=1`
- `go run ./cmd/nibboundary ./nib/...`
- `go run ./cmd/hookspurity ./nib/...`
- `go run scripts/check-go-quality.go`
