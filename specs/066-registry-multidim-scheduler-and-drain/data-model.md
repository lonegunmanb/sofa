# Data Model: 066 Registry Multi-Dimensional Scheduler and Drain

All registry-owned JSON keys are `snake_case`; nested `wontonsched` types are third-party and keep their exported Go field names (no JSON tags). Every new field is additive/optional so pre-066 state and clients
keep decoding; there is no persisted-state version bump.

## `ClaimSlotReq` (existing fields unchanged)

| Field | JSON | Type | Notes |
|-------|------|------|-------|
| `LeaseKey` | `lease_key` | string | idempotency key (unchanged) |
| `OwnerActorType` | `owner_actor_type` | string | unchanged |
| `OwnerActorID` | `owner_actor_id` | string | unchanged |
| `RequiredArch` | `required_arch` | string | unchanged |
| `RequireHostSandbox` | `require_host_sandbox` | bool | unchanged |
| `RunID` | `run_id` | string | **new** |
| `NodeAddr` | `node_addr` | string | **new** |
| `MilliCPU` | `milli_cpu` | int64 | **new**; `<=0` → floor |
| `MemoryBytes` | `memory_bytes` | uint64 | **new**; `0` → floor |
| `RequestedDevices` | `requested_devices` | `[]wontonsched.RequestedDevice` | **new** (`Name`, `Count`, `Constraints`, `Affinities`) |
| `Constraints` | `constraints` | `[]wontonsched.Constraint` | **new** (`LTarget`, `Operand`, `RTarget`) |
| `Affinities` | `affinities` | `[]wontonsched.Affinity` | **new** (embedded constraint fields + `Weight`) |

## `ClaimSlotResp`

| Field | JSON | Type | Notes |
|-------|------|------|-------|
| `Granted` | `granted` | bool | |
| `LeaseID` | `lease_id` | string | grant only |
| `LeaseKey` | `lease_key` | string | |
| `ProcessID` | `process_id` | string | grant only |
| `AppID` | `app_id` | string | grant only |
| `Reason` | `reason` | string | funnel summary / legacy denial text |
| `Pending` | `pending` | bool | **new** |
| `RetryAfter` | `retry_after` | `time.Duration` (ns) | **new**; `DefaultClaimRetryInterval` = 25 s, deliberately shorter than the 30 s pending TTL so renewal lands before expiry |
| `Rejections` | `rejections` | `PlacementRejections` | **new** |
| `PendingQueueLen` | `pending_queue_len` | int | **new** |
| `MilliCPU` | `milli_cpu` | int64 | **new**, resolved demand |
| `MemoryBytes` | `memory_bytes` | uint64 | **new**, resolved demand |
| `DeviceIDs` | `device_ids` | `[]string` | **new**, grant only |
| `RunID` | `run_id` | string | **new**, echoed |
| `NodeAddr` | `node_addr` | string | **new**, echoed |

## `SlotLease`

| Field | JSON | Type | Notes |
|-------|------|------|-------|
| `LeaseID` | `lease_id` | string | |
| `LeaseKey` | `lease_key` | string | |
| `ProcessID` | `process_id` | string | |
| `AppID` | `app_id` | string | |
| `OwnerActorType` | `owner_actor_type` | string | |
| `OwnerActorID` | `owner_actor_id` | string | |
| `AcquiredAt` | `acquired_at` | time | |
| `RunID` | `run_id` | string | **new** |
| `NodeAddr` | `node_addr` | string | **new** |
| `MilliCPU` | `milli_cpu` | int64 | **new**; deducted demand |
| `MemoryBytes` | `memory_bytes` | uint64 | **new**; deducted demand |
| `DeviceIDs` | `device_ids` | `[]string` | **new**; assigned instance IDs |

## `ProcessRecord`

Existing fields are untouched; `DeadAt` is **new**:

| Field | JSON | Type | Notes |
|-------|------|------|-------|
| `DeadAt` | `dead_at` | time | **new**; set on transition to `DEAD`; legacy fallback `last_heartbeat_at` |

Everything else (`process_id`, `app_id`, `max_concurrency`, `active_slots`, `arch`, `status`,
`registered_at`, `last_heartbeat_at`, `consecutive_failures`, `total_milli_cpu`,
`allocatable_milli_cpu`, `total_memory_bytes`, `allocatable_memory_bytes`, `attributes`, `devices`,
`allow_host_sandbox`) keeps its frozen name and meaning.

## `PendingClaim`

