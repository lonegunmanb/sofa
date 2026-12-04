# Implementation Plan: Slice 064

## Design

1. `internal/sysinfo/cdi.go` (new)
   - `DefaultCDISearchDirs = []string{"/etc/cdi", "/var/run/cdi"}` and
     `NVIDIACDIKind = "nvidia.com/gpu"`.
   - `CDIOptions{SearchDirs []string, Devices []wontonsched.NodeDeviceGroup, DisableGPU bool}`
     plus `CDIOptions.ReportDevices()` (returns `nil` when `DisableGPU`, else the probed
     devices) so "disable GPU ⇒ zero devices" is expressed once.
   - `EnsureNVIDIACDI(opts)` → no-op when disabled / no NVIDIA device with instances;
     otherwise scans dirs, decodes each `*.yaml|*.yml|*.json` into a generic document
     (`gopkg.in/yaml.v3`; JSON is a YAML subset, `encoding/json` used for `.json`), and
     accepts a document only when a top-level `kind` equals `nvidia.com/gpu` exactly (no case
     folding, no trimming) **and** `devices`/`Devices` is a non-empty sequence. A missing `kind`,
     an other-vendor `kind`, and a mapping/scalar `devices` all reject the file. Candidates are
     classified with `os.Stat` so non-regular entries (FIFO/socket/dir) are skipped without ever
     being opened.
   - Failure returns `errors.New(cdiMissingNVIDIAGPUError)` — the blueprint string, verbatim.
   - `HasContainerRuntime(attrs)` inspects `attrs["runtime"]` (`docker`, `nerdctl`, `podman`).
2. `internal/actor/registry`
   - `types.go`: `HeartbeatReq.Devices []wontonsched.NodeDeviceGroup \`json:"devices,omitempty"\``.
   - `actor.go`: `mergeDeviceHealth(cached, reported)` delegates to the shared pure
     `internal/devicehealth.OverlayHealth`, which deep-clones the cached groups (so the cached
     copy is never aliased by the caller's slices) and overwrites `Healthy`/`HealthDesc` for
     matched group+instance. An
     instance resolves to its full-tuple group first, then only to a **same-vendor** group that
     owns the instance id — never a bare id match, which would let a foreign vendor overwrite a
     cached card.
     `Heartbeat` assigns `existing.Devices = mergeDeviceHealth(existing.Devices, req.Devices)`.
   - `internal/devicehealth` (new leaf package, no transport/Dapr coupling) owns the single
     device clone and health-overlay implementation: `Clone(groups)` and
     `OverlayHealth(cached, reported)`. Incremental health reports must never be implemented
     twice — the daemon's degraded-probe overlay and the registry's heartbeat merge resolve
     identity through the same code, so the wire contract's rule cannot drift between them.
     Call-site policies stay at the callers: the daemon seeds an empty cache from a report,
     the registry never seeds inventory from a heartbeat.
3. `internal/worker/daemon`
   - `DefaultDeviceHealthInterval = 30 * time.Second`, `deviceProbeTimeout = 10 * time.Second`.
   - `Options.DeviceProbe func(ctx) ([]wontonsched.NodeDeviceGroup, error)` and
     `Options.DeviceHealthInterval time.Duration`.
   - `daemon.devices` cached under `d.mu`; one `snapshotDevices()` accessor returning a deep
     clone (groups, attribute maps, instance slices), used by `Devices()`, `heartbeatLoop` and
     both `RegisterProcessReq` builds; `New` deep-clones `Options.Devices` on entry.
   - `Options.Warnf` surfaces non-fatal degradations to the CLI's stderr.
   - `Start` launches `deviceHealthLoop(ctx)` in `d.wg` when `DeviceProbe != nil`;
     `Stop` cancels the loop context and `wg.Wait()`s it.
   - `refreshDeviceHealth` replaces the snapshot on success; on a degradation error it overlays
     the returned groups' `Healthy`/`HealthDesc` onto the cached inventory via
     `devicehealth.OverlayHealth` (wrapped by `overlayDeviceHealth`, which only adds the
     daemon-specific empty-cache seeding policy) and warns, and only a totally empty payload
     keeps the old snapshot.
4. `internal/cli`
   - `hostCapacityFlags.DisableGPU bool`, `CDIDegrade bool`, `CDISearchDirs []string`.
   - `resolveHostCapacity`: `probeHostDevices` returns `nil` when `DisableGPU`; after the memory
     and GPU probes, `validateHostCDI` runs — skipped when `DisableGPU`, when no NVIDIA device
     is present, or when no container runtime is configured; on error it is returned in strict
     mode or converted to a warning + `Devices = nil` in degrade mode.
   - `--disable-gpu` on `sofa worker` + `sofa server`; `runWorker` forwards
     `DisableGPU` (no `DeviceProbe`) / a `DeviceProbe` closure wrapping `hostGPUProbe` for the
     30s re-probe, and `DeviceHealthInterval` defaults to the daemon constant.
   - `sofa server --dev` sets `CDIDegrade: true` and forwards `DeviceProbe` to `devServerConfig`.
   - CDI search dirs stay overridable in tests via `hostCDISearchDirs` (same pattern as
     `hostGPUProbe`).

## Coupling review (anti-monolith)

Four small, independently testable stories: pure file validation (`sysinfo`), actor merge
(`registry`), loop + snapshot (`daemon`), flag/gate wiring (`cli`). No new package, no shared
helper outside the owned file list.

## Constitution Check

| Principle | Check | Result |
|-----------|-------|--------|
| I. Spec-Driven Development | `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/`, `quickstart.md`, `tasks.md` authored before code | PASS |
| II. TDD (tests before implementation) | every story has RED tasks first, RED output recorded in `tasks.md` | PASS |
| III. Anti-monolith | four ≤1-file stories, exclusive file list | PASS |
| IV. No golden re-implementation | no HCL decode/plan/apply change at all | PASS |
| V. Runtime safety invariants | never prompt-based; CDI hard gate is code; leases untouched | PASS |
| VI. Zero-CGo / dependency hygiene | no `go.mod` change, no CGo, no new module | PASS |
| VII. Frontend isolation | no `web/**` change | PASS |
