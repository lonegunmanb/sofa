# Research: Slice 064

## R1 — How a container runtime is considered "configured"

Slice 063's `sysinfo.Probe` already detects runtimes (`probe.go` `detectRuntimes`) and records
the winner in `Attributes["runtime"]` from the candidate list `docker`, `nerdctl`, `podman`,
plus the `host` pseudo-runtime when `--allow-host-sandbox` is set. There is no separate
"runtime configured" flag, so the CDI gate reuses this attribute:
`HasContainerRuntime(attrs)` is true only for the three container binaries — `host` runs the
runner on the host filesystem and therefore has no CDI requirement at all.

Decision: keep the detection in `sysinfo` (one helper, one place) and have the CLI pass
`resolvedHostCapacity.Attributes` in, instead of threading a new boolean through the probe
options (which would change slice-063's frozen surface).

## R2 — CDI spec shapes in the wild

`nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml` writes a CDI spec:

```yaml
cdiVersion: 0.5.0
kind: nvidia.com/gpu
devices:
  - name: "0"
    containerEdits: {...}
```

Real hosts therefore always carry a top-level `kind` and a `devices` list. Two variants must be
tolerated:

- YAML with any indentation/quoting — handled by decoding into a generic
  `map[string]any` with `gopkg.in/yaml.v3` (already a direct dependency used by
  `daprhost/components.go`; no `go.mod` change).
- JSON (`*.json`, e.g. `--format=json` output or hand-written fixtures) — `encoding/json`
  decoding into `map[string]any`; *key names* are matched case-insensitively so `Devices`-style
  generators pass, while the `kind` *value* must equal `nvidia.com/gpu` exactly — CDI kind names
  are resolved literally by the runtime, so folding case or trimming whitespace would accept a
  spec that registers no `nvidia.com/gpu` namespace.

A file whose `kind` names another vendor (`amd.com/gpu`) must **never** satisfy the NVIDIA
requirement even when it has devices; the vendor check is authoritative whenever `kind` exists.
The CDI specification mandates the top-level `kind`, and a runtime can only address
`nvidia.com/gpu=<device>`. A kind-less document is therefore *not* a usable NVIDIA spec, even
when it carries a devices list; doing so would let a misconfigured host pass the startup gate and
fail later when a container is actually started with the GPU. `devices` must also be a real
sequence: a mapping under `devices` is not a device list.

Non-regular files, unreadable files, undecodable documents, and `devices: []` are simply
"not a usable spec": the scan continues and the overall result is *not found*.

## R3 — Failing vs degrading

The blueprint distinguishes two operator experiences and the split is a CLI concern, not a
`sysinfo` concern: `EnsureNVIDIACDI` always returns the error; the caller chooses.
`sofa worker` (standalone) returns it (hard fail) because a worker that cannot start GPU
containers is useless. `sofa server --dev` turns it into `resolvedHostCapacity.Warning` and
nils out `Devices` so the embedded worker registers as CPU-only. Behaviour is expressed as
`hostCapacityFlags.CDIDegrade` so the default (zero value) stays strict and unit tests cannot
silently lose the gate.

Skipped entirely when there is no container runtime (host mode) — a GPU host running
`--allow-host-sandbox` without Docker/Podman has no container to create.

## R4 — 30s re-probe without blocking the 5s heartbeat

The heartbeat loop must stay at 5s. Options considered:

1. **Blocking probe inside the heartbeat tick** — rejected: `nvidia-smi` can hang for seconds
   on a wedged driver (`gpuProbeTimeout` is 10s in the CLI), which would delay heartbeats and
   trip the registry's own liveness checks.
2. **Ticker goroutine + cached snapshot (chosen)** — a second goroutine ticks at
   `DeviceHealthInterval`, calls `DeviceProbe` with a per-call timeout context, and stores the
   result in a `sync.Mutex`-guarded snapshot; the heartbeat loop only takes the lock for a
   shallow copy of the outer slice. A hung probe blocks nothing but itself.
3. **Probing in the registry actor** — rejected: the actor has no host access and would break
   the Dapr single-writer model.

Stop path: the probe context derives from the daemon's existing loop context (already
cancelled by `Stop`), the goroutine is registered in `d.wg`, and the per-call timeout bounds a
context-ignoring probe, so `Stop` remains prompt. Probe failure logs a warning and keeps the
previous snapshot — a transient `nvidia-smi` hiccup must not empty the device list.

## R5 — Device health merge semantics in the registry actor

`Heartbeat` already mutates `existing.Healthy`/`LastHeartbeat` under the actor's single-writer
loop. The device merge follows the same rules:

- Match groups by `(Vendor, Type, Model, Attributes["memory"], Attributes["is_mig"])` (the same
  identity slice 063 uses to aggregate) and instances by `ID`.
- Copy **only** `Healthy` and `HealthDesc`; never IDs, attributes, or ordering.
- Absent groups/instances keep their cached values (a card the driver stopped reporting must
  not vanish from the record and silently free a lease).
- Deep-clone `existing.Devices` before mutating so `ListProcesses` aliasing guarantees (slice
  063) still hold, and never let the request slice alias into actor state.
- Status/lease fields are untouched, so an unhealthy card never marks the process `DEAD` and
  never revokes a lease.

The same clone + identity rule is needed twice — here and in the daemon's degraded-probe overlay —
so it lives once in the pure leaf package `internal/devicehealth` (`Clone`, `OverlayHealth`),
which neither imports Dapr nor the daemon. Only the call-site policies differ: the daemon may seed
an empty cache from a report, the registry never seeds inventory from a heartbeat. Keeping one
implementation is a correctness requirement, not tidiness: two copies of the (vendor, instance id)
fallback had already diverged on `Attributes` normalisation.

## R6 — `--disable-gpu` placement

`--disable-gpu` is a *node* flag (worker + server), not an HCL attribute: it is an operator
escape hatch for a host where the container runtime cannot be given the GPU. Set once, it must
disable all three GPU paths (startup probe, CDI check, 30s re-probe). The daemon therefore only
receives `DeviceProbe` when GPU support is enabled; with `--disable-gpu` there is no probe and
the cached snapshot stays empty, which the heartbeat reports as "no devices" (omitempty).