| Field | JSON | Type |
|-------|------|------|
| `LeaseKey` | `lease_key` | string |
| `OwnerActorType` | `owner_actor_type` | string |
| `OwnerActorID` | `owner_actor_id` | string |
| `RunID` | `run_id` | string |
| `NodeAddr` | `node_addr` | string |
| `MilliCPU` | `milli_cpu` | int64 |
| `MemoryBytes` | `memory_bytes` | uint64 |
| `RequestedDevices` | `requested_devices` | `[]wontonsched.RequestedDevice` |
| `Constraints` | `constraints` | `[]wontonsched.Constraint` |
| `Affinities` | `affinities` | `[]wontonsched.Affinity` |
| `RequiredArch` | `required_arch` | string |
| `RequireHostSandbox` | `require_host_sandbox` | bool |
| `RequestedAt` | `requested_at` | time |
| `LastAttemptAt` | `last_attempt_at` | time |
| `Attempts` | `attempts` | int |
| `LastRejections` | `last_rejections` | `PlacementRejections` |

Queue ordering: ascending `(RequestedAt, LeaseKey)`. Re-claiming an existing `LeaseKey` replaces the
entry in place: `RequestedAt` and the FIFO position are preserved (the head keeps its age),
`Attempts++`, `LastAttemptAt=now`, and `LastRejections` is replaced by the latest funnel counts.
Exactly one persisted entry exists per `LeaseKey`.

## `DrainReservation`

| Field | JSON | Type |
|-------|------|------|
| `LeaseKey` | `lease_key` | string |
| `RunID` | `run_id` | string |
| `NodeAddr` | `node_addr` | string |
| `TargetProcessID` | `target_process_id` | string |
| `MilliCPU` | `milli_cpu` | int64 |
| `MemoryBytes` | `memory_bytes` | uint64 |
| `RequestedDevices` | `requested_devices` | `[]wontonsched.RequestedDevice` |
| `ReservedAt` | `reserved_at` | time |

At most one reservation exists per registry actor.

## `PlacementRejections`

| Field | JSON | Type |
|-------|------|------|
| `UnhealthyOrDead` | `unhealthy_or_dead` | int, `omitempty` |
| `HostDisabled` | `host_disabled` | int, `omitempty` |
| `Constraint` | `constraint` | int, `omitempty` |
| `CPUMemory` | `cpu_memory` | int, `omitempty` |
| `Device` | `device` | int, `omitempty` |
| `ActiveDrain` | `active_drain` | int, `omitempty` |

## `ListProcessesResp`

| Field | JSON | Type | Notes |
|-------|------|------|-------|
| `Processes` | `processes` | `[]ProcessRecord` | unchanged |
| `Leases` | `leases` | `[]SlotLease` | unchanged |
| `PendingQueue` | `pending_queue` | `[]PendingClaim` | **new**, `omitempty` |
| `ActiveDrain` | `active_drain` | `*DrainReservation` | **new**, `omitempty` |

## Constants

| Constant | Value | Meaning |
|----------|-------|---------|
| `DefaultDrainReservationTTL` | `30 * time.Second` | reservation expiry since `ReservedAt` |
| `DefaultPendingClaimTTL` | `30 * time.Second` | pending-claim expiry / queue pruning boundary |
| `DefaultDrainRenewalMargin` | `5 * time.Second` | renewal margin inside the pending TTL |
| `DefaultClaimRetryInterval` | `25 * time.Second` | advertised `retry_after` (`TTL - margin`) |
| `DeadRecordRetention` | `24 * time.Hour` | DEAD record retention |
| `MaxDeadRecords` | `32` | DEAD record cap |

`DefaultClaimRetryInterval` exists so the reminder cadence is strictly inside
`DefaultPendingClaimTTL`: expiry (`>= 30 s`) and pruning (`> 30 s`) are unchanged, but a renewal
always lands before the claim can expire.

## `SchedulerDemand` (shared mapper, `internal/sandbox/spec`)

| Field | Type | Notes |
|-------|------|-------|
| `MilliCPU` | int64 | main dimension (explicit or floor) **plus** explicit nesting |
| `MemoryBytes` | uint64 | main dimension (explicit or floor) **plus** explicit nesting |
| `Devices` | `[]wontonsched.RequestedDevice` | from main `resources.devices` |
| `Constraints` | `[]wontonsched.Constraint` | `Operator` defaults to `=` |
| `Affinities` | `[]wontonsched.Affinity` | `Operator` defaults to `=` |

`SchedulerDemandFor(cfg)` is the single conversion used by both `NodeActor` and `MergeActor`, so the
two dispatch surfaces cannot drift. `DefaultSchedulerDemand()` is the unresolvable-sandbox fallback
(floors only).

## Device handoff (`AllocatedDevices`)

