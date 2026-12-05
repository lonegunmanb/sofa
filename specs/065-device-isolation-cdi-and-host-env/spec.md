# Feature Specification: Device Isolation — CDI per-device flags and host `CUDA_VISIBLE_DEVICES`

**Feature Directory**: `specs/065-device-isolation-cdi-and-host-env/`

**Created**: 2026-12-05

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/065-device-isolation-cdi-and-host-env.md` (intent authority)

**Depends on**: `057` (shared epoch container), `060` (unified `resources.device` HCL)

## Goal

Carry the scheduler's per-device allocation from the control plane down to the sandbox so the
physical GPUs a node can see exactly match the scheduling ledger:

1. **Container runtimes** (`podman` / `docker` / `nerdctl`): for every allocated
   `nvidia`/`gpu` device, emit one `--device nvidia.com/gpu=<id>` in allocation order on the
   long-lived node container *and* on the nesting sidecar. Validate each `id` against
   `^[A-Za-z0-9_.:-]+$` and fail the arg builder on an invalid id — never emit an unvalidated
   flag and never shell-escape.
2. **Linux `host` runtime**: set `CUDA_VISIBLE_DEVICES` for the harness plugin subprocess,
   gatekeepers and host tool subprocesses from the allocated ids; when no `nvidia/gpu` device is
   allocated, still set `CUDA_VISIBLE_DEVICES=""` so a CPU-only task cannot steal a host GPU.
   Non-Linux hosts are untouched.

Allocation itself (`ClaimSlot` picking a concrete GPU/MIG id) is **not** implemented here — this
slice only transports an already-allocated list and must not change empty-allocation behaviour.

## User Stories & Acceptance Criteria

### US1 — Allocated devices reach the container

*As a scheduler, I want each lease's allocated GPU ids to become per-device CDI flags so a node can
only ever see its own cards.*

- AC1.1 `BuildRunArgs` emits exactly `--device nvidia.com/gpu=0 --device nvidia.com/gpu=1`
  (in allocation order, one flag pair per device) for two `nvidia`/`gpu` devices.
- AC1.2 An empty/absent `AllocatedDevices` produces byte-identical args to today's output.
- AC1.3 `apple`/`gpu` devices never produce a CDI flag.
- AC1.4 An `id` containing `=`, a space, a quote or `;` is rejected with an error and no flag is
  emitted.
- AC1.5 `BuildSidecarRunArgs` emits the same per-device flags (QC/sidecar parity).
- AC1.6 Scheduler reserve values are never rendered as hard `--cpus`/`--memory`: only an explicit
  non-empty `sandbox.resources.cpus/memory` produces those flags.

### US2 — Host-runtime GPU isolation

*As an operator, I want host-runtime nodes to see only their allocated GPUs, and CPU-only host
nodes to see none.*

- AC2.1 `HostDeviceEnv(devices, "linux")` with `nvidia`/`gpu` ids returns
  `{"CUDA_VISIBLE_DEVICES": "<id1>,<id2>"}`.
- AC2.2 `HostDeviceEnv(nil/empty, "linux")` returns `{"CUDA_VISIBLE_DEVICES": ""}` (key present).
- AC2.3 `HostDeviceEnv(apple/gpu, "linux")` returns `{"CUDA_VISIBLE_DEVICES": ""}`.
- AC2.4 `HostDeviceEnv(devices, "darwin"|"windows")` returns `nil`.
- AC2.5 `WithHostDeviceEnv` replaces an inherited `CUDA_VISIBLE_DEVICES` case-insensitively and
  leaves every other entry untouched.
- AC2.6 `HostSessionLauncher.Launch` starts the plugin subprocess with exactly one
  `CUDA_VISIBLE_DEVICES` entry derived from the lease, and with `""` when the lease has none.
- AC2.7 Host gatekeeper runs and host tool execs receive the same overlay.

### US3 — Plumbing from control plane to sandbox

*As a distributed system, I want the allocation to survive every hop.*

- AC3.1 `registry.SlotLease` and `registry.ClaimSlotResp` carry `AllocatedDevices`.
- AC3.2 `node.DispatchSpec` carries it and `buildDaemonStartNodeRequest` copies it into
  `daemon.StartNodeRequest`.
- AC3.3 `daemon.StartNodeRequest` carries it into `runner.NodeExecutionRequest`.
- AC3.4 `NodeExecutionRequest.AllocatedDevices` reaches `sandboxruntime.NodeContainerSpec` (and
  therefore `NodeContainerLayout` / `buildRunArgs`) and every `SessionMountLayout`.
- AC3.5 `NodeExecutionRequest.AllocatedDevices` reaches `GatekeeperRunSpec`.
- AC3.6 A request that omits `AllocatedDevices` stays `nil` end-to-end.

## Non-Goals

- No GPU/MIG allocation algorithm, no scheduler scoring or device accounter change (058/059/066).
- No HCL block/attribute change; `AllocatedDevice` is a runtime leaf type, never decoded from HCL.
- No change to `internal/actor/run/**` or `internal/actor/merge/**`.
- No `web/**` or `internal/webui/dist/**` change.
- No new dependency, no CGo, no container runtime needed for Tier-1 tests.
- No secret/env-map widening: only the fixed `CUDA_VISIBLE_DEVICES` key is ever added.
