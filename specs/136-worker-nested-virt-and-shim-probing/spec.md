# Spec: Slice 136 — Worker Startup Nested-Virt and `katacontainer` / `gvisor` Shim Probing

**Feature**: `specs/136-worker-nested-virt-and-shim-probing/`
**Blueprint**: `docs/stage9/136-worker-nested-virt-and-shim-probing.md`
**Design**: `docs/stage9/multi-runtime-sandbox-and-nested-virt-scheduling-design.md` §1–§4
**Depends on**: `135` (`cpu.nested_virt` and `katacontainer`/`gvisor` Schema contract)

## 1. Problem statement

Slice 135 froze the schema and scheduler demand contract for the isolated-kernel runtimes:
`katacontainer` and `gvisor` are driven through `nerdctl`, never auto-lock `cpu.nested_virt`, and
an explicit `constraint { attribute = "cpu.nested_virt" ... }` is allowed.

For that contract to be useful the fleet must actually publish the capability. Today
`internal/sysinfo.Probe` only emits `runtime` from a fixed `docker`/`nerdctl`/`podman` candidate
list and has no notion of host virtualization. As a result:

- a node can never be selected by `runtime set_contains katacontainer` / `gvisor`;
- a workflow that explicitly asks for `cpu.nested_virt = "true"` has no node attribute to match;
- operators on Rancher Desktop (Windows/macOS) get no probing at all, and Apple Silicon needs an
  ARM64-specific `nv`/`nv2` `/proc/cpuinfo` fallback;
- `kata-static` / `kata-deploy` install their shim under `/opt/kata/bin`, which is not on `PATH`.

Slice 136 fixes **probing and CLI wiring only**. Engine dispatch (`137`), harness wiring (`138`), and
the REST/UI projection (`141`/`142`) are separate slices.

## 2. User stories

- **US1 — Automatic capability labels**: as an operator, `sofa worker` (and `sofa server --dev`)
  advertises `cpu.nested_virt = "true" | "false"` without any extra flag.
- **US2 — Isolated-kernel discovery**: as a scheduler, a `nerdctl` host that also ships a Kata or
  gVisor shim advertises `katacontainer` / `gvisor` in its `runtime` attribute, so those sandboxes
  can be placed there.
- **US3 — Operator override**: as an operator with unusual hardware, `--nested-virt=true|false`
  (or `SOFA_WORKER_NESTED_VIRT`) overrides auto-detection; the flag beats the environment.
- **US4 — Fail-closed probing**: a missing or non-character `/dev/kvm` never yields
  `HasKVM`/`NestedVirt = true`, even when `sysfs` says nested is enabled.
- **US5 — Cross-platform determinism**: on Windows/macOS Rancher Desktop the probe runs inside the
  host Linux VM via `rdctl shell` with a bounded timeout and stdout-only parsing, so `wsl.exe`
  stderr noise cannot corrupt the result.
- **US6 — Zero regression**: `HostReader` keeps exactly its five existing methods; injected fake
  readers keep compiling and existing `docker`/`nerdctl`/`podman`/`host` attribute semantics are
  unchanged. `sofa server` without `--dev` never probes hardware or validates `--nested-virt`.

## 3. Functional requirements

- **FR-001** `internal/sysinfo/nested_virt.go` exports `NestedVirtMode` with `NestedVirtAuto`
  (`"auto"`), `NestedVirtTrue` (`"true"`), `NestedVirtFalse` (`"false"`), plus
  `ParseNestedVirtMode(raw string)`. Parsing trims and case-folds, maps `""`/`"auto"` to auto, and
  rejects everything else (`"1"`, `"yes"`, `"bogus"`) with a non-nil error.
- **FR-002** The file exports `ContainerVMProbe{Available, HasKVM, NestedVirt, HasKataShim,
  HasGVisorShim bool}` and the optional companion interface
  `VirtReader { ProbeContainerVM(ctx) (ContainerVMProbe, error) }`. `HostReader` is untouched.
