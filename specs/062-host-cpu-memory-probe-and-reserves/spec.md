# Feature Specification: Zero-CGo Host CPU/Memory Probe, Reserve Formula & `--meta` Node Labels

**Feature Directory**: `specs/062-host-cpu-memory-probe-and-reserves/`

**Created**: 2026-12-04

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/062-host-cpu-memory-probe-and-reserves.md` (verbatim authority)

**Depends on**: `060`

## Authorized Contract Amendment (human-signed, 2026-12-04)

**Status**: APPROVED scope change — supersedes the blueprint's literal `gopsutil/v4`
dependency clause for this slice.

The blueprint mandates `github.com/shirou/gopsutil/v4` (`mem.VirtualMemoryWithContext`,
`cpu.InfoWithContext`) as the host memory/CPU readers. That dependency cannot be added in
this execution environment: `go.mod`/`go.sum` are outside the declared write boundary and
the repository root is mounted read-only (`go get` fails with
`open /workspace/go.mod: read-only file system`).

The human operator explicitly authorized this amendment: **Slice 062's host-reader
contract is frozen as zero-dependency platform readers**, with `gopsutil/v4` recorded as an
approved future swap of `defaultHostReader` only.

Frozen replacement contract:

- Linux: `/proc/meminfo` (`MemTotal`) and `/proc/cpuinfo` (`model name`).
- Darwin: `unix.SysctlUint64("hw.memsize")` and `unix.Sysctl("machdep.cpu.brand_string")`.
- Windows: `GlobalMemoryStatusEx` via `syscall.NewLazyDLL` and the registry value
  `HKLM\HARDWARE\DESCRIPTION\System\CentralProcessor\0` → `ProcessorNameString`.
- All platforms remain zero-CGo; `golang.org/x/sys` is already a direct requirement.

The `HostReader` interface is deliberately shaped like the gopsutil calls
(`NumCPU`, `Hostname`, `VirtualMemory(ctx)`, `CPUModel(ctx)`, `LookPath`), so a future
gopsutil swap changes only `defaultHostReader` and no caller, test, or contract.

## Goal

Introduce `internal/sysinfo`, a pure-Go, zero-CGo package that probes host hardware
(logical CPU cores, total physical memory, CPU model), derives a built-in node attribute
dictionary (`os`, `arch`, `hostname`, `cpu.model`, `cpu.cores`, `memory.total`, `runtime`,
`meta.<key>`), computes allocatable capacity with a default safety reserve, and exposes
these values so `sofa worker` and `sofa server --dev` can report them through
`registry.RegisterProcessReq`.

## Non-Goals

- No scheduling or placement change (that is slice `066`).
- No GPU probing (that is slice `063`).
- No `--allow-host-sandbox` CLI flag (that is slice `061`; this slice only reserves the
  `AllowHostSandbox` option and the `host` runtime attribute).
- No `internalactor/config`, `internal/daprhost`, `internal/actor/run`, `internal/server`,
  or `web/` changes.
- No cross-platform runtime verification beyond compilation.

## Frozen Invariants

1. **Default memory reserve formula**: when `--memory-reserve` is unset (empty string),
   `reserve = min(1 GiB, totalMemoryBytes / 10)` using integer division.
2. **Explicit `"0"`**: `--memory-reserve 0` and `--cpu-reserve 0` mean zero reserve.
3. **Reject non-positive allocatable**: `reserve >= total` on either dimension is a fatal
   startup validation error (`equal` and `greater` both rejected).
4. **Meta key validation**: `--meta key=value` requires a non-empty key matching
   `^[a-zA-Z0-9_.-]+$`. Empty keys, spaces, `${`, and `=` inside the key are rejected at
   parse time. Values may be empty. Duplicate keys are last-wins deterministically.
5. **Zero-CGo**: all code builds with `CGO_ENABLED=0`; no cgo imports. The host reader is
   the human-authorized zero-dependency platform implementation described above, not
   `gopsutil/v4`; that substitution is an approved contract amendment, not a deviation.
6. Attribute emission rules: `cpu.model` is omitted when unavailable; `memory.total` is
   omitted when the reader fails; `runtime` is a deterministic, comma-joined, sorted set
   of detected container runtimes plus `host` when `AllowHostSandbox` is true.
7. Probe never panics on a failing reader. A memory-read failure returns a warning error
   while retaining every attribute that was readable, so startup can continue
   non-fatally without capacity.

## User Scenarios & Testing

### User Story 1 - Default Reserve on Unknown Hardware (Priority: P1)

An operator starts `sofa worker` without reserve flags on a 64 GiB machine. The worker
registers `total_memory_bytes = 68719476736` and `allocatable_memory_bytes = 67645734912`.

**Acceptance**: 64 GiB unset ⇒ reserve exactly 1 GiB, allocatable 63 GiB. 4 GiB unset ⇒
reserve exactly `total/10 = 429496729` bytes, allocatable `total - reserve`.

### User Story 2 - Explicit Reserve & Validation (Priority: P1)

An operator pins `--memory-reserve 2g --cpu-reserve 0.5`. The worker reserves exactly
2147483648 bytes and 500 milli-CPU. `--memory-reserve 0` yields zero reserve.

**Acceptance**: `"0"` ⇒ zero; `"2g"`/`"512m"` parsed via `wontonsched.ParseMemoryBytes`;
`"0.5"` ⇒ 500 milli-CPU; invalid literals fail before startup; reserves `>=` totals fail.

### User Story 3 - Built-in & Meta Node Attributes (Priority: P1)

The registered process carries built-in platform attributes and operator labels.

**Acceptance**: `--meta pool=gpu-ci --meta rack=a1` produces `meta.pool=gpu-ci` and
`meta.rack=a1`; invalid keys fail at parse time; duplicate keys last-wins.

### User Story 4 - Graceful Degradation (Priority: P1)

A host whose memory reader fails still registers platform/operator attributes and logs a
warning instead of crashing or refusing to start.

**Acceptance**: failing memory reader ⇒ attributes available (os/arch/hostname/meta),
non-nil warning error, no panic, no capacity reported.

## Failure & Recovery Cases

| Case | Behaviour |
|------|-----------|
| `--memory-reserve abc` | Fatal error before daemon start |
| `--memory-reserve 9999999t` | Fatal error (unknown unit) before daemon start |
| `--cpu-reserve -1` | Fatal error before daemon start |
| reserve equal to total | Fatal error `reserve must be less than total` |
| reserve greater than total | Same fatal error |
| `--meta bogus` (no `=`) | Fatal parse error before daemon start |
| `--meta =v` (empty key) | Fatal parse error |
| `--meta bad key=v` | Fatal parse error |
| Host memory reader error | Warning logged; capacity omitted; attributes retained |
