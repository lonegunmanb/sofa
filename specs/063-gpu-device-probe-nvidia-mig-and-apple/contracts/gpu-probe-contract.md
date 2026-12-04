# GPU Probe Contract

## Interfaces

```go
type GPUCommandRunner interface {
    LookPath(file string) (string, bool)
    CombinedOutput(ctx context.Context, name string, args ...string) ([]byte, error)
}

type GPUProbeOptions struct {
    Runner           GPUCommandRunner // nil => os/exec-based default
    GOOS             string           // "" => runtime.GOOS
    GOARCH           string           // "" => runtime.GOARCH
    AllowHostSandbox bool
    IgnoredGPUIDs    []string
}
```

## Entry points

```go
func ProbeGPUs(ctx context.Context, opts GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error)
func ProbeNVIDIADevices(ctx context.Context, opts GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error)
func ProbeAppleGPU(ctx context.Context, opts GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error)
```

## `ProbeGPUs` dispatch

| `GOOS` | Action |
|--------|--------|
| `linux` | `ProbeNVIDIADevices` |
| `windows` | `ProbeNVIDIADevices` (WSL2; `nvidia-smi` presence is the gate) |
| `darwin` | `ProbeAppleGPU` (which re-checks `arm64` + `AllowHostSandbox`) |
| anything else | `nil, nil` (no runner call) |

## NVIDIA parsing rules

1. `LookPath("nvidia-smi")` false ⇒ `nil, nil` (silent, no error).
2. Physical query:
   `nvidia-smi --query-gpu=index,uuid,name,memory.total,mig.mode.current --format=csv,noheader,nounits`.
   - Fields are comma-separated; quoted fields containing commas are honoured.
   - `memory.total` is MiB → bytes via `n * 1024 * 1024`.
3. `mig.mode.current != "Enabled"` (case-insensitive):
   - UUID in `IgnoredGPUIDs` (trimmed, case-insensitive) ⇒ skip the card.
   - Otherwise emit/aggregate `NodeDeviceGroup{Vendor:"nvidia", Type:"gpu", Model:name,
     Attributes:{"memory":"<bytes>","is_mig":"false"}}` with instance `{ID:uuid,Healthy:true}`.
4. `mig.mode.current == "Enabled"`:
   - The parent card is never emitted.
   - If the parent UUID is ignored, every child under its `GPU N:` header is dropped.
   - Children come from `nvidia-smi -L`, walking indented `MIG <profile> ... (UUID: <MIG-uuid>)`
     lines under their `GPU N:` parent header.
   - Each non-ignored `MIG-…` UUID becomes its own `DeviceInstance`; groups key on
     `(Model, profile-memory-bytes, IsMIG=true)` with `Attributes["is_mig"]="true"`.
5. Unhealthy detection: a field value of `"Unknown Error"`, `"ERR!"`, `"[N/A]"`, or `"N/A"`
   keeps the instance with `Healthy:false` and `HealthDesc:<raw value>`.
6. Any command error is a degradation: return the successfully parsed groups plus a
   non-fatal error. Group/instance order is first-seen.

## MIG memory semantics

A profile token is `<compute>g.<memory><unit>` (optionally prefixed, e.g. `1c.3g.20gb`).
The **last** dot segment is the memory slice: `<n>gb` ⇒ `n * 1024^3` bytes, `<n>mb` ⇒
`n * 1024^2` bytes. `1g.10gb` ⇒ 10 GiB; `3g.40gb` ⇒ 40 GiB; `7g.80gb` ⇒ 80 GiB.

## Apple parsing rules

1. Gate: `GOOS=="darwin" && GOARCH=="arm64" && AllowHostSandbox`. Otherwise `nil, nil` with
   no runner call.
2. Require `system_profiler SPDisplaysDataType -json` and `sysctl -n hw.memsize`.
   Missing/failing tools or an unparsable `sppci_model` ⇒ `nil, nil`.
3. Emit exactly one group:
   `{Vendor:"apple", Type:"gpu", Model:model, Attributes:{"memory":"<bytes>","is_mig":"false"},
   Instances:[{ID:"apple-gpu-0", Healthy:true}]}`.

## Degradation rules

- Tool absence is silent (empty list, `nil` error).
- Probe errors are non-fatal and never block startup.
- **Partial command output is never discarded.** A `CombinedOutput` error must not short-circuit
  before parsing: the bytes already produced are parsed first, the resulting groups are kept,
  and the failure is returned alongside them (`errors.Join`). This applies to the physical
  `--query-gpu` query AND the `-L` MIG listing:
  - `--query-gpu` fails after printing rows ⇒ those rows become groups; `err != nil`.
  - `--query-gpu` fails with no usable row ⇒ `nil` groups; `err != nil`.
  - `-L` fails after the physical query succeeded ⇒ non-MIG groups survive; MIG-enabled
    parents stay non-allocatable (never emitted); `err != nil`.
  - Later steps must not overwrite an earlier degradation error — they join it.
- Individual card errors are retained as `Healthy=false` instances.
- No probing ever panics.