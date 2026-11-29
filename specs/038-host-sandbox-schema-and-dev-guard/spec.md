# Feature Specification: `sandbox { runtime = "host" }` HCL Contract, Host-Relative Artifact Paths, and Single-Node `--dev` Guard (`038-host-sandbox-schema-and-dev-guard`)

**Feature Branch**: `038-host-sandbox-schema-and-dev-guard`

**Created**: 2026-12-01

**Status**: Approved

**Input**: `docs/stage4/README.md`, `docs/stage4/038-host-sandbox-schema-and-dev-guard.md`.

## User Scenarios & Testing *(mandatory)*

### User Story 1 - Host Sandbox HCL Contract (Priority: P1)

A workflow author declares `sandbox "host_dev" { runtime = "host" }` to run agent sessions directly on the
host filesystem instead of inside a container. The `sandbox` block therefore needs a runtime-dependently
optional `image` attribute and mutual exclusion with every container-only field:

- `image` becomes an optional attribute (`*string`, `hcl:"image,optional"`).
- `runtime = "host"` MUST reject:
  - any `image` attribute (even `image = ""`) with `sandbox with runtime "host" must not set image`;
  - any `mount` block with `sandbox with runtime "host" must not declare mount blocks`;
  - any `resources` block with `sandbox with runtime "host" must not declare resources`;
  - any explicit `network` other than `"host"` with `sandbox with runtime "host" only supports network = "host"`.
- `runtime = "host"` defaults `network` to `"host"`.
- `Value()` keeps the emitted `cty` object attribute set stable by exporting `image = ""` for host sandboxes.
- Container runtimes (`podman`, `docker`, `nerdctl`, `kirk`) keep every existing rule: non-empty, whitespace-free
  `image` is required and `network` defaults to `"bridge"`.

**Independent Test**: `internal/sandbox/spec/schema_test.go` decodes host and container sandbox blocks through
`golden.Decode`, asserting the accepted defaults and each precise rejection message.

### User Story 2 - Host-Relative `artifact().path` / `import_artifact().path` (Priority: P1)

When a `worker` (explicit `sandbox = sandbox.host_dev` or Root-Module singleton inheritance) or a
`dynamic_worker` content block binds a `runtime = "host"` sandbox:

- `${artifact("<name>").path}` evaluates to `.sofa/artifacts/<rel_path>`;
- `${import_artifact("<name>").path}` evaluates to `.sofa/imports/<rel_path>`;
- container runtimes keep `/.sofa/artifacts/<rel_path>` / `/.sofa/imports/<rel_path>` unchanged.

The decision is derived from the bound `sandbox` value (`sandbox.Value().GetAttr("runtime")`) and MUST be
identical during Plan-time evaluation and `internal/applyeval` deferred re-evaluation (`dynamic_worker`
instance projection and prompts/system prompts that reference upstream unknown values).

**Independent Test**:
- `internal/worker/spec/{worker_test.go,dynamic_test.go}` assert the Plan-time resolved prompt/system prompt
  values and `Values()["artifact"]` paths for host and podman sandboxes.
- `internal/applyeval/eval_test.go` plans and re-loads an archive containing a host singleton sandbox plus a
  deferred worker and a deferred `dynamic_worker`, then asserts the re-evaluated prompts contain
  `.sofa/artifacts/summary.md` and `.sofa/imports/in`, while the podman control case keeps `/.sofa/...`.

### User Story 3 - `--dev`-Only Runtime Guard and `--temp-dir` (Priority: P1)

Host sandbox execution is a single-node developer capability; it MUST be rejected by every distributed
boundary:

- `internal/server`: `POST /api/v1/runs` recursively walks the loaded Plan (including every nested
  `module` Plan) and, when `!cfg.DevMode`, responds `422` with a message containing
  `sandbox runtime "host" is only allowed in single-node "sofa server --dev" mode`.
- `internal/worker/daemon`: when `!opts.DevMode`, `start_node` rejects any request whose `sandboxes` map
  (worker and `qc` sandboxes) contains `Runtime == "host"`, and `run_merge_candidate` rejects
  `Sandbox.Runtime == "host"`, each with a clear error mentioning host and `sofa server --dev`.
- `internal/cli`: `sofa server` exposes `--temp-dir`; in `--dev` mode a non-empty flag value is used as the
  embedded daemon `Options.TempDir`, otherwise it defaults to `<absStateDir>/worker-tmp`.

