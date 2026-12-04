# CLI Flags Contract

## `--ignored-gpu-ids`

- Type: `StringSliceVar` (cobra), default empty.
- Grammar: comma-separated (`--ignored-gpu-ids GPU-a,GPU-b`) and repeatable
  (`--ignored-gpu-ids GPU-a --ignored-gpu-ids MIG-c`). Both forms merge into one list.
- Values are trimmed and matched case-insensitively by the probe.
- Present on `sofa worker` and `sofa server` (including `--dev`).

## Failure policy

| Situation | Policy |
|-----------|--------|
| `nvidia-smi` / Apple tools absent | Silent: empty devices, no error, no warning |
| GPU probe returns a non-fatal error | Append to `resolvedHostCapacity.Warning`; startup continues |
| Memory probe degraded | GPU probe still runs; both warnings are concatenated |
| GPU **and** memory probes both degrade | Both warnings appear on stderr; neither overwrites the other; partial devices still register |
| GPU probe exceeds its startup deadline | Degrades to a warning; the worker/dev server still starts |
| Invalid `--ignored-gpu-ids` | No validation error; unknown IDs simply match nothing |

## Startup deadline

The probe is bounded by `gpuProbeTimeout` (10 s) derived from the command context, so a wedged
`nvidia-smi` cannot block `sofa worker` or `sofa server --dev` startup. Caller cancellation
(interrupt) still aborts the probe immediately. Groups parsed before the deadline are kept.

## Verification points

- `TestWorkerDegradesWhenGPUAndMemoryProbesBothFail` — both warnings present, capacity unknown,
  attributes intact, devices forwarded.
- `TestServerDevRegistrationCarriesDeviceGroups` — mixed comma-separated/repeated
  `--ignored-gpu-ids` flatten into `GPUProbeOptions.IgnoredGPUIDs` on the `--dev` probe, with
  `AllowHostSandbox == false` and devices forwarded to the dev worker options.
- `TestServerWithoutDevNeverProbesGPUs` — a control-plane-only server never probes the host GPU.

## Forwarding

`hostCapacityFlags.AllowHostSandbox` (owned by slice `061`) is forwarded unchanged into
`GPUProbeOptions.AllowHostSandbox`; this slice does not add a `--allow-host-sandbox` flag.
`resolvedHostCapacity.Devices` flows into `daemon.Options.Devices` for both `sofa worker`
and `sofa server --dev`.