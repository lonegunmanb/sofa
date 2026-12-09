# Spec: Slice 135 — Sandbox Schema for Isolated-Kernel Runtimes and `cpu.nested_virt` Demand

**Feature**: `specs/135-sandbox-schema-and-nested-virt-demand/`
**Blueprint**: `docs/stage9/135-sandbox-schema-and-nested-virt-demand.md`
**Design**: `docs/stage9/multi-runtime-sandbox-and-nested-virt-scheduling-design.md` §1–§4
**Depends on**: none (single-package slice: `internal/sandbox/spec`).

## 1. Problem statement

Stage 9 Track D adds the `katacontainer` and `gvisor` sandbox runtimes. Both are driven through
`nerdctl` and both require an isolated guest/user-space kernel, which forbids the plain
container-network shortcuts used by `podman`/`docker`/`nerdctl`:

- a `host` or `none` network leaves no loopback path for the `:19500` harness plugin channel, so a
  sandbox accepted at plan time would always fail at apply time;
- the nested engine must be an mTLS Docker DinD sidecar (`docker:27-dind`), since `podman system
  service` has no native TLS server authentication.

Before this slice `internal/sandbox/spec` rejects `katacontainer`/`gvisor` outright and its scheduler
demand mapping cannot express "this task needs a runtime" nor "this task needs L2 KVM". As a result
the plan/apply contract and the `wontonsched` placement funnel would disagree once Track D lands.

Slice 135 fixes the **contract only** (schema + demand). Worker probing (`136`), engine dispatch
(`137`), and UI/API projection (`141`/`142`) are separate slices.

## 2. User stories

- **US1 — Fail at plan time, not apply time**: as a workflow author, `network = "none"` on a
  `katacontainer` sandbox is rejected while planning, with an error that explains the loopback
  requirement.
- **US2 — One nested-engine contract**: as a platform owner, `katacontainer` and `gvisor` always get
  `container_nesting.runtime = "docker"` / `"docker:27-dind"` by default, and any other nested engine
  is rejected at plan time.
- **US3 — GPU works on isolated kernels**: as an ML workflow author I can request
  `resources { device "nvidia/gpu" { count = 1 } }` on `katacontainer`/`gvisor`, while `kirk` stays
  rejected.
- **US4 — Runtime affinity is automatic**: as a scheduler, `docker`, `nerdctl`, `katacontainer` and
  `gvisor` sandboxes carry exactly one implicit `runtime set_contains <runtime>` hard constraint, so a
  `nerdctl`-only worker never receives a `katacontainer` task.
- **US5 — L2 KVM is opt-in**: as an operator, `katacontainer` does **not** imply
  `cpu.nested_virt = "true"` (the two parallel L1 MicroVMs need no host nested virtualization); a
  workflow that truly needs L2 KVM writes `constraint { attribute = "cpu.nested_virt" value = "true" }`
  and the attribute is accepted by the allowlist.
- **US6 — No regression**: `podman`/`docker`/`nerdctl`/`host`/`kirk` behaviour and all existing
  `podman` in-memory stub tests are unchanged.

## 3. Functional requirements

- **FR-001** `schema.go` exports `PodmanRuntime`, `DockerRuntime`, `NerdctlRuntime`, `KataRuntime`
  (`"katacontainer"`), `GVisorRuntime` (`"gvisor"`), `HostRuntime`, `AttrRuntime`,
  `AttrCPUNestedVirt` (`"cpu.nested_virt"`) and `IsIsolatedKernelRuntime(name string) bool`
  (case-insensitive, whitespace-trimmed; true only for `katacontainer`/`gvisor`).
- **FR-002** `schema.go` adds `DefaultNestedIsolatedDockerImg = "docker:27-dind"` alongside the
  existing nested defaults.
- **FR-003** `SandboxConfig.Validate()` accepts `katacontainer` and `gvisor` in the container runtime
  branch (error text becomes `sandbox runtime must be podman, docker, nerdctl, katacontainer, gvisor,
  kirk, or host`).
- **FR-004** `SandboxConfig.Validate()` rejects an isolated-kernel sandbox whose `Network` is not
  `"bridge"` — after the generic network enum check, so the message is exactly:
  `sandbox with runtime %q only supports network = "bridge" (got %q): isolated-kernel runtimes require
  loopback port forwarding for harness plugins`.
- **FR-005** `validateContainerNesting()` accepts `katacontainer`/`gvisor` as outer runtimes and its
  rejection message lists all five supported runtimes.
- **FR-006** `validateContainerNesting()` rejects a non-`docker` nested engine for isolated-kernel
  runtimes with exactly: `sandbox with runtime %q only supports container_nesting runtime "docker"
  (got %q)`.
- **FR-007** `containerNestingSpec()` resolves an omitted nested engine to `podman` for
  `podman`/`nerdctl`/empty, `docker` for `docker`, and `docker` for `katacontainer`/`gvisor`; an
  omitted image resolves to `DefaultNestedPodmanImage`, `DefaultNestedDockerImage`
  (`docker:27-dind-rootless`) or `DefaultNestedIsolatedDockerImg` (`docker:27-dind`) respectively.
  Explicit `runtime`/`image` always win.
- **FR-008** `nodeConstraintAttributes` gains `"cpu.nested_virt"` so both `constraint` and `affinity`
  blocks accept it.
- **FR-009** `SchedulerDemandFor(cfg)` prepends implicit `{LTarget: "runtime", Operand:
  "set_contains", RTarget: <runtime>}` constraints for `docker`, `nerdctl`, `katacontainer`, `gvisor`
  and never for `podman`/`host`/empty/other.
- **FR-010** Implicit constraints are merged **before** user constraints, preserving user order and
  dropping exact duplicates (struct equality). No implicit `cpu.nested_virt` constraint is ever added.

## 4. Non-functional requirements

- **NFR-001** Only four files change: `internal/sandbox/spec/{schema,demand}{,_test}.go`. Zero changes
  to `internal/actor/*`, `internal/third_party/wontonsched/*`, `internal/sysinfo`,
  `internal/sandbox/runtime`, or `internal/cli`.
- **NFR-002** No new dependency; `golden` HCL decoding and `wontonsched` primitives are used as-is.
- **NFR-003** All new coverage is Tier 1 (`go test ./internal/sandbox/spec/...`), no external process.
- **NFR-004** Every existing `internal/sandbox/spec` test keeps passing, notably the `podman`
  stub-based demand assertions that provide no `runtime` attribute.

## 5. Out of scope

- Worker-side probing of `/dev/kvm`, `rdctl`, or `containerd-shim-*` binaries (slice `136`).
- Multi-runtime container engine dispatch and container bookkeeping (slice `137`).
- API/CLI/Web UI projection of `supported_runtimes`/`nested_virt` (slices `141`/`142`).
