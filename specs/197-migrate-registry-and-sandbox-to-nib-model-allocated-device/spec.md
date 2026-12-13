# Feature Specification - Slice 197: migrate registry and sandbox runtime to `nib/model.AllocatedDevice`

## Summary

Switch every `AllocatedDevice` reference owned by the process registry and the sandbox
runtime to the zero-dependency `nib/model` type. The compatibility alias in
`nib/sandbox/spec` remains for legacy callers, but neither the registry DTO/domain nor the
runtime type surface may name that HCL-facing alias.

This is a structural Stage B migration. It changes no scheduler decision, lease accounting,
wire shape, TLA+ transition, or sandbox flag.

## Goals

- `nib/actor/registry`, `nib/actor/registry/domain`, and `nib/sandbox/runtime` import
  `github.com/lonegunmanb/sofa/nib/model` directly for `AllocatedDevice`.
- Registry and generated registry packages no longer import `nib/sandbox/spec` for device
  types.
- The sandbox runtime keeps its legitimate `SandboxConfig`/nesting dependencies while removing
  all `sandboxspec.AllocatedDevice` references.
- `contracts/actors/registry_spec.go` continues to describe the same generated registry actor;
  regeneration is byte-stable apart from explicitly intended generated output.
- `ProcessRegistry` remains verified at 85,140 distinct states and `MergeRegistryCluster` at
  546 distinct states, with the committed lock unchanged.

## Non-Goals

- No `SupportedExecutors`, `ClosedClaims`, or `ClaimDeadline` protocol work (Slice 202).
- No Actor state-machine, scheduling, placement, or protocol behavior change.
- No removal of the compatibility alias from `nib/sandbox/spec` (Slice 199 owns the HCL strip).
- No edits under `nib/artifact/**`, `nib/harness/**`, `nib/tool/**`,
  `nib/spec/taints.go`, or `tests/chaos/**`.
- No test backdoor, production fake-device branch, or `//nolint` complexity bypass.

## User Stories

### US1 - Registry DTOs carry a pure model device

As an independent `nib` worker/control-plane consumer, I can use registry lease and claim DTOs
without pulling an HCL-facing `AllocatedDevice` definition into the package graph.

Acceptance:
- Registry and domain production files do not import `nib/sandbox/spec`.
- `SlotLease.AllocatedDevices` and `ClaimSlotResp.AllocatedDevices` retain JSON field
  `allocated_devices,omitempty` and contain `[]model.AllocatedDevice` values.
- Existing registry tests and wire round trips remain unchanged.

### US2 - Sandbox runtime renders model devices directly

As a sandbox adapter author, I can pass `[]model.AllocatedDevice` to CDI and host device-env
renderers without depending on the old sandbox-spec alias.

Acceptance:
- No production file under `nib/sandbox/runtime` contains `sandboxspec.AllocatedDevice`.
- CDI flag generation and `CUDA_VISIBLE_DEVICES` derivation are unchanged.
- The runtime still uses `nib/sandbox/spec.SandboxConfig` where its public contract requires it.

### US3 - Generated model and formal evidence do not drift

As a maintainer, I can regenerate the registry Go backend and TLA+ artifacts and observe no
semantic or lock drift caused solely by the type-import migration.

Acceptance:
- `sofa-spec-gen --go-out nib/actor/gen/registry` succeeds.
- Regenerated TLA+ files are byte-identical to the committed artifacts.
- `proofs.lock.json` keeps `ProcessRegistry.distinct_states == 85140` and
  `MergeRegistryCluster.distinct_states == 546`.

## Functional Requirements

- FR-001: `AllocatedDevice` has exactly one definition, `nib/model.AllocatedDevice`; migrated
  code must use that import path directly.
- FR-002: Registry and domain packages must have zero direct import of
  `github.com/lonegunmanb/sofa/nib/sandbox/spec` after this slice.
- FR-003: Sandbox runtime production files must contain zero selector reference to
  `AllocatedDevice` through an import of `nib/sandbox/spec`.
- FR-004: JSON tags, ordering, cloning, validation, and zero-value behavior of allocated-device
  fields remain unchanged.
- FR-005: Generator output under `nib/actor/gen/registry` is produced only by
  `cmd/sofa-spec-gen`, never by hand editing.
- FR-006: The Stage 13 dependency snapshot may change only for the intended import-edge
  migration; `[NIB001]` remains green.

## Success Criteria

- `go test ./tests/arch -run 'Slice197|NibDependencyGraphSnapshot' -count=1` passes with an
  updated intended snapshot.
- `go run ./cmd/hookspurity ./nib/...` is clean.
- `go run ./scripts/check-go-quality.go` passes, including gofmt, `go vet ./...`,
  `nibboundary ./nib/...`, `golangci-lint` (`funlen <= 80`, `gocognit <= 30`), and
  `go test ./... -count=1 -p 1`.
- `bash scripts/verify-tla.sh` is either green or, when no container engine is available in
  the execution sandbox, the unavailable host-side step is explicitly recorded while the
  regeneration/lock comparison and formal-test compilation are verified.
- No forbidden/parallel-owned path is modified.