- **FR-003** `probeLinuxContainerVM(arch, statFn, readFileFn, lookPathFn)` is a pure, injectable
  function (no subprocess, no real filesystem) that:
  - sets `HasKVM` only when `/dev/kvm` stats successfully as a device **and** character device;
  - walks `linuxNestedParamPaths` (`kvm_intel`, `kvm_amd`, `kvm_hv`, `kvm`) and sets `NestedVirt`
    for `1`/`Y`/`y` **only when `HasKVM`**;
  - falls back on `arch == "arm64" || "aarch64"` when no sysfs parameter was readable, scanning
    `/proc/cpuinfo` `Features` for the exact `nv` / `nv2` token;
  - discovers Kata through `containerd-shim-kata-v2` / `kata-runtime` on `PATH` or an executable
    regular file at `/opt/kata/bin/...` / `/usr/local/bin/...`;
  - discovers gVisor through `containerd-shim-runsc-v1` / `runsc` on `PATH` or an executable
    regular file at `/usr/local/bin/containerd-shim-runsc-v1`;
  - always reports `Available = true`.
- **FR-004** `(defaultHostReader) ProbeContainerVM` returns the pure Linux probe on `linux`; on
  every other GOOS it returns the zero probe unless both `nerdctl` and `rdctl` are on `PATH`, in
  which case it runs `rdctl shell` with the frozen `rdctlProbeScript`, a `3s` context timeout and a
  `2s` `WaitDelay`, parses **stdout only**, and wraps a run failure as `rdctl probe: %w`.
- **FR-005** `parseRdctlVMProbeOutput` parses the `kvm=`/`nested=`/`kata=`/`gvisor=` key lines and
  degrades any missing or malformed input to all-false.
- **FR-006** `ProbeOptions` gains `NestedVirtMode`; `Probe` writes `attrs["cpu.nested_virt"]`
  (`"true"`/`"false"`) from the mode override or, in auto mode, from
  `vmProbe.Available && vmProbe.HasKVM && vmProbe.NestedVirt`. A `ProbeContainerVM` error is
  appended to `HostInfo.Warnings` and degrades to `"false"` — it never aborts the worker.
- **FR-007** `detectRuntimes` accepts the probe: when `nerdctl` is present **and** the probe is
  available, a gVisor shim adds `gvisor` and a Kata shim plus `HasKVM` adds `katacontainer`. The
  result stays sorted and de-duplicated.
- **FR-008** `HasContainerRuntime` treats `katacontainer` and `gvisor` as container runtimes for
  the NVIDIA CDI startup gate.
- **FR-009** `internal/cli` exports `EnvWorkerNestedVirt` and
  `ResolveWorkerNestedVirt(flagValue, lookup)`: flag beats environment, both empty yields
  `NestedVirtAuto`, and invalid values error as `invalid --nested-virt %q` or
  `invalid SOFA_WORKER_NESTED_VIRT %q`.
- **FR-010** `sofa worker` registers `--nested-virt`, resolves it before any Dapr work, and passes
  it through `hostCapacityFlags.NestedVirtMode` into `sysinfo.ProbeOptions`.
- **FR-011** `sofa server` registers `--nested-virt` but resolves it **only inside the `if dev`
  block**; a pure control-plane server never reads or validates it and never probes hardware.

## 4. Non-functional requirements

- **NFR-001** Zero CGo, no new dependency, `internal/actor/*`, `internal/third_party/wontonsched`,
  and `internal/sandbox/runtime/*` stay byte-identical.
- **NFR-002** `ProbeContainerVM` must never hang startup: 3s context timeout plus 2s `WaitDelay`.
- **NFR-003** Tier 1 tests are platform-independent: every filesystem read is injected, so the
  Intel/AMD/ARM64 matrices run identically on Windows, macOS, and Linux.

## 5. Acceptance

- `go test ./internal/sysinfo/... ./internal/cli/... -count=1` passes, including the new
  `nested_virt_test.go` matrices and `--nested-virt` precedence tests.
- `go run ./scripts/check-go-quality.go` passes (gofmt + vet + full `go test ./...`).
- `git diff --exit-code internal/actor internal/third_party/wontonsched internal/sandbox/runtime`
  is empty.
