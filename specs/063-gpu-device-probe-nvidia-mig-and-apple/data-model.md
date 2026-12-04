# Data Model: Slice 063

## `sysinfo.GPUCommandRunner`

```go
type GPUCommandRunner interface {
    LookPath(file string) (string, bool)
    CombinedOutput(ctx context.Context, name string, args ...string) ([]byte, error)
}
```

Nil `Runner` in `GPUProbeOptions` selects the `os/exec` default.

## `sysinfo.GPUProbeOptions`

| Field | Type | Notes |
|-------|------|-------|
| `Runner` | `GPUCommandRunner` | nil ⇒ `execGPUCommandRunner` |
| `GOOS` | `string` | `""` ⇒ `runtime.GOOS` |
| `GOARCH` | `string` | `""` ⇒ `runtime.GOARCH` |
| `AllowHostSandbox` | `bool` | Apple probe requires `true` |
| `IgnoredGPUIDs` | `[]string` | trimmed, case-insensitive matches |

## Probe entry points

| Function | Returns |
|----------|---------|
| `ProbeGPUs(ctx, opts)` | platform dispatch result |
| `ProbeNVIDIADevices(ctx, opts)` | `[]wontonsched.NodeDeviceGroup`, error |
| `ProbeAppleGPU(ctx, opts)` | `[]wontonsched.NodeDeviceGroup`, error |

## `wontonsched.NodeDeviceGroup` (frozen, reused)

| Field | Type | Notes |
|-------|------|-------|
| `Vendor` | `string` | `"nvidia"` or `"apple"` |
| `Type` | `string` | `"gpu"` |
| `Model` | `string` | card name / `Apple M4 Max` |
| `Attributes` | `map[string]string` | `memory` (bytes, decimal), `is_mig` (`"true"`/`"false"`) |
| `Instances` | `[]DeviceInstance` | aggregated per `(Model, MemoryBytes, IsMIG)` |

## `wontonsched.DeviceInstance` (frozen, reused)

| Field | Type | Notes |
|-------|------|-------|
| `ID` | `string` | `GPU-…`, `MIG-…`, or `apple-gpu-0` |
| `Healthy` | `bool` | `false` for `Unknown Error`/`ERR!`/`[N/A]`/`N/A` |
| `HealthDesc` | `string` | raw offending value when unhealthy |

## Registry additions

`RegisterProcessReq` and `ProcessRecord` (same JSON tag):

| Field | Type | JSON |
|-------|------|------|
| `Devices` | `[]wontonsched.NodeDeviceGroup` | `devices,omitempty` |

`cloneDeviceGroups` copies the outer slice, each `Attributes` map, and each `Instances` slice.

## `daemon.Options` pass-through

| Field | Type | Notes |
|-------|------|-------|
| `Devices` | `[]wontonsched.NodeDeviceGroup` | forwarded into both register literals |

## `cli.hostCapacityFlags` additions

| Field | Type | Notes |
|-------|------|-------|
| `IgnoredGPUIDs` | `[]string` | merged `--ignored-gpu-ids` values |
| `AllowHostSandbox` | `bool` | forwarded to `GPUProbeOptions` |
| `GPUProbe` | `func(ctx, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error)` | nil ⇒ `sysinfo.ProbeGPUs` |

## `cli.resolvedHostCapacity` addition

| Field | Type | Notes |
|-------|------|-------|
| `Devices` | `[]wontonsched.NodeDeviceGroup` | probe result, stored even on degradation |