**Independent Test**: `internal/server/server_test.go` (422 for root and nested-module host plans, allow under
`DevMode: true`), `internal/worker/daemon/daemon_test.go` (reject host node/merge when `DevMode: false`, accept
when `true`), and `internal/cli/cli_test.go` (`--help` exposes `--temp-dir`, dev default resolution).

### User Story 4 - Frozen HCL Contract Documentation (Priority: P2)

`docs/hcl-contract.md` documents `runtime = "host"`, the container-only field exclusions, host artifact/import
roots, and the `--dev`-only restriction.

**Independent Test**: documentation review against `docs/stage4/038-host-sandbox-schema-and-dev-guard.md` §3.

### Edge Cases

- `image = null` decodes to a nil pointer, so it is indistinguishable from omission and MUST be accepted for host
  (the frozen contract only rejects a set `image`).
- Sandbox values whose `cty` object has no `runtime` attribute (legacy/partial fixtures) MUST be treated as
  container runtimes rather than erroring.
- `SandboxRuntimeIsHost` MUST tolerate absent, null, unknown, map-shaped, and non-object inputs by reporting a
  container runtime, so legacy/partial fixtures decode as containers instead of panicking. This tolerance is a
  predicate-level contract only: a worker's `sandbox` attribute remains a required block reference that MUST be
  wholly known during plan, so an unknown worker-level `sandbox` binding is still rejected by the existing
  reference validation (unchanged by this slice).
- Fallback `source` validation matches declared artifacts by their emitted `path`, so it MUST accept both the
  container and host form of the same artifact.
- `--temp-dir` with surrounding whitespace is treated as unset.

## Requirements *(mandatory)*

- **FR-001**: `SandboxBlock.Image` MUST become `*string` with `hcl:"image,optional"`; `SandboxConfig.Image` MUST
  stay a plain `string`.
- **FR-002**: `SandboxConfig.Validate()` MUST accept `Runtime == "host"` and enforce the four exact host messages
  listed in US1 in the order image → mounts → resources → network.
- **FR-003**: The runtime enumeration error message MUST include `host` alongside the existing container runtimes.
- **FR-004**: `SandboxBlock.ExecuteDuringPlan()` and `SandboxBlock.SandboxConfig()` MUST default host `network` to
  `"host"` and MUST export `image = ""` in the planned `cty` object for host sandboxes.
- **FR-005**: `internal/worker/spec` MUST add `HostArtifactsRoot = ".sofa/artifacts"` and
  `HostImportsRoot = ".sofa/imports"` plus host-aware path helpers for `Artifact` and `ImportArtifact`.
- **FR-006**: `internal/worker/spec` MUST expose a predicate that reports whether a bound sandbox `cty.Value`
  selects the host runtime, tolerating missing/unknown `runtime` attributes.
- **FR-007**: Plan-time `artifact()` and `import_artifact` locals MUST resolve their `path` from the bound sandbox
  runtime for `worker` and `dynamic_worker` (including `Values()` artifact exports).
- **FR-008**: `internal/applyeval` deferred re-evaluation MUST apply the identical host/container decision for both
  `EvalReadyWorker` and dynamic instance projection.
- **FR-009**: Fallback declared-artifact matching MUST accept the host form of an artifact path.
- **FR-010**: `internal/server.handleCreateRun` MUST reject host sandboxes with HTTP `422` and the frozen message
  whenever `DevMode` is false, including inside nested `module` plans.
- **FR-011**: `internal/worker/daemon` MUST reject host sandboxes in `start_node` and `run_merge_candidate` when
  `Options.DevMode` is false.
- **FR-012**: `sofa server` MUST expose `--temp-dir` and use it as the embedded daemon temp dir in `--dev` mode,
  defaulting to `<absStateDir>/worker-tmp` when unset.
- **FR-013**: `docs/hcl-contract.md` MUST document the host sandbox contract.

### Key Entities

- `SandboxBlock` / `SandboxConfig` / `MountSpec` / `ResourcesSpec` (`internal/sandbox/spec`).
- `Artifact` / `ImportArtifact` path projections and the worker `Config.Sandbox` binding (`internal/worker/spec`).
- `plan.Plan` / `plan.NodeSpec` / `plan.ModuleSpec` recursion (`internal/plan`).
- `StartNodeRequest.Sandboxes` / `RunMergeCandidateRequest.Sandbox` (`internal/worker/daemon`).
- `devServerConfig` and `WorkerDaemon.Options.TempDir` (`internal/cli`).
