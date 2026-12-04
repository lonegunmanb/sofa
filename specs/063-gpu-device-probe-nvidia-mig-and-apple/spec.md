# Feature Specification: Zero-CGo GPU Device Probe (NVIDIA physical + MIG, macOS `apple/gpu`)

**Feature Directory**: `specs/063-gpu-device-probe-nvidia-mig-and-apple/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/063-gpu-device-probe-nvidia-mig-and-apple.md` (verbatim authority)

**Depends on**: `062`

## Goal

Extend `internal/sysinfo` with a pure-command-line, zero-CGo GPU device probe that reports
the host's allocatable GPU devices as `wontonsched.NodeDeviceGroup` values, and thread those
devices through startup so a worker registers them with `ProcessRegistryActor`:

- **NVIDIA (Linux and Windows/WSL2)** via `nvidia-smi`: physical cards (`GPU-…` UUIDs) and
  MIG partition instances (`MIG-…` UUIDs, `is_mig = "true"`), with `--ignored-gpu-ids`
  suppressing a whole card or a single MIG UUID (ignoring a MIG-enabled parent cascades to
  every child).
- **Apple Silicon (macOS `darwin/arm64`)** via `system_profiler` + `sysctl`: exactly one
  `apple/gpu` group, only when `AllowHostSandbox` is enabled.

The probe is injectable through a `GPUCommandRunner` interface so unit tests never execute a
real binary and no CGo, `go-nvml`, or `gopsutil` GPU dependency is introduced.

## Non-Goals

- No CDI container startup check, no `--disable-gpu`, no periodic GPU health heartbeat
  refresh (all slice `064`).
- No `--allow-host-sandbox` CLI flag (slice `061` owns it; this slice only forwards the
  existing `AllowHostSandbox` option so the Apple probe stays unit-testable).
- No scheduler device allocation, GPU request matching, or scoring change (slice `066`+).
- No `go.mod` / `go.sum` change; no `web/**` or `docs/**` change.
- No `internal/cli/server_cmd_test.go` creation; CLI tests live in `worker_cmd_test.go`.

## Frozen Invariants

1. **Tool absence is silent**: when `nvidia-smi` (or the Apple tools) is missing from `PATH`,
   the probe returns an empty device list and a `nil` error. A plain CPU-only machine never
   fails to start because of GPU probing.
2. **Degradation is non-fatal and never discards partial output**: any probe error returns
   the successfully parsed groups plus a non-fatal error; the CLI turns that error into a
   warning and startup continues. GPU probing can never block startup. A command error is
   never allowed to short-circuit before parsing: bytes a failing `nvidia-smi` already
   emitted are parsed and their groups are returned together with the error
   (`errors.Join`), and a later probe step joins — never overwrites — an earlier error.
3. **Per-card failure keeps the instance**: a card value of `Unknown Error`, `ERR!`, `[N/A]`,
   or `N/A` keeps the `DeviceInstance` with `Healthy=false` and `HealthDesc` set to the raw
   offending value; the instance is never silently dropped.
4. **MIG-enabled parents are never allocatable**: a card whose `mig.mode.current == "Enabled"`
   contributes only its MIG children, never itself.
5. **Ignored parent cascades**: a parent UUID listed in `IgnoredGPUIDs` drops the parent and
   every one of its MIG children.
6. **Aggregation**: identical `(Model, MemoryBytes, IsMIG)` physical cards aggregate into one
   `NodeDeviceGroup` with multiple `DeviceInstance`s; MIG instances likewise group by
   `(Model, profile-memory-bytes, IsMIG=true)`.
7. **Instance IDs are globally unique**: physical UUIDs, MIG UUIDs, and the Apple
   `apple-gpu-0` identifier never collide across groups.
8. **Deterministic ordering**: groups and instances appear in first-seen order, mirroring the
   probe's input order (`nvidia-smi --query-gpu` index order, `nvidia-smi -L` order).
9. **Ignored IDs grammar**: `--ignored-gpu-ids` accepts a comma-separated list and is
   repeatable (both forms merge); matching is trimmed and case-insensitive.
10. **Zero-CGo**: all code builds with `CGO_ENABLED=0`; no cgo, `go-nvml`, or `gopsutil`
    GPU imports.

## User Scenarios & Testing

### User Story 1 - Homogeneous & heterogeneous NVIDIA cards (Priority: P1)

A machine with 2× `NVIDIA RTX 4090` registers one `nvidia/gpu` group with two healthy
instances. A machine with one `A100-SXM4-80GB` and one `L4` registers two groups, each with
one instance.

**Acceptance**: 2×24564 MiB aggregate to one group whose `Attributes["memory"]` is
`"25757220864"` and `is_mig` is `"false"`; heterogeneous cards split into two groups with
distinct IDs and deterministic order.

### User Story 2 - MIG partitions replace the parent (Priority: P1)

An `A100` with MIG enabled and three `1g.10gb` plus one `3g.40gb` slices registers exactly
four instances, `is_mig == "true"`, with per-profile memory of 10 GiB and 40 GiB.

**Acceptance**: the parent `GPU-…` UUID appears in no group; the four `MIG-…` IDs are the
only instances.

### User Story 3 - Ignoring devices (Priority: P1)

`--ignored-gpu-ids` suppresses a whole non-MIG card, a single MIG UUID, or a MIG-enabled
parent (cascading to all of its children).

**Acceptance**: ignoring a card removes it entirely; ignoring one MIG UUID removes only that
instance; ignoring a MIG-enabled parent removes every child and the parent.

### User Story 4 - Unhealthy card retained (Priority: P1)

A card reporting `Unknown Error` or `ERR!` is still reported, marked `Healthy=false`.

**Acceptance**: the instance is present with a non-empty `HealthDesc`.

### User Story 5 - Apple Silicon `apple/gpu` (Priority: P1)

On `darwin/arm64` with `AllowHostSandbox` true, exactly one `apple/gpu` group is emitted with
the chip model and unified memory. On `darwin/arm64` with `AllowHostSandbox` false, on
`darwin/amd64`, or on `linux`, nothing is emitted.

**Acceptance**: `(darwin, arm64, true)` ⇒ one group with `apple-gpu-0`; all other
combinations ⇒ empty.

### User Story 6 - Registration seam (Priority: P1)

The resolved devices reach `ProcessRegistryActor` through `RegisterProcessReq.Devices`, both
on the initial registration and the post-fence re-registration, and are persisted and
returned without aliasing.

**Acceptance**: a registered two-group payload round-trips through JSON with `healthy:false`
preserved; mutating the request slice after registration leaves stored state unchanged.

## Failure & Recovery Cases

| Case | Behaviour |
|------|-----------|
| `nvidia-smi` absent | empty list, nil error |
| `nvidia-smi --query-gpu` fails after printing rows | those rows parsed into groups + non-fatal error → CLI warning |
| `nvidia-smi --query-gpu` fails with no usable row | empty list + non-fatal error → CLI warning |
| `nvidia-smi -L` fails with MIG parent | non-MIG groups + non-fatal error → CLI warning |
| Card reports `Unknown Error`/`ERR!`/`[N/A]`/`N/A` | instance kept, `Healthy=false`, `HealthDesc=raw` |
| `system_profiler` / `sysctl` missing or failing | empty list, nil error |
| `sppci_model` unparsable | empty list, nil error (never a fabricated device) |
| `AllowHostSandbox == false` on macOS | empty list, nil error |
| GPU probe error during `sofa worker` | warning on stderr, worker still starts |