# Feature Specification: `sandbox` `constraint` / `affinity` / `resources.device` HCL + Host Resource Declarations

**Feature Directory**: `specs/060-sandbox-resources-devices-constraints-hcl/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/060-sandbox-resources-devices-constraints-hcl.md` (verbatim authority)

## Goal

Extend the `sandbox` HCL block so operators can express multi-dimensional scheduling
demand — hard `constraint {}` predicates, soft `affinity {}` preferences, and typed
`resources.device "<name>" {}` requests — and lift the host-runtime ban on `resources` so
a host sandbox can declare the same scheduling intent as a container sandbox.

The decoded intent must survive `.sofaplan` export/load losslessly, schedule slice `066`
can consume it unchanged, and the frozen `sandbox.<name>.Value()` six-attribute shape must
not move.

## Non-Goals

- **No scheduler/registry change.** `ProcessRegistryActor`, `ClaimSlot`, drain reservation
  and node selection are slice `066`; this slice only produces validated spec structs.
- **No host probing.** CPU/memory/NVIDIA/MIG/Apple detection is slices `062`/`063`.
- **No CDI/device mounts.** Slice `065`.
- **No `host` dual-guard change.** The distributed/dev runtime restriction is slice `061`;
  this slice only changes which HCL attributes `host` may declare.
- **No `golden` re-implementation.** Block registration, `gohcl` decoding and `dynamic`
  expansion stay delegated to `golden`.
- **No `container_nesting` device support.** Nested sidecar resources remain CPU/memory
  only.
- **No web/UI change.** No `web/` file is modified.
- **No new module dependency.** `github.com/hashicorp/go-version` and the
  `wontonsched` package are already present.

## User / Operator Stories

### Story 1 (P1) — Declare node-level constraints and affinities

As an operator I can attach `0..N` `constraint {}` and `0..N` `affinity {}` blocks to a
`sandbox` so the scheduler only places work on nodes that satisfy hard requirements and
prefers nodes that match soft preferences.

**Acceptance scenarios**

1. A container sandbox declaring `constraint { attribute = "os" value = "linux" }` and
   `affinity { attribute = "meta.pool" value = "gpu-ci" weight = 50 }` decodes to a
   `SandboxConfig` with exactly those specs, in declaration order.
2. An omitted `operator` becomes `"="` in the spec struct; an explicit operator is kept
   verbatim.
3. HCL interpolation such as `attribute = "${node.os}"` is rejected at plan time with a
   message telling the operator to write the bare name (`os`, `meta.pool`, ...).

### Story 2 (P1) — Request typed devices

As an operator I can declare `0..N` labeled `device "<name>" { count = ..., constraint {} ... }`
blocks inside the OUTER `sandbox.resources {}` so work asks for GPUs by vendor/model with
hard filters and soft preferences.

**Acceptance scenarios**

1. `device "nvidia/gpu" { count = 2 ... }` decodes to `DeviceSpec{Name:"nvidia/gpu", Count:2}`.
2. `count` omitted defaults to `1`; explicit `count = 0` is preserved in the struct and then
   rejected by validation (never silently coerced to `1`).
3. Device names `gpu`, `<vendor>/gpu`, `<vendor>/gpu/<model>` are accepted; `""`, `/gpu`,
   `nvidia//gpu`, `nvidia/gpu/x/y`, and any name whose type segment is not `gpu` are
   rejected.
4. `runtime = "kirk"` plus any `device` block is rejected with a message naming both `kirk`
   and `resources.device`.
5. `container_nesting.resources { device "gpu" {} }` is rejected with exactly
   `sandbox container_nesting resources must not declare device blocks`.

### Story 3 (P1) — Host sandbox may declare resources/constraints/affinities

As an operator of a single-node `sofa server --dev` host sandbox I can declare `resources`,
`constraint` and `affinity` exactly like a container sandbox, while the host-specific bans
on `image`, `mount` and non-`"host"` `network` remain.

**Acceptance scenarios**

1. A host sandbox with `resources { cpus = "8" memory = "32g" device "apple/gpu" {...} }`,
   `constraint { attribute = "os" value = "darwin" }` and an affinity is accepted.
2. A host sandbox that declares `image`, a `mount {}`, a non-`"host"` `network`, or
   `container_nesting {}` is still rejected with the pre-existing messages.
3. A host sandbox with two `resources {}` blocks now reports
   `sandbox must have at most one resources block` instead of
   `sandbox with runtime "host" must not declare resources`.

### Story 4 (P1) — Plan-time validation is the single source of truth

As a maintainer I need every invalid scheduling declaration to fail at plan time with one
deterministic message, so a bad workflow never reaches a worker.

**Acceptance scenarios**

1. Node attributes are restricted to `os`, `arch`, `hostname`, `cpu.model`, `cpu.cores`,
   `memory.total`, `runtime`, or `meta.<non-empty-key>`; device attributes to `vendor`,
   `type`, `model`, `memory`, `is_mig`.
2. `regexp` and `version` operators are compiled/validated at plan time via
   `wontonsched.Constraint.Validate`.
3. `is_set` / `is_not_set` reject a non-empty `value`; every other operator rejects an
   empty `value`.
4. Affinity `weight` must be non-zero and within `[-100, 100]`.
5. Device `count` must be `>= 1`; device name must be non-empty and match the local 1–3
   segment grammar.
6. `SandboxConfig.Validate` and `SandboxBlock.ExecuteDuringPlan` share one helper set, so a
   struct built programmatically is rejected identically to HCL.
7. Device names come exclusively from the mandatory block label; `dynamic "device"` is
   unsupported because `golden` strips the label during expansion.

