# Tasks: `sandbox { runtime = "host" }` Contract, Host-Relative Paths, and `--dev` Guard (`038-host-sandbox-schema-and-dev-guard`)

**Input**: `specs/038-host-sandbox-schema-and-dev-guard/{spec.md,plan.md}`

**Prerequisites**: `spec.md`, `plan.md`

## Phase 1: Tests First (Red Phase — MUST fail before implementation)

- [x] T001 [US1] Add failing `internal/sandbox/spec/schema_test.go` cases: host without `image`/`network` passes with `network == "host"`; explicit `network = "host"` passes; `image` (including `image = ""`), `mount`, `resources`, `network = "bridge"`, and `network = "none"` each fail with the frozen messages; `runtime = "podman"` without `image` still fails; `Value()` exports `image == ""` for host. Update `TestSandboxBlockDefaultsNetworkToBridge` for the pointer image.
- [x] T002 [US2] Add failing Plan-time host path tests in `internal/worker/spec/worker_test.go`: an explicit `sandbox = sandbox.host_dev` reference makes `${artifact("summary").path}` → `.sofa/artifacts/summary.md`, a defaulted import → `.sofa/imports/defaulted`, and an explicit `path = "in"` → `.sofa/imports/in`, with `Values()["artifact"]` matching; podman stays `/.sofa/...`. Root-singleton binding (where `sandbox` is omitted and injected by the planner) is delivered by `internal/planner` `TestWorkerRootSandboxDefaultResolvesArtifactPaths`.
- [x] T003 [US2] Add the equivalent Plan-time coverage for a `dynamic "worker"` content block bound to a host sandbox via singleton inheritance. The decode-level package (`internal/worker/spec/dynamic_test.go`) requires an explicit `sandbox` reference, so singleton binding is exercised where the real root default is injected: `internal/planner/dynamic_worker_merge_test.go` `TestDynamicWorkerRootSandboxDefaultResolvesArtifactPaths` (artifact, defaulted import, and producer path for host and container, no `sandbox` on the content).
- [x] T004 [US2] Add failing `internal/applyeval/eval_test.go` cases: plan archive round-trip with a Root singleton host sandbox plus a deferred worker and a deferred `dynamic_worker`, asserting the re-evaluated prompts, `Imports["in"].ImportPath` and `Artifacts[...].ArtifactPath` contain `.sofa/artifacts/summary.md` / `.sofa/imports/in`; a podman control case keeps `/.sofa/...`. Delivered as `TestEndToEndRootSandboxSingletonInheritsRelativePaths` (the explicit-binding variant is `TestEndToEndHostSandboxRelativeArtifactPaths`).
- [x] T005 [US3] Add failing `internal/server/server_test.go` cases: non-dev `POST /api/v1/runs` returns `422` with `sandbox runtime "host" is only allowed in single-node "sofa server --dev" mode` for a root host plan and for a host sandbox declared inside a nested `module` plan; `DevMode: true` allows the run.
- [x] T006 [US3] Add failing `internal/worker/daemon/daemon_test.go` cases: `DevMode: false` rejects `start_node` when `sandboxes` (worker or `qc`) contains `Runtime == "host"` and rejects `run_merge_candidate` when `Sandbox.Runtime == "host"`; `DevMode: true` still schedules both.
- [x] T007 [US3] Add failing `internal/cli/server_cmd_test.go` cases: `sofa server --help` exposes `--temp-dir`; `cli.DevWorkerTempDir` returns the explicit value when set and `<absStateDir>/worker-tmp` otherwise.
- [x] T008 Run the targeted suites (`./internal/sandbox/... ./internal/worker/spec/... ./internal/applyeval/... ./internal/server/... ./internal/worker/daemon/... ./internal/cli/...`) and confirm every new test fails for the expected reason (compile error for the missing `*string` field / predicate / helper, then assertion failures).

## Phase 2: Implementation (Green Phase)

- [x] T009 [US1] Update `internal/sandbox/spec/schema.go`: `Image *string` with `hcl:"image,optional"`, host runtime acceptance and exclusions in `SandboxConfig.Validate()`, host `network` default, `image = ""` in `Value()`, pointer-aware `SandboxConfig()`.
- [x] T010 [US2] Update `internal/worker/spec/artifact.go`: add `HostArtifactsRoot`/`HostImportsRoot`, `HostPath`/`ArtifactPath`/`ImportPath` helpers, `artifactValueForRuntime`, and `SandboxRuntimeIsHost`.
- [x] T011 [US2] Update `internal/worker/spec/schema.go`: host-aware artifact projector and import locals, `applySandboxRuntime`/`syncImportLocals` after the sandbox binding is resolved in `decodeCore`, re-application in `ExecuteDuringPlan`, host-aware `Values()`.
- [x] T012 [US2] Update `internal/worker/spec/fallback.go` so declared-artifact matching accepts the host path projection.
- [x] T013 [US2] Update `internal/applyeval/eval.go` (`attachWorkerLocals` host flag at the `EvalReadyWorker` and `ProjectDynamicInstance` call sites).
- [x] T014 [US3] Update `internal/server/handlers.go` with the recursive `planHasHostSandbox` guard returning `422` when `!DevMode`.
- [x] T015 [US3] Update `internal/worker/daemon/daemon.go` to reject host sandboxes in `start_node` and `run_merge_candidate` when `!opts.DevMode`.
- [x] T016 [US3] Update `internal/cli/server_cmd.go` with `--temp-dir`, `devServerConfig.TempDir`, `DevWorkerTempDir`, and the embedded daemon wiring.
- [x] T017 [US4] Update `docs/hcl-contract.md` sandbox contract section for `runtime = "host"`, host artifact/import roots, and the single-node `--dev` restriction.

## Phase 3: Verification

- [x] T018 Run `gofmt -l .` (empty output), `go vet ./...`, and `go test ./... -count=1`; fix any regression until all three gates pass.
- [x] T019 Write `specs/038-host-sandbox-schema-and-dev-guard/summary.md` (files changed, tests added with pass evidence, deviations) and `/.sofa/artifacts/summary.md`.

## Phase 4: QC Round 1 Remediation

- [x] T020 [QC-004] Add failing `internal/worker/spec/artifact_test.go` `TestSandboxRuntimeIsHost` covering object/map/non-object/null/unknown/missing-runtime/marked inputs (revealed the `HasAttribute` panic on map values).
- [x] T021 [QC-004] Add failing `TestSandboxBlockHostAcceptsNullImage` and `TestSandboxBlockHostValidationOrder` in `internal/sandbox/spec/schema_test.go` (revealed the generic duplicate-resource error preempting the host exclusion).
- [x] T022 [QC-001] Fix `SandboxRuntimeIsHost` to branch on object vs map types, indexing maps with `cty.StringVal("runtime")`, with known/null/string-type guards.
- [x] T023 [QC-002] Fix `SandboxBlock.ExecuteDuringPlan` to run the host exclusions (image → mount → resources) before the generic at-most-one-resources cardinality check.
- [x] T024 Re-run `gofmt -l .`, `go vet ./...`, and `go test ./... -count=1`.