| Owner | Field | JSON | Notes |
|-------|-------|------|-------|
| node `persistedNodeState` | `AllocatedDevices` | `allocated_devices,omitempty` | device IDs granted for the active epoch |
| merge `CandidateTicket` | `AllocatedDevices` | `allocated_devices,omitempty` | device IDs granted for the in-flight attempt |
| `daemon.StartNodeRequest` | `AllocatedDevices` | `allocated_devices,omitempty` | dispatch payload |
| `daemon.RunMergeCandidateRequest` | `AllocatedDevices` | `allocated_devices,omitempty` | dispatch payload |
| `runner.NodeExecutionRequest` / `runner.MergeCandidateRequest` | `AllocatedDevices` | (in-process) | daemon → executor handoff |
| `sandboxruntime.SessionMountLayout` / `NodeContainerSpec` / `GatekeeperRunSpec` | `AllocatedDevices` | (in-process) | runtime container spec |

Both actors copy `ClaimSlotResp.DeviceIDs` into their bookkeeping and forward exactly those IDs, so
a GPU grant is never a dead end. Every assignment is normalized first
(`NormalizeAllocatedDevices`): blank, malformed (outside `^[A-Za-z0-9_.:-]+$`) and duplicated IDs are
rejected, preserving allocation order. `BuildRunArgs` then turns each assigned ID into one
`--device nvidia.com/gpu=<id>` flag and returns an error when a workload requests devices but was
assigned none (or fewer than requested), so an unenforced grant can never silently run without its
devices.

## Host device visibility (`internal/sandbox/runtime/devices.go`)

| Lease | `CUDA_VISIBLE_DEVICES` | `NVIDIA_VISIBLE_DEVICES` | `--device` args |
|-------|------------------------|--------------------------|-----------------|
| assigned `GPU-111,MIG-222` | `GPU-111,MIG-222` (allocation order) | inherited, untouched | one per assigned ID |
| CPU-only (no assignment) | `` (empty = no devices) | `none` | none |

`ApplyHostDeviceVisibility(baseEnv, allocated)` returns a copy of the base environment with those
pins appended **last** and any inherited occurrence of either key removed case-insensitively, so the
parent environment can never re-expand the visible set. It is applied to the gatekeeper subprocess
environment (`RunGatekeepers`) and to the host harness subprocess environment (`hostHarnessEnv` in
`internal/worker/runner/host_launcher.go`).

## Persisted state

`persistedRegistryState` gains `PendingQueue []PendingClaim` (`pending_queue`) and
`ActiveDrain *DrainReservation` (`active_drain`). Both are optional, so pre-066 payloads load with
zero values. Restored state is reconciled on load (`ListProcesses` prunes expired/over-cap DEAD
records and persists the result), so a reopened actor never exposes records that should be gone.

`SlotLease.MilliCPU`/`MemoryBytes` are optional on purpose: a pre-066 lease decodes both as zero and
is charged the same accounting floors a fresh claim gets, so restored state can never under-report
occupancy.

## Actor-owned pending-release bookkeeping

| Owner | Field | JSON | Notes |
|-------|-------|------|-------|
| `persistedNodeState` | `PendingReleaseKeys []string` | `pending_release_keys,omitempty` | claim keys whose cancellation `ReleaseSlot` could not be confirmed |
| `persistedMergeState` | `PendingReleaseKeys []string` | `pending_release_keys,omitempty` | same, for cancelled merge tickets |

Both lists are retried (3 attempts) on the cancellation path and re-flushed at the start of every
slot path, so a transient registry failure delays a cancelled claim's release by one sweep instead of
until the pending TTL.

The slot path alone is not enough while the actor is cancelled and idle (node's `PauseNode`
unregisters the slot reminder; merge's queue branch returns on an empty queue), so each actor owns a
dedicated claim-release-retry reminder:

| Actor | Reminder name | Cadence | Armed by | Disarmed by |
|-------|---------------|---------|----------|-------------|
| node | `node-claim-release-retry` (`DefaultClaimReleaseRetryReminderName`) | 2 s due + period (`claimReleaseRetryInterval`) | `retainPendingRelease` | `sweepPendingReleases` once `PendingReleaseKeys` is empty |
| merge | `merge-claim-release-retry` (`DefaultClaimReleaseRetryReminderName`) | 2 s due + period (`mergeClaimReleaseRetryInterval`) | `retainPendingRelease` | `sweepPendingReleases` once `PendingReleaseKeys` is empty |

The cadence sits well inside `registry.DefaultPendingClaimTTL` (30 s), so a retained key is retired
long before expiry even when every immediate attempt failed.
