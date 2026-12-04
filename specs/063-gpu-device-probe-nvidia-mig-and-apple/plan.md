# Implementation Plan: Slice 063

## Design

1. `internal/sysinfo/gpu_nvidia.go`
   - `GPUCommandRunner` interface: `LookPath(file string) (string, bool)` and
     `CombinedOutput(ctx, name, args...) ([]byte, error)`, with an `execGPUCommandRunner`
     default using `os/exec` (the only place a process is spawned).
   - `GPUProbeOptions{Runner, GOOS, GOARCH, AllowHostSandbox, IgnoredGPUIDs}`; empty `GOOS`
     / `GOARCH` fall back to `runtime.GOOS` / `runtime.GOARCH`.
   - `ProbeGPUs` dispatches: NVIDIA on `linux` and `windows`; Apple only on `darwin`
     (which then re-checks `arm64` + `AllowHostSandbox`); everything else returns
     `nil, nil` without touching a runner.
   - `ProbeNVIDIADevices` runs the physical query and `nvidia-smi -L`, parses with a small
     quote-aware CSV splitter, aggregates by `(Model, MemoryBytes, IsMIG)` in first-seen
     order, honours `IgnoredGPUIDs`, and records unhealthy cards.
2. `internal/sysinfo/gpu_apple.go`
   - `ProbeAppleGPU` gates on `darwin/arm64` + `AllowHostSandbox` before any lookup, runs
     `system_profiler SPDisplaysDataType -json` and `sysctl -n hw.memsize`, and emits one
     `apple/gpu` group. Missing/failing tools or an unparsable model yield `nil, nil`.
3. `internal/actor/registry` (additive)
   - `RegisterProcessReq.Devices` / `ProcessRecord.Devices` (`devices,omitempty`), deep-cloned
     on write (create and update) and on read (`ListProcesses`) via `cloneDeviceGroups`.
4. `internal/worker/daemon` (additive)
   - `daemon.Options.Devices` forwarded verbatim into both `RegisterProcessReq` literals
     (initial + post-fence).
5. `internal/cli`
   - `hostCapacityFlags` gains `IgnoredGPUIDs`, `AllowHostSandbox`, and an injectable
     `GPUProbe func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error)`
     defaulting to `sysinfo.ProbeGPUs`.
   - `resolvedHostCapacity.Devices`; `resolveHostCapacity` always probes GPUs and folds any
     error into `Warning` instead of failing, even when the memory reader degraded.
   - `--ignored-gpu-ids` (`StringSliceVar`, comma-separated + repeatable) on `sofa worker`
     and `sofa server`; forwarded through `devServerConfig.Devices` to the `--dev` worker.

## Constitution Check

| Principle | Check | Result |
|-----------|-------|--------|
| I. Spec-Driven Development | `spec.md`, `plan.md`, `tasks.md`, contracts authored before code | PASS |
| II. Zero-CGo & Portability | No cgo; commands behind `GPUCommandRunner`; `CGO_ENABLED=0 build/test` | PASS |
| III. Reuse over Re-implementation | `wontonsched.NodeDeviceGroup`/`DeviceInstance` reused verbatim; no redefinition | PASS |
| IV. Runtime Safety Invariants | GPU probe failure never blocks startup; probe never panics; unhealthy cards retained | PASS |
| V. Test-First (TDD) | RED fixture-driven tests written and run before implementation | PASS |
| VI. Single-Purpose Slices | Probe + registration seam only; CDI/`--disable-gpu`/heartbeat deferred to `064` | PASS |

## Complexity Tracking

| Knock-on file | Justification |
|---------------|---------------|
| `internal/actor/registry/{types,actor}.go` | `RegisterProcessReq` is built inside `internal/worker/daemon`; devices cannot reach a persisted `ProcessRecord` without an additive field on both request and record plus a deep clone to avoid map/slice aliasing. |
| `internal/worker/daemon/daemon.go` | The daemon owns both register literals (initial + post-fence); plain fields are the thinnest transport and keep `sysinfo` out of the daemon core. |
| `internal/cli/{worker,server}_cmd.go` | Startup owns flag parsing and the fatal-vs-warning policy; the GPU probe is injected there so unit tests never shell out. |
| `internal/sysinfo/gpu_apple.go` | Apple probing is platform-specific but kept in the same package behind the same `GPUCommandRunner`, so no build tags are needed and the file compiles everywhere. |