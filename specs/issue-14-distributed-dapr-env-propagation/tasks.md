# Tasks: `issue-14-distributed-dapr-env-propagation`

Dependency-ordered. Every RED task precedes its GREEN counterpart, per Constitution II.

## Phase 1 — Specification (Constitution I)

- [x] T001 Author `specs/issue-14-distributed-dapr-env-propagation/spec.md` (FR-001..FR-006,
      US-1..US-3, SC-001..SC-004).
- [x] T002 Author `research.md` with the `dapr/go-sdk` `NewClient()` environment-only
      resolution trace and the RED evidence.
- [x] T003 Author `data-model.md` (`distributedServerConfig.DaprAPIToken`,
      `daprProcessEnvOverrides`, `setProcessEnv` restore contract) and `contracts/env.md`.
- [x] T004 Author `plan.md` with the per-file change list and Constitution Check I–VI.
- [x] T005 Author `quickstart.md` (unit + full-suite + manual sidecar verification).
- [x] T006 Append the distributed env-propagation requirement to
      `specs/030-cli-server-worker-apply/spec.md` FR-002 / FR-003.

## Phase 2 — RED: failing tests first

- [x] T007 **(RED)** Extend `internal/cli/server_cmd_test.go` (package `cli_test`) with:
      - `TestDistributedServerExportsDaprGRPCPortWhileRunning`
      - `TestDistributedServerExportsDaprAPITokenFromLookupEnv`
      - helpers `startLoopbackGRPCServer`, `snapshotProcessEnv`, `awaitProcessEnv`,
        `runDistributedServerForTest`, `lockedBuffer`
      Run `go test ./internal/cli/ -run 'TestDistributedServerExports' -count=1 -v`:
      **FAILS** — the distributed server runs while `os.Getenv("DAPR_GRPC_PORT")` stays `""`
      (evidence in `research.md`).

## Phase 3 — GREEN: minimal production change

- [x] T008 Add `DaprAPIToken string` to `distributedServerConfig` and resolve it in the `server`
      `RunE` via `envOrDefault(lookup, "DAPR_API_TOKEN", "")`.
- [x] T009 Add `daprProcessEnvOverrides(grpcPort, apiToken string) map[string]string` emitting
      only non-blank keys.
- [x] T010 In `runDistributedServer`, apply `setProcessEnv(daprProcessEnvOverrides(...))` with
      `defer restore` before `connectExternalDaprClient` / `srv.StartInternal`.
- [x] T011 In `sofa worker`, resolve `DAPR_API_TOKEN` and apply the same override before
      `connectExternalDaprClient(resolvedGRPCPort)`.
- [x] T012 Update the `setProcessEnv` doc comment to cover dev, distributed, and worker modes.
- [x] T013 Re-run the RED tests: **PASS**. Add
      `TestDistributedServerRestoresPreexistingDaprEnv` covering ambient-value restoration and
      the "blank token never clobbers ambient" rule (FR-004); it **PASSES**.

## Phase 4 — REFACTOR

- [x] T014 Consolidate duplicated override construction into `daprProcessEnvOverrides` (shared
      by distributed server and worker) with no behavior change; keep all tests green.

## Phase 5 — Verification gates

- [x] T015 `gofmt -l .` prints nothing.
- [x] T016 `go vet ./...` passes.
- [x] T017 `go test ./internal/cli/... -count=1` passes.
- [x] T018 `go test ./... -count=1` passes.
- [x] T019 **(gate fix)** Correct the stale `--init` assertion in
      `internal/sandbox/runtime/podman_test.go` (`TestBuildRunArgsMatrixAndGuards`) that commit
      `0ef520d` invalidated: assert `NotContains("--init")` for `Detached: true` and add a
      non-detached foreground case asserting `--init`. `go run ./scripts/check-go-quality.go`
      exits 0.

## Phase 6 — QC-001 repair: worker propagation tests (TDD-WORKER-COVERAGE)

- [x] T020 **(RED)** Extend `internal/cli/worker_cmd_test.go` (package `cli`) with a
      loopback `dapr.proto.runtime.v1.Dapr` stub (`workerDaprStub`, `startWorkerDaprStub`) so
      `dapr/go-sdk`'s `grpc.WithBlock()` dial and `WorkerDaemon.Start`'s `RegisterProcess`
      succeed deterministically, plus helpers `workerSyncBuffer`, `snapshotWorkerDaprEnv`,
      `workerLookupEnv`, `awaitWorkerDaprEnv`.
- [x] T021 Add `TestWorkerExportsResolvedDaprEnvWhileRunning`: `Options.LookupEnv` supplies
      `DAPR_GRPC_PORT`/`DAPR_API_TOKEN`, the test asserts both are exported into the process
      environment while the worker runs and are unset again after cancellation (US-3/FR-003).
- [x] T022 Add `TestWorkerBlankTokenPreservesAmbientDaprEnv`: a blank resolved token must not
      clobber an ambient `DAPR_API_TOKEN`, and the ambient value must survive shutdown
      (FR-004).
- [x] T023 Add `TestWorkerRestoresDaprEnvAfterConnectionError`: a failed
      `connectExternalDaprClient` (closed loopback port) still restores exactly the pre-run
      environment (SC-003).
- [x] T024 Re-run `go test ./internal/cli/... -count=1`, `gofmt -l .`, `go vet ./...`, and
      `go run ./scripts/check-go-quality.go` (all green; gate exits 0).
