# Tasks: `sandbox` scheduling HCL

**Feature Directory**: `specs/060-sandbox-resources-devices-constraints-hcl/`

**Prerequisite**:
`specs/060-sandbox-resources-devices-constraints-hcl/{spec.md,research.md,data-model.md,contracts/sandbox-hcl-schema.md,quickstart.md,checklists/requirements.md,plan.md}`

Legend: each story lists failing test tasks **before** implementation tasks
(Constitution II). Each RED task records the verbatim failure observed before the
implementation existed.

## Story A — HCL decode + validation (ORDERS.md stories 1–4)

### Tests first (RED)

- [x] T-A1 `internal/sandbox/spec/schema_test.go`:
      `TestSandboxBlockSchedulingDecode` — container sandbox with top-level `constraint` +
      `affinity`, outer `resources { cpus, memory, device "nvidia/gpu" { count = 2,
      constraint {...}, affinity {...} } }`; assert the full `SandboxConfig`.
- [x] T-A2 `TestSandboxBlockSchedulingDefaults` — omitted `operator` → `"="`; omitted
      `count` → `1`; explicit `count = 0` stays `0` in the spec.
- [x] T-A3 `TestSandboxBlockSchedulingKeepsValueShape` — `Value()` has exactly the six
      frozen attributes.
- [x] T-A4 `TestSandboxBlockHostSchedulingAccepted` — host `resources` (cpus/memory +
      `apple/gpu` device), `constraint { attribute = "os" value = "darwin" }`, affinity.
- [x] T-A5 `TestSandboxBlockHostSchedulingRejections` — host still rejects `image`,
      `mount`, non-`"host"` network; multiple host resources →
      `sandbox must have at most one resources block`.
- [x] T-A6 `TestSandboxConfigValidateScheduling` — rejection table: `${node.os}`,
      unknown node attr, empty `meta.`, unknown device attr, invalid regexp, invalid
      version, `weight = 120`, `weight = 0`, `count = 0`, malformed device names
      (`""`, `/gpu`, `nvidia//gpu`, `nvidia/gpu/x/y`, `nvidia/cpu`), kirk device,
      `is_set` with value, `=` with empty value.
- [x] T-A7 `TestSandboxConfigValidateNestedResourcesDevice` — struct path yields
      `sandbox container_nesting resources must not declare device blocks`.
- [x] T-A8 `internal/planner/sandbox_test.go`:
      `TestSandboxPlannerHostResourcesAccepted` — host sandbox with `resources` plans
      successfully.
- [x] T-A9 `internal/sandbox/spec/schema_test.go`:
      `TestCloneSandboxConfigDeepCopiesScheduling` — clone then mutate
      constraints/affinities/device slices; original unchanged.
- [x] T-A10 RED run
      `go test ./internal/sandbox/spec ./internal/planner -run 'Scheduling' -count=1`.
      Recorded failure: `[build failed]` —
      `internal/sandbox/spec/schema_test.go:1028:19: undefined: AffinitySpec`,
      `internal/sandbox/spec/schema_test.go:1031:19: cfg.Resources.Devices undefined
      (type *ResourcesSpec has no field or method Devices)`,
      `internal/sandbox/spec/schema_test.go:1060:28: cfg.Constraints undefined
      (type SandboxConfig has no field or method Constraints)`,
      `internal/sandbox/spec/schema_test.go:1061:28: cfg.Affinities undefined`,
      `internal/planner/sandbox_test.go:247:33: undefined: sandboxspec.ConstraintSpec`,
      `FAIL github.com/lonegunmanb/sofa/internal/planner [build failed]`.
- [x] T-A11 Update obsolete host assertion in
      `TestSandboxBlockHostValidationOrder` per blueprint §3 (host resources now allowed;
      duplicate host resources → at most one resources block).

### Implementation (GREEN)

- [x] T-A12 `schema.go`: `ConstraintSpec`, `AffinitySpec`, `DeviceSpec`;
      `ResourcesSpec.Devices`; `SandboxConfig.Constraints/Affinities`.
- [x] T-A13 `schema.go`: `ConstraintBlock`, `AffinityBlock`, `DeviceBlock` (with
      `hcl:",label"`); wire blocks into `ResourcesBlock` / `SandboxBlock` via
      `golden.RegisterBlock`.
