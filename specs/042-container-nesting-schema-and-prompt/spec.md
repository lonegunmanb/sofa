# Feature Specification: `sandbox { container_nesting { ... } }` HCL Contract, Plan Serialization & System-Prompt Injection (`042-container-nesting-schema-and-prompt`)

**Feature Branch**: `042-container-nesting-schema-and-prompt`

**Created**: 2026-11-29

**Status**: Approved

**Input**: `docs/stage5/README.md`, `docs/stage5/042-container-nesting-schema-and-prompt.md`, `internal/sandbox/spec/schema.go`, `internal/planner/export.go`, `internal/plan/codec.go`, `internal/worker/runner/prompt_contract.go`, `internal/worker/runner/worker_runner.go`, `docs/hcl-contract.md`.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Declare an Optional `container_nesting` Block with Deterministic Defaults (Priority: P1)

A workflow author wants a `sandbox` that can run nested container engines (`podman`/`docker`) without hand-writing every low-level flag. They add at most one `container_nesting {}` block inside `sandbox "<name>"`, optionally overriding `runtime`, `image`, `privileged`, `startup_timeout`, `registry_mirror`, and a nested `resources` block. Omitted fields MUST derive deterministic defaults from the outer sandbox runtime so the same HCL always compiles to the same `SandboxConfig`.

**Independent Test**: `internal/sandbox/spec/schema_test.go` decodes `container_nesting {}` under outer `podman`, `nerdctl`, and `docker`, asserting the derived `ContainerNestingSpec` fields exactly (`runtime`, `image`, `privileged=true`, `startup_timeout="45s"`). Explicit overrides (`runtime="docker"`, `image`, `privileged=false`, `startup_timeout="1m"`, `registry_mirror`, `resources { cpus = "2"; memory = "4g" }`) are asserted field by field.

### User Story 2 - Reject Invalid Nesting Configurations at Plan Time (Priority: P1)

Operators must get a fast, precise Plan-time failure instead of a late container-runtime error. `SandboxConfig.Validate()` MUST reject: more than one `container_nesting` block, more than one nested `resources` block, an outer runtime of `host` or `kirk`, an inner runtime other than `podman`/`docker`, blank or whitespace-containing image, unparseable or non-positive `startup_timeout`, a `registry_mirror` that is not `http(s)://` / has no host / contains whitespace / embeds `user:pass@`, and nested resources that reuse the outer CPUs/Memory rules.

**Independent Test**: Table-driven rejection tests in `schema_test.go` assert each exact error substring, including the frozen message `sandbox container_nesting is only supported with runtime podman, docker, or nerdctl (got %q)` for both `host` and `kirk`.

### User Story 3 - Preserve `ContainerNesting` Through `.sofaplan` Export/Import (Priority: P1)

The compiled plan is serialized with generic `cty` messagepack (`internal/plan/codec.go`), so `ContainerNesting` MUST be encoded as a first-class attribute in `encodeSandboxConfig` and decoded back by `decodeSandboxFromPlanConfig`. A plan compiled from HCL with `container_nesting` MUST round-trip every field 1:1, including `resources.cpus`/`resources.memory`, `privileged=false`, and `registry_mirror`.

**Independent Test**: `internal/planner/export_test.go` builds a sandbox with `container_nesting`, exports the plan, marshals/unmarshals it, and asserts every cty attribute (including nested resources) is preserved.

### User Story 4 - Auto-Inject Nested Container Environment into Work/QC System Prompts (Priority: P1)

When the selected sandbox enables `container_nesting`, the Work and QC system prompts MUST deterministically describe the pre-connected nested engine: `CONTAINER_HOST`/`DOCKER_HOST` socket URI, shared `/workspace` and `/tmp`, `127.0.0.1:<port>` loopback reachability, and the prohibition on starting a long-running background engine daemon. When `ContainerNesting == nil`, output MUST be byte-identical to the current prompt.

**Independent Test**: `internal/worker/runner/prompt_contract_test.go` asserts `podman` and `docker` prompt content for both Work and QC, and asserts nil nesting adds no nesting text.

### Edge Cases

- `container_nesting {}` with outer `runtime = "host"` or `"kirk"`: rejected at Plan time with the frozen message, even though `ExecuteDuringPlan` has host-specific early checks.
- Inner `runtime = "nerdctl"`: rejected (only `podman`/`docker` are valid nested engines).
- `registry_mirror = "http://user:pass@mirror.example.com"`: rejected — plaintext credentials are never allowed.
- `startup_timeout = "0s"` or `"-1s"`: rejected as non-positive.
- Nested `resources` validation MUST reuse the outer `cpus`/`memory` semantics, not a divergent copy.
- `cloneSandboxConfig` MUST deep-copy `ContainerNesting` and its nested `ResourcesSpec` so sibling nodes never share pointers.
- `SandboxBlock.Value()` MUST keep its existing `cty.ObjectVal` shape; `container_nesting` is intentionally NOT added there (existing consumers read `address`/`kind`/`name`/`runtime`/`image`/`network`).

