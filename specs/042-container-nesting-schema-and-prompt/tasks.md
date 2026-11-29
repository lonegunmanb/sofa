# Tasks: `sandbox { container_nesting { ... } }` HCL Contract, Plan Serialization & System-Prompt Injection (`042-container-nesting-schema-and-prompt`)

**Input**: `spec.md`, `plan.md`, `docs/stage5/042-container-nesting-schema-and-prompt.md`

**Prerequisites**: Go 1.27 toolchain; `golden`/`gohcl` decoding available.

**Tests**: MANDATORY. Every story lists failing test tasks before implementation tasks.

## Phase 1: Setup & Investigation

- [x] T001 Re-read `internal/sandbox/spec/schema.go`, `internal/planner/export.go`, `internal/plan/codec.go`, `internal/actor/run/run_actor.go`, `internal/worker/runner/prompt_contract.go`, `internal/worker/runner/worker_runner.go`, `docs/hcl-contract.md`.
- [x] T002 Confirm `golden.Decode` handles nested `container_nesting { resources {} }` blocks without custom decoding.

## Phase 2: User Story 1 — Deterministic Defaults & Overrides (P1)

- [x] T003 [US1] RED: Add `TestSandboxBlockContainerNestingDefaults` (outer `podman`, `nerdctl`, `docker`; empty block) to `internal/sandbox/spec/schema_test.go`; run `go test ./internal/sandbox/spec/ -run ContainerNesting -count=1` and capture the failure.
- [x] T004 [US1] RED: Add `TestSandboxBlockContainerNestingExplicitOverrides` (inner `docker`, `image`, `privileged=false`, `startup_timeout="1m"`, `registry_mirror`, `resources { cpus="2"; memory="4g" }`); capture failure.
- [x] T005 [US1] GREEN: Add constants, `ContainerNestingSpec`, `ContainerNestingBlock`, `SandboxBlock.NestingBlocks`, and `containerNestingSpec` derivation helper in `internal/sandbox/spec/schema.go`; wire into `ExecuteDuringPlan()` and `SandboxConfig()`.
- [x] T006 [US1] REFACTOR: Ensure a single derivation helper backs both call sites; re-run T003/T004.

## Phase 3: User Story 2 — Plan-Time Rejection Matrix (P1)

- [x] T007 [US2] RED: Add `TestSandboxBlockContainerNestingRejections` (duplicate nesting blocks, duplicate nested resources, outer `kirk`/`host`, inner `nerdctl`, blank/whitespace image, invalid/non-positive `startup_timeout`, non-http(s)/userinfo `registry_mirror`, invalid nested resources) to `schema_test.go`; capture failures.
- [x] T008 [US2] RED: Add `TestSandboxConfigValidateContainerNesting` table for direct `SandboxConfig.Validate()` coverage; capture failure.
- [x] T009 [US2] GREEN: Implement `SandboxConfig.Validate()` nesting rules and extract `validateResources` shared helper in `schema.go`.
- [x] T010 [US2] GREEN: Deep-copy `ContainerNesting` and nested `ResourcesSpec` in `cloneSandboxConfig`.
- [x] T011 [US2] REFACTOR: Re-run T007/T008 and existing `TestSandboxConfigValidate` / host ordering tests.

## Phase 4: User Story 3 — `.sofaplan` Round-Trip (P1)

- [x] T012 [US3] RED: Add `TestExportPlanContainerNestingRoundTrip` to `internal/planner/export_test.go`; run `go test ./internal/planner/ -run ContainerNesting -count=1`; capture failure.
- [x] T013 [US3] GREEN: Extend `encodeSandboxConfig` with the `container_nesting` cty attribute in `internal/planner/export.go`.
- [x] T014 [US3] GREEN: Decode `container_nesting` in `decodeSandboxFromPlanConfig` in `internal/actor/run/run_actor.go`.
- [x] T015 [US3] REFACTOR: Re-run T012 and `go test ./internal/plan/... -count=1`.

## Phase 5: User Story 4 — Work/QC Prompt Injection (P1)

- [x] T016 [US4] RED: Add nil/podman/docker prompt tests for `buildWorkRuntimeContractPrompt` and `buildQCRuntimeContractPrompt` to `internal/worker/runner/prompt_contract_test.go`; capture failures.
- [x] T017 [US4] RED: Add `TestWorkerRunnerInjectsContainerNestingIntoWorkPrompt` to `internal/worker/runner/runner_test.go`; capture failure.
- [x] T018 [US4] GREEN: Add `ContainerNesting` fields and `renderContainerNestingSection` in `internal/worker/runner/prompt_contract.go`.
- [x] T019 [US4] GREEN: Wire `workSandbox.ContainerNesting` / `qcSandbox.ContainerNesting` in `internal/worker/runner/worker_runner.go`.
- [x] T020 [US4] REFACTOR: Re-run T016/T017 and existing prompt tests (nil must be byte-identical).

## Phase 6: Documentation & Verification

- [x] T021 [DOC] Document `container_nesting` grammar/defaults, compatibility matrix, `registry_mirror` constraints, nested resources, and main-container unprivileged invariant in `docs/hcl-contract.md`.
- [x] T022 Run `gofmt -l .` (must print nothing).
- [x] T023 Run `go vet ./...` and `go vet -tags integration ./...`.
- [x] T024 Run `go test ./... -count=1`.
- [x] T025 Run `go test ./internal/sandbox/spec/... ./internal/planner/... ./internal/plan/... ./internal/worker/runner/... -count=1`.
- [x] T026 Write `specs/042-container-nesting-schema-and-prompt/summary.md` (files changed, exported API, TDD evidence, gate results, deviations/limitations, prerequisite assumptions).

## Dependencies

- US1 → US2 → US3 → US4 (each builds on the schema added in US1).
- T021–T026 depend on all user stories.
