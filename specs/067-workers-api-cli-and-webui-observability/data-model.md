# Data Model — 067 Workers API

The wire model is a **read-only projection** of `registry.ListProcessesResp`. All timestamps
are RFC 3339 strings. All counts are integers; CPU is milli-CPU; memory is bytes. No field is
ever mutated by this slice.

## 1. Top-level envelope

### `WorkersResponse`

| JSON field | Go type | Omit? | Derivation |
|-----------|---------|-------|-----------|
| `workers` | `[]WorkerView` | never | One entry per `ProcessRecord` after `?include_dead` filtering, sorted by `process_id` ascending. `[]` when empty (never `null`). |
| `pending_queue_depth` | `int` | never | `len(ListProcessesResp.PendingQueue)`. |
| `pending_claims` | `[]PendingClaimView` | never | One entry per `PendingClaim`, in the registry's FIFO order (`requested_at`, then `lease_key`). `[]` when empty. |
| `active_drain` | `*ActiveDrainView` | `omitempty` | `null`/absent when `ListProcessesResp.ActiveDrain == nil`. |

```json
{
  "workers": [],
  "pending_queue_depth": 0,
  "pending_claims": [],
  "active_drain": null
}
```

## 2. Worker

### `WorkerView`

| JSON field | Go type | Omit? | Derivation |
|-----------|---------|-------|-----------|
| `process_id` | `string` | never | `ProcessRecord.ProcessID` verbatim. |
| `app_id` | `string` | never | `ProcessRecord.AppID`. |
| `status` | `string` | never | `ProcessRecord.Status` (`HEALTHY`, `SUSPECT`, `DEAD`). |
| `allow_host_sandbox` | `bool` | never | `ProcessRecord.AllowHostSandbox`. |
| `attributes` | `map[string]string` | never | Allow-list: `os`, `arch`, `hostname`, `runtime`, and every `meta.*` key. All other keys are dropped. `{}` when none. |
| `resources` | `ResourcesView` | never | See §2.1. |
| `active_leases` | `[]LeaseView` | never | Leases whose `ProcessID` equals this record, sorted by `acquired_at` ascending then `lease_key` ascending. `[]` when none. |
| `devices` | `[]DeviceView` | never | Expanded from `ProcessRecord.Devices`; one entry per `Instances[]`. `[]` when none. |
| `reserved_for_drain` | `*ReservedForDrainView` | `omitempty` | Present only when `ActiveDrain != nil && ActiveDrain.TargetProcessID == ProcessRecord.ProcessID`. |

### 2.1 `ResourcesView`

| JSON field | Go type | Derivation |
|-----------|---------|-----------|
| `total_milli_cpu` | `int64` | `ProcessRecord.TotalMilliCPU`. |
| `allocatable_milli_cpu` | `int64` | `ProcessRecord.AllocatableMilliCPU`. |
| `used_milli_cpu` | `int64` | `Σ Lease.MilliCPU` for this process's leases. |
| `total_memory_bytes` | `int64` | `ProcessRecord.TotalMemoryBytes`. |
| `allocatable_memory_bytes` | `int64` | `ProcessRecord.AllocatableMemoryBytes`. |
| `used_memory_bytes` | `int64` | `Σ Lease.MemoryBytes` for this process's leases. |
| `active_slots` | `int` | `ProcessRecord.ActiveSlots`. |
| `max_concurrency` | `int` | `ProcessRecord.MaxConcurrency`. |

### 2.2 `LeaseView`

| JSON field | Go type | Omit? | Derivation |
|-----------|---------|-------|-----------|
| `lease_key` | `string` | never | `SlotLease.LeaseKey`. |
| `run_id` | `string` | `omitempty` | `SlotLease.RunID`. |
| `node_addr` | `string` | `omitempty` | `SlotLease.NodeAddr`. |
| `milli_cpu` | `int64` | never | `SlotLease.MilliCPU`. |
| `memory_bytes` | `int64` | never | `SlotLease.MemoryBytes`. |
| `device_ids` | `[]string` | `omitempty` | `SlotLease.DeviceIDs` verbatim (sorted by the registry). |

### 2.3 `DeviceView`

| JSON field | Go type | Omit? | Derivation |
|-----------|---------|-------|-----------|
| `vendor` | `string` | never | `NodeDeviceGroup.Vendor`. |
| `type` | `string` | never | `NodeDeviceGroup.Type`. |
| `model` | `string` | `omitempty` | `NodeDeviceGroup.Model`. |
| `id` | `string` | never | `DeviceInstance.ID` verbatim — never synthesized. |
| `memory_bytes` | `int64` | never | Parsed from group `attributes["memory"]`; `0` when absent or unparsable. |
| `is_mig` | `bool` | never | Group `attributes["is_mig"] == "true"`. |
| `healthy` | `bool` | never | `DeviceInstance.Healthy`. |
| `health_desc` | `string` | `omitempty` | `DeviceInstance.HealthDesc`. |
| `leased_by_key` | `string` | `omitempty` | `LeaseKey` of this process's lease whose `DeviceIDs` contains `id`; empty when free. |
| `run_id` | `string` | `omitempty` | That lease's `RunID`. |
| `node_addr` | `string` | `omitempty` | That lease's `NodeAddr`. |

