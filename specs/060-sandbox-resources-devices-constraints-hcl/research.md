# Research: `sandbox` `constraint` / `affinity` / `resources.device` HCL

**Feature Directory**: `specs/060-sandbox-resources-devices-constraints-hcl/`

## R1. Nested labeled blocks via `gohcl` (`hcl:",label"`)

- **Investigation**: `golden.Decode` (`/go/pkg/mod/github.com/lonegunmanb/golden@…/block.go`)
  ultimately calls `gohcl.DecodeBody(body, ctx, target)`. `gohcl` supports a label field on
  *any* struct used for a nested block, not only top-level blocks: a field tagged
  `hcl:",label"` receives the concatenated block labels, and it must precede the other
  fields because label values are consumed first.
- **Decision**: model the device request as
  ```go
  type DeviceBlock struct {
      Name             string            `hcl:",label"`
      Count            *int              `hcl:"count,optional"`
      ConstraintBlocks []ConstraintBlock `hcl:"constraint,block"`
      AffinityBlocks   []AffinityBlock   `hcl:"affinity,block"`
  }
  ```
  and register it with `DeviceBlocks []DeviceBlock `hcl:"device,block"`` on the existing
  `ResourcesBlock`. No custom decode, no manual block iteration, no label validation in
  `golden`.
- **Rationale**: this is exactly how `sandbox "name"` already gets its label today
  (`SandboxBlock` is decoded through the same `golden.Decode` path). Adding label support to
  a nested struct only changes the destination struct, not the decoder.
- **Verified by**: `TestSandboxBlockSchedulingDecode` (RED first) proving
  `device "nvidia/gpu"` arrives with `Name == "nvidia/gpu"`.
