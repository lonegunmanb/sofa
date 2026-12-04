# Data Model: Slice 062

## `sysinfo.HostInfo`

| Field | Type | Notes |
|-------|------|-------|
| `TotalMilliCPU` | `int64` | `logicalCores * 1000`; 0 when unknown |
| `TotalMemoryBytes` | `uint64` | physical total; 0 on reader failure |
| `Attributes` | `map[string]string` | built-in + `meta.<key>` |
| `Warnings` | `[]string` | soft reader failures (hostname/model) |

## `sysinfo.ProbeOptions`

| Field | Type | Notes |
|-------|------|-------|
| `Reader` | `HostReader` | nil ⇒ `defaultHostReader` |
| `Meta` | `map[string]string` | pre-parsed operator labels |
| `AllowHostSandbox` | `bool` | appends `host` to `runtime` (061 wires the flag later) |

## `sysinfo.HostReader`

```go
type HostReader interface {
    NumCPU() int
    Hostname() (string, error)
    VirtualMemory(ctx context.Context) (uint64, error)
    CPUModel(ctx context.Context) (string, error)
    LookPath(file string) (string, bool)
}
```

## `sysinfo.ReserveOptions`

| Field | Type | Default |
|-------|------|---------|
| `MemoryReserve` | `string` | `""` ⇒ auto `min(1 GiB, total/10)` |
| `CPUReserve` | `string` | `""` / `"0"` ⇒ zero |

## `sysinfo.Capacity`

| Field | Type | Formula |
|-------|------|---------|
| `TotalMilliCPU` | `int64` | from `HostInfo` |
| `ReserveMilliCPU` | `int64` | parsed / zero |
| `AllocatableMilliCPU` | `int64` | `Total - Reserve` |
| `TotalMemoryBytes` | `uint64` | from `HostInfo` |
| `ReserveMemoryBytes` | `uint64` | formula |
| `AllocatableMemoryBytes` | `uint64` | `Total - Reserve` |

## Registry additions

`RegisterProcessReq` and `ProcessRecord` (same JSON tags):

| Field | Type | JSON |
|-------|------|------|
| `TotalMilliCPU` | `int64` | `total_milli_cpu` |
| `AllocatableMilliCPU` | `int64` | `allocatable_milli_cpu` |
| `TotalMemoryBytes` | `uint64` | `total_memory_bytes` |
| `AllocatableMemoryBytes` | `uint64` | `allocatable_memory_bytes` |
| `Attributes` | `map[string]string` | `attributes,omitempty` |

Attribute maps are cloned on write (create/update) and on read (`ListProcesses`).

## `daemon.Options` pass-through

Plain `TotalMilliCPU`, `AllocatableMilliCPU`, `TotalMemoryBytes`,
`AllocatableMemoryBytes`, `Attributes` forwarded into both register literals.