- [x] T-A14 `schema.go`: shared block→spec helpers (`constraintSpecs`, `affinitySpecs`,
      `deviceSpecs`, `resourcesSpec`) used by `ExecuteDuringPlan` AND `SandboxConfig()`.
- [x] T-A15 `schema.go`: `validateConstraints`, `validateAffinities`, attribute
      allowlists, device grammar/count, kirk rejection, nested-device rejection in
      both `containerNestingSpec` and `validateContainerNesting`.
- [x] T-A16 `schema.go`: remove both host `resources` rejections; host runs the same
      `validateResources`/scheduling validation as containers; preserve ordering.
- [x] T-A17 `schema.go`: deep-copy helpers for constraints/affinities/devices extended
      through `cloneResourcesSpec` and `cloneSandboxConfig`.
- [x] T-A18 GREEN run: Story A tests + the whole `internal/sandbox/spec` +
      `internal/planner` packages pass.

## Story C — `.sofaplan` export/decode (spec story 5)

### Tests first (RED)

- [x] T-C1 `internal/planner/export_test.go`:
      `TestExportPlanSchedulingRoundTrip` — container and host sandboxes survive
      `ExportPlan → Marshal → Unmarshal`; constraints/affinities/outer devices preserved;
      nested `container_nesting.resources` type is exactly `{cpus, memory}`; empty lists
      are typed empty lists.
- [x] T-C2 `internal/planner/sandbox_test.go`:
      `TestSandboxPlannerDynamicConstraintBlocks` — `dynamic "constraint"` at sandbox level
      expands via `golden` (`config.LoadDirectoryContext` + `planner.Init`/`RunPlan`; no
      manual expansion). `TestSandboxPlannerRejectsDynamicDeviceBlocks` — `dynamic "device"`
      is unsupported (label is required) and fails planning.
- [x] T-C3 `internal/actor/run/container_nesting_decode_test.go`:
      `TestDecodeSandboxFromPlanConfigScheduling` — plan-shaped cty object with all new
      fields decodes to the expected `SandboxConfig`.
- [x] T-C4 `TestDecodeSandboxFromPlanConfigLegacyWithoutScheduling` — legacy object without
      the new attributes decodes with empty slices and no error.
- [x] T-C5 RED run
      `go test ./internal/planner ./internal/actor/run -run 'Scheduling|DynamicConstraint|DynamicDevice' -count=1`.
      Recorded failure: `[build failed]` /
      `n.Config.GetAttr("constraints") ... object does not have attribute "constraints"`,
      `cfg.Constraints undefined`, `cfg.Resources.Devices undefined`.

### Implementation (GREEN)

- [x] T-C6 `internal/planner/export.go`: `constraintSpecType`, `affinitySpecType`,
      `deviceSpecType`, outer `resources` type with `devices`, separate nested
      resources type; encoders emit typed empty lists.
- [x] T-C7 `internal/planner/export.go`: encode top-level constraints/affinities and outer
      devices; `encodeContainerNesting` keeps the nested `{cpus,memory}` type.
- [x] T-C8 `internal/actor/run/run_actor.go`: extend `decodeSandboxFromPlanConfig` and
      `decodeResourcesFromPlanConfig` with legacy-tolerant scheduling decoding.
- [x] T-C9 `docs/hcl-contract.md`: host `resources` row allowed; document `constraint`,
      `affinity`, `resources.device`, nested-device prohibition, allowlists/operators,
      kirk device rejection, and the frozen six-attribute `Value()`.
- [x] T-C10 GREEN run: targeted + full suites pass.

## Refactor

- [x] T-R1 Collapse duplicate encode/decode loops into shared helpers where behavior is
      unchanged; keep all tests green.

## Verification

- [x] T-V1 `gofmt -l .` prints nothing.
- [x] T-V2 `go vet ./...` passes.
- [x] T-V3 `go test ./internal/sandbox/spec ./internal/planner ./internal/actor/run -count=1` passes.
- [x] T-V4 `go test ./... -count=1` passes.
- [x] T-V5 Write set respected; `docs/hcl-contract.md` updated; this file fully ticked.
