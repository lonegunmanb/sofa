# Data Model: Slice 064

No persistence schema change beyond one additive request field; no HCL model change.

## `sysinfo.CDIOptions`

| Field | Type | Default | Meaning |
|-------|------|---------|---------|
| `SearchDirs` | `[]string` | `{"/etc/cdi", "/var/run/cdi"}` | Directories scanned for CDI specs (`""`/`nil` ⇒ default) |
| `Devices` | `[]wontonsched.NodeDeviceGroup` | `nil` | Host devices from the slice-063 probe |
| `DisableGPU` | `bool` | `false` | Skip all GPU handling; `ReportDevices()` returns `nil` |

`ReportDevices() []wontonsched.NodeDeviceGroup` — `nil` when `DisableGPU`, otherwise the probe
result (so the "CPU-only" decision lives in one place, not in every caller).

## CDI document view (parsed, transient)

| Key | Type | Rule |
|-----|------|------|
| `kind` | `string` | Required; must equal `nvidia.com/gpu` exactly (no case folding, no trimming — a runtime resolves the kind literally). Missing, other-vendor, differently cased or padded values reject the file |
| `devices` / `Devices` | `[]object` | Required and must be a non-empty sequence; a mapping/scalar rejects the file. Content is not interpreted (only its length) |

Acceptance = `kind == nvidia.com/gpu && isSequence(devices) && len(devices) > 0`.

## `registry.HeartbeatReq` (additive)

| Field | Type | JSON | Notes |
|-------|------|------|-------|
| `ProcessID` | `string` | `process_id` | unchanged |
| `ActiveTasks` | `int` | `active_tasks` | unchanged |
| `Devices` | `[]wontonsched.NodeDeviceGroup` | `devices,omitempty` | new — latest host snapshot; absent ⇒ cached health untouched |

## `ProcessRecord.Devices` (unchanged shape, new writer)

`wontonsched.NodeDeviceGroup`:

| Field | Type | Notes |
|-------|------|-------|
| `vendor` | `string` | `nvidia` / `apple` |
| `type` | `string` | `gpu` |
| `model` | `string` | e.g. `NVIDIA L4` |
| `attributes` | `map[string]string` | `memory` (bytes), `is_mig` (`"true"`/`"false"`) |
| `instances` | `[]DeviceInstance` | `{id, healthy, health_desc}` — the only mutable-by-heartbeat fields |

## `daemon.Options` (additive)

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| `DeviceProbe` | `func(context.Context) ([]wontonsched.NodeDeviceGroup, error)` | `nil` | `nil` ⇒ no periodic re-probe (CPU-only / `--disable-gpu`) |
| `DeviceHealthInterval` | `time.Duration` | `DefaultDeviceHealthInterval` (30s) | ≤0 ⇒ default |
| `Warnf` | `func(format string, args ...any)` | `nil` | Surfaces non-fatal degradations (e.g. a partial probe whose groups were still applied) |

Daemon state:

| Field | Guard | Meaning |
|-------|-------|---------|
| `devices []wontonsched.NodeDeviceGroup` | `d.mu` | Latest snapshot; read by `Devices()`, heartbeat, register |
| `deviceHealthInterval` | immutable after `New` | Tick period |
| `wg sync.WaitGroup` | — | Tracks the probe goroutine; `Stop` cancels then waits |

Snapshot ownership: `devices` is only ever written through `setDevices` and read through the
single `snapshotDevices` accessor; both (and `New`, for `Options.Devices`) deep-clone the groups,
their `Attributes` map and their `Instances` slice. `Devices()` delegates to the same accessor so
there is exactly one copy body.

## State transitions

`ProcessRecord.Status` is untouched by a device-health heartbeat: `HEALTHY` stays `HEALTHY`,
leases are untouched, and an unhealthy instance only flips `instances[i].healthy=false` plus
`health_desc`.
