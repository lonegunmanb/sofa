# Data Model: Slice 065

## `sandboxspec.AllocatedDevice` (new leaf type)

`internal/sandbox/spec/schema.go`

| Field  | Type     | JSON      | Notes                                                    |
|--------|----------|-----------|----------------------------------------------------------|
| Vendor | `string` | `vendor`  | `nvidia`, `apple`; matched case-sensitively            |
| Type   | `string` | `type`    | `gpu` only today                                          |
| ID     | `string` | `id`      | CDI device id: `0`, `GPU-<uuid>`, `MIG-<uuid>`            |

Invariants:

* Only `Vendor == "nvidia" && Type == "gpu"` renders a CDI flag or a numeric `CUDA_VISIBLE_DEVICES`
  entry.
* `ID` must match `^[A-Za-z0-9_.:-]+$` whenever it is rendered on a container runtime.
* The zero value (`AllocatedDevice{}`) renders nothing.

## Plumbing fields (all `json:"allocated_devices,omitempty"`)

| Struct                                   | Package                    | Producer → Consumer                                  |
|------------------------------------------|----------------------------|------------------------------------------------------|
| `SlotLease.AllocatedDevices`             | `internal/actor/registry`  | accounter → node actor (`ClaimSlot`)                  |
| `ClaimSlotResp.AllocatedDevices`         | `internal/actor/registry`  | node actor → worker daemon                            |
| `DispatchSpec.AllocatedDevices`          | `internal/actor/node`      | persisted with the dispatch for retry/restart         |
| `StartNodeRequest.AllocatedDevices`      | `internal/worker/daemon`   | node actor → daemon                                   |
| `NodeExecutionRequest.AllocatedDevices`  | `internal/worker/runner`   | daemon → runner                                       |
| `NodeContainerSpec.AllocatedDevices`     | `internal/sandbox/runtime` | runner → engine                                       |
| `SessionMountLayout.AllocatedDevices`    | `internal/sandbox/runtime` | layout → `buildRunArgs` / `BuildSidecarRunArgs`       |
| `GatekeeperRunSpec.AllocatedDevices`     | `internal/sandbox/runtime` | runner → `RunGatekeepers` (host env + container args) |

`NodeContainerLayout(NodeContainerSpec)` copies the slice into `SessionMountLayout`;
`PodmanEngine.runGatekeeper` copies it from `GatekeeperRunSpec`.

## Derived state (never persisted)

`HostDeviceEnv(devices, GOOS)` → `map[string]string` with at most one key,
`CUDA_VISIBLE_DEVICES`. Linux only; empty value when no `nvidia/gpu` device is allocated.

## Non-persisted / untouched

* No HCL schema change: `AllocatedDevice` is never decoded from `.sofa.hcl`.
* No `go.mod`/`go.sum` change.
* The scheduler's `DeviceAssignment` / `NodeDeviceGroup` inventory types are unchanged; an
  `AllocatedDevice` is the concrete per-lease *selection*, not the inventory description.
