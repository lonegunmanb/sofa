# Feature Specification: Container CDI Startup Self-Check + 30s GPU Health Heartbeat

**Feature Directory**: `specs/064-cdi-startup-check-and-heartbeat-gpu-health/`

**Created**: 2026-12-05

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/064-cdi-startup-check-and-heartbeat-gpu-health.md` (verbatim authority)

**Depends on**: `063` (zero-CGo GPU device probe — not re-implemented here)

## Goal

Turn the slice-063 GPU device list into something a node can *trust* at runtime:

1. **Startup self-check** — when the host reports at least one `nvidia/gpu` device and a
   container runtime is configured, the process validates that a CDI specification for
   `nvidia.com/gpu` is present (`/etc/cdi`, `/var/run/cdi`) before it advertises GPUs. A
   missing/invalid spec is a hard failure for a standalone `sofa worker` with the exact
   remediation message, and a non-fatal warning + CPU-only degrade for `sofa server --dev`.
   `--disable-gpu` short-circuits probing and validation entirely.
2. **Runtime health heartbeat** — the worker daemon re-probes the host GPUs every 30s in a
   background goroutine (never blocking the 5s heartbeat loop) and ships the refreshed
   `Devices` on every `Heartbeat` call. `ProcessRegistryActor.Heartbeat` merges the reported
   per-instance health into the persisted record in place, so a card that starts failing is
   visible through the existing `ProcessRegistry`/`ListProcesses` actor API (and therefore to
   every current consumer of it) without waiting for a re-register, and without ever revoking an
   active lease or marking the process `DEAD`.

**Delivered read surface**: the refreshed health is exposed by the existing `ProcessRegistry`
actor — `HeartbeatReq.Devices` in, `ProcessRecord.devices` out through `ListProcesses`. That
actor API (plus its own tests) is the whole observable surface this slice ships.

**Not delivered here** — deferred to slice `067`, which owns worker observability: no
`GET /api/v1/workers` REST endpoint, no `WebSocket` worker/process view, no dashboard
`WorkersView`, and no `sofa worker list` subcommand exist in this slice, and none are claimed as
consumers of `ListProcesses`. `internal/cli/worker_cmd.go` keeps only `Use: "worker"` (the run
command).

## Non-Goals

- No HCL block/attribute change (no `device`/`gpu` block, no `sandbox`/`harness` change).
- No change to the slice-063 probe (`ProbeGPUs`/`ProbeNVIDIADevices`/`ProbeAppleGPU`).
- No scheduler allocation/scoring change (CDI validation never rewrites device IDs).
- No `go.mod`/`go.sum` change (`gopkg.in/yaml.v3` is already a direct dependency).
- No `web/**`, `internal/git`, `internal/actor/node`, `internal/actor/run` change.
- No lease revocation, no `DEAD` transition and no task interruption on unhealthy devices.
- **No operator-facing read API or CLI.** `internal/cli/worker_cmd.go` keeps only
  `Use: "worker"` (the run command); device health is read through the `ProcessRegistry` actor's
  `ListProcesses`. `GET /api/v1/workers`, the dashboard `WorkersView`, WebSocket worker views and
  a `sofa worker list` subcommand are all deferred to slice `067`, which owns worker
  observability.

## Users / Stories

### US1 — Operator starts a GPU worker that can actually see the GPU

An operator runs `sofa worker` on a GPU host with Podman/Docker. If the CDI spec is missing,
the command fails once, with a message naming the exact `nvidia-ctk cdi generate` command to
run, instead of starting a worker that will fail every GPU task at container-create time.

### US2 — Developer runs the single-node dev stack on a GPU laptop

`sofa server --dev` on a host whose container runtime cannot see the GPU must still boot the
control plane and the embedded worker; the GPUs are dropped and one explicit warning explains
the remediation. Developer flow is never blocked.

### US3 — Operator runs a deliberately CPU-only node

`sofa worker --disable-gpu` / `sofa server --dev --disable-gpu` skip the GPU probe, the CDI
check and the 30s health re-probe; the node registers zero devices.

### US4 — Scheduler/operator sees a dying GPU within one heartbeat

A card that reports `Unknown Error` on the second probe flips to `healthy=false` with the
driver's `health_desc` on the next 5s heartbeat, while healthy cards and any lease already
assigned to the process keep working.

The observation point is the existing `ProcessRegistry`/`ListProcesses` actor response (`devices`
on the process record). Slice 064 does **not** add an operator read surface: no
`GET /api/v1/workers`, no dashboard `WorkersView`, no WebSocket worker view and no
`sofa worker list` command — all deferred to slice `067`; see the out-of-scope note under the
goal.

## Functional Requirements

### CDI startup self-check (`internal/sysinfo`)

1. `EnsureNVIDIACDI(opts CDIOptions) error` validates the host CDI state. `CDIOptions` carries
   `SearchDirs []string` (defaults to `{"/etc/cdi", "/var/run/cdi"}`), the probed
   `Devices []wontonsched.NodeDeviceGroup`, and `DisableGPU bool`.
2. Validation is a no-op when `DisableGPU` is set, or when the device list contains no
   NVIDIA device with at least one instance. Apple/other-vendor devices never trigger it.
3. Every **regular** file in a search dir with extension `.yaml`/`.yml`/`.json` is parsed; the
   entry's resolved mode is checked first (`os.Stat`, so symlink targets are followed) because
   opening a FIFO/socket named `*.yaml` would block worker startup forever. A spec is
   *acceptable* only when its top-level `kind` equals `nvidia.com/gpu` exactly — byte-for-byte,
   with no case folding or whitespace trimming, because a runtime resolves CDI kind names
   literally — **and** `devices` is a non-empty sequence. A spec without a top-level `kind` is not
   usable (a runtime cannot address it), a differently cased or padded `kind` registers no
   `nvidia.com/gpu` namespace, and a `devices` mapping/scalar is not a device list; none of them
   is acceptable.
4. Missing search dirs, unreadable/undecodable files, empty `devices`, and other-vendor-only
   specs all count as "not found".
5. When no acceptable spec exists and an NVIDIA device is present, the returned error message
   contains exactly:
   `NVIDIA GPU detected on host, but container CDI specification for "nvidia.com/gpu" was not found in /etc/cdi or /var/run/cdi; generate it with "sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml" or pass --disable-gpu to start as a CPU-only worker`
6. `HasContainerRuntime(attributes map[string]string) bool` reports whether the slice-063
   probe detected a container runtime (`docker`/`nerdctl`/`podman` in `attributes["runtime"]`);
   the `host` pseudo-runtime is not a container runtime.

### CLI (`internal/cli`)

7. `--disable-gpu` (bool) is registered on `sofa worker` and `sofa server`; it skips the GPU
   probe, the CDI validation and the periodic health re-probe, and reports zero devices.
8. Default mode is **strict**: NVIDIA devices detected + container runtime configured +
   invalid CDI ⇒ `resolveHostCapacity` returns the CDI error (standalone `sofa worker`
   hard-fails before touching Dapr).
9. `sofa server --dev` uses **degrade** mode: same detection, but the CDI error becomes an
   explicit warning and the embedded worker starts as a CPU-only node (GPU groups dropped).
10. Pure `host`-mode nodes (no container runtime configured) skip CDI validation entirely, and
    the non-dev `sofa server` path is unaffected (it never probes hardware).

### Daemon (`internal/worker/daemon`)

11. `DefaultDeviceHealthInterval = 30 * time.Second`; `Options.DeviceHealthInterval` overrides it
    for tests.
12. When `Options.DeviceProbe` is set, a background goroutine re-probes on that interval into a
    mutex-guarded cached snapshot. A **total** probe failure (no groups returned) keeps the
    previous snapshot; a **degraded** probe that still returns usable groups (slice 063 returns
    parsed groups alongside a degradation error) overlays the observed `Healthy`/`HealthDesc`
    onto the cached inventory, keeps the inventory the probe could not report, and surfaces the
    degradation through `Options.Warnf`. Silently dropping that payload would keep a card the
    driver just reported unhealthy advertised as healthy.
13. Every 5s `Heartbeat` carries the latest cached `Devices`; the heartbeat loop never waits on
    a probe, and the probe goroutine stops with the daemon context on `Stop`.
14. Registration (initial and post-fence) uses the same snapshot accessor, so a fenced
    re-register reports the freshest devices. That accessor returns an independent deep copy —
    group attribute maps and instance slices included — so a consumer can neither mutate the
    cache nor race its serialisation, and `New` deep-clones `Options.Devices` on entry.

### Registry (`internal/actor/registry`)

15. `HeartbeatReq.Devices []wontonsched.NodeDeviceGroup` with `json:"devices,omitempty"`.
16. `Heartbeat` deep-clones the reported devices and merges `Healthy`/`HealthDesc` in place,
    matching groups by `(vendor, type, model, memory, is_mig)` and instances by `id`. When the
    probe renamed a group (a driver changing `model`/`memory` for an unhealthy card) the match
    falls back to the same **vendor** plus the instance id; a bare `id` match, which would let
    another vendor overwrite a cached card, is never allowed. Absent groups/instances are left
    intact (no revocation, no disappearance).
17. The merge never changes process status (stays `HEALTHY`), never revokes leases, never
    touches `ActiveTasks`, and no-ops for unknown processes (unchanged behaviour).

## Success Criteria

- `gofmt -l .` prints nothing; `go vet ./...` clean.
- `go test ./internal/sysinfo ./internal/worker/daemon ./internal/actor/registry ./internal/cli -count=1` green.
- `go test ./... -count=1` green.
- A CPU-only host (no `nvidia-smi`, no `/etc/cdi`) starts `sofa worker` unchanged — no CDI error.

## Frozen Invariants

1. GPU problems never revoke leases, interrupt tasks, or kill a process that is already healthy.
2. Health data only ever degrades *device* health, never the process liveness state.
3. The heartbeat loop is never blocked by a slow/hung probe.
4. Zero-CGo: CDI validation is pure file I/O; no `go-nvml`, no `os/exec`.
