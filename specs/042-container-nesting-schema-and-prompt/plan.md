# Implementation Plan: `sandbox { container_nesting { ... } }` HCL Contract, Plan Serialization & System-Prompt Injection (`042-container-nesting-schema-and-prompt`)

**Branch**: `042-container-nesting-schema-and-prompt` | **Date**: 2026-11-29 | **Spec**: [spec.md](file:///workspace/specs/042-container-nesting-schema-and-prompt/spec.md)

## Summary

Add an optional `container_nesting` block to the `sandbox` HCL contract with deterministic default derivation, strict Plan-time validation, lossless `.sofaplan` round-trip (cty encode + decode), and automatic Work/QC system-prompt injection describing the pre-connected nested container engine. No Sidecar engine, named-volume lifecycle, or `trusted-repo` workspace changes are in scope (those are slices `043`/`044`).

## Technical Context

- **Languages / Dependencies**: Go 1.27; `internal/sandbox/spec`, `internal/planner`, `internal/plan`, `internal/actor/run`, `internal/worker/runner`.
- **Testing**:
  - Tier 1: `internal/sandbox/spec/schema_test.go`, `internal/planner/export_test.go`, `internal/worker/runner/prompt_contract_test.go`, `internal/worker/runner/runner_test.go`.
- **Constraints**:
  - Delegate HCL decoding to `golden`/`gohcl`; do not re-implement block registration, meta-attributes, or DAG logic.
  - Keep `SandboxBlock.Value()` `cty.ObjectVal` shape unchanged.
  - Additive, surgical changes only; do not touch `043`/`044`-owned files (`internal/sandbox/runtime/sidecar.go`, `internal/git/cli.go`, `internal/worker/runner/nesting_workspace.go`).
  - Cross-platform: `runtime.GOOS`, `filepath`, `t.TempDir`, `strconv.Quote`; HCL fixtures are OS-independent source strings.

## Constitution Check

- **Principle I (Spec-First)**: `spec.md`, `plan.md`, and `tasks.md` are authored before production edits.
- **Principle II (Strict TDD)**: Every behavior has a Red-first table-driven test in `schema_test.go`, `export_test.go`, or `prompt_contract_test.go`; failures are captured before implementation.
- **Principle III (Pure Core & Real Boundaries)**: Default derivation and prompt rendering are deterministic pure functions; no container/Git boundary is invoked in Tier 1 tests.
- **Principle IV (Runtime Enforcement Over Prompt Trust)**: This slice only *documents* the nested-engine environment in prompts; actual isolation, mount, and network enforcement lands in `043`/`044`.
- **Principle V (Parity & Traceability)**: `ContainerNesting` is persisted in `.sofaplan` and decoded back, so standalone and distributed modes observe identical sandbox semantics.
- **Principle VI (Research-First & Surgical Sizing)**: Verified `encodeSandboxConfig`/`decodeSandboxFromPlanConfig`, `prompt_contract.go` renderers, and `worker_runner.go` wiring before scoping. No `golden` capability is re-implemented.

## File Map

| File | Change |
| --- | --- |
| `internal/sandbox/spec/schema.go` | Constants, `ContainerNestingSpec`, `ContainerNestingBlock`, `SandboxBlock.NestingBlocks`, shared derivation helper, `Validate()` rules, deep-copy `cloneSandboxConfig`. |
| `internal/sandbox/spec/schema_test.go` | Red-first default/override/rejection/deep-copy tests. |
| `internal/planner/export.go` | `encodeSandboxConfig` adds `container_nesting` cty attribute. |
| `internal/planner/export_test.go` | Plan round-trip test asserting 1:1 field preservation. |
| `internal/actor/run/run_actor.go` | `decodeSandboxFromPlanConfig` decodes `container_nesting` back into `SandboxConfig`. |
| `internal/worker/runner/prompt_contract.go` | `ContainerNesting` input field + deterministic Work/QC paragraphs. |
| `internal/worker/runner/prompt_contract_test.go` | Nil/podman/docker prompt tests for Work and QC. |
| `internal/worker/runner/worker_runner.go` | Wire `workSandbox.ContainerNesting` / `qcSandbox.ContainerNesting`. |
| `internal/worker/runner/runner_test.go` | End-to-end SystemPrompt injection assertion. |
| `docs/hcl-contract.md` | `container_nesting` grammar, defaults, compat matrix, mirror/resources rules, privilege invariant. |

## Technical Decisions

- **Derivation helper**: `containerNestingSpec(b *SandboxBlock) (*ContainerNestingSpec, error)` is the single source of truth for defaults and duplicate-block errors, called by both `ExecuteDuringPlan()` and `SandboxConfig()`.
- **Outer runtime matrix**: `podman`/`docker`/`nerdctl` allowed; `host`/`kirk` rejected with the frozen `%q` message. The check runs at the top of `SandboxConfig.Validate()` so the `host` early-return branch cannot bypass it.
- **Shared resources validation**: extract `validateResources(resources *ResourcesSpec) error` so outer and nested resources share byte-identical CPUs/Memory semantics (`sandbox resources cpus must be a positive number` / `sandbox resources memory must use a container memory size`). Only the "one resources block" duplicate messages are prefixed per scope.
- **Plan serialization**: `container_nesting` is a cty object attribute (null when absent) so the generic `cty` messagepack codec preserves it without JSON-tag-only assumptions; `decodeSandboxFromPlanConfig` reconstructs the Go struct.
- **Prompt rendering**: a shared `renderContainerNestingSection` returns `""` for nil and deterministic paragraphs otherwise; Work renders under `## Runtime & Protocol Constraints`, QC under `## Read-Only Audit Environment`.
- **`Value()` compatibility**: `SandboxBlock.Value()` is intentionally left unchanged (no `container_nesting` attribute) because existing consumers read only `address`/`kind`/`name`/`runtime`/`image`/`network`; `SandboxConfig()` carries the nesting spec. `TestSandboxBlockContainerNestingKeepsValueShape` pins the six-attribute shape.
- **JSON tags**: `ContainerNestingSpec` carries explicit `runtime`/`image`/`privileged`/`startup_timeout`/`registry_mirror`/`resources` tags, and `ResourcesSpec` gains `cpus`/`memory` tags (existing Go field names unchanged). `SandboxConfig.ContainerNesting` is tagged `json:"ContainerNesting,omitempty"` so Dapr actor-state payloads written before this slice stay byte-compatible and case-insensitive decoding still accepts legacy `CPUs`/`Memory` keys.
- **`SandboxConfig()` error handling**: the accessor has no error channel, so an unresolvable nesting block yields `nil` there; `ExecuteDuringPlan()` is the authoritative rejection path and always runs before a decoded block is consumed.

## Complexity Tracking

No constitution exceptions required.