### 2.4 `ReservedForDrainView`

| JSON field | Go type | Derivation |
|-----------|---------|-----------|
| `lease_key` | `string` | `DrainReservation.LeaseKey`. |
| `run_id` | `string` | `DrainReservation.RunID`. |
| `node_addr` | `string` | `DrainReservation.NodeAddr`. |
| `milli_cpu` | `int64` | `DrainReservation.MilliCPU`. |
| `memory_bytes` | `int64` | `DrainReservation.MemoryBytes`. |
| `requested_gpu_count` | `int` | `Σ RequestedDevice.Count` over `DrainReservation.RequestedDevices`. |

## 3. Queue

### 3.1 `PendingClaimView`

| JSON field | Go type | Omit? | Derivation |
|-----------|---------|-------|-----------|
| `lease_key` | `string` | never | `PendingClaim.LeaseKey`. |
| `run_id` | `string` | `omitempty` | `PendingClaim.RunID`. |
| `node_addr` | `string` | `omitempty` | `PendingClaim.NodeAddr`. |
| `milli_cpu` | `int64` | never | `PendingClaim.MilliCPU`. |
| `memory_bytes` | `int64` | never | `PendingClaim.MemoryBytes`. |
| `requested_gpu_count` | `int` | never | `Σ RequestedDevice.Count`. |
| `required_arch` | `string` | `omitempty` | `PendingClaim.RequiredArch`. |
| `require_host_sandbox` | `bool` | never | `PendingClaim.RequireHostSandbox`. |
| `requested_at` | `string` | `omitempty` | `PendingClaim.RequestedAt` (RFC 3339). |
| `attempts` | `int` | never | `PendingClaim.Attempts`. |
| `last_rejections` | `PlacementRejectionsView` | never | Six counters, always present (§3.2). |

### 3.2 `PlacementRejectionsView`

| JSON field | Go type | Source field |
|-----------|---------|--------------|
| `unhealthy_or_dead` | `int` | `PlacementRejections.UnhealthyOrDead` |
| `host_disabled` | `int` | `PlacementRejections.HostDisabled` |
| `constraint` | `int` | `PlacementRejections.Constraint` |
| `cpu_memory` | `int` | `PlacementRejections.CPUMemory` |
| `device` | `int` | `PlacementRejections.Device` |
| `active_drain` | `int` | `PlacementRejections.ActiveDrain` |

All six are emitted even when zero so the UI/CLI never needs to distinguish "absent" from
"none", and so `registry.PlacementRejections.Summary()` vocabulary is directly usable.

## 4. Drain

### `ActiveDrainView`

| JSON field | Go type | Omit? | Derivation |
|-----------|---------|-------|-----------|
| `lease_key` | `string` | never | `DrainReservation.LeaseKey`. |
| `run_id` | `string` | `omitempty` | `DrainReservation.RunID`. |
| `node_addr` | `string` | `omitempty` | `DrainReservation.NodeAddr`. |
| `target_process_id` | `string` | never | `DrainReservation.TargetProcessID`. |
| `milli_cpu` | `int64` | never | `DrainReservation.MilliCPU`. |
| `memory_bytes` | `int64` | never | `DrainReservation.MemoryBytes`. |
| `requested_gpu_count` | `int` | never | `Σ RequestedDevice.Count`. |
| `reserved_at` | `string` | `omitempty` | `DrainReservation.ReservedAt` (RFC 3339). |

## 5. Filtering & ordering rules

```text
1. group   : leasesByProcess[lease.ProcessID] = append(..., lease)
2. filter  : includeDead ? all : records where Status != DEAD
3. sort    : workers by ProcessID (byte-wise, `sort.Slice` + `<`)
4. sort    : active_leases by (AcquiredAt, LeaseKey)
5. expand  : devices in declaration order (group order, then instance order)
6. match   : device.leased_by_key = first lease (in active_leases order) containing device.id
```

The registry already returns processes sorted by `ProcessID`, leases sorted by `LeaseKey`,
and pending claims in FIFO order; the handler re-sorts only where the contract requires a
*different* key (`acquired_at`), so an unchanged fleet produces byte-identical JSON.

## 6. Non-goals (deliberately absent fields)

- `env`, `env_from`, `credentials`, `token`, `secret*`, `*.key`, `*.pem`
- `RegisteredAt`, `LastHeartbeatAt`, `ConsecutiveFailures`, `LastProbeError`, `DeadAt`
  (internal liveness bookkeeping; `status` is the operator-facing signal)
- `OwnerActorType` / `OwnerActorID` per lease (available in logs; not needed for triage)
- Any derived `free_*` field: the UI computes free from `allocatable - used`.