## Requirements *(mandatory)*

### Functional Requirements

- **FR-001**: `internal/sandbox/spec/schema.go` MUST define `DefaultNestedPodmanImage = "quay.io/podman/stable:v5.4"`, `DefaultNestedDockerImage = "docker:27-dind-rootless"`, and `DefaultNestingStartupTimeout = "45s"`.
- **FR-002**: `ContainerNestingSpec` MUST expose `Runtime`, `Image`, `Privileged`, `StartupTimeout`, `RegistryMirror` (omitempty), and `Resources *ResourcesSpec` (omitempty) with JSON tags for `.sofaplan` persistence; `ResourcesSpec` MUST carry `cpus`/`memory` JSON tags.
- **FR-003**: `SandboxBlock` MUST accept `NestingBlocks []ContainerNestingBlock` decoded from `container_nesting` blocks; `ContainerNestingBlock` MUST expose optional `runtime`/`image`/`privileged`/`startup_timeout`/`registry_mirror` and a nested `resources` block slice.
- **FR-004**: A single shared pure derivation helper MUST back both `ExecuteDuringPlan()` and `SandboxConfig()`: outer `docker` → inner `docker`, otherwise inner `podman`; image defaults by effective inner runtime; `privileged` defaults to `true`; `startup_timeout` defaults to `"45s"`; duplicate nesting/resources blocks produce the frozen errors.
- **FR-005**: `SandboxConfig.Validate()` MUST enforce the outer runtime compatibility matrix, inner runtime, image, startup timeout, registry mirror, and nested resources rules; the outer-runtime rejection message MUST be exactly `sandbox container_nesting is only supported with runtime podman, docker, or nerdctl (got %q)`.
- **FR-006**: `cloneSandboxConfig` MUST deep-copy `ContainerNesting` and its nested `ResourcesSpec`.
- **FR-007**: `internal/planner/export.go` `encodeSandboxConfig` MUST add a `container_nesting` attribute (null object when nil, otherwise `runtime`, `image`, `privileged`, `startup_timeout`, `registry_mirror`, `resources`), keeping existing attribute names/types unchanged.
- **FR-008**: `internal/actor/run/run_actor.go` `decodeSandboxFromPlanConfig` MUST decode `container_nesting` back into `SandboxConfig.ContainerNesting` so the runner observes it after `.sofaplan` load.
- **FR-009**: `workRuntimeContractInput` and `qcRuntimeContractInput` MUST carry `ContainerNesting *sandboxspec.ContainerNestingSpec`; non-nil values MUST render deterministic paragraphs under the Work runtime section and QC read-only audit section; nil MUST render nothing.
- **FR-010**: `worker_runner.go` MUST wire `workSandbox.ContainerNesting` and `qcSandbox.ContainerNesting` at the existing input construction sites with no other prompt gating.
- **FR-011**: `docs/hcl-contract.md` MUST document the `container_nesting` grammar/defaults, compatibility matrix, `registry_mirror` constraints, nested resources, and the invariant that Worker/Gatekeeper/QC main containers remain unprivileged while only the isolation Sidecar may be privileged.

### Key Entities

- **ContainerNestingSpec**: derived, serialized nested-engine configuration (`Runtime`, `Image`, `Privileged`, `StartupTimeout`, `RegistryMirror`, `Resources`).
- **ContainerNestingBlock**: HCL decode form with optional attributes and a nested `resources` block.
- **SandboxConfig.ContainerNesting**: optional pointer carried through plan export/import and consumed by the runner prompt renderer.

## Success Criteria *(mandatory)*

- **SC-001**: `gofmt -l .` prints nothing.
- **SC-002**: `go vet ./...` and `go vet -tags integration ./...` pass.
- **SC-003**: `go test ./... -count=1` passes, including the new Red-first schema, planner round-trip, and prompt contract tests.
- **SC-004**: `go test ./internal/sandbox/spec/... ./internal/planner/... ./internal/plan/... ./internal/worker/runner/... -count=1` passes.
- **SC-005**: Nil `ContainerNesting` produces byte-identical prompt output to the pre-slice behavior.
