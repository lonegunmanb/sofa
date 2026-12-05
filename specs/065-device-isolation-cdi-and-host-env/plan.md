# Implementation Plan: Slice 065

## Design

1. `internal/sandbox/spec/schema.go` (leaf type)
   - Add `AllocatedDevice{Vendor, Type, ID}` with the frozen JSON tags. No decode/HCL change;
     the type is produced by the scheduler in 058/059/066.
2. `internal/actor/registry/types.go`
   - `SlotLease.AllocatedDevices` and `ClaimSlotResp.AllocatedDevices`
     (`json:"allocated_devices,omitempty"`), imported from the leaf package so layering is
     `registry -> sandbox/spec`, never the reverse.
   - Allocation logic stays out of scope: `ClaimSlot` keeps returning an empty list until 066.
3. `internal/actor/node/{types,actor}.go`
   - `DispatchSpec.AllocatedDevices`; `cloneDispatchSpec` clones the slice.
   - `buildDaemonStartNodeRequest` prefers the claim's allocation (authoritative per lease) and
     falls back to the persisted dispatch copy.
4. `internal/worker/daemon/daemon.go`
   - `StartNodeRequest.AllocatedDevices`; `runNodeTask` forwards it into
     `runner.NodeExecutionRequest`.
5. `internal/worker/runner`
   - `NodeExecutionRequest.AllocatedDevices`; `types.go` unchanged otherwise.
   - `node_container.go` forwards it into `sandboxruntime.NodeContainerSpec`.
   - `worker_runner.go` sets it on every `SessionMountLayout` (work, work-negotiation, qc,
     qc-negotiation) and on every `GatekeeperRunSpec`, and wraps host tool exec so the device env
     is overlaid.
   - `host_launcher.go` applies `WithHostDeviceEnv` to the sanitized base env.
6. `internal/sandbox/runtime`
   - `spec.go`: `SessionMountLayout.AllocatedDevices`, `NodeContainerSpec.AllocatedDevices`,
     `GatekeeperRunSpec.AllocatedDevices`; a `deviceRunArgs` helper that validates and renders
     `--device nvidia.com/gpu=<id>`; `buildRunArgs` appends the flags immediately before the image.
   - `sidecar.go`: `BuildSidecarRunArgs` appends the same flags before the image.
   - `podman.go`: `NodeContainerLayout` copies `spec.AllocatedDevices` into the layout;
     `runGatekeeper` forwards `spec.AllocatedDevices`.
   - `host.go`: pure `HostDeviceEnv` / `WithHostDeviceEnv`; `RunGatekeepers` applies the overlay
     to the sanitized base env.

## Deviation from the prompt allowlist

`internal/sandbox/runtime/podman.go` is not named in the prompt's allowed-file list, but
`NodeContainerSpec -> SessionMountLayout` conversion (`NodeContainerLayout`) and the
`GatekeeperRunSpec -> SessionMountLayout` conversion live only in `podman.go`, and the blueprint
lists it explicitly. Without that propagation the frozen contract of §2 is unachievable, so it is
edited minimally and recorded in `research.md`.

## Ordering (TDD)

1. RED: runtime arg/host tests.
2. GREEN: `AllocatedDevice`, arg helper, host helpers.
3. RED: runner launcher/node-container/gatekeeper tests.
4. GREEN: runner plumbing.
5. RED: node/daemon passthrough tests.
6. GREEN: actor/daemon plumbing.
7. Refactor and rerun the full gates.
