# Tasks: Optional Kata sandbox `driver` (Issue #48)

**Feature Directory**: `specs/feat-issue48-kata-sandbox-driver/`

TDD order: every phase starts with the failing Tier 1 test that pins the rule, then the minimal
implementation, then the targeted package run.

## Phase 1 — Schema, demand & mount budget (FR-1, FR-6, FR-7)

- [x] T001 `internal/sandbox/spec/schema_driver_test.go`: write failing tests for the HCL
      accept/reject matrix — Kata with omitted/`nerdctl`/`docker` driver decodes and normalizes;
      Kata with any other value fails; `podman`/`docker`/`nerdctl`/`kirk`/`host` with a non-empty
      driver fails; the `SandboxConfig()` fallback path also carries the driver.
- [x] T002 `internal/sandbox/spec/demand_test.go`: write failing tests for `kata.driver`
      scheduling — Kata default injects `{kata.driver set_contains nerdctl}`, explicit `docker`
      injects `docker`, non-Kata injects nothing, and `wontonsched.Constraint.Evaluate` rejects a
      `docker` task on a `nerdctl`-only worker and vice versa.
- [x] T003 `internal/sandbox/spec/mount_budget_test.go` and
      `internal/planner/mount_budget_test.go`: write failing tests that a `driver = "docker"` Kata
      sandbox skips the 4096-byte nerdctl label budget while `nerdctl`/omitted still enforces it.
- [x] T004 Implement `KataNerdctlDriver`/`KataDockerDriver`/`AttrKataDriver`, `SandboxConfig.Driver`,
      `SandboxConfig.EffectiveKataDriver()`, `SandboxBlock.Driver`, `Validate()` driver rules,
      constraint attribute allow-list registration, and propagation through
      `ExecuteDuringPlan`/`SandboxConfig()`/`cloneSandboxConfig`.
- [x] T005 Implement the `kata.driver` implicit scheduler constraint in `demand.go` and the
      driver-aware `NerdctlMountBudgetAppliesForDriver`/`NerdctlMountBudgetForDriver`/
      `ValidateNerdctlMountBudgetForDriver` helpers; make `internal/planner/mount_budget.go` pass
      the sandbox driver.

## Phase 2 — Backend dispatch (FR-3, FR-4)

- [x] T006 `internal/sandbox/runtime/backend_test.go`: write failing tests for
      `ResolveSandboxBackend` (Kata `""`/`nerdctl` -> nerdctl, Kata `docker` -> docker, both with
      `io.containerd.kata.v2` + `IsolatedKernel`, explicit bin override, non-Kata driver ignored).
- [x] T007 `internal/sandbox/runtime/spec_test.go`: write a failing test that a Kata sandbox with
      `driver = "docker"` renders `--runtime io.containerd.kata.v2` and keeps
      `-p 127.0.0.1:19500` port publishing.
- [x] T008 Implement `ResolveSandboxBackend` and delegate `ResolveContainerBackend` to it; switch
      `podman.go` (`backendForSandbox`), `spec.go`, `sidecar.go`,
      `internal/harness/runtime/container_runner.go`, `internal/worker/runner/node_container.go`,
      `internal/worker/runner/types.go`, and `internal/worker/daemon/daemon.go` to the
      driver-aware resolver. Keep `nerdctlPortAllocMu` guarded by `CLIBin == "nerdctl"`.

## Phase 3 — Plan persistence & diverge (FR-2)

- [x] T009 `internal/planner/export_test.go`, `internal/server/node_config_test.go`,
      `internal/actor/run/container_nesting_decode_test.go`: write failing round-trip tests for
      `driver` in `.sofaplan` encoding, server decode, and run-actor decode (including a legacy
      plan without the attribute decoding to `""`).
- [x] T010 Implement `driver` in `encodeSandboxConfig`, `decodeSandboxNodeConfig`, and
      `decodeSandboxFromPlanConfig`. Confirm `internal/diverge` needs no change because it
      re-emits the original HCL source (add a test only if the existing export path drops it).

## Phase 4 — Worker probing & projection (FR-5)

- [x] T011 `internal/sysinfo/probe_test.go`, `internal/sysinfo/nested_virt_test.go`: write failing
      tests that docker + Kata (shim + `/dev/kvm`, no nerdctl) advertises
      `katacontainer` with `kata.driver = "docker"`; nerdctl-only advertises `nerdctl`; both
      advertises `docker,nerdctl`; an explicit daemon registration is honored; no Kata capability
      omits `kata.driver`.
- [x] T012 `internal/server/workers_handlers_test.go`: write a failing test that `kata.driver`
      survives the sanitized worker attribute projection while non-allow-listed keys do not.
- [x] T013 Implement `ContainerVMProbe.DockerKataRegistered`, the bounded
      `docker info` registration probe on `defaultHostReader`, the `detectRuntimes` driver result,
      the `kata.driver` attribute emission, and the `sanitizedAttributes` allow-list entry.

## Phase 5 — Contracts & verification

- [x] T014 `docs/hcl-contract.md`: document the `driver` attribute, its validation errors, the
      `kata.driver` capability broadcast, and the driver-aware scheduling/mount-budget rules.
- [x] T015 Run the targeted suites
      (`internal/sandbox/...`, `internal/sysinfo/...`, `internal/planner/...`,
      `internal/server/...`, `internal/actor/run/...`, `internal/worker/...`,
      `internal/harness/...`) and fix every regression.
- [x] T016 `go run ./scripts/check-go-quality.go` passes.
- [x] T017 Write `/.sofa/artifacts/summary.md` with the change summary and verification evidence.