- **Alternatives rejected**: decoding `ResourcesBlock` manually from `hclsyntax`, or
  flattening devices into unlabeled `device {}` blocks plus a `name` attribute (would
  break the blueprint's `device "<name>"` syntax and the Stage 6 contract).
- **`dynamic "device"` decision (human sign-off)**: unsupported. `golden` dynamic expansion
  copies the content body without the surrounding block label, so an expanded device would
  arrive with `Name == ""` and fail decoding with
  `Missing  for device; All device blocks must have 1 labels ().` Static labeled
  `device "<name>"` blocks are the only supported form; `dynamic "constraint"` remains
  supported because constraints are unlabeled. This supersedes the Stage 6 blueprint note.

## R2. Reuse `wontonsched` validation instead of re-implementing operators

- **Investigation**: `internal/third_party/wontonsched/constraints.go` already implements
  `Constraint.Validate()` with the frozen operator set (`=`, `!=`, `>`, `>=`, `<`, `<=`,
  `regexp`, `set_contains`, `version`, `is_set`, `is_not_set`), `${...}` rejection,
  whitespace rejection, at-plan-time `regexp.Compile`, and
  `go-version.NewConstraint` parsing. `Affinity.Validate()` adds the non-zero and
  `[-100, 100]` weight rules.
- **Decision**: call
  `wontonsched.Constraint{Operand: op, LTarget: attribute, RTarget: value}.Validate()`
  from `spec.validateConstraintSpec`, and keep the spec structs free of `wontonsched`
  types. Two rules are enforced *in addition* because the spec is stricter than the
  scheduler:
  - `is_set`/`is_not_set` must not carry a value (already true in `wontonsched`, but the
    spec wants a stable sofa-prefixed message).
  - every other operator must carry a non-empty value (stricter than `wontonsched`, which
    only requires it for `set_contains`).
- **Rationale**: one compile/validation implementation, zero drift between HCL validation
  and scheduler evaluation.
- **Alternatives rejected**: copying the operator switch into `internal/sandbox/spec`
  (duplicated frozen semantics, guaranteed to drift).

## R3. Attribute allowlists at plan time

- **Investigation**: the scheduler will later merge node attributes (`os`, `arch`,
  `hostname`, `cpu.model`, `cpu.cores`, `memory.total`, `runtime`, `meta.<key>`) and device
  attributes (`vendor`, `type`, `model`, `memory`, `is_mig`) from probe results. A typo
  such as `cpu.core` would otherwise silently never match.
- **Decision**: plan-time allowlists in `internal/sandbox/spec`:
  - node: exact `os`/`arch`/`hostname`/`cpu.model`/`cpu.cores`/`memory.total`/`runtime`,
    or `meta.` + non-empty key;
  - device: exact `vendor`/`type`/`model`/`memory`/`is_mig`.
  Unknown names error before `wontonsched` runs.
- **Rationale**: fail fast in `sofa plan` instead of a silently unsatisfiable schedule.

## R4. Device name grammar is local

- **Investigation**: `wontonsched.parseDeviceName` is unexported and accepts any
  `<type>`/`<vendor>/<type>`/`<vendor>/<type>/<model>`; slice `060` requires the type
  segment to be exactly `gpu`.
- **Decision**: implement `validateDeviceName` locally: 1–3 `/`-separated segments, every
  segment non-empty, and segment 1 (or segment 0 for the 1-segment form) must be `gpu`.
  This is intentionally not exported from `wontonsched`.
- **Rationale**: the exported `MatchesName` already accepts the validated name, and the
  scheduler keeps its unexported parser.

## R5. Distinct cty types for plan export

- **Investigation**: `encodeResourcesSpec` currently emits
  `{cpus, memory}` and `encodeContainerNesting(..., resourcesType)` reuses the same type for
  nested resources. Sharing one type with the new outer `devices` list would break the
  nested contract and make legacy plans ambiguous.
- **Decision**:
  - `constraintSpecType = {attribute:string, operator:string, value:string}`
  - `affinitySpecType = {attribute:string, operator:string, value:string, weight:number}`
  - `deviceSpecType = {name:string, count:number, constraints:list(constraint),
    affinities:list(affinity)}`
  - outer `resources` = `{cpus, memory, devices:list(device)}`
  - nested `container_nesting.resources` remains `{cpus, memory}`.
  - Empty lists are encoded as typed `cty.ListValEmpty`, never `null`.
- **Rationale**: deterministic schema; `plan.Marshal` preserves concrete object types, so
  the worker can assert on the shape and legacy plans keep loading.

## R6. Host resources re-enablement

- **Investigation**: `SandboxConfig.Validate` and `SandboxBlock.ExecuteDuringPlan` both
  hard-reject host `resources`. Slice `061` will add the real single-node guard; `060` must
  only stop rejecting the declaration.
- **Decision**: delete both host `resources` rejections and route host sandboxes through
  the same `validateResources` + scheduling validators as containers. Keep the host
  `image` → `mount` → `network` ordering. Multiple host resources now surface the generic
  `sandbox must have at most one resources block`.
- **Rationale**: blueprint §3 explicitly requires parity and preserves the
  `image`-before-`mount` assertion.

## R7. Deep copy

- **Investigation**: `cloneSandboxConfig` is the isolation boundary returned to consumers
  (`SandboxConfig()`); nested slices would otherwise alias the planned struct.
- **Decision**: add `cloneConstraintSpecs`, `cloneAffinitySpecs`, `cloneDeviceSpecs`;
  extend `cloneResourcesSpec` to deep-copy `Devices[].Constraints/Affinities`; deep-copy
  top-level `Constraints`/`Affinities` in `cloneSandboxConfig`.
- **Rationale**: callers may mutate the returned config freely (existing behavior for
  `Mounts`).

## R8. Legacy plan tolerance

- **Investigation**: `decodeSandboxFromPlanConfig` uses `getCtyAttr`, which returns
  `cty.NilVal` when an attribute is absent or not an object attribute.
- **Decision**: guard every new read with `getCtyAttr` null/known checks; absent device
  `count` defaults to `1`, absent operator defaults to `"="`. Missing lists decode as `nil`.
- **Rationale**: `.sofaplan` files written before this slice must keep loading.