### Story 5 (P2) — Lossless `.sofaplan` round-trip and frozen `Value()`

As a distributed operator I need scheduling intent exported into `.sofaplan`, loaded by the
worker, and I need the `sandbox.<name>` object used in expressions to stay exactly six
attributes.

**Acceptance scenarios**

1. A container sandbox and a host sandbox both survive
   `ExportPlan → plan.Marshal → plan.Unmarshal`, preserving top-level
   `constraints`/`affinities` and outer `resources.devices` including nested device
   constraints/affinities.
2. Nested `container_nesting.resources` still has only `cpus`/`memory` — no `devices` key.
3. Legacy plans without any of the new attributes decode to empty slices without error.
4. `sandbox.<name>.Value().Type().AttributeTypes()` is exactly `address`, `kind`, `name`,
   `runtime`, `image`, `network` — no new attributes.
5. `dynamic "constraint"` at sandbox level expands natively through `golden` during
   planning. `dynamic "device"` is **unsupported**: `golden` expands dynamic blocks without
   the block label, so a dynamic device loses its required `device "<name>"` label and
   planning fails. Use static labeled `device "<name>"` blocks.

## Frozen Invariants

1. **Single derivation**: block→spec conversion lives in one helper set reused by
   `ExecuteDuringPlan` and `SandboxConfig()`, so defaults (operator `"="`, device count `1`)
   can never drift.
2. **Vertex-only attribute surface**: `sandbox.<name>.Value()` never gains scheduling
   attributes; `.sofaplan` carries them on the node config only.
3. **No spec-layer `wontonsched` types**: `ConstraintSpec`/`AffinitySpec`/`DeviceSpec` stay
   plain JSON-friendly structs; `wontonsched` is used only inside validation.
4. **Nested resources stay CPU/memory**: `container_nesting.resources` never encodes or
   accepts devices.
5. **Error ordering preserved**: host `image` is reported before `mount`, and `mount`
   before `resources`; container `image`/`whitespace` ordering is unchanged.
6. **Determinism**: declarations are preserved in HCL order, never re-sorted.

## Frozen Error Surfaces

| Scenario | Message fragment |
| --- | --- |
| `${...}` attribute | `sandbox constraint attribute %q must not use ${...} interpolation; write the bare attribute name` |
| unknown node attribute | `sandbox constraint attribute %q is not a supported node attribute` |
| unknown device attribute | `sandbox constraint attribute %q is not a supported device attribute` |
| invalid device name | `sandbox resources device name %q must be "gpu", "<vendor>/gpu", or "<vendor>/gpu/<model>"` |
| device count `< 1` | `sandbox resources device %q count must be at least 1` |
| `weight == 0` | `sandbox affinity weight must not be zero` |
| `weight` out of range | `sandbox affinity weight %d is outside [-100, 100]` |
| `is_set`/`is_not_set` with value | `sandbox constraint operator %q does not take a value` |
| other operator without value | `sandbox constraint operator %q requires a value` |
| kirk devices | `sandbox runtime "kirk" does not support resources.device blocks` |
| nested device | `sandbox container_nesting resources must not declare device blocks` |
| multiple host resources | `sandbox must have at most one resources block` |
| invalid regexp | `does not compile` (from `wontonsched`) |
| invalid version | `is invalid` (from `wontonsched`) |

## Measurable Acceptance Scenarios (from blueprint §4)

| # | Blueprint requirement | Verification |
|---|-----------------------|--------------|
| A1 | Container sandbox decodes constraints/affinities/devices fully | `TestSandboxBlockSchedulingDecode` |
| A2 | Defaults: operator `=`, count `1` | `TestSandboxBlockSchedulingDefaults` |
| A3 | `Value()` keeps six attributes | `TestSandboxBlockSchedulingKeepsValueShape` |
| A4 | Host accepts resources/constraint/affinity | `TestSandboxBlockHostSchedulingAccepted` |
| A5 | Host still rejects image/mount/network/nesting | `TestSandboxBlockHostSchedulingRejections` |
| A6 | Validation rejection table | `TestSandboxConfigValidateScheduling` |
| A7 | Nested device exact error | `TestSandboxConfigValidateNestedResourcesDevice` |
| A8 | Deep copy isolates nested slices | `TestCloneSandboxConfigDeepCopiesScheduling` |
| A9 | Host resources accepted by planner | `TestSandboxPlannerHostResourcesAccepted` |
| A10 | `dynamic "constraint"` expands; `dynamic "device"` rejected | `TestSandboxPlannerDynamicConstraintBlocks`, `TestSandboxPlannerRejectsDynamicDeviceBlocks` |
| A11 | Plan marshal/unmarshal round-trip | `TestExportPlanSchedulingRoundTrip` |
| A12 | Nested resources never gains `devices` | `TestExportPlanSchedulingRoundTrip` |
| A13 | Legacy plan decode yields empty slices | `TestDecodeSandboxFromPlanConfigLegacyWithoutScheduling` |
| A14 | Plan-shaped decode restores all fields | `TestDecodeSandboxFromPlanConfigScheduling` |

## Edge / Failure Cases

- Attribute containing `${` is rejected before operator handling (clearer operator message).
- `meta.` with an empty key is rejected; `meta.pool` and `meta.gpu-pool` are accepted.
- Affinity `weight` is mandatory HCL (`hcl:"weight"`), so a missing weight is a `golden`
  decode error, not a validation message.
- Device count `0`/negative is rejected; `count` omitted is `1`.
- Non-`gpu` single-segment names (e.g. `"fpga"`) are rejected.
- Device specs with nil nested slices round-trip as typed empty lists, never `null`.
- Legacy plans with absent `constraints`/`affinities`/`devices` still decode.
